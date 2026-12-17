package admin

import (
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"testing"
)

// The JSON view of a session carries the decoded header and payload of each
// token, never the compact token or its signature: whoever reads it must not
// get a bearer token it can replay.
func TestHandleDetail_jsonNeverLeaksRawJWT(t *testing.T) {
	signature := []byte("SECRET-SIGNATURE-SHOULD-NEVER-LEAK")
	raw := buildJWT(t,
		`{"alg":"RS256","kid":"kid1"}`,
		`{"sub":"pau","aud":"kubernetes"}`,
		signature,
	)
	ts := newTestServer(t, fakeDeps(func(d *fakeDepsState) {
		d.detail = &SessionDetail{
			SessionID: "sid123",
			Subject:   "pau",
			Tokens:    []SessionToken{{Label: "muster → kubernetes", Raw: raw}},
		}
	}))
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/sessions/sid123", nil)
	req.Header.Set("Accept", "application/json")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	s := string(body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, s)
	}
	if !strings.Contains(s, `\"sub\":\"pau\"`) && !strings.Contains(s, `"sub": "pau"`) && !strings.Contains(s, `"sub":"pau"`) {
		t.Fatalf("decoded payload claim missing from JSON: %s", s)
	}
	if strings.Contains(s, raw) {
		t.Fatal("raw compact JWT leaked into JSON")
	}
	if strings.Contains(s, string(signature)) {
		t.Fatal("raw signature leaked into JSON")
	}
	if strings.Contains(s, base64.RawURLEncoding.EncodeToString(signature)) {
		t.Fatal("base64url signature leaked into JSON")
	}
}
