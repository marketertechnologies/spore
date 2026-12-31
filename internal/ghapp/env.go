package ghapp

import (
	"fmt"
	"strconv"
	"strings"
)

// credentialHelper answers git's `get` with the app token from the
// environment, so the token never appears in argv or a config file.
const credentialHelper = `!f() { test "$1" = get || return 0; echo username=x-access-token; echo "password=$GH_TOKEN"; }; f`

// Env returns base with GH_TOKEN and GH_ENTERPRISE_TOKEN (which gh
// reads instead for a GitHub Enterprise Server host) set to token,
// and a git credential helper added through AddConfig, so both `gh`
// and `git push` over https act as the app. The empty helper first
// clears any inherited helper (the operator's own gh or store
// credentials).
func Env(base []string, token string) []string {
	out := make([]string, 0, len(base)+7)
	for _, kv := range base {
		switch k, _, _ := strings.Cut(kv, "="); k {
		case "GH_TOKEN", "GH_ENTERPRISE_TOKEN":
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "GH_TOKEN="+token, "GH_ENTERPRISE_TOKEN="+token)
	return AddConfig(out, [2]string{"credential.helper", ""}, [2]string{"credential.helper", credentialHelper})
}

// AddConfig returns base with each key and value set through
// GIT_CONFIG_COUNT / GIT_CONFIG_KEY_n / GIT_CONFIG_VALUE_n, after any
// entries base already carries. These outrank every config file.
func AddConfig(base []string, pairs ...[2]string) []string {
	out := make([]string, 0, len(base)+2*len(pairs)+1)
	count := 0
	for _, kv := range base {
		if v, ok := strings.CutPrefix(kv, "GIT_CONFIG_COUNT="); ok {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				count = n
			}
			continue
		}
		out = append(out, kv)
	}
	for _, p := range pairs {
		out = append(out,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", count, p[0]),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", count, p[1]))
		count++
	}
	return append(out, "GIT_CONFIG_COUNT="+strconv.Itoa(count))
}

// CheckHTTPSRemote rejects a remote URL the app token cannot push to.
// An ssh remote would push as the operator's own key, not the app.
func CheckHTTPSRemote(url string) error {
	if strings.HasPrefix(url, "https://") {
		return nil
	}
	return fmt.Errorf("ghapp: remote %q is not https; the GitHub App pushes over https only (an ssh remote would push as your own key). Switch it: git remote set-url origin https://github.com/<owner>/<repo>.git", url)
}

// GHRepo turns an https origin URL into gh's GH_REPO form
// (HOST/OWNER/REPO). Pinning gh to origin keeps it from resolving a
// different remote (gh prefers `upstream`) than the one git pushes to.
func GHRepo(url string) (string, error) {
	if err := CheckHTTPSRemote(url); err != nil {
		return "", err
	}
	parts := strings.Split(strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(url, "https://"), "/"), ".git"), "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", fmt.Errorf("ghapp: remote %q is not https://<host>/<owner>/<repo>", url)
	}
	host := parts[0]
	if _, h, ok := strings.Cut(host, "@"); ok {
		host = h
	}
	return host + "/" + parts[1] + "/" + parts[2], nil
}
