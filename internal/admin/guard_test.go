package admin

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newGuardedHandler(t *testing.T, deps Deps) http.Handler {
	t.Helper()
	srv, err := NewServer(Config{Token: testToken, AllowedHosts: []string{"Muster-Admin.example"}}, deps)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return srv.routes()
}

func TestGuard_requestsToTheAdminListener(t *testing.T) {
	h := newGuardedHandler(t, fakeDeps(func(*fakeDepsState) {}))

	tests := []struct {
		name   string
		host   string
		setup  func(r *http.Request)
		status int
	}{
		{name: "no token", host: "127.0.0.1:9999", status: http.StatusUnauthorized},
		{name: "wrong basic password", host: "127.0.0.1:9999", setup: func(r *http.Request) { r.SetBasicAuth("admin", "nope") }, status: http.StatusUnauthorized},
		{name: "wrong bearer", host: "127.0.0.1:9999", setup: func(r *http.Request) { r.Header.Set("Authorization", "Bearer nope") }, status: http.StatusUnauthorized},
		{name: "token as basic password, any user", host: "localhost:9999", setup: func(r *http.Request) { r.SetBasicAuth("anyone", testToken) }, status: http.StatusOK},
		{name: "token as bearer", host: "127.0.0.1:9999", setup: bearer, status: http.StatusOK},
		{name: "bearer scheme in lower case", host: "127.0.0.1:9999", setup: func(r *http.Request) { r.Header.Set("Authorization", "bearer "+testToken) }, status: http.StatusOK},
		{name: "IPv6 loopback", host: "[::1]:9999", setup: bearer, status: http.StatusOK},
		{name: "localhost without port", host: "localhost", setup: bearer, status: http.StatusOK},
		{name: "configured host, any case", host: "muster-admin.EXAMPLE:443", setup: bearer, status: http.StatusOK},
		{name: "other host with a valid token", host: "attacker.example:9999", setup: bearer, status: http.StatusForbidden},
		{name: "empty host with a valid token", host: "", setup: bearer, status: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/sessions", nil)
			r.Host = tt.host
			if tt.setup != nil {
				tt.setup(r)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tt.status {
				t.Fatalf("status=%d, want %d; body=%s", w.Code, tt.status, w.Body)
			}
			if tt.status == http.StatusUnauthorized {
				if got := w.Header().Get("WWW-Authenticate"); !strings.HasPrefix(got, "Basic ") {
					t.Fatalf("WWW-Authenticate=%q, want a Basic challenge", got)
				}
			}
		})
	}
}

// A page on another site cannot make the browser of a signed-in operator end
// a session: the browser sends the Basic credentials it has, so the token
// alone does not stop it.
func TestGuard_refusesCrossSitePost(t *testing.T) {
	deleted := false
	h := newGuardedHandler(t, fakeDeps(func(d *fakeDepsState) {
		d.onDelete = func(string) { deleted = true }
	}))

	r := httptest.NewRequest(http.MethodPost, "/sessions/sid1/delete", nil)
	r.Host = "127.0.0.1:9999"
	r.SetBasicAuth("admin", testToken)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if w.Code != http.StatusForbidden {
		t.Fatalf("status=%d, want 403", w.Code)
	}
	if deleted {
		t.Fatal("a cross-site POST ended the session")
	}
}

func TestNewServer_refusesEmptyToken(t *testing.T) {
	if _, err := NewServer(Config{}, fakeDeps(func(*fakeDepsState) {})); err == nil {
		t.Fatal("expected an error for a server without a token")
	}
}

// net/http answers "OPTIONS *" by itself unless the server turns that off;
// the admin listener sends it through the guard like every other request.
func TestServer_generalOptionsRequestPassesTheGuard(t *testing.T) {
	srv, err := NewServer(Config{Token: testToken}, fakeDeps(func(*fakeDepsState) {}))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewUnstartedServer(nil)
	ts.Config = srv.http
	ts.Start()
	defer ts.Close()

	conn, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, "OPTIONS * HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status=%d, want 401", resp.StatusCode)
	}
}

func bearer(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testToken) }
