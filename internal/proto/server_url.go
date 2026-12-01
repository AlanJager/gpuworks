package proto

import (
	"net/url"
	"strings"
)

// Hello.ServerURL is the control-plane base URL the agent dialed for this
// connection, whatever set it (its configuration file, environment or flag).
// The server shows it to an administrator next to the node's recorded server
// address, who may adopt it; it is never stored or adopted on its own, since
// anyone holding the node's token could report any address. An agent the
// server dials, and agents that predate the field, send none.

// MaxServerURLLen bounds Hello.ServerURL: the server stores at most this
// many bytes of it.
const MaxServerURLLen = 512

// NormalizeServerURL is the server URL as the wire carries it: trimmed,
// without a trailing slash, or "" for a value that is not an absolute
// http(s) URL without credentials, query or fragment, or is longer than
// MaxServerURLLen. A path prefix (a reverse proxy's route) is kept. The agent
// applies it before sending and the server again on receipt, since the
// server never trusts what an agent sends.
func NormalizeServerURL(raw string) string {
	v := strings.TrimRight(strings.TrimSpace(raw), "/")
	if v == "" || len(v) > MaxServerURLLen || strings.ContainsAny(v, " \t\r\n\x00") {
		return ""
	}
	u, err := url.Parse(v)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return ""
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return ""
	}
	return v
}
