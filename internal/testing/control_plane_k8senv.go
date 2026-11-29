//go:build !windows && k8senv

package testing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/giantswarm/k8senv"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// kubernetesModeSupported: the k8senv control plane runs here.
const kubernetesModeSupported = true

// controlPlaneStartTimeout bounds the first start: kine, kube-apiserver and
// the CRDs of the code under test. A cold start takes 5 to 15 seconds; a
// loaded CI machine needs more.
const controlPlaneStartTimeout = 2 * time.Minute

// controlPlane is the one API server a muster test run shares between its
// Kubernetes-mode instances: a giantswarm/k8senv kube-apiserver on kine and
// SQLite, started on the first of them. Each instance has its own namespace
// and its own proxy in front of it; the control plane itself is never
// touched by a scenario.
//
// The pool holds one instance: a kube-apiserver costs a few hundred MiB, and
// namespaces already isolate the scenarios. It lives in a file of its own
// with a build constraint so the release binary carries neither k8senv nor
// its SQLite driver; make test-envtest builds with -tags k8senv.
type controlPlane struct {
	issuer   *serviceAccountDiscovery
	once     sync.Once
	manager  k8senv.Manager
	instance k8senv.Instance
	config   *rest.Config
	client   client.Client
	startErr error
}

// start brings the control plane up once, its data under dataDir; later
// calls report the first result.
func (cp *controlPlane) start(logger TestLogger, debug bool, dataDir string) error {
	cp.once.Do(func() {
		cp.startErr = cp.startOnce(logger, debug, dataDir)
	})
	return cp.startErr
}

func (cp *controlPlane) startOnce(logger TestLogger, debug bool, dataDir string) error {
	binaries, reason := controlPlaneBinaries()
	if reason != "" {
		return errors.New(reason)
	}
	crdDir, err := findCRDDirectory()
	if err != nil {
		return err
	}
	// k8senv logs its progress at info level; it belongs in the harness's
	// debug output, not in every run's.
	k8senv.SetLogger(slog.New(slog.NewTextHandler(testLoggerWriter{logger: logger, debug: debug}, nil)).With("component", "k8senv"))
	issuer, launcher, err := prepareCallerIssuer(dataDir, binaries.kubeAPIServer)
	if err != nil {
		return fmt.Errorf("prepare ServiceAccount issuer: %w", err)
	}
	defer func() {
		if cp.issuer == nil {
			issuer.server.Close()
		}
	}()
	manager := k8senv.NewManager(
		k8senv.WithPoolSize(1),
		k8senv.WithKineBinary(binaries.kine),
		k8senv.WithKubeAPIServerBinary(launcher),
		k8senv.WithCRDDir(crdDir),
		k8senv.WithBaseDataDir(filepath.Join(dataDir, "k8senv")),
		k8senv.WithAcquireTimeout(controlPlaneStartTimeout),
	)
	ctx, cancel := context.WithTimeout(context.Background(), controlPlaneStartTimeout)
	defer cancel()
	if err := manager.Initialize(ctx); err != nil {
		_ = manager.Shutdown()
		return fmt.Errorf("failed to initialize the k8senv control plane: %w", err)
	}
	instance, err := manager.Acquire(ctx)
	if err != nil {
		_ = manager.Shutdown()
		return fmt.Errorf("failed to start the k8senv control plane: %w", err)
	}
	cfg, err := instance.Config()
	if err != nil {
		_ = manager.Shutdown()
		return fmt.Errorf("failed to read the k8senv control plane's config: %w", err)
	}
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(musterv1alpha1.AddToScheme(scheme))
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		_ = manager.Shutdown()
		return fmt.Errorf("failed to create the k8senv client: %w", err)
	}
	if err := issuer.publish(ctx, cfg); err != nil {
		_ = manager.Shutdown()
		return fmt.Errorf("publish ServiceAccount signing keys: %w", err)
	}
	cp.issuer = issuer
	cp.manager, cp.instance, cp.config, cp.client = manager, instance, cfg, c
	if debug {
		logger.Debug("☸️  Started the k8senv control plane at %s (kine %s, kube-apiserver %s) with CRDs from %s\n", cfg.Host, binaries.kine, binaries.kubeAPIServer, crdDir)
	}
	return nil
}

// apiServerAddr is the host:port the proxies dial.
func (cp *controlPlane) apiServerAddr() string {
	if u, err := url.Parse(cp.config.Host); err == nil && u.Host != "" {
		return u.Host
	}
	return strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(cp.config.Host, "https://"), "http://"), "/")
}

// stop tears the control plane down, its processes included; a no-op when it
// never started.
func (cp *controlPlane) stop() error {
	if cp.manager == nil {
		return nil
	}
	// Released first, so the manager does not stop an instance it believes
	// in use; the purge this does is cheap on a database about to go.
	_ = cp.instance.Release()
	cp.issuer.server.Close()
	err := cp.manager.Shutdown()
	cp.manager, cp.instance = nil, nil
	return err
}

// crdChartDir is the CRD chart whose CRDs the API server gets, relative to
// the repository root.
var crdChartDir = filepath.Join("helm", "muster-crds", "files", "crds")

// findCRDDirectory locates the CRD chart's CRDs from the working directory
// upwards: muster test runs from the repository (make test, a checkout) and
// the API server needs the CRDs of the code under test, not a released copy.
func findCRDDirectory() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("failed to get current directory: %w", err)
	}
	for dir := cwd; ; dir = filepath.Dir(dir) {
		candidate := filepath.Join(dir, crdChartDir)
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			return candidate, nil
		}
		if filepath.Dir(dir) == dir {
			return "", fmt.Errorf("no %s found between %s and the filesystem root; run muster test from a muster checkout", crdChartDir, cwd)
		}
	}
}

// testLoggerWriter writes a library's log lines to the harness's debug output
// and drops them otherwise.
type testLoggerWriter struct {
	logger TestLogger
	debug  bool
}

func (w testLoggerWriter) Write(p []byte) (int, error) {
	if w.debug {
		w.logger.Debug("%s", p)
	}
	return len(p), nil
}
