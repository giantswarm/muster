package callerwrite

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// Clients of one factory share one REST mapper, so a caller's client does
// not download the apiserver's API discovery again before its first request.
// The mapper is lazy: building the clients contacts no apiserver.
func TestKubernetesClientFactory_SharesOneRESTMapper(t *testing.T) {
	factory := NewKubernetesClientFactory(&rest.Config{Host: "https://127.0.0.1:1", BearerToken: "muster-sa"})

	alice, err := factory("alice-token")
	require.NoError(t, err)
	bob, err := factory("bob-token")
	require.NoError(t, err)

	assert.Same(t, alice.RESTMapper(), bob.RESTMapper())
}

// fakeAPIServer serves the core group's discovery and its ConfigMaps and
// Secrets, recording the bearer of every request.
type fakeAPIServer struct {
	mu sync.Mutex
	// bearers maps a request path to the Authorization headers it came with.
	bearers map[string][]string
	// failDiscovery answers the core group's resource list with an error
	// while it is above zero, counting down.
	failDiscovery int
	// secrets makes the core group list Secrets, as a resource installed
	// later would appear.
	secrets bool
}

func (f *fakeAPIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	if f.bearers == nil {
		f.bearers = map[string][]string{}
	}
	f.bearers[r.URL.Path] = append(f.bearers[r.URL.Path], r.Header.Get("Authorization"))
	fail := f.failDiscovery > 0 && r.URL.Path == "/api/v1"
	if fail {
		f.failDiscovery--
	}
	secrets := f.secrets
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if fail {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(metav1.Status{
			TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
			Status:   metav1.StatusFailure, Code: http.StatusServiceUnavailable, Reason: metav1.StatusReasonServiceUnavailable,
		})
		return
	}
	var body any
	switch r.URL.Path {
	case "/api":
		body = metav1.APIVersions{TypeMeta: metav1.TypeMeta{Kind: "APIVersions"}, Versions: []string{"v1"}}
	case "/apis":
		body = metav1.APIGroupList{TypeMeta: metav1.TypeMeta{Kind: "APIGroupList", APIVersion: "v1"}}
	case "/api/v1":
		resources := []metav1.APIResource{{Name: "configmaps", Namespaced: true, Kind: "ConfigMap", Verbs: metav1.Verbs{"get"}}}
		if secrets {
			resources = append(resources, metav1.APIResource{Name: "secrets", Namespaced: true, Kind: "Secret", Verbs: metav1.Verbs{"get"}})
		}
		body = metav1.APIResourceList{TypeMeta: metav1.TypeMeta{Kind: "APIResourceList", APIVersion: "v1"}, GroupVersion: "v1", APIResources: resources}
	case "/api/v1/namespaces/default/configmaps/settings":
		body = corev1.ConfigMap{TypeMeta: metav1.TypeMeta{Kind: "ConfigMap", APIVersion: "v1"}, ObjectMeta: metav1.ObjectMeta{Name: "settings", Namespace: "default"}}
	case "/api/v1/namespaces/default/secrets/token":
		body = corev1.Secret{TypeMeta: metav1.TypeMeta{Kind: "Secret", APIVersion: "v1"}, ObjectMeta: metav1.ObjectMeta{Name: "token", Namespace: "default"}}
	default:
		http.NotFound(w, r)
		return
	}
	_ = json.NewEncoder(w).Encode(body)
}

func (f *fakeAPIServer) seen(path string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.bearers[path]...)
}

func (f *fakeAPIServer) set(change func(*fakeAPIServer)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

func getConfigMap(t *testing.T, client ctrlclient.Client) error {
	t.Helper()
	return client.Get(context.Background(), ctrlclient.ObjectKey{Namespace: "default", Name: "settings"}, &corev1.ConfigMap{})
}

// The shared mapper discovers once, as the base identity; every resource
// request carries its own caller's bearer and never the base identity's.
func TestKubernetesClientFactory_DiscoversAsBaseAndRequestsAsCaller(t *testing.T) {
	apiserver := &fakeAPIServer{}
	srv := httptest.NewServer(apiserver)
	t.Cleanup(srv.Close)
	factory := NewKubernetesClientFactory(&rest.Config{Host: srv.URL, BearerToken: "muster-sa"})

	alice, err := factory("alice-token")
	require.NoError(t, err)
	require.NoError(t, getConfigMap(t, alice))
	bob, err := factory("bob-token")
	require.NoError(t, err)
	require.NoError(t, getConfigMap(t, bob))

	assert.Equal(t, []string{"Bearer muster-sa"}, apiserver.seen("/api/v1"), "one discovery of the core group, as the base identity")
	for _, path := range []string{"/api", "/apis"} {
		for _, bearer := range apiserver.seen(path) {
			assert.Equal(t, "Bearer muster-sa", bearer, "discovery of %s", path)
		}
	}
	assert.Equal(t, []string{"Bearer alice-token", "Bearer bob-token"},
		apiserver.seen("/api/v1/namespaces/default/configmaps/settings"), "each request as its caller")
}

// A discovery that fails fails the request; the next use discovers again.
// A resource the apiserver lists only later is found once it does.
func TestKubernetesClientFactory_RecoversFromDiscoveryFailuresAndFindsNewResources(t *testing.T) {
	apiserver := &fakeAPIServer{failDiscovery: 1}
	srv := httptest.NewServer(apiserver)
	t.Cleanup(srv.Close)
	factory := NewKubernetesClientFactory(&rest.Config{Host: srv.URL, BearerToken: "muster-sa"})

	alice, err := factory("alice-token")
	require.NoError(t, err)
	require.Error(t, getConfigMap(t, alice), "the request fails while discovery does")
	require.NoError(t, getConfigMap(t, alice), "the next use discovers again")

	secret := ctrlclient.ObjectKey{Namespace: "default", Name: "token"}
	require.Error(t, alice.Get(context.Background(), secret, &corev1.Secret{}), "Secrets are not served yet")
	apiserver.set(func(f *fakeAPIServer) { f.secrets = true })
	bob, err := factory("bob-token")
	require.NoError(t, err)
	require.NoError(t, bob.Get(context.Background(), secret, &corev1.Secret{}), "a resource listed later is discovered")

	assert.Equal(t, []string{"Bearer bob-token"}, apiserver.seen("/api/v1/namespaces/default/secrets/token"))
	for _, bearer := range apiserver.seen("/api/v1") {
		assert.Equal(t, "Bearer muster-sa", bearer)
	}
}
