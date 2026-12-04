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
	manager := newStorageTestManager(t)
	configPath := t.TempDir()
	preConfiguration := &MusterPreConfiguration{
		MainConfig: &MainConfig{Config: map[string]interface{}{
			"aggregator": map[interface{}]interface{}{"serverReadyWait": "0"},
		}},
		MockOAuthServers: []MockOAuthServerConfig{{Name: "idp"}},
	}
	require.NoError(t, manager.generateConfigFilesWithMocks(configPath, preConfiguration, 24100, nil, "config-test", manager.logger))
	content, err := os.ReadFile(filepath.Join(configPath, "muster", "config.yaml"))
	require.NoError(t, err)
	var rendered config.MusterConfig
	require.NoError(t, yaml.Unmarshal(content, &rendered))
	require.Equal(t, "0", rendered.Aggregator.ServerReadyWait)
	require.Equal(t, "localhost", rendered.Aggregator.Host)
	require.Equal(t, 24100, rendered.Aggregator.Port)
	require.Equal(t, "streamable-http", rendered.Aggregator.Transport)
	require.True(t, rendered.Aggregator.OAuth.MCPClient.Enabled)
}
