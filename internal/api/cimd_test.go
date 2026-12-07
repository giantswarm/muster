package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

type cimdOAuthHandler struct {
	OAuthHandler
	idJAG http.HandlerFunc
}

func (cimdOAuthHandler) ShouldServeCIMD() bool { return true }
func (cimdOAuthHandler) GetCIMDPath() string   { return "/.well-known/oauth-client.json" }
func (cimdOAuthHandler) GetCIMDHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("public")) }
}
func (h cimdOAuthHandler) IDJAGCIMD() (string, http.HandlerFunc) {
	return "/.well-known/oauth-client-id-jag.json", h.idJAG
}

func TestMountCIMDs(t *testing.T) {
	serve := func(mux *http.ServeMux, path string) (int, string) {
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		return recorder.Code, recorder.Body.String()
	}

	mux := http.NewServeMux()
	MountCIMDs(mux, cimdOAuthHandler{idJAG: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("id-jag")) }})
	code, body := serve(mux, "/.well-known/oauth-client.json")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "public", body)
	code, body = serve(mux, "/.well-known/oauth-client-id-jag.json")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "id-jag", body)

	mux = http.NewServeMux()
	MountCIMDs(mux, cimdOAuthHandler{})
	code, _ = serve(mux, "/.well-known/oauth-client-id-jag.json")
	require.Equal(t, http.StatusNotFound, code)
}
