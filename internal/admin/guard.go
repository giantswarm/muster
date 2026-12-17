package admin

import (
	"crypto/sha256"
	"crypto/subtle"
	"net"
	"net/http"
	"strings"
)

// loopbackHosts are the Host values the admin listener always accepts: the
// names a browser uses behind `kubectl port-forward` or on the host itself.
var loopbackHosts = []string{"localhost", "127.0.0.1", "::1"}

// guard wraps the admin router with the checks every request passes, in this
// order:
//
//  1. The Host header names an allowed host, so a page on another site cannot
//     reach the listener through DNS rebinding.
//  2. The request carries the admin token, as the password of HTTP Basic auth
//     (a browser prompts for it) or as a Bearer token (for curl).
//  3. A state-changing request (POST) comes from the admin UI itself, not from
//     another site.
func guard(next http.Handler, token string, extraHosts []string) http.Handler {
	allowed := make(map[string]struct{}, len(loopbackHosts)+len(extraHosts))
	for _, h := range append(append([]string{}, loopbackHosts...), extraHosts...) {
		if h = normalizeHost(h); h != "" {
			allowed[h] = struct{}{}
		}
	}
	want := sha256.Sum256([]byte(token))

	csrf := http.NewCrossOriginProtection().Handler(next)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := allowed[requestHost(r)]; !ok {
			http.Error(w, "host not allowed", http.StatusForbidden)
			return
		}
		if !tokenMatches(r, want) {
			w.Header().Set("WWW-Authenticate", `Basic realm="muster admin", charset="UTF-8"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		csrf.ServeHTTP(w, r)
	})
}

// tokenMatches compares digests so that neither the content nor the length
// of the token leaks through the time the comparison takes.
func tokenMatches(r *http.Request, want [sha256.Size]byte) bool {
	var got string
	if _, password, ok := r.BasicAuth(); ok {
		got = password
	} else if h := r.Header.Get("Authorization"); len(h) > len("Bearer ") && strings.EqualFold(h[:len("Bearer ")], "Bearer ") {
		// The scheme name is case-insensitive (RFC 9110, section 11.1).
		got = strings.TrimSpace(h[len("Bearer "):])
	} else {
		return false
	}
	digest := sha256.Sum256([]byte(got))
	return subtle.ConstantTimeCompare(digest[:], want[:]) == 1
}

// requestHost returns the host of the request's Host header without its port,
// in lower case, and without the brackets of an IPv6 literal.
func requestHost(r *http.Request) string {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return normalizeHost(host)
}

func normalizeHost(h string) string {
	h = strings.TrimSpace(h)
	h = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
	return strings.ToLower(strings.TrimSuffix(h, "."))
}
