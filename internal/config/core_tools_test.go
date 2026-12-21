package config

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestCoreToolsConfigValidate(t *testing.T) {
	tests := []struct {
		name       string
		config     CoreToolCategoryConfig
		kubernetes bool
		wantErr    string
	}{
		{name: "unset", kubernetes: false},
		{name: "read-only in Kubernetes mode", config: CoreToolCategoryConfig{ReadOnly: true, Message: "Use the other writer."}, kubernetes: true},
		{name: "read-only outside Kubernetes mode", config: CoreToolCategoryConfig{ReadOnly: true, Message: "Use the other writer."}, wantErr: "coreTools.mcpserver.readOnly needs Kubernetes mode (kubernetes: true)"},
		{name: "read-only without message", config: CoreToolCategoryConfig{ReadOnly: true, Message: "  "}, kubernetes: true, wantErr: "coreTools.mcpserver.readOnly needs coreTools.mcpserver.message: the answer a refused call gets"},
		{name: "message without read-only", config: CoreToolCategoryConfig{Message: "Use the other writer."}, kubernetes: true, wantErr: "coreTools.mcpserver.message is set without coreTools.mcpserver.readOnly"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CoreToolsConfig{MCPServer: tt.config}.Validate(tt.kubernetes)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tt.wantErr)
		})
	}
}

func TestCoreToolsConfigYAML(t *testing.T) {
	var cfg MusterConfig
	require.NoError(t, yaml.Unmarshal([]byte("coreTools:\n  mcpserver:\n    readOnly: true\n    message: Use the other writer.\n"), &cfg))
	require.Equal(t, CoreToolsConfig{MCPServer: CoreToolCategoryConfig{ReadOnly: true, Message: "Use the other writer."}}, cfg.CoreTools)
}
