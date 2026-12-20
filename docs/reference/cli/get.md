# muster get

Get detailed information about a resource

## Synopsis

Get detailed information about a specific resource.

Available resource types:
  service             - Get detailed status of a service (by name)
  mcpserver           - Get MCP server details and configuration (by name)
  workflow            - Get workflow definition and details (by name)
  workflow-run        - Get a workflow run with its steps (by run ID)
  tool                - Get MCP tool details including input schema (by name)
  resource            - Get MCP resource metadata or read its contents with --read
  prompt              - Get MCP prompt details including arguments (by name)

Examples:
  muster get service prometheus
  muster get workflow auth-flow
  muster get workflow-run 0b5c3c4e-8d0a-4f43-9a52-3f1d3e5b7c21
  muster get mcpserver kubernetes --output yaml
  muster get tool core_service_list
  muster get resource auth://status
  muster get resource file:///readme --server files
  muster get resource file:///readme --server files --read
  muster get prompt code_review

A resource or prompt of an aggregated server is shown with that server.
Use --server to select the server of a URI that several servers expose.
Use --read to retrieve contents. The default output is resource metadata.

Note: The aggregator server must be running (use 'muster serve') before using these commands.

```
muster get <type> <name|uri|id>
```

## Options

```
      --auth string               Authentication mode: none (default: fail with auth_required), prompt, or auto (env: MUSTER_AUTH_MODE)
      --config-path string        Configuration directory (default "~/.config/muster")
      --context string            Use a specific context (env: MUSTER_CONTEXT)
      --debug[=true|false]        Enable debug logging (show MCP protocol messages)
      --endpoint string           Remote muster aggregator endpoint URL (env: MUSTER_ENDPOINT)
  -h, --help[=true|false]         help for get
      --login[=true|false]        Open the browser to sign in when authentication is required (same as --auth auto)
      --no-headers[=true|false]   Suppress header row in table output
  -o, --output string             Output format (table, wide, json, yaml) (default "table")
  -q, --quiet[=true|false]        Suppress non-essential output
      --read[=true|false]         Read resource contents (for resource only)
      --server string             Select the server of a resource (for resource only)
```

## SEE ALSO

* [muster](README.md)	 - Aggregate MCP servers behind one authenticated endpoint
