package release

// WindowsLaunch is sent over the owner-only supervisor socket. The launcher
// presents ProbeCookie to the authenticated session endpoint and checks that
// the response contains Proof, which it never sends over the forwarded port.
type WindowsLaunch struct {
	Admission   string `json:"admission,omitempty"`
	StartID     string `json:"start_id,omitempty"`
	Identity    string `json:"identity"`
	BrowserURL  string `json:"browser_url"`
	ProbeCookie string `json:"probe_cookie"`
	Proof       string `json:"proof"`
}

const (
	ManagementSessionCookie = "ailab_session"
	ManagementSessionPath   = "/api/v1/session"
)
