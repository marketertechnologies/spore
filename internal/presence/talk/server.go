package talk

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

//go:embed web
var web embed.FS

const (
	cookieName  = "spore_talk"
	sessionLife = 7 * 24 * time.Hour
	maxSessions = 32
	maxBody     = 32 << 10

	// Per minute, for the whole server: every client arrives from
	// loopback, so there is no address to tell them apart by.
	requestRate = 600
	loginRate   = 10
	sendRate    = 20
)

const csp = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// Server serves the page and its API.
type Server struct {
	tokenSum       [32]byte
	hosts          map[string]bool
	store          *Store
	coordinatorDir string

	requests, logins, sends rateWindow

	mu       sync.Mutex
	sessions map[[32]byte]time.Time
}

// NewServer builds a server for enabled settings. coordinatorDir holds
// one <project>/inbox per coordinator.
func NewServer(cfg Settings, store *Store, coordinatorDir string) (*Server, error) {
	if !cfg.Enabled || len(cfg.Token) < minTokenLen {
		return nil, errors.New("talk: settings are not enabled")
	}
	s := &Server{
		tokenSum:       sha256.Sum256([]byte(cfg.Token)),
		hosts:          map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true},
		store:          store,
		coordinatorDir: coordinatorDir,
		requests:       rateWindow{max: requestRate},
		logins:         rateWindow{max: loginRate},
		sends:          rateWindow{max: sendRate},
		sessions:       map[[32]byte]time.Time{},
	}
	if host, _, err := net.SplitHostPort(cfg.Listen); err == nil {
		s.hosts[host] = true
	}
	for _, h := range cfg.Hosts {
		s.hosts[h] = true
	}
	return s, nil
}

// Listen opens addr after checking it is loopback, and checks again
// what was actually bound.
func Listen(addr string) (net.Listener, error) {
	addr, err := loopbackAddr(addr)
	if err != nil {
		return nil, fmt.Errorf("talk: %w", err)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		// OpError quotes the address, which is a private setting.
		var op *net.OpError
		if errors.As(err, &op) {
			err = op.Err
		}
		return nil, fmt.Errorf("talk: listen: %w", err)
	}
	if tcp, ok := ln.Addr().(*net.TCPAddr); !ok || !tcp.IP.IsLoopback() {
		_ = ln.Close()
		return nil, errors.New("talk: bound address is not loopback")
	}
	return ln, nil
}

func (s *Server) httpServer() *http.Server {
	return &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
}

// Serve runs on ln until ctx ends.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := s.httpServer()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		stop, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return srv.Shutdown(stop)
	}
}

// Handler is the whole server behind its request checks.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", asset("web/index.html", "text/html; charset=utf-8"))
	mux.HandleFunc("GET /app.js", asset("web/app.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /app.css", asset("web/app.css", "text/css; charset=utf-8"))
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("GET /api/projects", s.authed(s.listProjects))
	mux.HandleFunc("GET /api/messages", s.authed(s.listMessages))
	mux.HandleFunc("POST /api/messages", s.authed(s.send))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Permissions-Policy", "microphone=(self), camera=(), geolocation=()")

		// The Host check stops a rebound DNS name from reaching the
		// server as the page's own origin.
		if name, _, ok := splitHost(r.Host, ""); !ok || !s.hosts[name] {
			fail(w, http.StatusForbidden, "host not allowed")
			return
		}
		// Refused before counting, or any web page open in a browser
		// that reaches the port could spend the operator's budget.
		if foreignPage(r) {
			fail(w, http.StatusForbidden, "cross-site request")
			return
		}
		if !s.requests.allow(s.store.Now()) {
			fail(w, http.StatusTooManyRequests, "too many requests")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if !s.originOK(r) {
				fail(w, http.StatusForbidden, "origin not allowed")
				return
			}
			if ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || ct != "application/json" {
				fail(w, http.StatusUnsupportedMediaType, "want application/json")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		}
		mux.ServeHTTP(w, r)
	})
}

// foreignPage reports a request the browser says another page made. A
// link to the page is let through: it loads a document, in view.
func foreignPage(r *http.Request) bool {
	site := r.Header.Get("Sec-Fetch-Site")
	if site != "cross-site" && site != "same-site" {
		return false
	}
	return r.Method != http.MethodGet || r.Header.Get("Sec-Fetch-Dest") != "document"
}

// splitHost splits a Host header value, filling defaultPort when it has
// none.
func splitHost(hostport, defaultPort string) (name, port string, ok bool) {
	u, err := url.Parse("//" + hostport)
	if err != nil || u.Host != hostport || u.Hostname() == "" {
		return "", "", false
	}
	if port = u.Port(); port == "" {
		port = defaultPort
	}
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), ".")), port, true
}

// originOK wants an allowlisted Origin that is also the Host the
// request was sent to. The port counts: SameSite cookies are shared by
// every port of a host, so a page from another local server is same-site.
func (s *Server) originOK(r *http.Request) bool {
	u, err := url.Parse(r.Header.Get("Origin"))
	if err != nil {
		return false
	}
	def := map[string]string{"http": "80", "https": "443"}[u.Scheme]
	if def == "" {
		return false
	}
	name, port, ok := splitHost(u.Host, def)
	hostName, hostPort, hostOK := splitHost(r.Host, def)
	return ok && hostOK && s.hosts[name] && name == hostName && port == hostPort
}

func asset(path, contentType string) http.HandlerFunc {
	body, err := web.ReadFile(path)
	if err != nil {
		panic(err)
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(body)
	}
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, msg string) {
	reply(w, status, map[string]string{"error": msg})
}

func readBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	err := dec.Decode(v)
	if err == nil && dec.More() {
		err = errors.New("trailing data")
	}
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		fail(w, http.StatusRequestEntityTooLarge, "request too large")
	case err != nil:
		fail(w, http.StatusBadRequest, "bad request")
	default:
		return true
	}
	return false
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if !s.logins.allow(s.store.Now()) {
		fail(w, http.StatusTooManyRequests, "too many login attempts; wait a minute")
		return
	}
	var in struct {
		Token string `json:"token"`
	}
	if !readBody(w, r, &in) {
		return
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(in.Token)))
	if subtle.ConstantTimeCompare(sum[:], s.tokenSum[:]) != 1 {
		fail(w, http.StatusUnauthorized, "wrong token")
		return
	}
	id, err := randomHex(32)
	if err != nil {
		fail(w, http.StatusInternalServerError, "no session")
		return
	}
	s.addSession(id)
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    id,
		Path:     "/",
		MaxAge:   int(sessionLife / time.Second),
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		// An HTTPS origin means a proxy terminates TLS in front.
		Secure: strings.HasPrefix(r.Header.Get("Origin"), "https://"),
	})
	reply(w, http.StatusOK, map[string]bool{"ok": true})
}

// addSession keeps sessions in memory only, so a restart logs out.
func (s *Server) addSession(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.store.Now()
	var oldest [32]byte
	var oldestAt time.Time
	for k, exp := range s.sessions {
		if !now.Before(exp) {
			delete(s.sessions, k)
			continue
		}
		if oldestAt.IsZero() || exp.Before(oldestAt) {
			oldest, oldestAt = k, exp
		}
	}
	if len(s.sessions) >= maxSessions {
		delete(s.sessions, oldest)
	}
	s.sessions[sha256.Sum256([]byte(id))] = now.Add(sessionLife)
}

func (s *Server) authed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(cookieName)
		if err == nil {
			s.mu.Lock()
			exp, ok := s.sessions[sha256.Sum256([]byte(c.Value))]
			s.mu.Unlock()
			if ok && s.store.Now().Before(exp) {
				next(w, r)
				return
			}
		}
		fail(w, http.StatusUnauthorized, "log in first")
	}
}

func (s *Server) listProjects(w http.ResponseWriter, _ *http.Request) {
	names, err := Projects(s.coordinatorDir)
	if err != nil {
		fail(w, http.StatusInternalServerError, "cannot list projects")
		return
	}
	reply(w, http.StatusOK, map[string]any{"projects": names})
}

func (s *Server) listMessages(w http.ResponseWriter, _ *http.Request) {
	names, err := Projects(s.coordinatorDir)
	if err != nil {
		fail(w, http.StatusInternalServerError, "cannot list projects")
		return
	}
	entries, err := s.store.Recent(func(project string) (string, bool) {
		i := slices.Index(names, project)
		if i < 0 {
			return "", false
		}
		return s.inbox(names[i]), true
	})
	if err != nil {
		fail(w, http.StatusInternalServerError, "cannot read messages")
		return
	}
	reply(w, http.StatusOK, map[string]any{"messages": entries})
}

func (s *Server) inbox(project string) string {
	return filepath.Join(s.coordinatorDir, project, "inbox")
}

func (s *Server) send(w http.ResponseWriter, r *http.Request) {
	if !s.sends.allow(s.store.Now()) {
		fail(w, http.StatusTooManyRequests, "too many messages; wait a minute")
		return
	}
	var in struct {
		Project string `json:"project"`
		Text    string `json:"text"`
	}
	if !readBody(w, r, &in) {
		return
	}
	names, err := Projects(s.coordinatorDir)
	if err != nil {
		fail(w, http.StatusInternalServerError, "cannot list projects")
		return
	}
	i := slices.Index(names, in.Project)
	if i < 0 {
		fail(w, http.StatusNotFound, "unknown project")
		return
	}
	text := strings.TrimSpace(strings.Map(func(c rune) rune {
		if unicode.IsControl(c) && c != '\n' && c != '\t' {
			return ' '
		}
		return c
	}, in.Text))
	switch {
	case text == "":
		fail(w, http.StatusBadRequest, "empty message")
		return
	case len(text) > MaxText:
		fail(w, http.StatusRequestEntityTooLarge, "message too long")
		return
	}
	m, err := s.store.Send(names[i], s.inbox(names[i]), text)
	if err != nil {
		log.Printf("spore presence: cannot send: %v", err)
		fail(w, http.StatusInternalServerError, "cannot send")
		return
	}
	reply(w, http.StatusCreated, map[string]string{"id": m.ID})
}

// rateWindow allows max hits in any one minute.
type rateWindow struct {
	max  int
	mu   sync.Mutex
	hits []time.Time
}

func (l *rateWindow) allow(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hits = slices.DeleteFunc(l.hits, func(t time.Time) bool { return now.Sub(t) >= time.Minute })
	if len(l.hits) >= l.max {
		return false
	}
	l.hits = append(l.hits, now)
	return true
}
