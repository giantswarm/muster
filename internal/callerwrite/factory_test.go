package callerwrite

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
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
