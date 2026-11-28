package principal

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/giantswarm/mcp-oauth/providers/oidc"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/toolset"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

// Authenticate implements api.OrganizationPrincipalHandler.
//
// It reads the bearer's claims unverified first, only to tell whose token it
// is: a token of another issuer, or a person's token of muster's Dex, is
// api.ErrNotOrganizationPrincipal and goes on to the authentication of
// people. Among muster's Dex's tokens it claims
//
//   - those issued to a principal's client (azp, else the single aud): they
//     are verified, and accepted only as the client's own token (sub naming
//     the client, no act). The same client's token for a person is refused,
//     since a principal's client carries no person.
//   - a client's own token of any other client: refused, so no machine
//     passes as a person. Its signature is not checked, as nothing is
//     granted.
func (r *Registry) Authenticate(ctx context.Context, bearer string) (context.Context, api.OrganizationPrincipal, error) {
	claims, err := oidc.ParseUnverifiedClaims(bearer)
	if err != nil {
		return ctx, api.OrganizationPrincipal{}, api.ErrNotOrganizationPrincipal
	}
	if iss, _ := claims["iss"].(string); strings.TrimSuffix(iss, "/") != r.issuer {
		return ctx, api.OrganizationPrincipal{}, api.ErrNotOrganizationPrincipal
	}
	sub, _ := claims["sub"].(string)
	ownClient, own := pkgoauth.DexClientOf(sub)
	client := clientOf(claims)
	p, configured := r.byClient[client]
	if !configured {
		if !own {
			return ctx, api.OrganizationPrincipal{}, api.ErrNotOrganizationPrincipal
		}
		return ctx, api.OrganizationPrincipal{}, &api.OrganizationPrincipalRefusal{
			ClientID: ownClient,
			Reason:   fmt.Sprintf("a Dex client's own token is accepted only as an organization's principal, and client %q is none", ownClient),
		}
	}

	verified, err := r.verify(ctx, bearer, p.ClientID)
	if err != nil {
		// The principal the token claims to be, for the audit line.
		return ctx, p, fmt.Errorf("organization principal %s: %w", p.Organization, err)
	}
	if verified.Subject != pkgoauth.DexClientSubject(p.ClientID) {
		return ctx, api.OrganizationPrincipal{}, &api.OrganizationPrincipalRefusal{
			ClientID: p.ClientID,
			Reason:   fmt.Sprintf("client %q is the principal of organization %s: muster accepts only the client's own token from it, not one it obtained for a person", p.ClientID, p.Organization),
		}
	}
	if verified.Act != nil {
		return ctx, api.OrganizationPrincipal{}, &api.OrganizationPrincipalRefusal{
			ClientID: p.ClientID,
			Reason:   fmt.Sprintf("the principal of organization %s acts for nobody: its token may not name an acting party", p.Organization),
		}
	}
	return ContextAs(ctx, p), p, nil
}

// clientOf is the client a Dex ID token was issued to: azp when it names
// several audiences (cross-client), else its single audience.
func clientOf(claims map[string]any) string {
	if azp, _ := claims["azp"].(string); azp != "" {
		return azp
	}
	switch aud := claims["aud"].(type) {
	case string:
		return aud
	case []any:
		if len(aud) == 1 {
			s, _ := aud[0].(string)
			return s
		}
	}
	return ""
}

// verify checks the token's signature against muster's Dex's keys, its iss,
// exp, nbf and iat, and that its aud names the client.
func (r *Registry) verify(ctx context.Context, token, clientID string) (*oidc.IDTokenClaims, error) {
	endpoints, err := r.endpoints(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", api.ErrOrganizationPrincipalUnavailable, err)
	}
	claims, err := oidc.ValidateIDToken(ctx, token, r.jwks, endpoints.JWKSURI, r.issuer, []string{clientID})
	if errors.Is(err, oidc.ErrJWKSFetchFailed) {
		return nil, fmt.Errorf("%w: %w", api.ErrOrganizationPrincipalUnavailable, err)
	}
	return claims, err
}

// ContextAs returns ctx as the principal: its subject and session, its
// toolset bound to the request (a header can narrow it, never widen it) and
// the principal itself, which the aggregator reads to keep it within its
// namespace and to refuse it what needs a person.
func ContextAs(ctx context.Context, p api.OrganizationPrincipal) context.Context {
	ctx = api.WithSubject(ctx, p.Subject())
	ctx = api.WithSessionID(ctx, p.SessionID())
	ctx = toolset.ContextWithBound(ctx, p.Toolset)
	return api.WithOrganizationPrincipal(ctx, p)
}
