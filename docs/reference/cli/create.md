# muster create

Create a resource

## Synopsis

Create a resource in the muster environment.

Available resource types:
  workflow      - Create a Workflow definition
  mcpserver     - Create an MCP server definition (stdio, streamable-http, or sse)

An MCP server is created with its approval settings: --preset is required.
  --preset recommended                 Read-only tools run, the rest ask (rule Ask)
  --preset allow-all                   Everything runs (rule Allow)
  --preset ask-all                     Everything asks (rule Ask)
A server not connected yet lists no tools, so the preset writes its rule
only; set per-tool settings afterwards with core_mcpserver_set_approval
(explicit approval settings are not available on the command line).

Examples:
  muster create workflow example-workflow
  muster create mcpserver my-stdio-server --type=stdio --command=npx --args="@modelcontextprotocol/server-git" --autoStart=true --preset=allow-all
  muster create mcpserver my-http-server --type=streamable-http --url=https://api.example.com/mcp --timeout=30 --preset=recommended
  muster create mcpserver my-sse-server --type=sse --url=https://sse.example.com/mcp --timeout=60 --preset=ask-all
  muster create mcpserver kagi-search --type=streamable-http --url=https://mcp.example.com/kagi --display-name="Kagi Search" --description="Web search" --preset=recommended

Authentication (remote server types only):
  --auth-type oauth                    Enable OAuth 2.0/OIDC authentication
  --auth-issuer <url>                  Pin the authorization server issuer for servers
                                       without RFC 9728 metadata (requires --auth-type=oauth)
  --auth-scopes "<scopes>"             OAuth scopes for the pinned issuer (space-separated)
  --forward-token                      Forward the session's ID token for SSO (implies oauth)
  --forward-identity                   Also send the session's ID token in X-Muster-Id-Token,
                                       next to the pinned grant (requires --auth-issuer)
  --required-audiences <a1,a2>         Extra audiences to request for the forwarded token

  muster create mcpserver my-oauth-server --type=streamable-http --url=https://api.example.com/mcp --auth-type=oauth --preset=recommended
  muster create mcpserver my-pinned-server --type=streamable-http --url=https://api.example.com/mcp --auth-type=oauth --auth-issuer=https://auth.example.com --auth-scopes="openid profile" --preset=recommended
  muster create mcpserver my-sso-server --type=streamable-http --url=https://mcp.example.com/mcp --forward-token --required-audiences=dex-k8s-authenticator --preset=recommended
  muster create mcpserver my-two-hats-server --type=streamable-http --url=https://mcp.example.com/mcp --auth-type=oauth --auth-issuer=https://github.com/login/oauth --forward-identity --required-audiences=dex-k8s-authenticator --preset=recommended

Note: The aggregator server must be running (use 'muster serve') before using these commands.

```
muster create
```

## Options

```
      --auth string               Authentication mode: none (default: fail with auth_required), prompt, or auto (env: MUSTER_AUTH_MODE)
      --config-path string        Configuration directory (default "~/.config/muster")
      --context string            Use a specific context (env: MUSTER_CONTEXT)
      --debug[=true|false]        Enable debug logging (show MCP protocol messages)
      --endpoint string           Remote muster aggregator endpoint URL (env: MUSTER_ENDPOINT)
  -h, --help[=true|false]         help for create
      --login[=true|false]        Open the browser to sign in when authentication is required (same as --auth auto)
      --no-headers[=true|false]   Suppress header row in table output
  -o, --output string             Output format (table, wide, json, yaml) (default "table")
  -q, --quiet[=true|false]        Suppress non-essential output
```

## SEE ALSO

* [muster](README.md)	 - Aggregate MCP servers behind one authenticated endpoint
