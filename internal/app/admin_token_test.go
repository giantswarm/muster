package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/giantswarm/muster/v5/internal/config"
)

// Muster refuses to start the admin listener without a token, and the error
// names the config key the operator must set.
func TestInitializeServices_adminListenerNeedsAToken(t *testing.T) {
	dir := t.TempDir()
	blank := filepath.Join(dir, "blank")
	if err := os.WriteFile(blank, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	valid := filepath.Join(dir, "token")
	if err := os.WriteFile(valid, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name      string
		tokenFile string
		wantErr   bool
	}{
		{name: "no token file", tokenFile: "", wantErr: true},
		{name: "missing token file", tokenFile: filepath.Join(dir, "absent"), wantErr: true},
		{name: "blank token file", tokenFile: blank, wantErr: true},
		{name: "token file", tokenFile: valid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := InitializeServices(&Config{
				MusterConfig: &config.MusterConfig{
					Aggregator: config.AggregatorConfig{
						Admin: config.AdminConfig{Enabled: true, TokenFile: tt.tokenFile},
					},
				},
				ConfigPath: config.DefaultConfigPathFlag(),
			})
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "aggregator.admin.tokenFile") {
				t.Fatalf("error=%v, want one naming aggregator.admin.tokenFile", err)
			}
		})
	}
}
