package mcpserver

import (
	"fmt"

	"github.com/giantswarm/muster/v5/internal/mcpserver"
)

// sharedCredentialRefusedError is a 401 to the credential muster sends to the
// server for every caller (api.MCPServer.SharedCredentialHeader). Like
// machineIdentityUnauthorizedError it does not carry the auth-required
// marker: no person's sign-in replaces that credential.
type sharedCredentialRefusedError struct {
	header  string
	authErr *mcpserver.AuthRequiredError
}

func (e *sharedCredentialRefusedError) Error() string {
	return fmt.Sprintf("the server returned 401 to the shared credential in header %s; replace the credential", e.header)
}

func (e *sharedCredentialRefusedError) Unwrap() error {
	return e.authErr.Err
}
