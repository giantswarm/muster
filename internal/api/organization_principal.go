package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// OrganizationPrincipalSubjectPrefix marks the subject of an organization
// principal: "client:<Dex client ID>". No person's subject has it: a person's
// is the opaque sub Dex issues or the claim a trusted issuer maps.
const OrganizationPrincipalSubjectPrefix = "client:"

// organizationPrincipalSessionPrefix starts the session ID of an
// organization principal, so it never collides with a person's session.
const organizationPrincipalSessionPrefix = "principal-"

// OrganizationPrincipal is the identity an organization's triggers and runs
// act as: a confidential Dex client of its own, with the client_credentials
// grant, that muster accepts for the organization's namespace and toolset
// only. It is a machine subject: no person signs in as it, so muster refuses
// it every tool and action that needs a person (a sign-in, a server reached
// with the caller's identity, a change to muster's own configuration).
type OrganizationPrincipal struct {
	// Organization is the organization's name.
	Organization string
	// Namespace is the organization's namespace: the principal sees the MCP
	// servers of this namespace and no other.
	Namespace string
	// ClientID is the Dex client the principal authenticates as.
	ClientID string
	// Issuer is the Dex issuer that signs the principal's tokens.
	Issuer string
	// Toolset is the selector list bound to every request of the principal:
	// a request header can narrow it and never widen it.
	Toolset []string
	// MusterNamespace is muster's own namespace, the namespace of a server
	// whose key carries none (MCPServerKey).
	MusterNamespace string
}

// Subject is the principal's subject, "client:<client ID>": what audit lines
// and the dispatch log name, and what any per-subject state is keyed on.
func (p OrganizationPrincipal) Subject() string {
	return OrganizationPrincipalSubjectPrefix + p.ClientID
}

// SessionID is the principal's muster session: one per issuer and client, the
// same on every replica and for every token the client obtains, so its tokens
// renewing at Dex keep the session.
func (p OrganizationPrincipal) SessionID() string {
	sum := sha256.Sum256([]byte(p.Issuer + "\x00" + p.ClientID))
	return organizationPrincipalSessionPrefix + hex.EncodeToString(sum[:16])
}

// Visibility is what the principal sees of the MCP servers: those of its
// namespace, nothing else. It does not ask the Kubernetes API: muster's
// configuration binds the principal to its namespace.
func (p OrganizationPrincipal) Visibility() ServerVisibility {
	return ServersOfNamespacesVisible(p.MusterNamespace, []string{p.Namespace})
}

// IsOrganizationPrincipalSession reports whether sessionID is an organization
// principal's session.
func IsOrganizationPrincipalSession(sessionID string) bool {
	return strings.HasPrefix(sessionID, organizationPrincipalSessionPrefix)
}

type organizationPrincipalContextKey struct{}

// WithOrganizationPrincipal returns a context marking the request as the
// principal's.
func WithOrganizationPrincipal(ctx context.Context, p OrganizationPrincipal) context.Context {
	return context.WithValue(ctx, organizationPrincipalContextKey{}, p)
}

// OrganizationPrincipalFromContext returns the organization principal of the
// request, and false when a person (or nobody) makes it.
func OrganizationPrincipalFromContext(ctx context.Context) (OrganizationPrincipal, bool) {
	p, ok := ctx.Value(organizationPrincipalContextKey{}).(OrganizationPrincipal)
	return p, ok
}

// ErrNotOrganizationPrincipal is OrganizationPrincipalHandler.Authenticate's
// answer to a bearer that is no Dex client's own token: the request goes on
// to the authentication of people.
var ErrNotOrganizationPrincipal = errors.New("not an organization principal's token")

// ErrOrganizationPrincipalUnavailable marks a transient failure reaching Dex
// for discovery, signing keys or a token. The caller can retry.
var ErrOrganizationPrincipalUnavailable = errors.New("muster's Dex did not answer")

// ErrOrganizationPrincipalConfiguration marks a Dex endpoint or address policy
// that prevents muster from verifying a principal until configuration changes.
var ErrOrganizationPrincipalConfiguration = errors.New("organization principal Dex configuration")

// OrganizationPrincipalRefusal is Authenticate's answer to a client's own token
// that muster does not accept: one of a client no organization names, or a
// token issued to a principal's client for anyone but the client itself.
// Reason says which, without token material.
type OrganizationPrincipalRefusal struct {
	ClientID string
	Reason   string
}

func (e *OrganizationPrincipalRefusal) Error() string {
	return e.Reason
}

// The kinds of OrganizationPrincipalCallRefusal.
const (
	// OrganizationPrincipalCallNeedsPerson refuses a call that needs a
	// person: a core tool that signs a person in or out or changes muster's
	// own configuration, or a server reached with a person's sign-in,
	// identity or grants.
	OrganizationPrincipalCallNeedsPerson = "needs-person"
	// OrganizationPrincipalCallOutsideToolset refuses a call outside the
	// toolset bound to the principal, or one muster cannot check against it.
	OrganizationPrincipalCallOutsideToolset = "outside-toolset"
	// OrganizationPrincipalCallAudienceNotAllowed refuses a server whose URL
	// the platform has not approved for its audience.
	OrganizationPrincipalCallAudienceNotAllowed = "principal-audience-not-allowed"
)

// OrganizationPrincipalCallRefusal is the refusal of a call made as an
// organization principal (CallToolInternal), before anything runs. Kind says
// which principal policy refused the call. The call fails the
// same until muster's configuration or the toolset changes. Reason is the
// text the caller gets.
type OrganizationPrincipalCallRefusal struct {
	Tool   string
	Reason string
	Kind   string
}

func (e *OrganizationPrincipalCallRefusal) Error() string {
	return e.Reason
}

// Is preserves the allowlist error for callers checking the cause of a refusal.
func (e *OrganizationPrincipalCallRefusal) Is(target error) bool {
	return e.Kind == OrganizationPrincipalCallAudienceNotAllowed && target == ErrPrincipalAudienceNotAllowed
}

// OrganizationPrincipalHandler is the organization principal: it accepts the
// principal's tokens and gives the context an organization's triggers and
// runs act in.
type OrganizationPrincipalHandler interface {
	// Authenticate recognizes a bearer as an organization principal's own
	// token, verifies it (signature by the issuer's keys, iss, aud naming the
	// client, exp) and returns ctx as the principal (ContextAs) with the
	// token's expiry. A bearer that is no Dex client's own token gets
	// ErrNotOrganizationPrincipal, a client's own token muster does not
	// accept an *OrganizationPrincipalRefusal, and a token that does not
	// verify any other error, with the principal it claims to be for the
	// audit line (never to act as).
	Authenticate(ctx context.Context, bearer string) (context.Context, OrganizationPrincipal, error)

	// PrincipalOf returns the principal of the organization whose namespace
	// is namespace, and false when no organization principal is configured
	// for it.
	PrincipalOf(namespace string) (OrganizationPrincipal, bool)

	// Namespaces returns the namespaces that have an organization
	// principal, sorted.
	Namespaces() []string

	// ActAs returns ctx as the principal of the organization whose namespace
	// is namespace, for muster's own work in that organization (a trigger's
	// poll, a run's step). A tool call made with it (CallToolInternal) runs as
	// the principal: within its namespace and its toolset, refused where a
	// person is needed, with "client:<id>" in the dispatch log.
	//
	// It holds a token the principal obtained at Dex with its client Secret
	// (client_credentials), verified like an inbound one, and obtains a new
	// one before it expires, so a run is not bounded by one token's lifetime.
	// No person's token is involved. It fails when no principal is configured
	// for namespace, its Secret is not set or not readable, or Dex refuses
	// (ErrOrganizationPrincipalUnavailable when Dex does not answer). A call
	// made with it that the principal may not make fails with an
	// *OrganizationPrincipalCallRefusal.
	ActAs(ctx context.Context, namespace string) (context.Context, error)

	// TokenFor returns the ID token of the principal of the organization
	// whose namespace is namespace, for audience: a tool server's Dex client
	// ID (spec.auth.principalAudience). muster obtains it at Dex with the
	// client Secret, client_credentials and the scope
	// "openid audience:server:client_id:<audience>", holds it to the rules of
	// a token it receives, requires its aud to name audience, and renews it as
	// ActAs's. Dex issues it with aud [audience, client], azp the client and
	// sub Dex's encoding of the client, and only when audience's client lists
	// the principal's client in trustedPeers.
	//
	// serverURL is the MCP server the token is for: TokenFor refuses, before
	// it asks Dex, an audience AudienceRefusal does not let muster send there.
	// It fails as ActAs does otherwise (ErrOrganizationPrincipalUnavailable
	// when Dex does not answer).
	TokenFor(ctx context.Context, namespace, audience, serverURL string) (string, error)

	// AudienceRefusal returns why muster may not send a principal's token
	// for audience to the MCP server at serverURL, and nil when
	// aggregator.oauth.server.principalAudiences lists serverURL for
	// audience. Whoever writes MCPServers in an organization's namespace
	// chooses an MCPServer's principalAudience and URL; the platform chooses
	// the list, so a writer cannot direct the principal's token to a URL of
	// their own. The refusal wraps ErrPrincipalAudienceNotAllowed.
	AudienceRefusal(audience, serverURL string) error
}

// ErrPrincipalAudienceNotAllowed is the class of a server whose
// spec.auth.principalAudience muster may not send to its URL
// (OrganizationPrincipalHandler.AudienceRefusal): muster obtains no token
// for it, connects to it for no one, and the server is Failed with the
// refusal.
var ErrPrincipalAudienceNotAllowed = errors.New("not in aggregator.oauth.server.principalAudiences")

// PrincipalAudienceNotAllowed is the refusal of a server whose
// principalAudience muster may not send to serverURL.
func PrincipalAudienceNotAllowed(audience, serverURL string) error {
	return fmt.Errorf("principalAudience %q may not be sent to %s: %w", audience, serverURL, ErrPrincipalAudienceNotAllowed)
}

// PrincipalAudienceRefusal returns why muster may not send an organization
// principal's token for audience to the MCP server at serverURL
// (OrganizationPrincipalHandler.AudienceRefusal). Without organization
// principals nothing is listed.
func PrincipalAudienceRefusal(audience, serverURL string) error {
	principals := GetOrganizationPrincipals()
	if principals == nil {
		return PrincipalAudienceNotAllowed(audience, serverURL)
	}
	return principals.AudienceRefusal(audience, serverURL)
}

var (
	organizationPrincipalMu      sync.RWMutex
	organizationPrincipalHandler OrganizationPrincipalHandler
)

// RegisterOrganizationPrincipals registers the organization principal
// handler; nil removes it. Without one muster accepts no organization
// principal.
func RegisterOrganizationPrincipals(h OrganizationPrincipalHandler) {
	organizationPrincipalMu.Lock()
	defer organizationPrincipalMu.Unlock()
	organizationPrincipalHandler = h
}

// GetOrganizationPrincipals returns the registered organization principal
// handler, or nil.
func GetOrganizationPrincipals() OrganizationPrincipalHandler {
	organizationPrincipalMu.RLock()
	defer organizationPrincipalMu.RUnlock()
	return organizationPrincipalHandler
}
