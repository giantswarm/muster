package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

type cimdOAuthHandler struct {
	OAuthHandler
	documents map[string]http.HandlerFunc
}

func (h cimdOAuthHandler) ClientIDMetadataDocuments() map[string]http.HandlerFunc {
	return h.documents
}

func TestMountClientIDMetadataDocuments(t *testing.T) {
	serve := func(mux *http.ServeMux, path string) (int, string) {
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		return recorder.Code, recorder.Body.String()
	}
	write := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }
	}

	mux := http.NewServeMux()
	MountClientIDMetadataDocuments(mux, cimdOAuthHandler{documents: map[string]http.HandlerFunc{
		"/.well-known/oauth-client.json": write("public"),
		"/oauth/id-jag-client.json":      write("id-jag"),
	}})
	code, body := serve(mux, "/.well-known/oauth-client.json")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "public", body)
	code, body = serve(mux, "/oauth/id-jag-client.json")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "id-jag", body)

	mux = http.NewServeMux()
	MountClientIDMetadataDocuments(mux, cimdOAuthHandler{})
	code, _ = serve(mux, "/oauth/id-jag-client.json")
	require.Equal(t, http.StatusNotFound, code)
}
