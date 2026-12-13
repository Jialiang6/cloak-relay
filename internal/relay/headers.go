package relay

import (
	"net"
	"net/http"
	"strings"
)

var hopByHopHeaders = []string{
	"Connection",
	"Proxy-Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

// stripHopByHop removes connection-scoped headers and any header named by a
// Connection token. When keepUpgrade is true the Connection and Upgrade headers
// are preserved so an HTTP Upgrade can be forwarded end-to-end.
func stripHopByHop(h http.Header, keepUpgrade bool) {
	for _, v := range h.Values("Connection") {
		for _, token := range strings.Split(v, ",") {
			token = strings.TrimSpace(token)
			if token == "" {
				continue
			}
			if keepUpgrade && (strings.EqualFold(token, "upgrade") || strings.EqualFold(token, "keep-alive")) {
				continue
			}
			h.Del(token)
		}
	}
	for _, k := range hopByHopHeaders {
		if keepUpgrade && (k == "Connection" || k == "Upgrade") {
			continue
		}
		h.Del(k)
	}
	// Proxy-Authorization is never forwarded even during an Upgrade, because
	// the header is consumed here and replaced when an upstream proxy is used.
	h.Del("Proxy-Authorization")
	h.Del("Proxy-Connection")
}

func isUpgradeRequest(h http.Header) bool {
	if h.Get("Upgrade") == "" {
		return false
	}
	for _, v := range h.Values("Connection") {
		for _, token := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

func copyHeader(dst, src http.Header) {
	for k, values := range src {
		for _, v := range values {
			dst.Add(k, v)
		}
	}
}

// normalizeConnectTarget turns an authority-form CONNECT target into host:port,
// defaulting to 443 and rejecting header-injection characters and malformed
// hosts. The target is copied into the upstream CONNECT request line, so a
// client must not be able to smuggle '@', '/', '?', control bytes, or similar
// into it.
func normalizeConnectTarget(target string) (string, error) {
	target = strings.TrimSpace(target)
	if target == "" || strings.ContainsAny(target, " \t\r\n") {
		return "", errInvalidTarget
	}
	if host, port, err := net.SplitHostPort(target); err == nil {
		if !validPort(port) || !validHost(host) {
			return "", errInvalidTarget
		}
		return net.JoinHostPort(host, port), nil
	}
	// No port: accept a bare hostname, a bare IP, or a bracketed IPv6 literal.
	if strings.HasPrefix(target, "[") && strings.HasSuffix(target, "]") {
		host := strings.TrimSuffix(strings.TrimPrefix(target, "["), "]")
		if !validHost(host) {
			return "", errInvalidTarget
		}
		return net.JoinHostPort(host, "443"), nil
	}
	if strings.Contains(target, ":") {
		return "", errInvalidTarget
	}
	if !validHost(target) {
		return "", errInvalidTarget
	}
	return net.JoinHostPort(target, "443"), nil
}

// validHost accepts an IP literal or a conservative DNS name. It deliberately
// rejects characters that have meaning in a URI/authority or in HTTP framing.
func validHost(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	if net.ParseIP(host) != nil {
		return true
	}
	host = strings.TrimSuffix(host, ".")
	if host == "" {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
				(c >= '0' && c <= '9') || c == '-' || c == '_' {
				continue
			}
			return false
		}
	}
	return true
}

func validPort(port string) bool {
	if port == "" {
		return false
	}
	n := 0
	for _, r := range port {
		if r < '0' || r > '9' {
			return false
		}
		n = n*10 + int(r-'0')
		if n > 65535 {
			return false
		}
	}
	return n >= 1
}
