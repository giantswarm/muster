package api

import (
	"net/http"

	"github.com/giantswarm/muster/v5/pkg/logging"
)

// MountCIMDs serves muster's self-hosted Client ID Metadata Documents on mux:
// the public one muster signs in with at backends and, when configured, the
// private_key_jwt one it authenticates with when it exchanges ID-JAGs for
// access tokens.
func MountCIMDs(mux *http.ServeMux, handler OAuthHandler) {
	if handler.ShouldServeCIMD() {
		if path, serve := handler.GetCIMDPath(), handler.GetCIMDHandler(); path != "" && serve != nil {
			mux.HandleFunc(path, serve)
			logging.Info("OAuth", "Mounted self-hosted CIMD at %s", path)
		}
	}
	if path, serve := handler.IDJAGCIMD(); path != "" && serve != nil {
		mux.HandleFunc(path, serve)
		logging.Info("OAuth", "Mounted the ID-JAG Client ID Metadata Document at %s", path)
	}
}
