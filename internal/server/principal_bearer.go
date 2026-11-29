package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/giantswarm/mcp-oauth/providers"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/pkg/logging"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

// withOrganizationPrincipals serves a request whose bearer is an
// organization principal's own token as the principal, ahead of mcp-oauth,
// and refuses a Dex client's own token that is no principal's. Every other
// request goes to next (mcp-oauth and the authentication of people)
// unchanged. Without organization principals it is next.
//
// The principal's token is put where a session's resource bearer goes, so
// the session ends when it expires unless a later token of the principal
// arrives, and nowhere a backend gets a token from: it is never filed as a
// login, forwarded or exchanged.
func (s *OAuthHTTPServer) withOrganizationPrincipals(next http.Handler) http.Handler {
	if len(s.config.OrganizationPrincipals) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principals := api.GetOrganizationPrincipals()
		bearer := extractBearerToken(r)
		if principals == nil || bearer == "" {
			next.ServeHTTP(w, r)
			return
		}
		ctx, p, err := principals.Authenticate(r.Context(), bearer)
		if errors.Is(err, api.ErrNotOrganizationPrincipal) {
			next.ServeHTTP(w, r)
			return
		}
		audit := logging.AuditEvent{
			Action:  "organization_principal_bearer",
			Subject: p.Subject(),
			Target:  "muster",
		}
		// Keep Dex diagnostics in the audit log for server-side failures.
		refuse := func(status int, challenge, reason string) {
			audit.Outcome, audit.Error = "failure", reason
			logging.Audit(audit)
			if status == http.StatusServiceUnavailable {
				writeUnavailable(w)
				return
			}
			if challenge == "" {
				http.Error(w, http.StatusText(status), status)
				return
			}
			w.Header().Set("WWW-Authenticate", challenge)
			http.Error(w, http.StatusText(status)+": "+reason, status)
		}
		var refusal *api.OrganizationPrincipalRefusal
		switch {
		case errors.Is(err, api.ErrOrganizationPrincipalUnavailable):
			refuse(http.StatusServiceUnavailable, "", err.Error())
			return
		case errors.Is(err, api.ErrOrganizationPrincipalConfiguration):
			refuse(http.StatusInternalServerError, "", err.Error())
			return
		case errors.As(err, &refusal):
			audit.Subject = api.OrganizationPrincipalSubjectPrefix + refusal.ClientID
			refuse(http.StatusForbidden, s.insufficientScopeChallenge(refusal.Reason), refusal.Reason)
			return
		case err != nil:
			refuse(http.StatusUnauthorized, s.invalidTokenChallenge(), "the organization principal's token does not verify: "+err.Error())
			return
		}
		audit.Outcome = "success"
		audit.Details = fmt.Sprintf("organization=%s namespace=%s session=%s toolset=[%s]",
			p.Organization, p.Namespace, logging.TruncateIdentifier(p.SessionID()), strings.Join(p.Toolset, ","))
		logging.Audit(audit)

		ctx = ContextWithCallerTokens(ctx, CallerTokens{Bearer: bearer})
		s.fireOnAuthenticated(ctx)
		s.mcpHandler.ServeHTTP(w, r.WithContext(ctx))
	})
}

// isClientOwnToken reports whether a bearer mcp-oauth validated is a Dex
// client's own token (client_credentials) of muster's Dex: a machine's, which
// never passes as a person.
func (s *OAuthHTTPServer) isClientOwnToken(userInfo *providers.UserInfo) bool {
	if userInfo == nil || s.config.Dex.IssuerURL == "" {
		return false
	}
	if strings.TrimSuffix(userInfo.Issuer, "/") != strings.TrimSuffix(s.config.Dex.IssuerURL, "/") {
		return false
	}
	_, own := pkgoauth.DexClientOf(userInfo.ID)
	return own
}

// refuseClientOwnToken answers a request whose bearer is a Dex client's own
// token on an endpoint that serves people only, with 403 and the reason.
func (s *OAuthHTTPServer) refuseClientOwnToken(w http.ResponseWriter, r *http.Request, userInfo *providers.UserInfo) {
	const reason = "a Dex client's own token names no person; this endpoint serves people only"
	client, _ := pkgoauth.DexClientOf(userInfo.ID)
	logging.Audit(logging.AuditEvent{
		Action:  "client_own_token",
		Outcome: "failure",
		Subject: api.OrganizationPrincipalSubjectPrefix + client,
		Target:  r.Method + " " + r.URL.Path,
		Error:   reason,
	})
	w.Header().Set("WWW-Authenticate", s.insufficientScopeChallenge(reason))
	http.Error(w, http.StatusText(http.StatusForbidden)+": "+reason, http.StatusForbidden)
}
