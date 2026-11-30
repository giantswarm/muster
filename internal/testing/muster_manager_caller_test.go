package testing

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestScenarioCallerSelection(t *testing.T) {
	m := &musterInstanceManager{}
	token, err := m.defaultClientBearer(t.Context(), "filesystem", 20400, nil)
	require.NoError(t, err)
	require.Empty(t, token)
	for _, tc := range []struct {
		name   string
		config *MusterPreConfiguration
		want   bool
	}{
		{"filesystem", nil, false},
		{"Kubernetes default", &MusterPreConfiguration{Mode: ModeKubernetes}, true},
		{"backend provider only", &MusterPreConfiguration{Mode: ModeKubernetes, MockOAuthServers: []MockOAuthServerConfig{{Name: "backend"}}}, true},
		{"explicit muster provider", &MusterPreConfiguration{Mode: ModeKubernetes, MockOAuthServers: []MockOAuthServerConfig{{UseAsMusterOAuthServer: true}}}, false},
		{"organization Dex", withOrganizationDex(&MusterPreConfiguration{Mode: ModeKubernetes, Organizations: []OrganizationConfig{{Name: "team"}}}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, usesScenarioCaller(tc.config))
		})
	}
}
