//go:build !windows && k8senv

package testing

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"

	"github.com/giantswarm/muster/v5/internal/testing/mock"
)

type serviceAccountDiscovery struct {
	callerIssuer
	server *httptest.Server
}

func (cp *controlPlane) scenarioIssuer() *callerIssuer {
	return &cp.issuer.callerIssuer
}

// prepareCallerIssuer reserves the issuer URL before kube-apiserver starts.
// k8senv exposes its binary path but no issuer option. Kubernetes signs with
// the first --service-account-issuer. Keep the original API audience explicit.
func prepareCallerIssuer(dir, binary string) (*serviceAccountDiscovery, string, error) {
	cert, ca, err := mock.NewLocalhostCertificate()
	if err != nil {
		return nil, "", err
	}
	binary, err = filepath.Abs(binary)
	if err != nil {
		return nil, "", err
	}
	srv := httptest.NewUnstartedServer(nil)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{*cert}, MinVersion: tls.VersionTLS12}
	issuer := &serviceAccountDiscovery{server: srv, callerIssuer: callerIssuer{url: "https://" + srv.Listener.Addr().String(), ca: ca}}
	// The binary path is operator-supplied and can contain shell metacharacters.
	quotedBinary := "'" + strings.ReplaceAll(binary, "'", "'\\''") + "'"
	wrapper := filepath.Join(dir, "scenario-kube-apiserver")
	script := fmt.Sprintf("#!/bin/sh\nexec %s --service-account-issuer='%s' --api-audiences='%s' \"$@\"\n", quotedBinary, issuer.url, kubernetesAPIAudience)
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil { //nolint:gosec // k8senv executes this launcher in the run's private directory
		srv.Close()
		return nil, "", err
	}
	return issuer, wrapper, nil
}

const serviceAccountJWKSPath = "/openid/v1/jwks"

// publish fetches the public keys once with the admin client. The copy holds
// because the pool has one k8senv instance and its kube-apiserver is started
// once: k8senv makes a new signing key on every start, so a restarted or
// second API server would sign tokens these keys refuse. No request to this
// listener can select the upstream path, change its query, or access its credentials.
func (i *serviceAccountDiscovery) publish(ctx context.Context, cfg *rest.Config) error {
	c, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return err
	}
	keys, err := c.RESTClient().Get().AbsPath(serviceAccountJWKSPath).DoRaw(ctx)
	if err != nil {
		return fmt.Errorf("read ServiceAccount JWKS: %w", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+serviceAccountJWKSPath, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/jwk-set+json")
		_, _ = w.Write(keys)
	})
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// The Dex provider requires authorization and token endpoint URLs at
		// discovery. This issuer supports pre-issued ServiceAccount tokens only.
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer": i.url, "jwks_uri": i.url + serviceAccountJWKSPath,
			"authorization_endpoint": i.url + "/authorize", "token_endpoint": i.url + "/token",
		})
	})
	i.server.Config.Handler = mux
	i.server.StartTLS()
	return nil
}
