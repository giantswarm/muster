package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestServerVisibility_CacheKey(t *testing.T) {
	all := AllServersVisible().CacheKey()
	orgA := ServersOfNamespacesVisible("muster", []string{"org-a", "muster"}).CacheKey()

	assert.Equal(t, orgA, ServersOfNamespacesVisible("muster", []string{"muster", "org-a"}).CacheKey(), "the order of the namespaces")
	assert.NotEqual(t, all, orgA)
	assert.NotEqual(t, orgA, ServersOfNamespacesVisible("muster", []string{"org-a"}).CacheKey())
	assert.NotEqual(t, orgA, ServersOfNamespacesVisible("other", []string{"org-a", "muster"}).CacheKey())
	assert.NotEqual(t, NoServerVisible("signed out").CacheKey(), NoServerVisible("token rejected").CacheKey())
	assert.NotEqual(t, ServersOfNamespacesVisible("muster", []string{"a,b"}).CacheKey(), ServersOfNamespacesVisible("muster", []string{"a", "b"}).CacheKey())
}
