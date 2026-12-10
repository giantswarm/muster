package services

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

// The state version counts changes of state, so a state that changed and
// changed back reads another version; an update to the same state is none.
func TestBaseService_StateVersionCountsStateChanges(t *testing.T) {
	b := NewBaseService("github", TypeMCPServer, nil)
	assert.Equal(t, uint64(0), b.StateVersion())

	b.UpdateState(StateRunning, HealthHealthy, nil)
	b.UpdateState(StateRunning, HealthHealthy, nil)
	assert.Equal(t, uint64(1), b.StateVersion())

	b.UpdateState(StateFailed, HealthUnhealthy, nil)
	b.UpdateState(StateRunning, HealthHealthy, nil)
	assert.Equal(t, uint64(3), b.StateVersion())

	info := &serviceInfoAdapter{service: versionedTestService{base: b}}
	versioned, ok := api.ServiceInfo(info).(api.StateVersioned)
	require.True(t, ok)
	version, counted := versioned.StateVersion()
	assert.True(t, counted)
	assert.Equal(t, uint64(3), version)
}

// versionedTestService is a Service whose state version is a BaseService's,
// as every service embedding one has.
type versionedTestService struct {
	Service
	base *BaseService
}

func (s versionedTestService) StateVersion() uint64 { return s.base.StateVersion() }
