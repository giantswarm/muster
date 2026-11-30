package api

// RequiresUserSignIn reports whether the configuration alone says that a
// person signs in before the server can be used: OAuth with a pinned
// authorization server, reached with a grant of the person's own rather than
// with the caller's forwarded identity (UsesSessionAuth).
//
// Like UsesSessionAuth, this must not be inferred from how the backend
// answered a connection probe. Some backends (Google's remote MCP servers
// among them) answer initialize and tools/list without a token and refuse
// only the tool calls: a token-less shared client would list every tool and
// fail every call with 401, while the server never asked anyone to sign in.
//
// A bare Type "oauth" without AuthorizationServer is not enough: muster
// learns its authorization server from the 401 and RFC 9728 metadata, so a
// backend that answers anonymously stays usable anonymously.
func (a *MCPServerAuth) RequiresUserSignIn() bool {
	return a != nil &&
		a.Type == MCPServerAuthTypeOAuth &&
		a.AuthorizationServer != nil &&
		!a.UsesSessionAuth()
}
