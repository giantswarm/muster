package mcpserver

import (
	"context"
	"fmt"

	"github.com/giantswarm/muster/v5/internal/mcpserver"
)

// discardAnonymousSignInProbe settles a start whose anonymous probe a
// sign-in server (api.MCPServerAuth.RequiresUserSignIn) accepted. The backend
// answering initialize and tools/list without a token proves it is reachable,
// not that it serves anyone without a sign-in: keeping the probe client would
// register the server globally, list its tools to every session and fail each
// call with 401, while no one is ever asked to sign in.
//
// The probe client is closed and the server is settled the way a 401 settles
// it: Failed when no sign-in can work (the pin's client Secret is refused or
// another MCPServer describes the issuer differently), Auth Required
// otherwise. The returned AuthRequiredError carries no AuthInfo; the pinned
// authorization server supplies the sign-in's issuer and scopes.
func (s *Service) discardAnonymousSignInProbe(ctx context.Context) error {
	s.LogInfo("MCP server accepted an anonymous connection but pins an authorization server " +
		"for a person's sign-in: discarding the token-less client, tools are served after sign-in")
	if err := s.closeClient(); err != nil {
		s.LogWarn("Error closing anonymous probe client: %v", err)
	}
	if pinErr := s.refusedPinSecret(ctx); pinErr != nil {
		return s.failStart(pinErr)
	}
	if conflictErr := s.conflictingAuthorizationServer(); conflictErr != nil {
		return s.failStart(conflictErr)
	}
	authErr := &mcpserver.AuthRequiredError{
		URL: s.definition.URL,
		Err: fmt.Errorf("server %s requires a sign-in with its pinned authorization server", s.GetName()),
	}
	s.enterAuthRequired(authErr)
	return authErr
}
