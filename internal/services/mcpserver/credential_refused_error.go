package mcpserver

import "github.com/giantswarm/muster/v5/internal/mcpserver"

// credentialRefusedError is a 401 to the credential muster sent to the server
// for every caller (api.MCPServer.SendsOwnCredential). It carries the
// AuthRequiredError's message for the status and the failure event, but not
// its marker: there is no user to send to a login flow, so no caller that
// classifies a start result with api.IsAuthRequiredError may take the server
// for one awaiting a sign-in. The underlying transport error stays reachable
// through Unwrap.
type credentialRefusedError struct {
	authErr *mcpserver.AuthRequiredError
}

func (e *credentialRefusedError) Error() string {
	return "credential refused: " + e.authErr.Err.Error()
}

func (e *credentialRefusedError) Unwrap() error {
	return e.authErr.Err
}
