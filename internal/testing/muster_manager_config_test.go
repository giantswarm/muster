package testing

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/giantswarm/muster/v5/internal/config"
)

func TestScenarioAggregatorOverridesKeepGeneratedConfig(t *testing.T) {
	for _, test := range []struct {
		name                 string
		override             any
		wantMCPClientEnabled bool
	}{
		{name: "YAML-keyed override", override: map[any]any{"serverReadyWait": "0"}, wantMCPClientEnabled: true},
		{name: "string-keyed override", override: map[string]any{"serverReadyWait": "0"}, wantMCPClientEnabled: true},
		{name: "clear OAuth", override: map[string]any{"serverReadyWait": "0", "oauth": nil}},
		{name: "disable OAuth MCP client", override: map[string]any{"serverReadyWait": "0", "oauth": map[string]any{"mcpClient": map[string]any{"enabled": false}}}},
		{name: "clear aggregator"},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager := newStorageTestManager(t)
			preConfiguration := &MusterPreConfiguration{
				MockOAuthServers: []MockOAuthServerConfig{{Name: "idp"}},
				MainConfig:       &MainConfig{Config: map[string]any{"aggregator": test.override}},
			}
			configPath := t.TempDir()
			require.NoError(t, manager.generateConfigFilesWithMocks(configPath, preConfiguration, 24100, nil, "config-test", manager.logger))
			content, err := os.ReadFile(filepath.Join(configPath, "muster", "config.yaml"))
			require.NoError(t, err)
			var configurationFields map[string]any
			require.NoError(t, yaml.Unmarshal(content, &configurationFields))
			if test.override == nil {
				require.Contains(t, configurationFields, "aggregator")
				require.Nil(t, configurationFields["aggregator"])
				return
			}
			var rendered config.MusterConfig
			require.NoError(t, yaml.Unmarshal(content, &rendered))
			require.Equal(t, "0", rendered.Aggregator.ServerReadyWait)
			require.Equal(t, "localhost", rendered.Aggregator.Host)
			require.Equal(t, 24100, rendered.Aggregator.Port)
			require.Equal(t, "streamable-http", rendered.Aggregator.Transport)
			require.Equal(t, test.wantMCPClientEnabled, rendered.Aggregator.OAuth.MCPClient.Enabled)
			if test.wantMCPClientEnabled {
				require.Equal(t, "http://localhost:24100", rendered.Aggregator.OAuth.MCPClient.PublicURL)
			} else {
				require.Equal(t, test.override.(map[string]any)["oauth"], configurationFields["aggregator"].(map[string]any)["oauth"])
			}
		})
	}
}
