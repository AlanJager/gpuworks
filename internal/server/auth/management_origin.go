package auth

import (
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Browser origins use ASCII hostnames (international names are sent as punycode).
var originHostname = regexp.MustCompile(`^[a-zA-Z0-9_-]+(\.[a-zA-Z0-9_-]+)*\.?$`)

// WebOrigin returns a comparable HTTP(S) origin, or an empty string for a
// malformed value. A root slash and an explicit default port in server.yaml
// name the same origin a browser serializes without them.
func WebOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil ||
		(u.Path != "" && u.Path != "/") || strings.ContainsAny(raw, "?#%") {
		return ""
	}
	host := u.Hostname()
	if strings.HasPrefix(u.Host, "[") {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() {
			return ""
		}
		host = "[" + ip.String() + "]"
	} else if !originHostname.MatchString(host) {
		return ""
	}
	port := u.Port()
	if strings.HasSuffix(u.Host, ":") {
		return ""
	}
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return ""
		}
		if !(u.Scheme == "http" && n == 80 || u.Scheme == "https" && n == 443) {
			host += ":" + strconv.FormatUint(n, 10)
		}
	}
	return u.Scheme + "://" + strings.ToLower(host)
}

// ManagementOrigin is the outcome for a browser management request. The two
// origins contain only a scheme and authority, so they can be logged safely.
type ManagementOrigin struct {
	Browser, Observed string
	Allowed, Secure   bool
}

// CheckManagementOrigin evaluates the browser and transport evidence for a management write.
func (p SessionPolicy) CheckManagementOrigin(r *http.Request) ManagementOrigin {
	observed := p.Proxies.Origin(r)
	result := ManagementOrigin{Observed: WebOrigin(observed), Secure: r.TLS != nil || strings.HasPrefix(observed, "https://")}
	origins, sites := r.Header.Values("Origin"), r.Header.Values("Sec-Fetch-Site")
	if len(origins) == 1 {
		result.Browser = WebOrigin(origins[0])
	}
	site := r.Header.Get("Sec-Fetch-Site")
	if len(sites) > 1 || strings.Contains(site, ",") || site == "cross-site" || site == "same-site" {
		return result
	}
	if len(origins) == 0 {
		result.Allowed = true // Non-browser clients need no Origin.
		return result
	}
	if result.Browser == "" {
		return result
	}
	// Preserve the original comparison for direct and correctly forwarded
	// requests. Only a trusted HTTP proxy can lose the browser's authority.
	result.Allowed = strings.EqualFold(strings.TrimSuffix(origins[0], "/"), observed)
	if !result.Allowed && p.Proxies.browserBehindProxy(r) {
		result.Allowed = site == "same-origin" || len(sites) == 0 && slices.Contains(p.TrustedOrigins, result.Browser)
	}
	if result.Allowed && strings.HasPrefix(result.Browser, "https://") {
		result.Secure = true
	}
	return result
}

func (p *ProxyTrust) browserBehindProxy(r *http.Request) bool {
	if a, ok := arrivalOf(r); ok {
		return a.forwarded && a.trustedHTTPProxy
	}
	return p.Peer(r)
}
