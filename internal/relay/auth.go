package relay

import (
	"crypto/subtle"
	"encoding/base64"
	"net/http"
	"strings"

	"cloakrelay/internal/config"
)

// Authenticate checks the Proxy-Authorization header against the shared
// credentials. If Auth.Username is empty any username is accepted.
func Authenticate(h http.Header, auth config.Auth) bool {
	v := strings.TrimSpace(h.Get("Proxy-Authorization"))
	const prefix = "basic "
	if len(v) <= len(prefix) || !strings.EqualFold(v[:len(prefix)], prefix) {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(v[len(prefix):]))
	if err != nil {
		return false
	}
	i := strings.IndexByte(string(raw), ':')
	if i < 0 {
		return false
	}
	user, pass := raw[:i], raw[i+1:]
	if auth.Username != "" && subtle.ConstantTimeCompare(user, []byte(auth.Username)) != 1 {
		return false
	}
	return subtle.ConstantTimeCompare(pass, []byte(auth.Password)) == 1
}

// AuthenticateBearer checks an admin API bearer token.
func AuthenticateBearer(h http.Header, token string) bool {
	v := strings.TrimSpace(h.Get("Authorization"))
	const prefix = "bearer "
	if len(v) <= len(prefix) || !strings.EqualFold(v[:len(prefix)], prefix) {
		return false
	}
	got := strings.TrimSpace(v[len(prefix):])
	return subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
}
