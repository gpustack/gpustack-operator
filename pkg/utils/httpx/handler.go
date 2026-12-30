package httpx

import (
	"net"
	"net/http"
	"strconv"
	"strings"
)

// LoopbackAccessHandlerFunc restricts an HTTP handler function to loopback
// peers targeting a loopback Host header, returning 404 Not Found otherwise.
type LoopbackAccessHandlerFunc func(http.ResponseWriter, *http.Request)

func (f LoopbackAccessHandlerFunc) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackRequest(r) {
		http.NotFound(w, r)
		return
	}

	f(w, r)
}

func isLoopbackRequest(r *http.Request) bool {
	if r == nil {
		return false
	}

	remoteIP := parseRemoteIP(r.RemoteAddr)
	if remoteIP == nil || !remoteIP.IsLoopback() {
		return false
	}

	host, ok := parseRequestHost(r.Host)
	if !ok {
		return false
	}

	return host == "127.0.0.1" || host == "::1" || strings.EqualFold(host, "localhost")
}

func parseRemoteIP(remoteAddr string) net.IP {
	addr := strings.TrimSpace(remoteAddr)
	if addr == "" {
		return nil
	}

	if host, port, err := net.SplitHostPort(addr); err == nil {
		if !isValidPort(port) {
			return nil
		}
		if strings.HasPrefix(addr, "[") && !strings.Contains(host, ":") {
			return nil
		}
		return net.ParseIP(host)
	}

	return net.ParseIP(stripIPv6Brackets(addr))
}

func parseRequestHost(rawHost string) (string, bool) {
	raw := strings.TrimSpace(rawHost)
	if raw == "" {
		return "", false
	}

	if host, port, err := net.SplitHostPort(raw); err == nil {
		if !isValidPort(port) {
			return "", false
		}
		if strings.HasPrefix(raw, "[") && !strings.Contains(host, ":") {
			return "", false
		}
		return host, true
	}

	return stripIPv6Brackets(raw), true
}

func stripIPv6Brackets(s string) string {
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		inner := s[1 : len(s)-1]
		if strings.Contains(inner, ":") {
			return inner
		}
	}
	return s
}

func isValidPort(port string) bool {
	p, err := strconv.ParseUint(port, 10, 16)
	return err == nil && p > 0
}
