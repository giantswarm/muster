package oauth

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"

	"golang.org/x/oauth2"
)

// TokenStore provides secure storage for OAuth tokens.
// It supports both file-based (XDG-compliant) and in-memory storage.
//
// SECURITY: This store handles sensitive OAuth credentials. The following
// security measures are implemented:
//   - Files are created with 0600 permissions (owner read/write only)
//   - Storage directory is created with 0700 permissions (owner only)
//   - Token values are NEVER logged (only server URLs and issuers)
//   - Expired tokens are automatically rejected
//   - Token expiry includes a 60-second buffer for safety
type TokenStore struct {
	mu         sync.RWMutex
	storageDir string
	tokens     map[string]*StoredToken // In-memory cache
	fileMode   bool                    // Whether to persist to files
}

// StoredToken represents a stored OAuth token with metadata.
type StoredToken struct {
	// AccessToken is the OAuth access token.
	AccessToken string `json:"access_token"`

	// RefreshToken is the OAuth refresh token (if available).
	RefreshToken string `json:"refresh_token,omitempty"`

	// TokenType is typically "Bearer".
	TokenType string `json:"token_type"`

	// Expiry is when the access token expires.
	Expiry time.Time `json:"expiry,omitempty"`

	// IDToken is the OIDC ID token (if available).
	IDToken string `json:"id_token,omitempty"`

	// ServerURL is the URL of the server this token authenticates to.
	ServerURL string `json:"server_url"`

	// IssuerURL is the OAuth issuer that issued this token.
	IssuerURL string `json:"issuer_url"`

	// ClientID is the OAuth client_id that was used to obtain this token.
	// This must be used when refreshing the token (RefreshClientID).
	ClientID string `json:"client_id,omitempty"`

	// CreatedAt is when the token was stored.
	CreatedAt time.Time `json:"created_at"`
}

// TokenStoreConfig configures the token store.
type TokenStoreConfig struct {
	// StorageDir is the directory for storing token files.
	// Defaults to ~/.config/muster/tokens
	StorageDir string

	// FileMode enables file-based persistence. If false, tokens are in-memory only.
	FileMode bool
}

// NewTokenStore creates a new token store with the specified configuration.
func NewTokenStore(cfg TokenStoreConfig) (*TokenStore, error) {
	storageDir := cfg.StorageDir
	if storageDir == "" {
		var err error
		storageDir, err = pkgoauth.DefaultTokenDir()
		if err != nil {
			return nil, err
		}
	}

	store := &TokenStore{
		storageDir: storageDir,
		tokens:     make(map[string]*StoredToken),
		fileMode:   cfg.FileMode,
	}

	// Create storage directory if file mode is enabled
	if cfg.FileMode {
		if err := os.MkdirAll(storageDir, 0700); err != nil {
			return nil, fmt.Errorf("failed to create token storage directory: %w", err)
		}
	}

	return store, nil
}

// RefreshClientID returns the client_id to refresh this token with: the one it
// was obtained with, or DefaultAgentClientID for a token file written before
// the client_id was recorded.
func (t *StoredToken) RefreshClientID() string {
	if t.ClientID != "" {
		return t.ClientID
	}
	return DefaultAgentClientID
}

// StoreToken stores an OAuth token for a specific server, together with the
// client_id it was obtained with.
// SECURITY: Token values are never logged. Only server/issuer URLs are logged for audit purposes.
func (s *TokenStore) StoreToken(serverURL, issuerURL, clientID string, token *oauth2.Token) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	storedToken := &StoredToken{
		AccessToken:  token.AccessToken,
		RefreshToken: token.RefreshToken,
		TokenType:    token.TokenType,
		Expiry:       token.Expiry,
		ServerURL:    serverURL,
		IssuerURL:    issuerURL,
		ClientID:     clientID,
		CreatedAt:    time.Now(),
	}

	// Extract ID token from extra data if available
	if idToken := token.Extra("id_token"); idToken != nil {
		if idTokenStr, ok := idToken.(string); ok {
			storedToken.IDToken = idTokenStr
		}
	}

	// Store in memory cache
	key := s.tokenKey(serverURL)
	s.tokens[key] = storedToken

	// Persist to file if file mode is enabled
	if s.fileMode {
		if err := s.writeTokenFile(key, storedToken); err != nil {
			slog.Debug("OAuth token storage failed",
				"event", "token_store_failed",
				"server_url", serverURL,
				"issuer_url", issuerURL,
				"error", err.Error(),
			)
			return fmt.Errorf("failed to persist token: %w", err)
		}
		logStoreChange("OAuth token stored",
			"event", "token_stored",
			"server_url", serverURL,
			"issuer_url", issuerURL,
			"expiry", storedToken.Expiry.Format(time.RFC3339),
			"has_refresh_token", storedToken.RefreshToken != "",
		)
	}

	return nil
}

// GetToken retrieves a stored token for a specific server.
// Returns nil if no token exists or the token has expired/expiring.
// Note: This does NOT delete expired tokens from cache to allow GetTokenIncludingExpiring
// to retrieve them for refresh purposes.
func (s *TokenStore) GetToken(serverURL string) *StoredToken {
	key := s.tokenKey(serverURL)

	// Fast path with read lock - check memory cache
	s.mu.RLock()
	if token, ok := s.tokens[key]; ok {
		if s.isTokenValid(token) {
			s.mu.RUnlock()
			return token
		}
		// Token is expiring/expired - return nil but don't delete from cache
		// so GetTokenIncludingExpiring can still access it for refresh
		s.mu.RUnlock()
		return nil
	}
	s.mu.RUnlock()

	// Slow path with write lock for cache population
	s.mu.Lock()
	defer s.mu.Unlock()

	// Double-check in case another goroutine populated it
	if token, ok := s.tokens[key]; ok {
		if s.isTokenValid(token) {
			return token
		}
		// Token is expiring/expired - return nil but keep in cache for refresh
		return nil
	}

	// Try loading from file if file mode is enabled
	if s.fileMode {
		token, err := s.readTokenFile(key)
		if err == nil {
			// Cache the token even if expiring (for refresh purposes)
			s.tokens[key] = token
			if s.isTokenValid(token) {
				return token
			}
			// Token loaded from file but is expiring - return nil
			return nil
		}
	}

	return nil
}

// DeleteToken removes a stored token for a specific server.
// SECURITY: Logs token deletion for audit trail without logging token values.
func (s *TokenStore) DeleteToken(serverURL string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	key := s.tokenKey(serverURL)
	delete(s.tokens, key)

	if s.fileMode {
		if err := s.deleteTokenFile(key); err != nil {
			slog.Debug("OAuth token deletion failed",
				"event", "token_delete_failed",
				"server_url", serverURL,
				"error", err.Error(),
			)
			return err
		}
	}

	logStoreChange("OAuth token deleted",
		"event", "token_deleted",
		"server_url", serverURL,
	)
	return nil
}

// logStoreChange logs a write or removal in the store at debug level together
// with the pid and the command words of this process (program name and
// sub-commands, never flags or their values). Several muster processes share
// ~/.config/muster/tokens; the attributes say which one changed a file.
func logStoreChange(msg string, attrs ...any) {
	slog.Debug(msg, append(attrs, "pid", os.Getpid(), "command", commandWords(os.Args))...)
}

// commandWords returns the program name and the leading non-flag arguments of
// an invocation: `muster call x_tool --arg=v` becomes "muster call x_tool".
func commandWords(args []string) string {
	if len(args) == 0 {
		return ""
	}
	words := []string{filepath.Base(args[0])}
	for _, arg := range args[1:] {
		if strings.HasPrefix(arg, "-") {
			break
		}
		words = append(words, arg)
	}
	return strings.Join(words, " ")
}

// ToOAuth2Token converts a StoredToken to an oauth2.Token.
func (t *StoredToken) ToOAuth2Token() *oauth2.Token {
	token := &oauth2.Token{
		AccessToken:  t.AccessToken,
		RefreshToken: t.RefreshToken,
		TokenType:    t.TokenType,
		Expiry:       t.Expiry,
	}

	// Add ID token to extra data
	if t.IDToken != "" {
		token = token.WithExtra(map[string]interface{}{
			"id_token": t.IDToken,
		})
	}

	return token
}

// tokenKey generates a unique key for a server URL.
// Uses SHA256 hash to create filesystem-safe identifiers.
func (s *TokenStore) tokenKey(serverURL string) string {
	hash := sha256.Sum256([]byte(serverURL))
	return hex.EncodeToString(hash[:16]) // Use first 16 bytes (32 hex chars)
}

// tokenExpiryBuffer is the margin added when checking token validity.
// This accounts for clock skew, network latency, and long-running operations.
const tokenExpiryBuffer = 60 * time.Second

// isTokenValid checks if a token is still valid (not expired).
// Adds a 60-second margin to account for clock skew, network latency,
// and to provide buffer for long-running operations.
func (s *TokenStore) isTokenValid(token *StoredToken) bool {
	if token == nil {
		return false
	}

	// If no expiry is set, consider the token valid
	if token.Expiry.IsZero() {
		return true
	}

	// Add margin for safety (clock skew, network latency, long operations)
	return time.Now().Add(tokenExpiryBuffer).Before(token.Expiry)
}

// writeTokenFile persists a token to its JSON file atomically: the JSON goes
// into a temporary file (0600) in the same directory and is renamed over the
// target, so another muster process reading or refreshing the same endpoint
// at that moment sees the old token or the new one -- never a truncated file
// that fails to parse and looks like a missing token.
func (s *TokenStore) writeTokenFile(key string, token *StoredToken) error {
	filePath := filepath.Join(s.storageDir, key+".json")

	data, err := json.MarshalIndent(token, "", "  ") //nolint:gosec
	if err != nil {
		return fmt.Errorf("failed to marshal token: %w", err)
	}

	tmp, err := os.CreateTemp(s.storageDir, key+".*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temporary token file: %w", err)
	}
	tmpPath := tmp.Name()
	fail := func(what string, err error) error {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("failed to %s token file: %w", what, err)
	}
	if _, err := tmp.Write(data); err != nil {
		return fail("write", err)
	}
	if err := tmp.Sync(); err != nil {
		return fail("sync", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("failed to close token file: %w", err)
	}
	if err := os.Rename(tmpPath, filePath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("failed to replace token file: %w", err)
	}

	return nil
}

// readTokenFile reads a token from a JSON file.
func (s *TokenStore) readTokenFile(key string) (*StoredToken, error) {
	filePath := filepath.Join(s.storageDir, key+".json")

	// #nosec G304 -- filePath is constructed from internal key, not user input
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}

	var token StoredToken
	if err := json.Unmarshal(data, &token); err != nil {
		return nil, fmt.Errorf("failed to unmarshal token: %w", err)
	}

	return &token, nil
}

// deleteTokenFile removes a token file.
func (s *TokenStore) deleteTokenFile(key string) error {
	filePath := filepath.Join(s.storageDir, key+".json")
	err := os.Remove(filePath)
	if os.IsNotExist(err) {
		return nil // Already deleted
	}
	return err
}

// isRenewable reports whether token still serves a request, or a refresh
// can renew it.
func (s *TokenStore) isRenewable(token *StoredToken) bool {
	return token.RefreshToken != "" || s.isTokenValid(token)
}

// HasValidToken checks if a valid (non-expired) token exists for a server.
func (s *TokenStore) HasValidToken(serverURL string) bool {
	return s.GetToken(serverURL) != nil
}

// HasCredentials checks whether the store holds credentials that the mcp-go
// transport can use: either a non-expired access token or an expired token
// that carries a refresh token.
func (s *TokenStore) HasCredentials(serverURL string) bool {
	if s.HasValidToken(serverURL) {
		return true
	}
	token := s.GetTokenIncludingExpiring(serverURL)
	return token != nil && token.RefreshToken != ""
}

// GetTokenIncludingExpiring retrieves a stored token even if it's about to expire.
// This is used for token refresh - we need the refresh token even if the access token
// is expiring soon. Returns nil if no token exists at all.
//
// A cached token nothing can renew, its access token expired and no refresh
// token left (DropRefreshToken), is read from the file again: a sign-in in
// another process may have replaced it, and no refresh would ever read it.
func (s *TokenStore) GetTokenIncludingExpiring(serverURL string) *StoredToken {
	key := s.tokenKey(serverURL)

	// Fast path with read lock - check memory cache
	s.mu.RLock()
	if token, ok := s.tokens[key]; ok && s.isRenewable(token) {
		// Don't check expiry - return the token even if expiring soon
		s.mu.RUnlock()
		return token
	}
	s.mu.RUnlock()

	// Slow path with write lock for cache population
	s.mu.Lock()
	defer s.mu.Unlock()

	// Double-check in case another goroutine populated it
	cached, ok := s.tokens[key]
	if ok && s.isRenewable(cached) {
		return cached
	}

	// Try loading from file if file mode is enabled
	if s.fileMode {
		token, err := s.readTokenFile(key)
		if err == nil {
			s.tokens[key] = token
			return token
		}
	}
	if ok {
		return cached
	}

	return nil
}

// GetByIssuer retrieves a stored token for a specific issuer.
// This enables SSO by allowing token lookup by issuer URL rather than server URL.
// Returns nil if no token exists for the issuer or the token has expired.
func (s *TokenStore) GetByIssuer(issuerURL string) *StoredToken {
	// Fast path with read lock - check memory cache
	s.mu.RLock()
	for _, token := range s.tokens {
		if token.IssuerURL == issuerURL && s.isTokenValid(token) {
			s.mu.RUnlock()
			return token
		}
	}
	s.mu.RUnlock()

	// Slow path: if file mode is enabled, scan files for issuer match
	// This requires a write lock because we cache the found token
	if s.fileMode {
		s.mu.Lock()
		defer s.mu.Unlock()

		// Double-check cache in case another goroutine populated it
		for _, token := range s.tokens {
			if token.IssuerURL == issuerURL && s.isTokenValid(token) {
				return token
			}
		}

		// Scan files for matching issuer
		token := s.findTokenByIssuerFromFilesLocked(issuerURL)
		if token != nil && s.isTokenValid(token) {
			return token
		}
	}

	return nil
}

// findTokenByIssuerFromFilesLocked scans token files to find one matching the issuer.
// This is a slower path used when the token is not in the memory cache.
// REQUIRES: s.mu must be held (write lock) by the caller.
func (s *TokenStore) findTokenByIssuerFromFilesLocked(issuerURL string) *StoredToken {
	entries, err := os.ReadDir(s.storageDir)
	if err != nil {
		return nil
	}

	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" { //nolint:goconst
			continue
		}

		key := strings.TrimSuffix(entry.Name(), ".json")
		token, err := s.readTokenFile(key)
		if err != nil {
			continue
		}

		if token.IssuerURL == issuerURL {
			// Cache the token for future lookups (safe: we hold the write lock)
			s.tokens[key] = token
			return token
		}
	}

	return nil
}

// HasValidTokenForIssuer checks if a valid token exists for a specific issuer.
func (s *TokenStore) HasValidTokenForIssuer(issuerURL string) bool {
	return s.GetByIssuer(issuerURL) != nil
}

// Clear removes all stored tokens (both in-memory and file-based).
// SECURITY: Logs bulk token clearing for audit trail.
func (s *TokenStore) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tokenCount := len(s.tokens)

	// Clear memory cache
	s.tokens = make(map[string]*StoredToken)

	// Clear token files if file mode is enabled
	if s.fileMode {
		entries, err := os.ReadDir(s.storageDir)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return fmt.Errorf("failed to read token directory: %w", err)
		}

		fileCount := 0
		for _, entry := range entries {
			if !entry.IsDir() && filepath.Ext(entry.Name()) == ".json" {
				filePath := filepath.Join(s.storageDir, entry.Name())
				if err := os.Remove(filePath); err != nil {
					return fmt.Errorf("failed to remove token file %s: %w", entry.Name(), err)
				}
				logStoreChange("OAuth token file removed",
					"event", "token_file_removed",
					"file", entry.Name(),
				)
				fileCount++
			}
		}

		logStoreChange("All OAuth tokens cleared",
			"event", "tokens_cleared",
			"memory_tokens_cleared", tokenCount,
			"file_tokens_cleared", fileCount,
		)
	}

	return nil
}
