package fleet

import "time"

// Login is the host's Claude login as `claude auth status` reports it.
type Login struct {
	// Known is false when the state could not be read: no CLI,
	// unparsable output, or a masked credentials file.
	Known bool
	// Masked is true when the CLI says logged out only because the
	// credentials file is not readable from here.
	Masked    bool
	LoggedOut bool
	// ExpiresAt is zero for an API key.
	ExpiresAt time.Time
}

// HostLogin reads the login state the way Nudge does.
func HostLogin() Login {
	st, ok := nudgeAuthStatus()
	if !ok {
		return Login{}
	}
	if !st.LoggedIn && nudgeCredentials() == credsUnreadable {
		return Login{Masked: true}
	}
	at, _ := st.expiry()
	return Login{Known: true, LoggedOut: !st.LoggedIn || st.expired(time.Now()), ExpiresAt: at}
}
