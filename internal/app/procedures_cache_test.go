package app

import (
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/giantswarm/muster/v5/internal/config"
)

func TestDurableRunsWatchOnlyTheNamespacesTheyDrive(t *testing.T) {
	assert.Equal(t, []string{"muster"}, slices.Sorted(maps.Keys(durableNamespaces("muster", nil))))
	got := durableNamespaces("muster", []config.OrganizationPrincipalConfig{{Namespace: "org-a"}, {Namespace: "org-b"}, {Namespace: "muster"}})
	assert.Equal(t, []string{"muster", "org-a", "org-b"}, slices.Sorted(maps.Keys(got)))
}
