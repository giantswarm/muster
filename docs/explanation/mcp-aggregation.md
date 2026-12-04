# MCP Aggregation

Deep dive into how muster aggregates and unifies tools from multiple MCP servers.

## Overview

The Model Context Protocol (MCP) aggregation is one of muster's core capabilities. It provides a unified interface for AI agents to access tools from multiple MCP servers without needing to know about the underlying complexity of managing multiple connections, tool conflicts, or server lifecycles.

## The Aggregation Challenge

### Without Aggregation

AI agents typically face these challenges when working with multiple MCP servers:

```mermaid
graph TB
    Agent[AI Agent]

    Agent --> K8s[Kubernetes MCP Server]
    Agent --> Prom[Prometheus MCP Server]
    Agent --> Git[Git MCP Server]
    Agent --> AWS[AWS MCP Server]
    Agent --> Custom[Custom MCP Server]

    K8s --> K8sTools[kubectl_apply, kubectl_get, ...]
    Prom --> PromTools[query_metrics, alert_status, ...]
    Git --> GitTools[git_commit, git_push, ...]
    AWS --> AWSTools[ec2_list, s3_upload, ...]
    Custom --> CustomTools[deploy_app, check_health, ...]
```

**Problems:**
- **Connection Management**: Agent must manage multiple MCP connections
- **Tool Discovery**: Agent must query each server separately for available tools
- **Name Conflicts**: Multiple servers might provide tools with the same name
- **Lifecycle Complexity**: Agent must handle server startup, failure, and recovery
- **Authentication**: Agent must manage credentials for each server
- **Protocol Variations**: Different servers might implement MCP protocol differently

### With muster Aggregation

muster solves these problems by providing a single aggregation layer:

```mermaid
graph TB
    Agent[AI Agent]

    Agent --> MusterAgent[muster agent<br/>Meta-Tools]
    MusterAgent --> Aggregator[muster Aggregator<br/>Unified Tool Interface]

    Aggregator --> K8s[Kubernetes MCP Server]
    Aggregator --> Prom[Prometheus MCP Server]
    Aggregator --> Git[Git MCP Server]
    Aggregator --> AWS[AWS MCP Server]
    Aggregator --> Custom[Custom MCP Server]
```

**Benefits:**
- **Single Connection**: Agent connects only to muster
- **Unified Discovery**: `list_tools` or `filter_tools` reveal all available tools
- **Conflict Resolution**: Automatic tool name prefixing prevents conflicts
- **Lifecycle Management**: muster handles all server management and tools get updated automatically (without restart in eg Cursor)
- **Protocol Normalization**: Consistent MCP interface regardless of server implementation

## Aggregation Architecture

### Two-Layer Design

muster implements a sophisticated two-layer aggregation architecture:

#### Layer 1: Agent Interface (Meta-Tools)

The server exposes 13 meta-tools that AI agents use to interact with the aggregation system:

| Meta-Tool | Purpose | Example |
|-----------|---------|---------|
| `list_tools` | Discover all available tools | Show tools from all connected servers |
| `call_tool` | Execute any aggregated tool | Execute tools from any connected server |
| `describe_tool` | Get detailed tool documentation | Show parameters and usage for any tool |
| `filter_tools` | Find tools matching patterns | Find all Kubernetes-related tools |
| `get_resource` | Access aggregated resources | Get files from any connected server |
| `list_resources` | Discover available resources | Show all available files and data |
| `get_prompt` | Access aggregated prompts | Get templates from any connected server |
| `list_prompts` | Discover available prompts | Show all available prompt templates |

#### Layer 2: Aggregator Engine

The aggregator engine manages the actual tool execution and server coordination:

```go
// Simplified aggregator architecture
type Aggregator struct {
    servers    map[string]*MCPServer
    tools      map[string]*AggregatedTool
    registry   *ToolRegistry
}

type AggregatedTool struct {
    Name         string
    OriginalName string
    ServerName   string
    Description  string
    Schema       ToolSchema
}
```

### Tool Namespace Management

#### Automatic Prefixing

muster automatically resolves tool name conflicts by prefixing tools with their server name and a muster prefix (default: 'x_'):

```yaml
# Original tools from different servers
k8s:
  - name: apply
  - name: get
  - name: delete

prometheus:
  - name: query
  - name: alert

custom:
  - name: apply  # Conflict with kubernetes!
  - name: deploy

# Aggregated tools with automatic prefixing
aggregator:
  - name: x_k8s_apply          # kubernetes-server apply
  - name: x_k8s_get            # kubernetes-server get
  - name: x_k8s_delete         # kubernetes-server delete
  - name: x_prometheus_query         # prometheus-server query
  - name: x_prometheus_alert         # prometheus-server alert
  - name: x_custom_apply       # custom-server apply
  - name: x_custom_deploy      # custom-server deploy
```

## Tool Discovery and Registration

### Dynamic Tool Registration

Tools are discovered and registered dynamically as MCP servers connect:

```mermaid
sequenceDiagram
    participant A as Aggregator
    participant S as MCP Server
    participant R as Tool Registry

    A->>S: Connect to MCP Server
    S->>A: Connection Established
    A->>S: List Available Tools
    S->>A: Tool Definitions
    A->>R: Register Tools with Prefixed Names
    R->>A: Registration Complete
    A->>A: Update Aggregated Tool List
```

### Tool Metadata Aggregation

Each aggregated tool maintains rich metadata:

```go
type AggregatedTool struct {
    // Identity
    Name         string `json:"name"`
    OriginalName string `json:"originalName"`
    ServerName   string `json:"serverName"`

    // Documentation
    Description string     `json:"description"`
    Schema      ToolSchema `json:"schema"`
    Examples    []Example  `json:"examples"`

    // Runtime Information
    Available   bool      `json:"available"`
    LastSeen    time.Time `json:"lastSeen"`
    CallCount   int64     `json:"callCount"`
    ErrorCount  int64     `json:"errorCount"`

    // Server Information
    ServerVersion string            `json:"serverVersion"`
    ServerStatus  ServerStatus      `json:"serverStatus"`
    Capabilities  []string          `json:"capabilities"`
    Tags          map[string]string `json:"tags"`
}
```

## Execution Flow

### Tool Execution Through Aggregation

When an AI agent executes a tool through the aggregation layer:

```mermaid
sequenceDiagram
    participant Agent as AI Agent
    participant MA as muster agent
    participant Agg as Aggregator
    participant TS as Target Server

    Agent->>MA: call_tool("k8s_apply", args)
    MA->>Agg: Execute Tool Request
    Agg->>Agg: Resolve Tool Name
    Agg->>Agg: Validate Arguments
    Agg->>TS: Forward to kubernetes-server
    TS->>TS: Execute kubectl apply
    TS->>Agg: Return Results
    Agg->>Agg: Process Response
    Agg->>MA: Formatted Response
    MA->>Agent: Tool Execution Result
```

### Progress Notifications

A client that sends a `progressToken` in a tool call's `_meta` (on `call_tool`
or on a tool called directly) gets the `notifications/progress` of the
downstream tools the call reaches, under its own token:

- The caller's token never leaves muster. Each downstream request carries a
  token muster mints for it, unique on the downstream connection, and muster
  translates every progress notification back to the caller's token.
- A connection shared by several sessions (a server without per-session
  authentication, or a pooled per-session client) serves each caller only its
  own progress: notifications are routed by the minted token, never by
  connection.
- A notification whose token belongs to no call in flight (it arrived after
  the call returned, or the server sent a token muster never issued) is
  dropped and counted.
- A call that reaches several downstream tools (a workflow) relays all of
  their progress under one token. The protocol requires progress to increase,
  so a value that does not exceed the last one relayed is dropped and counted.
- A call without a `progressToken` sends none downstream.

The counter is `muster.downstream_progress_notifications` (see
[Observability](observability.md)).

### Protocol Revisions and Input Requests

muster speaks MCP 2026-07-28 to every downstream server that does, and falls
back per server to the revision it answers `initialize` with, 2025-11-25 at
most. A downstream server that asks the person for input mid-call does so
with an `input_required` elicitation: muster declares on each call the
elicitation capability of the client it calls for, passes the server's request
to that client with the server's key in front of each message, and carries the
client's answers back to the same tool on the retry (see
[A call a server answers with an input request](../reference/mcp-tools.md#a-call-a-server-answers-with-an-input-request)).
An elicitation in a mode the client did not declare fails the call. Only the
first bracket of a message is muster's: a server can write a second one into
its own message (`[org-a/x] [agent-manager] …`), so the person trusts the
first bracket alone to name the server that asks.
A 2025-11-25 downstream server is declared no capability and asks nothing
through muster.

A 2026-07-28 server delivers `notifications/tools/list_changed` and the other
list changes it declares on a `subscriptions/listen` stream muster holds open
to it, reopened when it drops; a 2025-11-25 server on the standalone GET
stream, as before. The periodic re-listing covers a server that sends none.

A 2026-07-28 server that declares the MCP events extension has its event
types listed with its tools. muster serves them to its clients by poll and
push under `{musterPrefix}_{serverPrefix}_{event}`, to the callers who see
the server, and relays each subscription to the server as the caller (see
[MCP events](mcp-events.md)).

### Tool Calls Across a Replica Stop

A replica that stops (a rolling update, an evicted pod) drains its tool calls
before it stops its backends:

- It answers no new call: one arriving now is answered `interrupted` at once,
  and the caller's next call reaches another replica.
- A call in flight gets 10 seconds to answer, inside the pod's termination
  grace period.
- A call still running then, typically one kept alive by progress (a wait of
  up to `progress.maxDuration`, an hour), is cancelled and answered with an
  error result naming the interruption, never the backend's own answer to the
  cancellation (a wait's `timeout` verdict): the text starts with
  `interrupted:` and `_meta` carries
  `"io.giantswarm.muster/interrupted": {"reason": "...", "retryable": true}`.

Its outcome is unknown, so the caller decides: a read-only call (a wait, a
list, a status) is called again and another replica serves it; a write tool's
effect is checked before it is repeated. muster never re-issues a call on its
own.

The chart rolls the Deployment surge first (`strategy.rollingUpdate`:
`maxSurge: 1`, `maxUnavailable: 0`): the new pod is Ready before an old one
stops, so the call made again finds a Ready replica, at one replica too.

### Error Handling and Resilience

The aggregator provides robust error handling:

```go
type ExecutionResult struct {
    Success    bool        `json:"success"`
    Result     interface{} `json:"result,omitempty"`
    Error      string      `json:"error,omitempty"`
    ServerInfo ServerInfo  `json:"serverInfo"`
    Duration   duration    `json:"duration"`
    Retries    int         `json:"retries"`
}

type ExecutionPolicy struct {
    RetryAttempts    int           `json:"retryAttempts"`
    RetryDelay       time.Duration `json:"retryDelay"`
    TimeoutDuration  time.Duration `json:"timeoutDuration"`
    FallbackServers  []string      `json:"fallbackServers"`
}
```

### Performance Optimization

#### Connection Pooling

```go
type ConnectionPool struct {
    servers     map[string]*ServerConnection
    maxIdle     int
    maxActive   int
    idleTimeout time.Duration
    healthCheck func(*ServerConnection) bool
}
```

#### Caching Strategy

```go
type ToolCache struct {
    toolDefinitions map[string]*CachedTool
    resultCache     map[string]*CachedResult
    ttl             time.Duration
    maxSize         int
}
```

## Advanced Aggregation Features

### Server Health Monitoring

The aggregator continuously monitors server health:

```yaml
# Server health configuration
health_monitoring:
  enabled: true
  check_interval: 30s
  failure_threshold: 3
  recovery_threshold: 2

  checks:
    - type: connection
      timeout: 5s
    - type: tool_list
      timeout: 10s
    - type: ping_tool
      tool_name: "_health_check"
      timeout: 5s
```

## Configuration and Management

### MCP Server Configuration

```yaml
# MCP server definition
apiVersion: muster.giantswarm.io/v1alpha1
kind: MCPServer
metadata:
  name: kubernetes-tools
spec:
  command: kubectl
  args: ["mcp-server"]
  env:
    KUBECONFIG: /etc/kubernetes/config
```

### Aggregator Configuration

```yaml
# Aggregator configuration
aggregator:
    port: 8090
    host: localhost
    transport: streamable-http
    enabled: true
```

### Debugging and Troubleshooting

```bash
# Check aggregator status
muster agent --repl

# List all servers and their tools
> list tools

# Check specific server health
> call core_mcpserver_list

# Debug tool execution
> call x_k8s_apply '{"manifest": "..."}'
```

## Best Practices

### Server Design

- **Focused Responsibility**: Each MCP server should have a clear, focused purpose
- **Consistent Naming**: Use consistent tool naming patterns within servers
- **Error Handling**: Provide clear, actionable error messages
- **JSON Output**: Make sure your MCP server responds with JSON. Not only the MCP JSON-RPC responds but also the payload should be JSON to use all the features of muster.

### Tool Naming

- **Descriptive Names**: Use clear, descriptive tool names
- **Avoid Conflicts**: Choose unique names when possible
- **Consistent Patterns**: Use consistent naming patterns (verb_noun format)
- **Namespace Awareness**: Consider how names will look with prefixes

### Performance

- **Efficient Tools**: Design tools to be fast and efficient
- **Appropriate Timeouts**: Set reasonable timeout values
- **Resource Management**: Clean up resources properly
- **Caching**: Cache expensive operations when appropriate

## Related Documentation

- [System Architecture](architecture.md) - Overall system design
- [MCP Server Management](../how-to/mcp-server-management.md) - Practical MCP server management
- [Core MCP Tools Reference](../reference/mcp-tools.md) - Complete tool documentation
- [AI Agent Integration](../getting-started/quick-start.md) - Setting up AI agents
