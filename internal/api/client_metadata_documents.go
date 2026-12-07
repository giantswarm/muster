package api

import (
	"net/http"

	"github.com/giantswarm/muster/v5/pkg/logging"
)

// MountClientMetadataDocuments serves muster's self-hosted Client ID Metadata
// Documents on mux: the public document muster signs in with at backends and,
// when configured, the private_key_jwt document it redeems ID-JAGs with.
func MountClientMetadataDocuments(mux *http.ServeMux, handler OAuthHandler) {
	if handler.ShouldServeCIMD() {
		if path, serve := handler.GetCIMDPath(), handler.GetCIMDHandler(); path != "" && serve != nil {
			mux.HandleFunc(path, serve)
			logging.Info("OAuth", "Mounted self-hosted CIMD at %s", path)
		}
	}
	if path, serve := handler.IDJAGClientMetadataDocument(); path != "" && serve != nil {
		mux.HandleFunc(path, serve)
		logging.Info("OAuth", "Mounted the ID-JAG client metadata document at %s", path)
	}
}
