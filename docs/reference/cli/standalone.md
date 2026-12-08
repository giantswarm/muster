# muster standalone

Start the muster in standalone mode

## Synopsis

Standalone mode starts the muster aggregator server and the agent in a single process.
It enforces the MCP server mode for the agent and disables serve logging.

```
muster standalone [flags]
```

## Options

```
      --auth string                          Authentication mode: none (default: fail with auth_required), prompt, or auto (env: MUSTER_AUTH_MODE)
      --config-path string                   Configuration directory (default "~/.config/muster")
      --context string                       Use a specific context (env: MUSTER_CONTEXT)
      --debug[=true|false]                   Enable general debug logging
      --disable-auto-sso[=true|false]        Disable automatic authentication with remote MCP servers after muster auth
      --endpoint string                      Aggregator MCP endpoint URL (default: from config)
      --extra-ca-file string                 PEM file whose certificates are appended to the system trust pool at startup
  -h, --help[=true|false]                    help for standalone
      --json-rpc[=true|false]                Enable full JSON-RPC message logging
      --login[=true|false]                   Open the browser to sign in when authentication is required (same as --auth auto)
      --mcp-server[=true|false]              Run as MCP server (stdio transport)
      --no-color[=true|false]                Disable colored output
      --oauth-mcp-client[=true|false]        Enable OAuth MCP client/proxy for remote MCP server authentication
      --oauth-mcp-client-id string           OAuth client identifier (CIMD URL). If empty, auto-derived from public URL
      --oauth-mcp-client-public-url string   Publicly accessible URL of the muster server for OAuth callbacks
      --oauth-server[=true|false]            Enable OAuth 2.1 protection for muster server (requires config file for full setup)
      --oauth-server-base-url string         Base URL of the muster server for OAuth (e.g., https://muster.example.com)
      --pprof-bind-address string            Address the /debug/pprof/ endpoints listen on, e.g. 127.0.0.1:6060. Turns on mutex and block profiling. Empty or 0 disables profiling
      --repl[=true|false]                    Start interactive REPL mode
      --silent[=true|false]                  Attempt silent re-auth using OIDC prompt=none (requires IdP support, not supported by Dex) (default true)
      --timeout duration                     Timeout for a tool call made through the REPL or the MCP server bridge (call_tool's timeout argument overrides it for one call) (default 5m0s)
      --transport string                     Transport to use (streamable-http, sse) (default "streamable-http")
      --verbose[=true|false]                 Enable verbose logging (show keepalive messages)
```

## SEE ALSO

* [muster](README.md)	 - Aggregate MCP servers behind one authenticated endpoint
