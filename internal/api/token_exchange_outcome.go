package api

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/giantswarm/mcp-oauth/providers/oidc"

	"github.com/giantswarm/muster/v5/pkg/logging"
)

// TokenExchangeFailureClass names why a per-user RFC 8693 token exchange
// failed in a way that is the server's, not one caller's. It doubles as the
// reason of the MCPServer's Ready condition while the server is Failed for it.
//
// A failure that is specific to the caller's own token -- invalid_grant, an
// expired subject token, a rejected audience -- has no class: it is reported
// on the session and never changes the server's state.
type TokenExchangeFailureClass string

const (
	// TokenExchangeFailureNone: the failure is the caller's, not the server's.
	TokenExchangeFailureNone TokenExchangeFailureClass = ""

	// TokenExchangeFailureCredentials: the client credentials are wrong or
	// cannot be loaded -- the referenced Secret is missing or lacks the keys,
	// or the authorization server answered invalid_client.
	TokenExchangeFailureCredentials TokenExchangeFailureClass = "TokenExchangeCredentials"

	// TokenExchangeFailureEndpoint: the token endpoint did not answer (DNS,
	// connection refused, TLS, timeout) or answered with a server error.
	TokenExchangeFailureEndpoint TokenExchangeFailureClass = "TokenExchangeEndpoint"

	// TokenExchangeFailureConnector: the authorization server does not know
	// the configured connector.
	TokenExchangeFailureConnector TokenExchangeFailureClass = "TokenExchangeConnector"

	// TokenExchangeFailureMetadata: the backend's metadata cannot serve an
	// ID-JAG exchange (IDJAGMetadataError).
	TokenExchangeFailureMetadata TokenExchangeFailureClass = "TokenExchangeMetadata"
)

// TokenExchangeCredentialsError reports that client credentials could not be
// loaded from a referenced Secret or installation signing-key file.
type TokenExchangeCredentialsError struct {
	// Secret is the "namespace/name" of a referenced Secret, empty for an installation file.
	Secret string
	Err    error
}

// NewTokenExchangeCredentialsError wraps err as a credentials-loading failure
// for the Secret ref, resolved against defaultNamespace.
func NewTokenExchangeCredentialsError(ref *ClientCredentialsSecretRef, defaultNamespace string, err error) error {
	secret := "<unset>"
	if ref != nil {
		namespace := ref.Namespace
		if namespace == "" {
			namespace = defaultNamespace
		}
		secret = namespace + "/" + ref.Name
	}
	return &TokenExchangeCredentialsError{Secret: secret, Err: err}
}

func (e *TokenExchangeCredentialsError) Error() string {
	if e.Secret == "" {
		return fmt.Sprintf("token exchange client credentials: %v", e.Err)
	}
	return fmt.Sprintf("token exchange credentials from Secret %s: %v", e.Secret, e.Err)
}

func (e *TokenExchangeCredentialsError) Unwrap() error { return e.Err }

// TokenEndpointUnavailableError reports that a probe of a token exchange's
// token endpoint got no answer from the authorization server: a transport
// failure, a 5xx, or a non-OAuth answer from something in front of it. The
// server is Failed for it and the probe is repeated on the reconnect backoff,
// unlike an OAuth error, which stays until something changes.
type TokenEndpointUnavailableError struct {
	// Endpoint is the probed token endpoint URL.
	Endpoint string
	Err      error
}

func (e *TokenEndpointUnavailableError) Error() string {
	return fmt.Sprintf("token endpoint %s did not answer as an authorization server: %v", e.Endpoint, e.Err)
}

func (e *TokenEndpointUnavailableError) Unwrap() error { return e.Err }

// TokenEndpointProber is implemented by the OAuth handler when it can check,
// without a caller, that a token exchange's token endpoint answers. It returns
// the error the endpoint's answer produced, classified like an exchange's
// (ClassifyTokenExchangeError): TokenExchangeFailureNone means the
// authorization server answered and only a caller's token is missing.
type TokenEndpointProber interface {
	ProbeTokenEndpoint(ctx context.Context, config *TokenExchangeConfig) error
}

// ClassifyTokenExchangeError decides whether a failed token exchange is the
// server's (every caller fails the same way) or the caller's.
//
// A refusal by the token endpoint (oidc.TokenExchangeError) is classified by
// its status and OAuth error code. Other errors come from before the request
// left muster, such as the exchange client's own connector validation, and are
// matched by their text. Anything else the authorization server says about the
// request is about the subject token, which is the caller's.
func ClassifyTokenExchangeError(err error) TokenExchangeFailureClass {
	if err == nil {
		return TokenExchangeFailureNone
	}

	var credentialsErr *TokenExchangeCredentialsError
	if errors.As(err, &credentialsErr) {
		return TokenExchangeFailureCredentials
	}

	var unavailableErr *TokenEndpointUnavailableError
	if errors.As(err, &unavailableErr) {
		return TokenExchangeFailureEndpoint
	}
	var metadataErr *IDJAGMetadataError
	if errors.As(err, &metadataErr) {
		return TokenExchangeFailureMetadata
	}
	var idJAGFailure *oidc.IDJAGError
	if errors.As(err, &idJAGFailure) {
		var issuanceRefusal *oidc.TokenExchangeError
		if idJAGFailure.Stage == oidc.IDJAGStageIssuance && errors.As(idJAGFailure, &issuanceRefusal) {
			return classifyTokenEndpointRefusal(issuanceRefusal)
		}
		switch {
		case idJAGFailure.StatusCode >= 500, idJAGFailure.StatusCode == 0, idJAGFailure.StatusCode >= 300 && idJAGFailure.StatusCode < 400, idJAGFailure.Code == "refused":
			return TokenExchangeFailureEndpoint
		case idJAGFailure.Code == "invalid_client":
			return TokenExchangeFailureCredentials
		default:
			return TokenExchangeFailureNone
		}
	}

	var refusal *oidc.TokenExchangeError
	if errors.As(err, &refusal) {
		return classifyTokenEndpointRefusal(refusal)
	}

	var urlErr *url.Error
	var netErr net.Error
	if errors.As(err, &urlErr) || errors.As(err, &netErr) || errors.Is(err, context.DeadlineExceeded) {
		return TokenExchangeFailureEndpoint
	}

	text := strings.ToLower(err.Error())
	switch {
	case strings.Contains(text, "invalid_client"):
		return TokenExchangeFailureCredentials
	case strings.Contains(text, "connector"):
		return TokenExchangeFailureConnector
	case isTokenEndpointServerError(text):
		return TokenExchangeFailureEndpoint
	default:
		return TokenExchangeFailureNone
	}
}

// Dex answers a connector_id it does not know with invalid_request and one it
// does not allow for the client with invalid_grant. OAuth has no error code for
// either, so these two Dex descriptions are the only ones muster matches.
const (
	dexUnknownConnectorDescription    = "Requested connector does not exist."
	dexConnectorNotAllowedDescription = "Connector not allowed for this client."
)

// classifyTokenEndpointRefusal classifies a token endpoint's refusal by its
// HTTP status and OAuth error code (RFC 6749 §5.2), never by the human-readable
// description, except Dex's unknown-connector answer, which has no code of its
// own.
func classifyTokenEndpointRefusal(refusal *oidc.TokenExchangeError) TokenExchangeFailureClass {
	switch {
	case refusal.StatusCode >= 500:
		return TokenExchangeFailureEndpoint
	case refusal.Code == "invalid_client":
		return TokenExchangeFailureCredentials
	case refusal.Code == "invalid_request" && refusal.Description == dexUnknownConnectorDescription,
		refusal.Code == "invalid_grant" && refusal.Description == dexConnectorNotAllowedDescription:
		return TokenExchangeFailureConnector
	default:
		return TokenExchangeFailureNone
	}
}

// isTokenEndpointServerError reports whether the lower-cased error text names
// an HTTP 5xx answer from the token endpoint, as the exchange client formats a
// non-OAuth answer ("token exchange failed with status 502 (content type ...").
func isTokenEndpointServerError(text string) bool {
	for _, marker := range []string{"with status 50", "with status 51", "status code 50", "status code 51"} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// TokenExchangeOutcomeRecorder is implemented by an MCPServer service that is
// served per session through RFC 8693 token exchange. The aggregator reports
// every exchange it performs for a caller through
// ReportMCPServerTokenExchange; the service turns a failure that is the
// server's into its Failed state and a success back out of it.
type TokenExchangeOutcomeRecorder interface {
	// RecordTokenExchangeOutcome records one exchange: err is nil when it
	// succeeded.
	RecordTokenExchangeOutcome(err error)
}

// ReportMCPServerTokenExchange tells the named MCPServer service how a
// per-user token exchange ended (err nil: it succeeded). Best-effort: a server
// the registry does not know, or whose service does not record outcomes, is
// skipped without error, as UpdateMCPServerState does.
func ReportMCPServerTokenExchange(name string, err error) {
	registry := GetServiceRegistry()
	if registry == nil {
		return
	}
	service, exists := registry.Get(name)
	if !exists {
		logging.Debug("API", "Cannot record token exchange outcome for MCPServer %s: not found in registry", name)
		return
	}
	recorder, ok := service.(TokenExchangeOutcomeRecorder)
	if !ok {
		return
	}
	recorder.RecordTokenExchangeOutcome(err)
}
