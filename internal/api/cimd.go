package api

import (
	"net/http"

	"github.com/giantswarm/muster/v5/pkg/logging"
)

// MountClientIDMetadataDocuments serves the Client ID Metadata Documents muster
// hosts itself on mux.
func MountClientIDMetadataDocuments(mux *http.ServeMux, handler OAuthHandler) {
	for path, serve := range handler.ClientIDMetadataDocuments() {
		mux.HandleFunc(path, serve)
		logging.Info("OAuth", "Mounted a Client ID Metadata Document at %s", path)
	}
}
