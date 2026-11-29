package testing

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigsyaml "sigs.k8s.io/yaml"

	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"

	"gopkg.in/yaml.v3"
)

// Definition sources a scenario can run its muster serve instance on.
const (
	// ModeFilesystem is the default: definitions are files in the instance's
	// config directory, watched by the filesystem detector.
	ModeFilesystem = "filesystem"
	// ModeKubernetes runs the instance in Kubernetes mode against the run's
	// k8senv API server: definitions are MCPServer and Workflow CRs in the
	// instance's own namespace, read through informers; the reconciler and the
	// boot pass drive the services the way they do on an installation.
	ModeKubernetes = "kubernetes"
)

// instanceMode reports the definition source a pre-configuration asks for,
// defaulting to filesystem.
func instanceMode(config *MusterPreConfiguration) string {
	if config == nil || config.Mode == "" {
		return ModeFilesystem
	}
	return strings.ToLower(config.Mode)
}

// validateModeConfig rejects a mode block the harness cannot honour, at load
// time: an unknown mode, an apiserver block outside Kubernetes mode, and a
// stdio mock in Kubernetes mode, where muster refuses stdio definitions and
// the scenario would wait out its readiness for a server that never registers.
func validateModeConfig(config *MusterPreConfiguration) error {
	if config == nil {
		return nil
	}
	mode := instanceMode(config)
	switch mode {
	case ModeFilesystem, ModeKubernetes:
	default:
		return fmt.Errorf("pre_configuration.mode must be %q or %q, got %q", ModeFilesystem, ModeKubernetes, config.Mode)
	}
	if config.APIServer != nil {
		if mode != ModeKubernetes {
			return fmt.Errorf("pre_configuration.apiserver needs mode: %s", ModeKubernetes)
		}
		if config.APIServer.ReachableAfter < 0 {
			return fmt.Errorf("pre_configuration.apiserver.reachable_after must not be negative, got %s", config.APIServer.ReachableAfter)
		}
	}
	if mode != ModeKubernetes {
		return nil
	}
	for _, server := range config.MCPServers {
		serverType, _ := server.Config["type"].(string)
		if serverType == "" || serverType == "stdio" {
			return fmt.Errorf("mcp server %q: mode %s runs muster in Kubernetes mode, which refuses stdio servers; declare type: streamable-http or sse", server.Name, ModeKubernetes)
		}
	}
	return nil
}

// Environment variables that name the control plane's binaries; without
// them kube-apiserver is taken from KUBEBUILDER_ASSETS (where setup-envtest
// puts it) or PATH, and kine from PATH.
const (
	envKineBinary          = "MUSTER_TEST_KINE"
	envKubeAPIServerBinary = "MUSTER_TEST_KUBE_APISERVER"
)

// controlPlaneBinaryPaths are the binaries the k8senv control plane runs.
type controlPlaneBinaryPaths struct {
	kine          string
	kubeAPIServer string
}

// controlPlaneBinaries finds kine and kube-apiserver, or says why it cannot.
func controlPlaneBinaries() (controlPlaneBinaryPaths, string) {
	var paths controlPlaneBinaryPaths
	var missing []string
	paths.kine = findBinary(envKineBinary, "", "kine")
	if paths.kine == "" {
		missing = append(missing, fmt.Sprintf("kine (set %s or put it on PATH)", envKineBinary))
	}
	paths.kubeAPIServer = findBinary(envKubeAPIServerBinary, os.Getenv("KUBEBUILDER_ASSETS"), "kube-apiserver")
	if paths.kubeAPIServer == "" {
		missing = append(missing, fmt.Sprintf("kube-apiserver (set %s or KUBEBUILDER_ASSETS, or put it on PATH)", envKubeAPIServerBinary))
	}
	if len(missing) > 0 {
		return paths, "mode: kubernetes scenarios need the k8senv control plane's binaries, and these are missing: " + strings.Join(missing, ", ") + "; make test-envtest fetches them"
	}
	return paths, ""
}

// findBinary returns the binary the environment variable names, else name in
// dir, else name on PATH; "" when none exists.
func findBinary(envVar, dir, name string) string {
	if path := os.Getenv(envVar); path != "" {
		// The path comes from the environment on purpose: it is where the
		// make target or CI put the binary, and only its presence is checked.
		if _, err := os.Stat(path); err == nil { //nolint:gosec
			return path
		}
		return ""
	}
	if dir != "" {
		candidate := filepath.Join(dir, name)
		if _, err := os.Stat(candidate); err == nil { //nolint:gosec
			return candidate
		}
	}
	if path, err := exec.LookPath(name); err == nil {
		return path
	}
	return ""
}

// kubernetesModeUnavailableReason reports why Kubernetes-mode scenarios cannot
// run in this process, or "" when they can.
func kubernetesModeUnavailableReason() string {
	if !kubernetesModeSupported {
		return "mode: kubernetes scenarios need the k8senv control plane, which this binary was built without (go build -tags k8senv) or which does not run on this platform"
	}
	_, reason := controlPlaneBinaries()
	return reason
}

// renderKubeconfig writes the control plane's admin credentials into a
// kubeconfig whose server is the instance's proxy.
func renderKubeconfig(cfg *rest.Config, server string) ([]byte, error) {
	cluster := map[string]interface{}{"server": server}
	switch {
	case len(cfg.CAData) > 0:
		cluster["certificate-authority-data"] = base64.StdEncoding.EncodeToString(cfg.CAData)
	case cfg.Insecure:
		// k8senv's kube-apiserver serves a self-signed certificate it does
		// not hand out; its own clients skip verification too.
		cluster["insecure-skip-tls-verify"] = true
	default:
		return nil, errors.New("control plane config carries no CA data and does not skip verification")
	}
	user := map[string]interface{}{}
	switch {
	case cfg.BearerToken != "":
		user["token"] = cfg.BearerToken
	case len(cfg.CertData) > 0 && len(cfg.KeyData) > 0:
		user["client-certificate-data"] = base64.StdEncoding.EncodeToString(cfg.CertData)
		user["client-key-data"] = base64.StdEncoding.EncodeToString(cfg.KeyData)
	default:
		return nil, errors.New("control plane config carries neither a bearer token nor a client certificate")
	}
	kubeconfig := map[string]interface{}{
		keyAPIVersion: "v1",
		"kind":        "Config",
		"clusters": []interface{}{map[string]interface{}{
			"name":    "test",
			"cluster": cluster,
		}},
		"users": []interface{}{map[string]interface{}{
			"name": "muster",
			"user": user,
		}},
		"contexts": []interface{}{map[string]interface{}{
			"name":    "test",
			"context": map[string]interface{}{"cluster": "test", "user": "muster"},
		}},
		"current-context": "test",
	}
	return yaml.Marshal(kubeconfig)
}

// instanceNamespace derives the instance's namespace from its ID: a DNS label
// (lower case, 63 characters at most) that keeps the scenario name readable
// and stays unique through a hash of the full ID.
func instanceNamespace(instanceID string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(instanceID) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	sum := sha256.Sum256([]byte(instanceID))
	suffix := hex.EncodeToString(sum[:])[:8]
	const maxLabel = 63
	label := strings.Trim(b.String(), "-")
	if label == "" {
		label = "instance"
	}
	if len(label) > maxLabel-len(suffix)-1 {
		label = strings.TrimRight(label[:maxLabel-len(suffix)-1], "-")
	}
	return label + "-" + suffix
}

// instanceKubernetes is what a Kubernetes-mode instance owns on the shared
// control plane: its namespace, the kubeconfig muster serve was given and the
// proxy that kubeconfig points at.
type instanceKubernetes struct {
	callerIssuer   *callerIssuer
	namespace      string
	kubeconfigPath string
	proxy          *tcpRelay
	proxyPort      int
	// replicaRelays are the relays of replica 1 onwards, by index - 1.
	replicaRelays []*replicaRelay
	// organizationNamespaces are the organization namespaces the instance
	// holds (startOrganizations).
	organizationNamespaces []string
	// appliedElsewhere are the objects the instance applied outside its own
	// and its organizations' namespaces, deleted with it.
	appliedElsewhere []*unstructured.Unstructured
}

// startKubernetes prepares a Kubernetes-mode instance: the run's control
// plane (started on first use), the instance's namespace, its API server
// proxy on a port from the harness's allocator, and the kubeconfig muster
// serve reads through KUBECONFIG. With apiserver.reachable_after the proxy
// opens that long after this returns, which is after muster serve started.
func (m *musterInstanceManager) startKubernetes(ctx context.Context, instanceID, configPath string, config *MusterPreConfiguration, logger TestLogger) error {
	if instanceMode(config) != ModeKubernetes {
		return nil
	}
	if err := m.controlPlane.start(logger, m.debug, m.tempDir); err != nil { //nolint:staticcheck // always an error in a build without the k8senv tag
		return fmt.Errorf("mode %s: %w", ModeKubernetes, err)
	}

	var delay time.Duration
	if config.APIServer != nil {
		delay = config.APIServer.ReachableAfter
	}
	proxy, port, err := m.newInstanceRelay(instanceID, "api server proxy", m.controlPlane.apiServerAddr(), delay, logger)
	if err != nil {
		return err
	}

	ik := &instanceKubernetes{
		namespace:      instanceNamespace(instanceID),
		kubeconfigPath: filepath.Join(configPath, "kubeconfig"),
		proxy:          proxy,
		proxyPort:      port,
	}
	if usesScenarioCaller(config) {
		ik.callerIssuer = m.controlPlane.scenarioIssuer()
	}
	m.mu.Lock()
	m.kubernetes[instanceID] = ik
	m.mu.Unlock()

	fail := func(err error) error {
		m.stopKubernetes(instanceID, logger)
		return err
	}

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ik.namespace}}
	if err := m.controlPlane.client.Create(ctx, ns); err != nil {
		return fail(fmt.Errorf("failed to create namespace %s: %w", ik.namespace, err))
	}
	if err := m.startOrganizations(ctx, instanceID, ik, config, logger); err != nil {
		return fail(err)
	}
	kubeconfig, err := renderKubeconfig(m.controlPlane.config, "https://"+ik.proxy.addr())
	if err != nil {
		return fail(err)
	}
	if err := os.WriteFile(ik.kubeconfigPath, kubeconfig, 0o600); err != nil {
		return fail(fmt.Errorf("failed to write kubeconfig: %w", err))
	}

	if delay <= 0 {
		if err := ik.proxy.open(); err != nil {
			return fail(err)
		}
		if m.debug {
			logger.Debug("☸️  Instance %s runs in Kubernetes mode: namespace %s, api server via %s\n", instanceID, ik.namespace, ik.proxy.addr())
		}
		return nil
	}
	if m.debug {
		logger.Debug("☸️  Instance %s runs in Kubernetes mode: namespace %s, api server via %s reachable after %s\n", instanceID, ik.namespace, ik.proxy.addr(), delay)
	}
	ik.proxy.openAfter(ctx, delay, func(err error) {
		if err != nil {
			logger.Debug("⚠️  Delayed api server open for %s failed: %v\n", instanceID, err)
		} else if m.debug {
			logger.Debug("☸️  Api server for %s now reachable via %s\n", instanceID, ik.proxy.addr())
		}
	})
	return nil
}

// kubernetesFor returns the instance's Kubernetes-mode state, or nil when the
// instance runs on the filesystem.
func (m *musterInstanceManager) kubernetesFor(instanceID string) *instanceKubernetes {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.kubernetes[instanceID]
}

// definitionsRoot is the directory the instance's MCPServer and Workflow
// definitions are rendered into: muster's own config directory in filesystem
// mode, where it reads them; crs/ beside it in Kubernetes mode, where the
// harness applies them from and muster never looks.
func (m *musterInstanceManager) definitionsRoot(configPath, instanceID string) string {
	if m.kubernetesFor(instanceID) != nil {
		return filepath.Join(configPath, "crs")
	}
	return filepath.Join(configPath, "muster")
}

// applyModeConfig switches muster's main configuration to Kubernetes mode
// in the instance's namespace. A filesystem instance leaves it alone.
func (m *musterInstanceManager) applyModeConfig(mainConfig map[string]interface{}, instanceID string) {
	ik := m.kubernetesFor(instanceID)
	if ik == nil {
		return
	}
	mainConfig["kubernetes"] = true
	mainConfig[keyNamespace] = ik.namespace
	if ik.callerIssuer != nil {
		// The ServiceAccount caller's token carries the API server's audience.
		// A scenario's own writesAsCaller settings stay, an audience included.
		writes, _ := mainConfig["writesAsCaller"].(map[string]interface{})
		if writes == nil {
			writes = map[string]interface{}{}
		}
		if _, set := writes["kubernetesAudience"]; !set {
			writes["kubernetesAudience"] = kubernetesAPIAudience
		}
		mainConfig["writesAsCaller"] = writes
	}
	if len(ik.organizationNamespaces) > 0 {
		// Scope this instance to exactly the organizations its scenario owns.
		mainConfig["mcpServerNamespaceSelector"] = map[string]interface{}{
			"matchExpressions": []map[string]interface{}{{
				"key": "kubernetes.io/metadata.name", "operator": "In", "values": ik.organizationNamespaces,
			}},
		}
	}
}

// applyDefinitions creates the definitions the harness rendered into
// definitionsRoot -- the same MCPServer and Workflow documents a filesystem
// instance reads from its config directory -- as CRs in the instance's
// namespace. Straight to the control plane, not through the proxy, so a
// scenario whose API server is unreachable at start still finds its CRs there
// once it is reachable.
func (m *musterInstanceManager) applyDefinitions(ctx context.Context, instanceID, definitionsRoot string, logger TestLogger) error {
	ik := m.kubernetesFor(instanceID)
	if ik == nil {
		return nil
	}
	for _, kind := range []string{"mcpservers", "workflows"} {
		files, err := filepath.Glob(filepath.Join(definitionsRoot, kind, "*.yaml"))
		if err != nil {
			return err
		}
		for _, file := range files {
			data, err := os.ReadFile(file) //nolint:gosec
			if err != nil {
				return fmt.Errorf("failed to read definition %s: %w", file, err)
			}
			obj := &unstructured.Unstructured{}
			if err := sigsyaml.Unmarshal(data, &obj.Object); err != nil {
				return fmt.Errorf("failed to parse definition %s: %w", file, err)
			}
			// An organization's server stays in the organization's
			// namespace (mcpServerMetadata); every other definition goes to
			// the instance's.
			if !isOrganizationNamespace(obj.GetNamespace()) {
				obj.SetNamespace(ik.namespace)
			}
			if err := m.controlPlane.client.Create(ctx, obj); err != nil {
				return fmt.Errorf("failed to create %s %s in namespace %s: %w", obj.GetKind(), obj.GetName(), ik.namespace, err)
			}
			if m.debug {
				logger.Debug("☸️  Applied %s %s to namespace %s\n", obj.GetKind(), obj.GetName(), ik.namespace)
			}
		}
	}
	return nil
}

// stopKubernetes releases what the instance held on the control plane: the
// proxy and its port, the CRs of its namespace and the namespace itself
// (the control plane runs no namespace controller, so the namespace stays terminating
// -- empty, and never reused since every instance ID is unique).
func (m *musterInstanceManager) stopKubernetes(instanceID string, logger TestLogger) {
	m.mu.Lock()
	ik, exists := m.kubernetes[instanceID]
	if exists {
		delete(m.kubernetes, instanceID)
	}
	m.mu.Unlock()
	if !exists {
		return
	}
	ik.proxy.shutdown()
	m.releasePort(ik.proxyPort, instanceID, logger)
	for _, relay := range ik.replicaRelays {
		relay.proxy.shutdown()
		m.releasePort(relay.proxyPort, instanceID, logger)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	m.deleteAppliedElsewhere(ctx, instanceID, ik, logger)
	for _, ns := range ik.organizationNamespaces {
		m.releaseNamespace(ctx, ns, logger)
	}
	if ik.callerIssuer != nil {
		account, role, binding := callerObjects(ik.namespace)
		for _, obj := range []client.Object{binding, role, account} {
			if err := m.controlPlane.client.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
				logger.Debug("⚠️  Failed to delete scenario caller %T in namespace %s: %v\n", obj, ik.namespace, err)
			}
		}
	}
	inNamespace := client.InNamespace(ik.namespace)
	for _, obj := range []client.Object{&musterv1alpha1.MCPServer{}, &musterv1alpha1.Workflow{}} {
		if err := m.controlPlane.client.DeleteAllOf(ctx, obj, inNamespace); err != nil && !apierrors.IsNotFound(err) {
			logger.Debug("⚠️  Failed to delete the CRs of namespace %s: %v\n", ik.namespace, err)
		}
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ik.namespace}}
	if err := m.controlPlane.client.Delete(ctx, ns); err != nil && !apierrors.IsNotFound(err) {
		logger.Debug("⚠️  Failed to delete namespace %s: %v\n", ik.namespace, err)
	}
	if m.debug {
		logger.Debug("☸️  Released Kubernetes-mode state of %s (namespace %s)\n", instanceID, ik.namespace)
	}
}

// requireKubernetes returns the instance's Kubernetes-mode state or the error
// a filesystem-mode instance gets from a Kubernetes-only tool.
func (m *musterInstanceManager) requireKubernetes(instanceID string) (*instanceKubernetes, error) {
	ik := m.kubernetesFor(instanceID)
	if ik == nil {
		return nil, fmt.Errorf("instance %s runs in %s mode; declare pre_configuration.mode: %s", instanceID, ModeFilesystem, ModeKubernetes)
	}
	return ik, nil
}

// SetAPIServerReachable closes or opens the instance's API server proxy.
func (m *musterInstanceManager) SetAPIServerReachable(instanceID string, reachable bool) error {
	ik, err := m.requireKubernetes(instanceID)
	if err != nil {
		return err
	}
	if reachable {
		return ik.proxy.open()
	}
	ik.proxy.close()
	return nil
}

// PatchCR applies a JSON merge patch (RFC 7386: nested objects merge, null
// removes) to an object of any kind in the instance's namespace and returns
// the stored object; kind "" is MCPServer.
func (m *musterInstanceManager) PatchCR(ctx context.Context, instanceID, kind, name string, patch map[string]interface{}) (map[string]interface{}, error) {
	return m.PatchObject(ctx, instanceID, objectRef{kind: kind, name: name}, patch)
}

// GetCR reads an object of any kind in the instance's namespace as the API
// server stores it; kind "" is MCPServer.
func (m *musterInstanceManager) GetCR(ctx context.Context, instanceID, kind, name string) (map[string]interface{}, error) {
	return m.GetObject(ctx, instanceID, objectRef{kind: kind, name: name})
}

// MutateMCPServerDefinition applies mutate to an MCPServer definition of the
// instance where muster reads it: the CR in Kubernetes mode (read, mutate,
// update), the file in the instance's config directory in filesystem mode.
// Either way the change reaches muster as a definition update -- informer
// event or filesystem event -- and the reconciler acts on it.
func (m *musterInstanceManager) MutateMCPServerDefinition(ctx context.Context, instance *MusterInstance, name string, mutate func(definition map[string]interface{}) error) error {
	if ik := m.kubernetesFor(instance.ID); ik != nil {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(musterv1alpha1.GroupVersion.WithKind(kindMCPServer))
		key := client.ObjectKey{Namespace: ik.namespace, Name: name}
		if err := m.controlPlane.client.Get(ctx, key, obj); err != nil {
			return fmt.Errorf("failed to get MCPServer %s: %w", name, err)
		}
		if err := mutate(obj.Object); err != nil {
			return err
		}
		if err := m.controlPlane.client.Update(ctx, obj); err != nil {
			return fmt.Errorf("failed to update MCPServer %s: %w", name, err)
		}
		return nil
	}

	filename := filepath.Join(instance.ConfigPath, "muster", "mcpservers", name+".yaml")
	data, err := os.ReadFile(filename) //nolint:gosec
	if err != nil {
		return fmt.Errorf("failed to read MCPServer definition %s: %w", filename, err)
	}
	var definition map[string]interface{}
	if err := yaml.Unmarshal(data, &definition); err != nil {
		return fmt.Errorf("failed to parse MCPServer definition %s: %w", filename, err)
	}
	if definition == nil {
		definition = map[string]interface{}{}
	}
	if err := mutate(definition); err != nil {
		return err
	}
	out, err := yaml.Marshal(definition)
	if err != nil {
		return fmt.Errorf("failed to render MCPServer definition %s: %w", filename, err)
	}
	if err := os.WriteFile(filename, out, 0o600); err != nil {
		return fmt.Errorf("failed to write MCPServer definition %s: %w", filename, err)
	}
	return nil
}
