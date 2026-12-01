package httpx

import (
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

// ClientIP returns the address of the client that made r.
//
// With trustProxy set, the gateway sits behind a reverse proxy (Caddy) that
// appends the real peer address to X-Forwarded-For, so the last entry is the
// one the proxy saw. Earlier entries come from the client and can be forged,
// so they are ignored. Without trustProxy, the header is ignored entirely and
// the TCP peer address is used.
func ClientIP(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if ip := strings.TrimSpace(parts[len(parts)-1]); ip != "" {
				return ip
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// LimitKey turns a client address into the key that per-client limits count
// against. An IPv4 address is its own key. An IPv6 address is cut to its /64,
// because one customer line gets a whole /64 (or more) and can pick a fresh
// address for every request. Text that is not an IP address is returned as is.
func LimitKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.Unmap().WithZone("")
	if addr.Is4() {
		return addr.String()
	}
	p, err := addr.Prefix(64)
	if err != nil {
		return addr.String()
	}
	return p.String()
}

// OriginChecker returns a WebSocket CheckOrigin function. A request is allowed
// when:
//
//   - it has no Origin header (not a browser: the k6 load test, the Go check
//     scripts; an Origin check cannot stop those anyway), or
//   - its Origin host equals the Host it was sent to (the page and the socket
//     come from the same site, including behind a proxy that keeps Host), or
//   - its Origin exactly matches an entry in allowed, such as
//     "https://draw.example.com" (scheme and host, no path).
//
// Anything else is a page on another site trying to open a socket with the
// visitor's browser, and is refused.
func OriginChecker(allowed []string) func(*http.Request) bool {
	set := make(map[string]struct{}, len(allowed))
	for _, a := range allowed {
		if a = strings.TrimRight(strings.TrimSpace(a), "/"); a != "" {
			set[strings.ToLower(a)] = struct{}{}
		}
	}
	return func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" {
			return true
		}
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" {
			return false
		}
		if strings.EqualFold(u.Host, r.Host) {
			return true
		}
		_, ok := set[strings.ToLower(u.Scheme+"://"+u.Host)]
		return ok
	}
}

// SplitList parses a comma-separated config value, dropping empty entries.
func SplitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
