//go:build windows || !k8senv

package testing

import (
	"errors"
	"net/url"
	"strings"

	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// kubernetesModeSupported: the muster binary carries no control plane unless it
// is built with the k8senv tag (make test-envtest does); k8senv's processes are
// not supported on Windows. Every mode: kubernetes scenario is then reported as
// skipped. The tag keeps k8senv and its SQLite driver out of the release binary
// and the scratch image.
const kubernetesModeSupported = false

// controlPlane is the stand-in for the control plane a k8senv build starts: it
// never starts, and says why.
type controlPlane struct {
	config *rest.Config
	client client.Client
}

func (cp *controlPlane) start(TestLogger, bool, string) error {
	return errors.New(kubernetesModeUnavailableReason())
}

func (cp *controlPlane) apiServerAddr() string {
	if cp.config == nil {
		return ""
	}
	if u, err := url.Parse(cp.config.Host); err == nil && u.Host != "" {
		return u.Host
	}
	return strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(cp.config.Host, "https://"), "http://"), "/")
}

func (cp *controlPlane) scenarioIssuer() *callerIssuer { return nil }

func (cp *controlPlane) stop() error { return nil }
