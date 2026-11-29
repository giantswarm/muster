package mock

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

// jwtHeader is the pre-computed base64-encoded JWT header for unsigned tokens.
// We use "none" algorithm since this is for testing only.
// Value: base64url({"alg":"none","typ":"JWT"})
//
// SECURITY WARNING: This generates unsigned JWTs with alg:none for TESTING ONLY.
// Production OAuth servers and downstream MCP servers MUST:
//  1. Use proper cryptographic signing (RS256, ES256, etc.)
//  2. Explicitly reject tokens with alg:none to prevent signature bypass attacks
//  3. Validate token signatures against the IdP's JWKS endpoint
//
// If you see alg:none tokens in production, it indicates a security misconfiguration.
const jwtHeader = "eyJhbGciOiJub25lIiwidHlwIjoiSldUIn0"

// jwtDummySignature satisfies mcp-oauth's structural JWT check that requires
// three non-empty segments (see oidc.ParseUnverifiedClaims). The value is a
// constant placeholder — these tokens are still unsigned (alg:none) and MUST
// NOT be trusted outside tests.
const jwtDummySignature = "dGVzdC1zaWduYXR1cmU"

// idTokenClaims represents the claims in an ID token.
type idTokenClaims struct {
	Iss           string   `json:"iss"`                      // Issuer
	Sub           string   `json:"sub"`                      // Subject (user ID)
	Aud           string   `json:"aud"`                      // Audience (client ID)
	Exp           int64    `json:"exp"`                      // Expiration time
	Iat           int64    `json:"iat"`                      // Issued at
	Nonce         string   `json:"nonce,omitempty"`          // OIDC nonce echoed from the auth request
	Email         string   `json:"email,omitempty"`          // User email
	EmailVerified bool     `json:"email_verified,omitempty"` // Whether the email is verified (Dex sets this)
	Name          string   `json:"name,omitempty"`           // User name
	Groups        []string `json:"groups,omitempty"`         // User groups for RBAC
}

// OAuthServerConfig configures the mock OAuth server behavior
type OAuthServerConfig struct {
	// Issuer is the OAuth issuer identifier (e.g., "http://localhost:9999")
	Issuer string

	// AcceptedScopes lists scopes the server will accept
	AcceptedScopes []string

	// TokenLifetime is how long tokens remain valid
	TokenLifetime time.Duration

	// SimulateErrors can be set to simulate various error conditions
	SimulateErrors *OAuthErrorSimulation

	// Debug enables debug logging
	Debug bool

	// PKCERequired enforces PKCE flow
	PKCERequired bool

	// AutoApprove skips user consent in tests
	AutoApprove bool

	// ClientID is the expected OAuth client ID
	ClientID string

	// ClientSecret is the expected OAuth client secret (optional)
	ClientSecret string

	// Clock is the clock to use for time operations (defaults to RealClock)
	// Set this to a MockClock for testing token expiry without waiting
	Clock Clock

	// UseTLS enables HTTPS mode with a self-signed certificate.
	// This is required for testing muster's OAuth server integration,
	// as the Dex provider enforces HTTPS for security.
	UseTLS bool

	// TrustedIssuers maps connector IDs to trusted issuer URLs for RFC 8693 token exchange.
	// When a token exchange request is received with a connector_id, this map is used
	// to look up the trusted issuer and validate the subject token.
	// Key: connector_id, Value: issuer URL
	TrustedIssuers map[string]string

	// SignTokens makes the server generate an EC P-256 signing key and serve a real
	// JWKS, enabling MintSignedJWT to issue ES256-signed tokens that a downstream
	// (e.g. muster's broker) can verify against this server's JWKS. Default false
	// keeps the legacy alg:none ID tokens and empty JWKS used by most scenarios.
	SignTokens bool

	// SupportsCIMD advertises client_id_metadata_document_supported in the
	// AS metadata, signalling that CIMD URLs are accepted as client_id.
	SupportsCIMD bool

	// SupportsDCR advertises a registration_endpoint in the AS metadata and
	// serves RFC 7591 Dynamic Client Registration at /register.
	SupportsDCR bool

	// RequireRegisteredClient makes the token endpoint reject authorization
	// codes issued to client_ids that are neither the configured ClientID
	// nor a DCR-registered client — mimicking DCR-only authorization servers
	// that treat unknown client_ids (e.g. CIMD URLs) as unregistered.
	RequireRegisteredClient bool

	// RejectRegistrationScope makes the registration endpoint reject RFC 7591
	// requests that carry a scope member with invalid_client_metadata —
	// mimicking authorization servers (e.g. Miro's) that reject scopes they
	// don't know instead of ignoring them.
	RejectRegistrationScope bool

	// AuthorizeAcceptsAnyClient makes the authorization endpoint skip its
	// client_id check, so only the token endpoint enforces registration —
	// mimicking authorization servers whose authorize responses reveal
	// nothing about an unknown client. Muster's pre-challenge registration
	// probe then sees a healthy AS and the token endpoint's invalid_client
	// is the only signal that the registration is gone.
	AuthorizeAcceptsAnyClient bool

	// AdvertiseIssParameter advertises
	// authorization_response_iss_parameter_supported in the AS metadata, so a
	// client must refuse an authorization response that carries no RFC 9207
	// `iss` parameter.
	AdvertiseIssParameter bool

	// OmitTokenScope leaves `scope` out of token responses, as Dex does: RFC
	// 6749 §5.1 allows that when the granted scope equals the requested one,
	// and the client has to remember what it asked for.
	OmitTokenScope bool

	// OmitDiscovery serves no RFC 8414 / OIDC discovery document (404 on both
	// well-known paths), as GitHub does: a client has to know the endpoints.
	OmitDiscovery bool

	// OmitTokenExpiry leaves `expires_in` out of token responses, as GitHub
	// does: the access token has no expiry the client could learn.
	OmitTokenExpiry bool

	// OmitRegistrationClientURI leaves registration_client_uri and
	// registration_access_token out of RFC 7591 registration responses, as
	// the MCP TypeScript SDK's authorization server does: the client cannot
	// read its registration back through RFC 7592 and has to probe the
	// authorization endpoint instead.
	OmitRegistrationClientURI bool

	// ForgetRegistrationsOnRestart makes Restart drop every RFC 7591
	// registration, the way an authorization server whose client store lives
	// in memory (pro) loses its clients with the process.
	ForgetRegistrationsOnRestart bool
}

// OAuthErrorSimulation allows simulating error conditions
type OAuthErrorSimulation struct {
	// TokenEndpointError returns this error from /token
	TokenEndpointError string

	// AuthorizeEndpointDelay adds delay to /authorize
	AuthorizeEndpointDelay time.Duration

	// InvalidGrant rejects all token exchanges
	InvalidGrant bool

	// InvalidToken rejects all token validations
	InvalidToken bool
}

// OAuthServer is a mock OAuth 2.1 authorization server
type OAuthServer struct {
	config     OAuthServerConfig
	httpServer *http.Server
	// socket is the bound TCP socket; it outlives the http.Server across
	// Restart so the port cannot be taken in between (see retainedListener).
	socket   *retainedListener
	listener net.Listener
	port     int
	running  bool
	mu       sync.RWMutex

	// State tracking
	authCodes    map[string]*authCodeEntry // code -> entry
	issuedTokens map[string]*issuedToken   // access_token -> token info

	// issuedMu guards issuedCredentials, every credential value the server
	// ever handed out, kept after it is redeemed, rotated or revoked.
	issuedMu          sync.Mutex
	issuedCredentials []string

	// DCR state (populated when config.SupportsDCR is true)
	registeredClients map[string]*registeredClient // client_id -> registration
	registrationCount int                          // total /register requests served

	// clock is the clock used for time operations
	clock Clock

	// TLS certificate and CA for HTTPS mode
	tlsCert   *tls.Certificate
	caCertPEM []byte // PEM-encoded CA certificate for clients

	// JWT signing material (populated when config.SignTokens is true)
	signingKey *ecdsa.PrivateKey
	signingKID string

	// tokenOutage makes /token answer 503 with an HTML page, see
	// SetTokenEndpointOutage.
	tokenOutage bool

	// principalClients are the confidential clients that may use the
	// client_credentials grant, by ID (their secrets); trustedPeers lists,
	// per audience client, the clients that may ask for a token for it
	// (Dex's trustedPeers). See dex_principal.go.
	principalClients map[string]string
	trustedPeers     map[string]map[string]bool
}

// registeredClient records one RFC 7591 dynamic client registration.
type registeredClient struct {
	ClientID        string
	RedirectURIs    []string
	ApplicationType string
	// RegistrationAccessToken is the bearer an RFC 7592 read of this
	// registration must present.
	RegistrationAccessToken string
}

type authCodeEntry struct {
	ClientID        string
	RedirectURI     string
	Scope           string
	State           string
	CodeChallenge   string
	ChallengeMethod string
	CreatedAt       time.Time
	Subject         string // Optional: override subject in generated tokens
	Nonce           string // OIDC nonce from the auth request; echoed in id_token
}

type issuedToken struct {
	AccessToken  string
	RefreshToken string
	Scope        string
	ClientID     string
	ExpiresAt    time.Time
	Subject      string // Subject (sub) claim used in this token's ID token
}

// TokenResponse is the OAuth token response
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in,omitempty"`
	Scope        string `json:"scope,omitempty"`
	IDToken      string `json:"id_token,omitempty"`
}

// NewOAuthServer creates a new mock OAuth server
func NewOAuthServer(config OAuthServerConfig) *OAuthServer {
	if config.TokenLifetime == 0 {
		config.TokenLifetime = 1 * time.Hour
	}
	if len(config.AcceptedScopes) == 0 {
		config.AcceptedScopes = []string{"openid", "profile", "email"}
	}
	if config.ClientID == "" {
		config.ClientID = "test-client"
	}

	// Use the provided clock or default to one on the system time that
	// test_advance_clock can move forward with muster's own.
	clock := config.Clock
	if clock == nil {
		clock = NewOffsetClock()
	}

	s := &OAuthServer{
		config:            config,
		authCodes:         make(map[string]*authCodeEntry),
		issuedTokens:      make(map[string]*issuedToken),
		registeredClients: make(map[string]*registeredClient),
		clock:             clock,
	}

	if config.SignTokens {
		key, kid, err := newSigningKey()
		if err != nil {
			// Key generation only fails if crypto/rand is unavailable, which never
			// happens in practice; a mock server has no error return.
			panic(fmt.Errorf("mock OAuth server: %w", err))
		}
		s.signingKey = key
		s.signingKID = kid
	}

	return s
}

// Start starts the OAuth server on a random available port
func (s *OAuthServer) Start(ctx context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.running {
		return s.port, nil
	}

	// Listen on random port
	listener, err := net.Listen("tcp", ":0") //nolint:gosec
	if err != nil {
		return 0, fmt.Errorf("failed to listen: %w", err)
	}
	s.socket = retainListener(listener)
	s.port = listener.Addr().(*net.TCPAddr).Port

	// Generate self-signed certificate for TLS mode
	if s.config.UseTLS {
		cert, caPEM, err := NewLocalhostCertificate()
		if err != nil {
			_ = s.socket.release()
			return 0, fmt.Errorf("failed to generate self-signed certificate: %w", err)
		}
		s.tlsCert = cert
		s.caCertPEM = caPEM
	}

	// Update issuer with actual port if it's a placeholder
	if s.config.Issuer == "" {
		if s.config.UseTLS {
			s.config.Issuer = fmt.Sprintf("https://localhost:%d", s.port)
		} else {
			s.config.Issuer = fmt.Sprintf("http://localhost:%d", s.port)
		}
	}

	s.serveLocked(s.socket)

	if s.config.Debug {
		protocol := "http"
		if s.config.UseTLS {
			protocol = "https"
		}
		fmt.Fprintf(os.Stderr, "🔐 Mock OAuth server started on port %d (%s, issuer: %s)\n", s.port, protocol, s.config.Issuer)
	}

	return s.port, nil
}

// serveLocked wraps the listener with TLS when configured and serves the
// endpoints on it. Callers hold s.mu.
func (s *OAuthServer) serveLocked(listener net.Listener) {
	if s.config.UseTLS {
		listener = tls.NewListener(listener, &tls.Config{
			Certificates: []tls.Certificate{*s.tlsCert},
			MinVersion:   tls.VersionTLS12,
		})
	}
	s.listener = listener

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", s.handleMetadata)
	mux.HandleFunc("/.well-known/openid-configuration", s.handleMetadata)
	mux.HandleFunc("/register", s.handleRegister)
	mux.HandleFunc("/register/", s.handleRegistrationRead)
	mux.HandleFunc("/authorize", s.handleAuthorize)
	mux.HandleFunc("/token", s.handleToken)
	mux.HandleFunc("/userinfo", s.handleUserInfo)
	mux.HandleFunc("/jwks", s.handleJWKS)
	mux.HandleFunc("/callback", s.handleCallback)

	// Create server with error log that discards TLS handshake errors
	// These are common during test startup when clients probe connections
	httpServer := &http.Server{ //nolint:gosec
		Handler:  mux,
		ErrorLog: log.New(io.Discard, "", 0),
	}
	s.httpServer = httpServer

	go func() {
		if err := httpServer.Serve(listener); err != nil && err != http.ErrServerClosed {
			if s.config.Debug {
				fmt.Fprintf(os.Stderr, "OAuth server error: %v\n", err)
			}
		}
	}()

	s.running = true
}

// Restart replaces the server behind the port and issuer -- the
// authorization server's pod replaced behind its Service. Whatever the real
// server keeps outside its process stays (issued tokens, pending codes, the
// configured client); with ForgetRegistrationsOnRestart the RFC 7591
// registrations go with the old process. The listening socket is kept bound
// throughout: released, the port would be free for any other socket on the
// host to take before the new server listens (see retainedListener). Returns
// how many registrations were forgotten.
func (s *OAuthServer) Restart(ctx context.Context) (int, error) {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return 0, fmt.Errorf("mock OAuth server on port %d is not running", s.port)
	}
	httpServer := s.httpServer
	s.running = false
	s.mu.Unlock()

	// Shutdown waits for in-flight handlers, which take s.mu: never hold it here.
	if err := httpServer.Shutdown(ctx); err != nil {
		return 0, fmt.Errorf("failed to stop mock OAuth server on port %d: %w", s.port, err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	forgotten := 0
	if s.config.ForgetRegistrationsOnRestart {
		forgotten = len(s.registeredClients)
		s.registeredClients = make(map[string]*registeredClient)
	}

	if err := s.socket.reopen(); err != nil {
		return forgotten, fmt.Errorf("failed to serve again on port %d: %w", s.port, err)
	}
	s.serveLocked(s.socket)

	if s.config.Debug {
		fmt.Fprintf(os.Stderr, "🔐 Mock OAuth server restarted on port %d (%d registration(s) forgotten)\n", s.port, forgotten)
	}
	return forgotten, nil
}

// Stop stops the OAuth server
func (s *OAuthServer) Stop(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.running {
		return nil
	}

	if s.config.Debug {
		fmt.Fprintf(os.Stderr, "🔐 Stopping mock OAuth server on port %d\n", s.port)
	}

	err := s.httpServer.Shutdown(ctx)
	s.running = false
	if releaseErr := s.socket.release(); err == nil {
		err = releaseErr
	}
	return err
}

// SetTokenEndpointOutage makes the token endpoint answer every request with
// 503 and an HTML page while down is set -- a gateway in front of an
// authorization server that does not answer -- and serve normally once it is
// cleared.
func (s *OAuthServer) SetTokenEndpointOutage(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokenOutage = down
}

// Port returns the port the server is listening on
func (s *OAuthServer) Port() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.port
}

// IsRunning returns whether the server is currently running
func (s *OAuthServer) IsRunning() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.running
}

// GetIssuerURL returns the full issuer URL
func (s *OAuthServer) GetIssuerURL() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config.Issuer
}

// GetMetadataURL returns the OAuth metadata URL
func (s *OAuthServer) GetMetadataURL() string {
	return s.GetIssuerURL() + "/.well-known/oauth-authorization-server"
}

// GetCACertPEM returns the PEM-encoded CA certificate for TLS mode.
// This can be used by clients to trust the self-signed certificate.
// Returns nil if the server is not running in TLS mode.
func (s *OAuthServer) GetCACertPEM() []byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.caCertPEM
}

// IsTLS returns whether the server is running in TLS mode.
func (s *OAuthServer) IsTLS() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config.UseTLS
}

// NewLocalhostCertificate generates a self-signed TLS certificate for testing.
// It returns the TLS certificate and the PEM-encoded CA certificate.
func NewLocalhostCertificate() (*tls.Certificate, []byte, error) {
	// Generate ECDSA private key (P-256 curve)
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to generate private key: %w", err)
	}

	// Create certificate template
	serialNumber, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to generate serial number: %w", err)
	}

	notBefore := time.Now()
	notAfter := notBefore.Add(24 * time.Hour) // Valid for 24 hours

	template := x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			Organization: []string{"Muster Test"},
			CommonName:   "localhost",
		},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true, // Self-signed, so it's its own CA
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}

	// Create self-signed certificate
	derBytes, err := x509.CreateCertificate(rand.Reader, &template, &template, &privateKey.PublicKey, privateKey)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create certificate: %w", err)
	}

	// Encode certificate to PEM
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})

	// Encode private key to PEM
	keyBytes, err := x509.MarshalECPrivateKey(privateKey)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal private key: %w", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})

	// Parse into tls.Certificate
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse key pair: %w", err)
	}

	return &cert, certPEM, nil
}

// GetAuthorizeURL returns the authorization endpoint URL
func (s *OAuthServer) GetAuthorizeURL() string {
	return s.GetIssuerURL() + "/authorize"
}

// GetTokenURL returns the token endpoint URL
func (s *OAuthServer) GetTokenURL() string {
	return s.GetIssuerURL() + "/token"
}

// GenerateAuthCode generates an authorization code for testing
// This simulates a user completing the OAuth flow
func (s *OAuthServer) GenerateAuthCode(clientID, redirectURI, scope, state, codeChallenge, codeChallengeMethod, nonce string) string {
	return s.GenerateAuthCodeWithSubject(clientID, redirectURI, scope, state, codeChallenge, codeChallengeMethod, "", nonce)
}

// GenerateAuthCodeWithSubject generates an authorization code with a custom subject claim.
// If subject is empty, the default "test-user-123" is used. The nonce, when non-empty,
// is echoed back in the issued id_token to satisfy OIDC nonce-echo verification.
func (s *OAuthServer) GenerateAuthCodeWithSubject(clientID, redirectURI, scope, state, codeChallenge, codeChallengeMethod, subject, nonce string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	code := generateOpaqueToken()
	s.recordIssued(code)

	s.authCodes[code] = &authCodeEntry{
		ClientID:        clientID,
		RedirectURI:     redirectURI,
		Scope:           scope,
		State:           state,
		CodeChallenge:   codeChallenge,
		ChallengeMethod: codeChallengeMethod,
		CreatedAt:       s.clock.Now(),
		Subject:         subject,
		Nonce:           nonce,
	}

	if s.config.Debug {
		fmt.Fprintf(os.Stderr, "🔐 Generated auth code for client %s (sub=%s): %s\n", clientID, subject, code[:16]+"...")
	}

	return code
}

// SimulateCallback simulates a user completing OAuth flow
// This is called by tests to complete authentication without a real browser
func (s *OAuthServer) SimulateCallback(code string) (*TokenResponse, error) {
	s.mu.RLock()
	entry, exists := s.authCodes[code]
	s.mu.RUnlock()

	if !exists {
		return nil, fmt.Errorf("invalid authorization code")
	}

	// Exchange code for tokens
	accessToken := s.generateAccessToken(entry.ClientID, entry.Scope)
	refreshToken := generateOpaqueToken()

	// Generate ID token, using subject override from auth code if present.
	// Echo the request-bound nonce so mcp-oauth's nonce-echo verification accepts it.
	var idToken string
	if entry.Subject != "" {
		idToken = s.generateIDTokenWithSub(entry.ClientID, entry.Scope, entry.Subject, entry.Nonce)
	} else {
		idToken = s.generateIDToken(entry.ClientID, entry.Scope, entry.Nonce)
	}

	sub := entry.Subject
	if sub == "" {
		sub = "test-user-123" //nolint:goconst
	}

	token := &issuedToken{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		Scope:        entry.Scope,
		ClientID:     entry.ClientID,
		ExpiresAt:    s.clock.Now().Add(s.config.TokenLifetime),
		Subject:      sub,
	}

	s.mu.Lock()
	s.issuedTokens[accessToken] = token
	s.recordIssued(accessToken, refreshToken, idToken)
	// Also store the ID token for SSO token forwarding validation.
	// When muster forwards the ID token to downstream MCP servers, those servers
	// need to be able to validate it against this OAuth server.
	if idToken != "" {
		s.issuedTokens[idToken] = token
	}
	delete(s.authCodes, code)
	s.mu.Unlock()

	return &TokenResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    pkgoauth.SchemeBearer,
		ExpiresIn:    int(s.config.TokenLifetime.Seconds()),
		Scope:        entry.Scope,
		IDToken:      idToken,
	}, nil
}

// ValidateToken checks if a token is valid
func (s *OAuthServer) ValidateToken(accessToken string) bool {
	if s.config.SimulateErrors != nil && s.config.SimulateErrors.InvalidToken {
		return false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	token, exists := s.issuedTokens[accessToken]
	if !exists {
		return false
	}

	return s.clock.Now().Before(token.ExpiresAt)
}

// GenerateTestToken generates a test access token directly without going through the OAuth flow.
// This is useful for testing scenarios where the test framework needs to authenticate
// with muster's OAuth server without implementing the full browser-based OAuth flow.
func (s *OAuthServer) GenerateTestToken(clientID, scope string) *TokenResponse {
	s.mu.Lock()
	defer s.mu.Unlock()

	if clientID == "" {
		clientID = s.config.ClientID
	}
	if scope == "" {
		scope = "openid profile email"
	}

	accessToken := s.generateAccessToken(clientID, scope)
	refreshToken := generateOpaqueToken()
	idToken := s.generateIDToken(clientID, scope, "")

	token := &issuedToken{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		Scope:        scope,
		ClientID:     clientID,
		ExpiresAt:    s.clock.Now().Add(s.config.TokenLifetime),
	}

	s.issuedTokens[accessToken] = token
	s.recordIssued(accessToken, refreshToken, idToken)
	// Also store the ID token for SSO token forwarding validation.
	if idToken != "" {
		s.issuedTokens[idToken] = token
	}

	if s.config.Debug {
		fmt.Fprintf(os.Stderr, "🔐 Generated test token for client %s (scope: %s)\n", clientID, scope)
	}

	return &TokenResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    pkgoauth.SchemeBearer,
		ExpiresIn:    int(s.config.TokenLifetime.Seconds()),
		Scope:        scope,
		IDToken:      idToken,
	}
}

// GetTokenInfo returns information about a token
func (s *OAuthServer) GetTokenInfo(accessToken string) *issuedToken {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.issuedTokens[accessToken]
}

// handleMetadata returns OAuth 2.1 server metadata
func (s *OAuthServer) handleMetadata(w http.ResponseWriter, r *http.Request) {
	if s.config.OmitDiscovery {
		// GitHub publishes no RFC 8414 / OIDC discovery document.
		http.NotFound(w, r)
		return
	}
	metadata := map[string]interface{}{
		"issuer":                                s.config.Issuer,
		"authorization_endpoint":                s.config.Issuer + "/authorize",
		"token_endpoint":                        s.config.Issuer + "/token",
		"userinfo_endpoint":                     s.config.Issuer + "/userinfo",
		"jwks_uri":                              s.config.Issuer + "/jwks",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{pkgoauth.GrantTypeAuthorizationCode, pkgoauth.GrantTypeRefreshToken, pkgoauth.GrantTypeTokenExchange, GrantTypeClientCredentials},
		"token_endpoint_auth_methods_supported": []string{"none", "client_secret_post", "client_secret_basic"},
		"scopes_supported":                      s.config.AcceptedScopes,
		"code_challenge_methods_supported":      []string{"S256", "plain"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
	}

	if s.config.SupportsCIMD {
		metadata["client_id_metadata_document_supported"] = true
	}
	if s.config.SupportsDCR {
		metadata["registration_endpoint"] = s.config.Issuer + "/register"
	}
	if s.config.AdvertiseIssParameter {
		metadata["authorization_response_iss_parameter_supported"] = true
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(metadata)
}

// handleRegister implements RFC 7591 Dynamic Client Registration. Only
// served when SupportsDCR is enabled; the issued client_id is accepted at
// the authorize and token endpoints.
func (s *OAuthServer) handleRegister(w http.ResponseWriter, r *http.Request) {
	if !s.config.SupportsDCR {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		RedirectURIs    []string `json:"redirect_uris"`
		ApplicationType string   `json:"application_type"`
		ClientID        string   `json:"client_id"`
		Scope           string   `json:"scope"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{
			pkgoauth.JSONFieldError:            "invalid_client_metadata",
			pkgoauth.JSONFieldErrorDescription: "request body is not valid JSON",
		})
		return
	}

	// RFC 7591 §2: the client must not pick its own client_id.
	if req.ClientID != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{
			pkgoauth.JSONFieldError:            "invalid_client_metadata",
			pkgoauth.JSONFieldErrorDescription: "client_id must not be present on registration requests",
		})
		return
	}

	// Miro-style strictness: any scope member is rejected as unknown.
	if s.config.RejectRegistrationScope && req.Scope != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{
			pkgoauth.JSONFieldError:            "invalid_client_metadata",
			pkgoauth.JSONFieldErrorDescription: "Requested scopes are not valid: " + req.Scope,
		})
		return
	}

	client := &registeredClient{
		ClientID:                "dcr-" + generateOpaqueToken(),
		RedirectURIs:            req.RedirectURIs,
		ApplicationType:         req.ApplicationType,
		RegistrationAccessToken: generateOpaqueToken(),
	}

	s.mu.Lock()
	s.registeredClients[client.ClientID] = client
	s.registrationCount++
	s.mu.Unlock()
	s.recordIssued(client.RegistrationAccessToken)

	if s.config.Debug {
		fmt.Fprintf(os.Stderr, "🔐 DCR registration: client_id=%s application_type=%s\n",
			client.ClientID, client.ApplicationType)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(s.registrationResponse(client))
}

// registrationResponse is the RFC 7591 registration document of a client.
// A well-behaved server adds the RFC 7592 management pair
// (registration_client_uri, registration_access_token); the MCP TypeScript
// SDK's does not (OmitRegistrationClientURI).
func (s *OAuthServer) registrationResponse(client *registeredClient) map[string]interface{} {
	response := map[string]interface{}{
		"client_id":                  client.ClientID,
		"redirect_uris":              client.RedirectURIs,
		"token_endpoint_auth_method": "none",
	}
	if !s.config.OmitRegistrationClientURI {
		response["registration_access_token"] = client.RegistrationAccessToken
		response["registration_client_uri"] = s.registrationClientURI(client.ClientID)
	}
	return response
}

// registrationClientURI is where RFC 7592 reads a registration.
func (s *OAuthServer) registrationClientURI(clientID string) string {
	return s.config.Issuer + "/register/" + clientID
}

// handleRegistrationRead implements the RFC 7592 §2.1 client read: GET the
// registration_client_uri with the registration_access_token as bearer. 200
// with the registration while the client is known; 401 (§2.3) when the token
// matches no registration -- also what a forgotten client's token gets.
// Served only when the server registers clients and hands out the URI.
func (s *OAuthServer) handleRegistrationRead(w http.ResponseWriter, r *http.Request) {
	if !s.config.SupportsDCR || s.config.OmitRegistrationClientURI {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	clientID := strings.TrimPrefix(r.URL.Path, "/register/")
	token := ExtractBearerToken(r.Header.Get("Authorization"))

	s.mu.RLock()
	client, known := s.registeredClients[clientID]
	s.mu.RUnlock()

	if !known || token == "" || token != client.RegistrationAccessToken {
		w.Header().Set("WWW-Authenticate", pkgoauth.SchemeBearer)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.registrationResponse(client))
}

// isAcceptedClientID reports whether the client_id is the statically
// configured one or a DCR-registered one.
func (s *OAuthServer) isAcceptedClientID(clientID string) bool {
	if clientID == s.config.ClientID {
		return true
	}
	s.mu.RLock()
	_, registered := s.registeredClients[clientID]
	s.mu.RUnlock()
	return registered
}

// RegistrationCount returns the number of RFC 7591 registrations served.
func (s *OAuthServer) RegistrationCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.registrationCount
}

// RegisteredClientCount returns the number of DCR-registered clients the
// server currently knows.
func (s *OAuthServer) RegisteredClientCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.registeredClients)
}

// ForgetRegisteredClients drops every DCR registration, the way an
// authorization server with an in-memory client store forgets its clients
// when it restarts. RegistrationCount is unaffected, so scenarios can assert
// that muster registered again afterwards. Returns how many were forgotten.
func (s *OAuthServer) ForgetRegisteredClients() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	forgotten := len(s.registeredClients)
	s.registeredClients = make(map[string]*registeredClient)
	return forgotten
}

// writeOAuthError answers with an RFC 6749 §5.2-style JSON error object.
func writeOAuthError(w http.ResponseWriter, status int, code, description string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		pkgoauth.JSONFieldError:            code,
		pkgoauth.JSONFieldErrorDescription: description,
	})
}

// redirectOAuthError reports an authorization error to the client's
// redirect_uri (RFC 6749 §4.1.2.1), echoing the state when there is one.
func redirectOAuthError(w http.ResponseWriter, r *http.Request, redirectURL *url.URL, code, description, state string) {
	target := *redirectURL
	q := target.Query()
	q.Set(pkgoauth.JSONFieldError, code)
	q.Set(pkgoauth.JSONFieldErrorDescription, description)
	if state != "" {
		q.Set("state", state)
	}
	target.RawQuery = q.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound) //nolint:gosec // G710: mock IdP authorization endpoint must honour the request's redirect_uri
}

// handleAuthorize handles authorization requests
func (s *OAuthServer) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	if s.config.SimulateErrors != nil && s.config.SimulateErrors.AuthorizeEndpointDelay > 0 {
		time.Sleep(s.config.SimulateErrors.AuthorizeEndpointDelay)
	}

	clientID := r.URL.Query().Get(pkgoauth.FormFieldClientID)
	redirectURI := r.URL.Query().Get(pkgoauth.FormFieldRedirectURI)
	scope := r.URL.Query().Get(pkgoauth.FormFieldScope)
	state := r.URL.Query().Get("state")
	codeChallenge := r.URL.Query().Get("code_challenge")
	codeChallengeMethod := r.URL.Query().Get("code_challenge_method")
	responseType := r.URL.Query().Get("response_type")
	nonce := r.URL.Query().Get("nonce")

	if s.config.Debug {
		fmt.Fprintf(os.Stderr, "🔐 Authorization request: client_id=%s, redirect_uri=%s, scope=%s\n",
			clientID, redirectURI, scope)
	}

	// RFC 6749 §4.1.2.1: client_id and redirect_uri are validated first and
	// their failures are answered directly, never redirected. The MCP
	// TypeScript SDK answers them as JSON OAuth error objects; the mock does
	// the same so muster's registration probe sees what a TS-SDK-based
	// authorization server sends for a client it has forgotten.
	if s.config.ClientID != "" && !s.config.AuthorizeAcceptsAnyClient && !s.isAcceptedClientID(clientID) {
		writeOAuthError(w, http.StatusBadRequest, pkgoauth.ErrInvalidClient, "Invalid client_id")
		return
	}
	redirectURL, err := url.Parse(redirectURI)
	if redirectURI == "" || err != nil || !redirectURL.IsAbs() {
		writeOAuthError(w, http.StatusBadRequest, pkgoauth.ErrInvalidRequest, "invalid redirect_uri")
		return
	}

	// Every other parameter error goes back to the now-trusted redirect_uri.
	if responseType != "code" {
		redirectOAuthError(w, r, redirectURL, "unsupported_response_type", "response_type must be code", state)
		return
	}
	if s.config.PKCERequired && codeChallenge == "" {
		redirectOAuthError(w, r, redirectURL, pkgoauth.ErrInvalidRequest, "PKCE required: code_challenge missing", state)
		return
	}

	// Generate authorization code
	code := s.GenerateAuthCode(clientID, redirectURI, scope, state, codeChallenge, codeChallengeMethod, nonce)

	if s.config.AutoApprove {
		// Auto-redirect with code (simulating user approval)
		q := redirectURL.Query()
		q.Set("code", code)
		if state != "" {
			q.Set("state", state)
		}
		redirectURL.RawQuery = q.Encode()

		if s.config.Debug {
			fmt.Fprintf(os.Stderr, "🔐 Auto-approving and redirecting to: %s\n", redirectURL.String())
		}

		http.Redirect(w, r, redirectURL.String(), http.StatusFound) //nolint:gosec // G710: mock IdP authorization endpoint must honour the request's redirect_uri
		return
	}

	// Return HTML page for manual testing (shows code for test to capture)
	w.Header().Set("Content-Type", "text/html")
	//nolint:gosec // test-only mock server; HTML escaping not required
	_, _ = fmt.Fprintf(w, `<!DOCTYPE html>
<html>
<head><title>Mock OAuth Server</title></head>
<body>
<h1>Mock OAuth Server Authorization</h1>
<p>Client ID: <code>%s</code></p>
<p>Requested Scopes: <code>%s</code></p>
<p>Authorization Code: <code id="code">%s</code></p>
<p>State: <code>%s</code></p>
<form action="%s" method="GET">
<input type="hidden" name="code" value="%s">
<input type="hidden" name="state" value="%s">
<button type="submit">Authorize</button>
</form>
</body>
</html>`, clientID, scope, code, state, redirectURI, code, state)
}

// handleToken handles token exchange requests
func (s *OAuthServer) handleToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	s.mu.RLock()
	outage := s.tokenOutage
	s.mu.RUnlock()
	if outage {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("<html><head><title>503 Service Temporarily Unavailable</title></head><body>503 Service Temporarily Unavailable</body></html>"))
		return
	}

	if err := r.ParseForm(); err != nil { //nolint:gosec
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}

	grantType := r.FormValue(pkgoauth.FormFieldGrantType) //nolint:gosec

	if s.config.SimulateErrors != nil {
		if s.config.SimulateErrors.TokenEndpointError != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{
				pkgoauth.JSONFieldError:            pkgoauth.ErrServerError,
				pkgoauth.JSONFieldErrorDescription: s.config.SimulateErrors.TokenEndpointError,
			})
			return
		}
		if s.config.SimulateErrors.InvalidGrant {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{
				pkgoauth.JSONFieldError:            pkgoauth.ErrInvalidGrant,
				pkgoauth.JSONFieldErrorDescription: "authorization code is invalid",
			})
			return
		}
	}

	switch grantType {
	case pkgoauth.GrantTypeAuthorizationCode:
		s.handleAuthCodeExchange(w, r)
	case pkgoauth.GrantTypeRefreshToken:
		s.handleRefreshToken(w, r)
	case pkgoauth.GrantTypeTokenExchange:
		s.handleTokenExchange(w, r)
	case GrantTypeClientCredentials:
		s.handleClientCredentials(w, r)
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{
			pkgoauth.JSONFieldError:            pkgoauth.ErrUnsupportedGrantType,
			pkgoauth.JSONFieldErrorDescription: fmt.Sprintf("grant_type %s not supported", grantType),
		})
	}
}

func (s *OAuthServer) handleAuthCodeExchange(w http.ResponseWriter, r *http.Request) {
	code := r.FormValue(pkgoauth.FormFieldCode)                 //nolint:gosec
	codeVerifier := r.FormValue(pkgoauth.FormFieldCodeVerifier) //nolint:gosec
	clientID := r.FormValue(pkgoauth.FormFieldClientID)         //nolint:gosec

	if s.config.Debug {
		fmt.Fprintf(os.Stderr, "🔐 Token exchange request: code=%s..., client_id=%s\n",
			code[:min(16, len(code))], clientID)
	}

	// DCR-only servers look unknown client_ids up as literal strings in
	// their client registry and reject them — the "Client Not Registered"
	// failure mode this flag exists to reproduce.
	if s.config.RequireRegisteredClient && !s.isAcceptedClientID(clientID) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{
			pkgoauth.JSONFieldError:            pkgoauth.ErrInvalidClient,
			pkgoauth.JSONFieldErrorDescription: "client not registered",
		})
		return
	}

	s.mu.Lock()
	entry, exists := s.authCodes[code]
	if exists {
		delete(s.authCodes, code)
	}
	s.mu.Unlock()

	if !exists {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{
			pkgoauth.JSONFieldError:            pkgoauth.ErrInvalidGrant,
			pkgoauth.JSONFieldErrorDescription: "authorization code not found or expired",
		})
		return
	}

	// PKCE verification
	if entry.CodeChallenge != "" {
		if codeVerifier == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{
				pkgoauth.JSONFieldError:            pkgoauth.ErrInvalidGrant,
				pkgoauth.JSONFieldErrorDescription: "code_verifier required",
			})
			return
		}

		// Verify the code verifier
		if !s.verifyPKCE(entry.CodeChallenge, entry.ChallengeMethod, codeVerifier) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{
				pkgoauth.JSONFieldError:            pkgoauth.ErrInvalidGrant,
				pkgoauth.JSONFieldErrorDescription: "code_verifier verification failed",
			})
			return
		}
	}

	// Issue tokens
	accessToken := s.generateAccessToken(entry.ClientID, entry.Scope)
	refreshToken := generateOpaqueToken()

	// Generate ID token for SSO token forwarding support.
	// Use subject override from auth code if present and echo the request-bound
	// nonce so mcp-oauth's nonce-echo verification accepts the upstream id_token.
	var idToken string
	if entry.Subject != "" {
		idToken = s.generateIDTokenWithSub(entry.ClientID, entry.Scope, entry.Subject, entry.Nonce)
	} else {
		idToken = s.generateIDToken(entry.ClientID, entry.Scope, entry.Nonce)
	}

	sub := entry.Subject
	if sub == "" {
		sub = "test-user-123"
	}

	token := &issuedToken{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		Scope:        entry.Scope,
		ClientID:     entry.ClientID,
		ExpiresAt:    s.clock.Now().Add(s.config.TokenLifetime),
		Subject:      sub,
	}

	s.mu.Lock()
	s.issuedTokens[accessToken] = token
	s.recordIssued(accessToken, refreshToken, idToken)
	// Also store the ID token for SSO token forwarding validation.
	// When muster forwards the ID token to downstream MCP servers, those servers
	// need to be able to validate it against this OAuth server.
	if idToken != "" {
		s.issuedTokens[idToken] = token
	}
	s.mu.Unlock()

	response := TokenResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    pkgoauth.SchemeBearer,
		ExpiresIn:    s.responseExpiresIn(),
		Scope:        s.responseScope(entry.Scope),
		IDToken:      idToken,
	}

	if s.config.Debug {
		fmt.Fprintf(os.Stderr, "🔐 Issued tokens for client %s (with ID token)\n", entry.ClientID)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response) //nolint:gosec
}

// RefreshedTokenPrefix marks access tokens the mock issued on a refresh_token
// grant, so scenarios can assert that a client redeemed its refresh token.
const RefreshedTokenPrefix = "refreshed-"

func (s *OAuthServer) handleRefreshToken(w http.ResponseWriter, r *http.Request) {
	refreshToken := r.FormValue(pkgoauth.FormFieldRefreshToken) //nolint:gosec

	// Find the token by refresh token
	var originalToken *issuedToken
	s.mu.RLock()
	for _, token := range s.issuedTokens {
		if token.RefreshToken == refreshToken {
			originalToken = token
			break
		}
	}
	s.mu.RUnlock()

	if originalToken == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{
			pkgoauth.JSONFieldError:            pkgoauth.ErrInvalidGrant,
			pkgoauth.JSONFieldErrorDescription: "refresh token not found",
		})
		return
	}

	// Generate new tokens. The access token carries a marker so a scenario
	// can tell a refreshed token from the original one the consent issued.
	newAccessToken := RefreshedTokenPrefix + s.generateAccessToken(originalToken.ClientID, originalToken.Scope)
	newRefreshToken := generateOpaqueToken()

	// Generate new ID token, preserving subject from original token.
	// Always use generateIDTokenWithSub to avoid sentinel-value fragility.
	sub := originalToken.Subject
	if sub == "" {
		sub = "test-user-123"
	}
	// Nonce is bound to the auth request, not the refresh, so no echo on refresh.
	newIDToken := s.generateIDTokenWithSub(originalToken.ClientID, originalToken.Scope, sub, "")

	newToken := &issuedToken{
		AccessToken:  newAccessToken,
		RefreshToken: newRefreshToken,
		Scope:        originalToken.Scope,
		ClientID:     originalToken.ClientID,
		ExpiresAt:    s.clock.Now().Add(s.config.TokenLifetime),
		Subject:      originalToken.Subject,
	}

	s.mu.Lock()
	// Remove old token
	delete(s.issuedTokens, originalToken.AccessToken)
	// Add new token
	s.issuedTokens[newAccessToken] = newToken
	s.mu.Unlock()
	s.recordIssued(newAccessToken, newRefreshToken, newIDToken)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(TokenResponse{ //nolint:gosec
		AccessToken:  newAccessToken,
		RefreshToken: newRefreshToken,
		TokenType:    pkgoauth.SchemeBearer,
		ExpiresIn:    s.responseExpiresIn(),
		Scope:        s.responseScope(originalToken.Scope),
		IDToken:      newIDToken,
	})
}

// responseExpiresIn is the `expires_in` a token response carries: the token
// lifetime, or nothing (omitted from the JSON) when the server is configured
// to leave it out (OmitTokenExpiry) -- the token still expires on the server
// after TokenLifetime, the client just is not told.
func (s *OAuthServer) responseExpiresIn() int {
	if s.config.OmitTokenExpiry {
		return 0
	}
	return int(s.config.TokenLifetime.Seconds())
}

// responseScope is the `scope` a token response carries: the granted scope,
// or nothing when the server is configured to omit it (OmitTokenScope).
func (s *OAuthServer) responseScope(granted string) string {
	if s.config.OmitTokenScope {
		return ""
	}
	return granted
}

// handleTokenExchange implements RFC 8693 OAuth 2.0 Token Exchange.
// This allows exchanging a token from a trusted issuer for a token valid on this server.
func (s *OAuthServer) handleTokenExchange(w http.ResponseWriter, r *http.Request) {
	subjectToken := r.FormValue(pkgoauth.FormFieldSubjectToken)      //nolint:gosec
	subjectTokenType := r.FormValue(pkgoauth.FormFieldSubjectTokenT) //nolint:gosec
	scope := r.FormValue(pkgoauth.FormFieldScope)                    //nolint:gosec

	// Dex uses "connector_id" as the audience parameter for token exchange.
	// RFC 8693 uses "audience". Accept both for compatibility.
	connectorID := r.FormValue("connector_id")              //nolint:gosec
	audience := r.FormValue(pkgoauth.FormFieldRequestedAud) //nolint:gosec
	if connectorID != "" && audience == "" {
		audience = connectorID
	}

	if s.config.Debug {
		fmt.Fprintf(os.Stderr, "🔐 Token exchange request: connector_id=%s, audience=%s, token_type=%s\n",
			connectorID, audience, subjectTokenType)
	}

	// Validate required parameters
	if subjectToken == "" {
		s.tokenExchangeError(w, "invalid_request", "subject_token is required")
		return
	}
	if subjectTokenType == "" {
		subjectTokenType = "urn:ietf:params:oauth:token-type:id_token" //nolint:gosec,ineffassign
	}
	if audience == "" {
		s.tokenExchangeError(w, "invalid_request", "audience or connector_id is required")
		return
	}

	// Check if we have a trusted issuer for this connector_id
	trustedIssuer, ok := s.config.TrustedIssuers[audience]
	if !ok {
		s.tokenExchangeError(w, "invalid_request", "Requested connector does not exist.")
		return
	}

	// Validate the subject token (extract and verify issuer)
	tokenIssuer := s.extractIssuerFromToken(subjectToken)
	if tokenIssuer == "" {
		s.tokenExchangeError(w, "invalid_grant", "could not extract issuer from subject_token")
		return
	}

	// Verify the token is from the trusted issuer
	if tokenIssuer != trustedIssuer {
		if s.config.Debug {
			fmt.Fprintf(os.Stderr, "🔐 Token exchange failed: issuer mismatch (got: %s, expected: %s)\n",
				tokenIssuer, trustedIssuer)
		}
		s.tokenExchangeError(w, "invalid_grant", "subject_token issuer does not match trusted issuer")
		return
	}

	// Extract user info from the subject token for the new token
	userID := s.extractSubFromToken(subjectToken)
	if userID == "" {
		userID = "test-user-123" // fallback
	}

	// Default scope if not provided
	if scope == "" {
		scope = "openid profile email groups"
	}

	// Issue new tokens for this server
	accessToken := s.generateAccessToken(s.config.ClientID, scope)
	// RFC 8693 token exchange: no nonce binding from the original auth request.
	idToken := s.generateIDTokenWithSub(s.config.ClientID, scope, userID, "")

	token := &issuedToken{
		AccessToken:  accessToken,
		RefreshToken: "", // No refresh token for exchanged tokens (per RFC 8693 best practice)
		Scope:        scope,
		ClientID:     s.config.ClientID,
		ExpiresAt:    s.clock.Now().Add(s.config.TokenLifetime),
	}

	s.mu.Lock()
	s.issuedTokens[accessToken] = token
	s.mu.Unlock()
	s.recordIssued(accessToken, idToken)

	if s.config.Debug {
		fmt.Fprintf(os.Stderr, "🔐 Token exchange successful: issued token for user %s\n", userID)
	}

	// RFC 8693 response format
	response := map[string]interface{}{ //nolint:gosec
		"access_token":      accessToken,
		"issued_token_type": "urn:ietf:params:oauth:token-type:access_token",
		"token_type":        "Bearer",
		"expires_in":        int(s.config.TokenLifetime.Seconds()),
		"scope":             scope,
		"id_token":          idToken,
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

// tokenExchangeError sends an RFC 8693 compliant error response
func (s *OAuthServer) tokenExchangeError(w http.ResponseWriter, errorCode, description string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]string{
		pkgoauth.JSONFieldError:            errorCode,
		pkgoauth.JSONFieldErrorDescription: description,
	})
}

// extractIssuerFromToken extracts the issuer (iss) claim from a JWT token
func (s *OAuthServer) extractIssuerFromToken(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return ""
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}

	var claims struct {
		Iss string `json:"iss"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}

	return claims.Iss
}

// extractSubFromToken extracts the subject (sub) claim from a JWT token
func (s *OAuthServer) extractSubFromToken(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return ""
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}

	var claims struct {
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}

	return claims.Sub
}

// generateIDTokenWithSub generates an ID token with a specific subject.
// When nonce is non-empty, it is echoed in the `nonce` claim so callers can
// satisfy OIDC nonce-echo verification (RFC 8252, OpenID Connect Core §3.1.2.7).
func (s *OAuthServer) generateIDTokenWithSub(clientID, scope, subject, nonce string) string {
	now := s.clock.Now()

	claims := idTokenClaims{
		Iss:           s.config.Issuer,
		Sub:           subject,
		Aud:           clientID,
		Exp:           now.Add(s.config.TokenLifetime).Unix(),
		Iat:           now.Unix(),
		Nonce:         nonce,
		Email:         "test@example.com",
		EmailVerified: true,
		Name:          "Test User",
	}

	// Include groups claim if the "groups" scope was requested
	if hasScope(scope, "groups") {
		claims.Groups = []string{"test-group", "developers"}
	}

	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		panic(fmt.Errorf("failed to marshal ID token claims: %w", err))
	}

	return s.encodeIDToken(claimsJSON)
}

func (s *OAuthServer) handleUserInfo(w http.ResponseWriter, r *http.Request) {
	token := ExtractBearerToken(r.Header.Get("Authorization"))
	if token == "" || !s.ValidateToken(token) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	// Use subject from token if available, otherwise default
	sub := "test-user-123"
	s.mu.RLock()
	if issued, ok := s.issuedTokens[token]; ok && issued.Subject != "" {
		sub = issued.Subject
	}
	s.mu.RUnlock()

	userInfo := map[string]interface{}{
		"sub":   sub,
		"name":  "Test User",
		"email": "test@example.com",
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(userInfo)
}

func (s *OAuthServer) handleJWKS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	// When signing is enabled, publish the real signing public key so downstreams
	// (e.g. muster's broker) can verify ES256 tokens minted via MintSignedJWT.
	if jwks := s.publicJWKS(); jwks != nil {
		_ = json.NewEncoder(w).Encode(jwks)
		return
	}

	// Legacy behavior: opaque tokens / alg:none ID tokens have no published key.
	_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{}})
}

func (s *OAuthServer) handleCallback(w http.ResponseWriter, r *http.Request) {
	// This endpoint is used by the test framework to receive callbacks
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")
	errorParam := r.URL.Query().Get("error")

	if errorParam != "" {
		errorDesc := r.URL.Query().Get("error_description")
		w.Header().Set("Content-Type", "text/html")
		//nolint:gosec // test-only mock server; HTML escaping not required
		_, _ = fmt.Fprintf(w, `<!DOCTYPE html>
<html>
<head><title>OAuth Error</title></head>
<body>
<h1>OAuth Error</h1>
<p>Error: %s</p>
<p>Description: %s</p>
</body>
</html>`, errorParam, errorDesc)
		return
	}

	w.Header().Set("Content-Type", "text/html")
	//nolint:gosec // test-only mock server; HTML escaping not required
	_, _ = fmt.Fprintf(w, `<!DOCTYPE html>
<html>
<head><title>OAuth Success</title></head>
<body>
<h1>OAuth Authorization Successful</h1>
<p>You have successfully authorized the application.</p>
<p>Code: <code>%s</code></p>
<p>State: <code>%s</code></p>
<p>You can close this window now.</p>
</body>
</html>`, code, state)
}

// verifyPKCE verifies the PKCE code verifier against the challenge
func (s *OAuthServer) verifyPKCE(challenge, method, verifier string) bool {
	switch method {
	case "S256":
		// SHA256 hash the verifier and compare with challenge
		hash := sha256.Sum256([]byte(verifier))
		computed := base64.RawURLEncoding.EncodeToString(hash[:])
		return computed == challenge
	case "plain", "":
		// Plain comparison
		return verifier == challenge
	default:
		return false
	}
}

// generateAccessToken generates an opaque access token.
// Note: clientID and scope are accepted for API consistency but not used
// in token generation since we use opaque tokens for testing simplicity.
func (s *OAuthServer) generateAccessToken(_, _ string) string {
	return generateOpaqueToken()
}

// generateOpaqueToken generates a random opaque token.
// Panics if crypto/rand fails, which should never happen in practice.
func generateOpaqueToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Errorf("crypto/rand failed: %w", err))
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// hasScope checks if a specific scope is present in a space-separated scope string.
// This performs exact matching to avoid false positives (e.g., "no-groups" matching "groups").
func hasScope(scopeString, target string) bool {
	for _, s := range strings.Split(scopeString, " ") {
		if s == target {
			return true
		}
	}
	return false
}

// generateIDToken generates a mock JWT ID token for testing.
//
// SECURITY WARNING: This generates UNSIGNED tokens (alg: none) for TESTING ONLY.
// These tokens have no cryptographic signature and MUST NOT be used in production.
// Production environments MUST:
//   - Use proper JWT signing (RS256, ES256)
//   - Reject tokens with alg: none
//   - Verify signatures against the IdP's JWKS
func (s *OAuthServer) generateIDToken(clientID, scope, nonce string) string {
	now := s.clock.Now()

	claims := idTokenClaims{
		Iss:           s.config.Issuer,
		Sub:           "test-user-123",
		Aud:           clientID,
		Exp:           now.Add(s.config.TokenLifetime).Unix(),
		Iat:           now.Unix(),
		Nonce:         nonce,
		Email:         "test@example.com",
		EmailVerified: true,
		Name:          "Test User",
	}

	// Include groups claim if the "groups" scope was requested
	if hasScope(scope, "groups") {
		claims.Groups = []string{"test-group", "developers"}
	}

	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		// This should never happen with our fixed struct
		panic(fmt.Errorf("failed to marshal ID token claims: %w", err))
	}

	return s.encodeIDToken(claimsJSON)
}

// WaitForReady waits for the OAuth server to be ready
func (s *OAuthServer) WaitForReady(ctx context.Context) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if s.IsRunning() {
				// Try to connect to verify it's really ready
				conn, err := net.DialTimeout("tcp", fmt.Sprintf("localhost:%d", s.Port()), 1*time.Second)
				if err == nil {
					_ = conn.Close()
					return nil
				}
			}
		}
	}
}

// GetClientID returns the configured client ID
func (s *OAuthServer) GetClientID() string {
	return s.config.ClientID
}

// GetScopes returns the accepted scopes for this OAuth server
func (s *OAuthServer) GetScopes() []string {
	return s.config.AcceptedScopes
}

// GetClock returns the clock used by this server
func (s *OAuthServer) GetClock() Clock {
	return s.clock
}

// SetClock sets the clock used by this server (primarily for testing)
func (s *OAuthServer) SetClock(clock Clock) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clock = clock
}

// SetTrustedIssuers sets the trusted issuers for RFC 8693 token exchange.
// This should be called after all OAuth servers are started, so their issuer URLs are known.
func (s *OAuthServer) SetTrustedIssuers(trustedIssuers map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.config.TrustedIssuers = trustedIssuers
	if s.config.Debug && len(trustedIssuers) > 0 {
		fmt.Fprintf(os.Stderr, "🔐 Configured %d trusted issuers for token exchange\n", len(trustedIssuers))
	}
}

// WWWAuthenticateHeader returns the WWW-Authenticate header value for this server
func (s *OAuthServer) WWWAuthenticateHeader() string {
	return fmt.Sprintf(`Bearer realm="%s", authz_server="%s"`, s.config.Issuer, s.config.Issuer)
}

// AddToken directly adds a token to the server (for testing)
func (s *OAuthServer) AddToken(accessToken, refreshToken, scope, clientID string, expiresAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.issuedTokens[accessToken] = &issuedToken{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		Scope:        scope,
		ClientID:     clientID,
		ExpiresAt:    expiresAt,
	}
}

// RevokeToken removes a token from the server, making it invalid for future requests.
// This is used for testing scenarios where a token is revoked server-side but the
// client still has the token cached locally. Returns true if the token was found
// and revoked, false if the token didn't exist.
func (s *OAuthServer) RevokeToken(accessToken string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.issuedTokens[accessToken]; exists {
		delete(s.issuedTokens, accessToken)
		if s.config.Debug {
			fmt.Fprintf(os.Stderr, "🔐 Revoked token: %s...\n", accessToken[:min(16, len(accessToken))])
		}
		return true
	}
	return false
}

// RevokeAllTokens removes all tokens from the server.
// This is used for testing scenarios where all tokens need to be invalidated.
// Returns the number of tokens that were revoked.
func (s *OAuthServer) RevokeAllTokens() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	count := len(s.issuedTokens)
	s.issuedTokens = make(map[string]*issuedToken)
	if s.config.Debug {
		fmt.Fprintf(os.Stderr, "🔐 Revoked all tokens (%d tokens)\n", count)
	}
	return count
}

// GetPendingAuthCode returns a pending auth code if one exists for the given state
func (s *OAuthServer) GetPendingAuthCode(state string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for code, entry := range s.authCodes {
		if entry.State == state {
			return code
		}
	}
	return ""
}

// ExtractBearerToken extracts a bearer token from an Authorization header
func ExtractBearerToken(authHeader string) string {
	if authHeader == "" {
		return ""
	}
	if !strings.HasPrefix(authHeader, "Bearer ") {
		return ""
	}
	return strings.TrimPrefix(authHeader, "Bearer ")
}

// recordIssued notes credential values the server handed out; empty values
// are skipped.
func (s *OAuthServer) recordIssued(values ...string) {
	s.issuedMu.Lock()
	defer s.issuedMu.Unlock()
	for _, v := range values {
		if v != "" {
			s.issuedCredentials = append(s.issuedCredentials, v)
		}
	}
}

// IssuedCredentials returns every credential value the server handed out:
// authorization codes, access, refresh and ID tokens, and DCR registration
// access tokens, including those since redeemed, rotated or revoked.
func (s *OAuthServer) IssuedCredentials() []string {
	s.issuedMu.Lock()
	defer s.issuedMu.Unlock()
	return slices.Clone(s.issuedCredentials)
}
