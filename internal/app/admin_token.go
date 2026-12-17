package app

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// loadAdminToken reads the shared token of the admin listener. Muster refuses
// to start the admin listener without one, so every error names the config
// key to set. Surrounding whitespace, such as the trailing newline of a file
// written by hand, is not part of the token.
func loadAdminToken(path string) (string, error) {
	if path == "" {
		return "", errors.New("aggregator.admin.tokenFile is required when aggregator.admin.enabled is true: point it at a file holding the admin token, such as a key of a mounted Secret")
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- the path is operator configuration
	if err != nil {
		return "", fmt.Errorf("aggregator.admin.tokenFile: read the admin token: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", fmt.Errorf("aggregator.admin.tokenFile: the admin token file %s is empty", path)
	}
	return token, nil
}
