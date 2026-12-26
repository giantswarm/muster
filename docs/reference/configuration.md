# Configuration reference

Complete reference for configuring muster system settings, resources, and behavior.

## Overview

muster uses a file-based configuration system with YAML files organized in a structured directory hierarchy. Configuration is loaded from `~/.config/muster/` by default, or from a custom path specified with `--config-path`.

### Configuration Philosophy

- **Simple**: Direct YAML files that are easy to edit
- **Predictable**: Standard directory structure with clear separation
- **Flexible**: Support for both API-driven and manual file editing

## Configuration Directory Structure

```
~/.config/muster/
├── config.yaml              # Main system configuration
├── mcpservers/              # MCP server definitions
│   ├── kubernetes.yaml
│   ├── github.yaml
│   └── prometheus.yaml
├── workflows/               # Workflow definitions
│   ├── deploy-app.yaml
│   └── backup-database.yaml
└── status/                  # Written by muster: the status it records per definition
    ├── mcpservers/          # status/mcpservers/<name>.yaml for mcpservers/<name>.yaml
    └── workflows/
```

The definition files are yours: muster reads them and writes them only through
`core_mcpserver_create`/`core_mcpserver_update` and their workflow counterparts. The status it
observes for a definition (state, last error, last connection) goes to `status/`, at the
definition's own relative path, never into the definition file -- so an edit you make is
never overwritten by a status update, and a `status:` block still present in a definition
file from an older muster is ignored. `status/` is muster's; leave it out of version control.

## Main Configuration File

### Location
- **Default**: `~/.config/muster/config.yaml`
- **Custom**: Specified via `--config-path` flag

### Structure

```yaml
# ~/.config/muster/config.yaml
aggregator:
  port: 8090                    # Server port (default: 8090)
  host: "localhost"             # Bind address (default: localhost)
  transport: "streamable-http"  # MCP transport (default: streamable-http)
  enabled: true                 # Enable aggregator (default: true)

namespace: "default"            # Kubernetes namespace for CR discovery (default: default)
```

## Configuration Fields Reference

### Top-Level Configuration

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `namespace` | `string` | `"default"` | Kubernetes namespace for discovering MCPServer and Workflow CRs: muster's namespace |
| `mcpServerNamespaceSelector` | label selector | unset | In Kubernetes mode, the namespaces besides `namespace` whose MCPServer CRs muster serves, as prometheus-operator's `serviceMonitorNamespaceSelector` selects namespaces: unset, none (muster serves the [organization principals' namespaces](#organization-principals-organizationprincipals) whatever it says); `{}`, every namespace; otherwise (`matchLabels`, `matchExpressions`) the namespaces whose labels match, which muster reads (the chart then grants `get`, `list` and `watch` on `namespaces`). Set, muster watches MCPServer CRs of every namespace; a namespace whose labels change has its servers started or stopped as the selector now says, and a server that stops being served has its stored sign-ins swept. Workflow CRs, events and the broker's default Secret namespace stay in `namespace`. A server of another namespace is keyed `<namespace>/<name>`, its tools are exposed as `x_<namespace>_<toolPrefix or name>_<tool>` (as `x_<toolPrefix or name>_<tool>` in a [platform namespace](#top-level-configuration), `platformNamespaces`), and it may not set `auth.requiredAudiences`, `auth.forwardToken`, `auth.forwardIdentity`, `auth.tokenExchange`, `family`, or `auth.type: sigv4`. A server of `namespace` whose `toolPrefix` (else its name) or `family.name` is a selected namespace's name, or starts with it followed by `_`, takes every exposed name of that namespace's servers: those are not started and read `Failed` until it goes. Such a server signs in through `/oauth/ns/<namespace>/callback` with a client of its own namespace, and its sign-in is filed under its namespace and issuer and goes when the namespace's servers go; its pin's client Secret is read through a Role in its namespace with `get` on that Secret alone ([Servers outside muster's namespace](../how-to/connecting-non-rfc9728-mcp-servers.md#servers-outside-musters-namespace)). A person sees a server only when Kubernetes RBAC lets them `list` `mcpservers.muster.giantswarm.io` in its namespace, `namespace` included ([Who sees which MCP server](#who-sees-which-mcp-server)). Needs `aggregator.oauth.server` with the `dex` provider; muster refuses to start otherwise. Not with `mcpServerNamespaceSelectors`. Helm: `muster.mcpServerNamespaceSelector`. |
| `mcpServerNamespaceSelectors` | list of label selectors | `[]` | In Kubernetes mode, the namespaces besides `namespace` whose MCPServer CRs muster serves, as a list of label selectors ORed like the peers of a NetworkPolicy rule: muster serves the servers of every namespace that at least one entry selects, and not those of a namespace that no entry selects. Each entry has `matchLabels` or `matchExpressions`, and muster reads Namespace objects (the chart grants `get`, `list` and `watch` on `namespaces`). An entry with neither would select every namespace: muster refuses to start, and the chart refuses to render. An empty list selects none; the organization principals' namespaces are served whatever the list says. Everything that `mcpServerNamespaceSelector` does holds for the list too: the MCPServer CRs of every namespace watched, servers started or stopped when a namespace's labels change, sign-ins swept, keys and tool names with the namespace, no identity fields outside `namespace`, [who sees which server](#who-sees-which-mcp-server), and the need for `aggregator.oauth.server` with the `dex` provider. Set this list or `mcpServerNamespaceSelector`, not both: muster refuses to start, and the chart refuses to render, when both are set. Example: `[{matchExpressions: [{key: agent-platform.giantswarm.io/organization, operator: Exists}]}, {matchLabels: {kubernetes.io/metadata.name: public-agents}}]`. Helm: `muster.mcpServerNamespaceSelectors`. |
| `platformNamespaces` | list of namespace names | `[]` | In Kubernetes mode, the namespaces whose servers muster exposes without the namespace, as those of `namespace`: the server `slack` of `public-agents` exposes its tool `slack_send_message` as `x_slack_send_message`, not `x_public-agents_slack_slack_send_message`. Its key keeps the namespace (`public-agents/slack`). See [Server names in commands](#server-names-in-commands) for bare-name lookup. The namespace also drops out of exposed event type names (the server's events get the names they had in `namespace`; a Workflow subscription to the name with the namespace reads `Unobserved`, "unknown event", until it is renamed): a namespace selector or an organization principal still decides whether muster serves the namespace, and its servers still get no identity from muster and sign in through `/oauth/ns/<namespace>/callback`. A server of a platform namespace whose `toolPrefix` (else its name) equals the `toolPrefix`, name or `family.name` of a server of `namespace`, or one of the two is the other followed by `_` and more, would share exposed names with it: the server of `namespace` keeps them, and the other is not started and reads `Failed` until that one goes (the overlap window of a move from `namespace`). Between two platform namespaces, the one first by name keeps them. An organization's servers keep their names against a server of a platform namespace whose prefix is the organization's namespace or starts with it followed by `_`: that server reads `Failed`, so a writer of a platform namespace can refuse only its own server. The `Failed` reason names the key and the namespace of the server that keeps the names. muster also reconciles these servers when a namespace's labels move it in or out of the selection. Names, not a label selector: a label change must not rename tools. muster refuses to start when an entry is `namespace`, an [organization principal's](#organization-principals-organizationprincipals) namespace (an organization's servers keep the namespace in their names, which tells two organizations' connectors apart), named twice, or not a namespace name. Helm: `muster.platformNamespaces`. |
| `mcpServerSelector` | label selector | unset | In Kubernetes mode, the MCPServer CRs muster serves, in `namespace` and in the selected namespaces, by their labels: unset, every one (prometheus-operator's `serviceMonitorSelector` selects none when unset; muster keeps serving every server). A server whose labels stop matching is stopped as if deleted. Helm: `muster.mcpServerSelector`. |
| `coreTools` | `CoreToolsConfig` | `{}` | muster's own `core_*` tools, by category. `mcpserver.readOnly: true` hides the `core_mcpserver_*` tools that write (`create`, `update`, `connect`, `set_approval`, `delete`, and any later tool whose annotations do not say `readOnlyHint`) from every listing, and answers a call of one by name with `core_<tool> is turned off on this installation.` followed by `mcpserver.message`, before any approval is asked: on this installation MCPServer objects are written by something else, which the message names. `core_service_start`, `_stop` and `_restart` on an MCPServer write its object too (`spec.suspended`, `spec.restartRequestedAt`): they refuse with `mcpserver.message` as well, while their answers that write nothing (already running, already suspended) and every other service stay. `_list`, `_get`, `_validate`, `_detect` and `core_service_list` and `_status` stay. Kubernetes mode only. muster refuses to start with `readOnly` outside Kubernetes mode, with `readOnly` and no `message`, or with a `message` and no `readOnly`. Helm: `muster.coreTools`, where `readOnly` also drops `create` on Secrets from the `mcpserver-editor` Role. |
| `kubernetes` | `bool` | `false` | Enable Kubernetes CRD mode. When `true`, uses Kubernetes CRDs for resource storage and requires the apiserver: if the Kubernetes client cannot be created at startup (apiserver unreachable, muster CRDs not installed), `muster serve` retries for about half a minute and then exits with an error instead of falling back to the filesystem, so the kubelet restarts it. When `false`, uses filesystem YAML files. The Helm chart sets this to `true` by default. |
| `aggregator` | `AggregatorConfig` | see below | Aggregator service configuration |
| `auth` | `AuthConfig` | see below | Authentication settings for CLI |
| `toolsetPresets` | `map[string]Preset` | `{}` | Toolset presets an agent's `X-muster-Toolset` header can name as `preset:<name>`; `read-only`, `none` and `full` are built in and cannot be redefined. See [Toolsets](toolsets.md). |
| `secretBinding` | `SecretBindingConfig` | `{}` | The admission policy muster requires before it reads a Secret for an MCPServer, and the Secrets it never reads for one. See [Protected Secrets](#protected-secrets). |
| `approval` | `ApprovalConfig` | `{}` | The round trip of calls that ask ([Tool approval](../how-to/mcp-server-management.md#when-a-call-asks)): `ttl` (pending approval lifetime, default `5m`, max `30m`), `lastObservedMaxAge` (how old a server's last observed settings may be to decide a call during an API server outage, default `30m`, max `1h`; older: refused as `approval settings unavailable`), `installation` (name shown on the approval page) and `trustedClients` (OAuth client ids trusted with a person's approvals: [deciding inline](../how-to/mcp-server-management.md#deciding-inline-from-a-trusted-client) and [sign-in handoff](../how-to/mcp-server-management.md#sign-in-handoff-from-a-trusted-client); default none, list only the portal's own client). `handoffClients` is the earlier name, still read. muster refuses to start on an invalid duration. Read once at start, outside `aggregator`. Helm: `muster.approval`. |
| `governance` | `GovernanceConfig` | unset | `mode` (`trusted` or `governed`), `governedServers` (`server` key, optional `role`, `safe` tool names agents call unasked) and `roleFloors` (role to tool names added to the built-in floors) of [governance](../how-to/mcp-server-management.md#governance-and-floors). Invalid roles, duplicate servers, floors on a safe list and the removed `servers` shape fail startup. Read once at start, outside `aggregator`. Unset or another `mode`: the governed default. Helm: `muster.governance`. |
| `postgres` | `DatabaseConfig` | no database | muster's Postgres database, which keeps every Workflow run. See [Workflow runs](#workflow-runs). |
| `workflowRuns` | `WorkflowRunsConfig` | `retention: 720h` | How muster keeps Workflow runs. See [Workflow runs](#workflow-runs). |
| `outbound` | `OutboundConfig` | `{}` | The guarded transport of the destinations organizations choose (servers outside `namespace`, their authorization servers, and every server's icon): internal addresses refused after name resolution, https only. `privateHosts` lists the hostnames that may resolve to RFC 1918 or RFC 4193 addresses and be reached over plain http (exact hostnames, or IP addresses written as the servers' URLs write them; no port, no wildcard; loopback and link-local stay refused). A plain hostname holds for the servers of every guarded namespace; an entry `{host, namespaces}` holds for the servers of the listed namespaces only, so an in-cluster host listed for one namespace's connectors is not reachable by every organization's connectors. The host of each `aggregator.oauth.server.principalAudiences` URL that is plain `http` to a Service's cluster DNS name is a private host of the organization principals' namespaces too, without an entry here. muster chooses the guarded transport by the server's namespace, for its endpoint and every OAuth and metadata call that follows from it; a namespace no entry names gets the plain hosts, and icons get the plain hosts only. An entry with an empty `namespaces` list, a namespace that is not a DNS label, or a host that is not exact stops muster at start. `interceptingProxyCAFile` is the PEM CA of a TLS-intercepting proxy, an explicit opt-in: such a proxy sees every credential sent through it. The proxy itself comes from `HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY`. Read once at start; a CA file that cannot be read stops muster. See [Outbound calls](../operations/outbound.md). Helm: `muster.outbound`. |

### Server names in commands

A server outside muster's namespace has a full key such as `public-agents/slack`.
The `server` argument of `core_auth_login`, `core_auth_logout`, `core_auth_status`,
`describe_resource` and `get_resource` accepts this key or a bare name such as
`slack`. The same lookup applies to `--server` on `muster auth login|logout|status`,
`muster get resource` and `muster list tool|resource|prompt`. The resource
command returns metadata for either selector spelling. Add `--read` to
retrieve contents and report the full server key. Binary contents are returned
in base64 with their MIME type when available.

A server in muster's namespace takes precedence. If the caller's visibility
or toolset hides it, the command returns the usual missing-server response.
Use a full key to select a same-name platform connector. When there is no
local server with that name, a bare name can select a server in
`platformNamespaces` that the caller can see and the toolset admits. If
several such servers share the name, the command asks for one of their full keys. A server in an
organization's namespace always needs its full key. In `muster list tool`,
`core` and `workflow` include muster's own tools by kind, even when a
visible connector has the same name. A full key selects only that connector.

Stored references, including `server:` selectors in toolsets and approval
settings, Workflow and event subscription arguments, and sign-ins, use exact
server keys.

### Protected Secrets

muster never reads for an MCPServer (`headersFrom`, `auth.tokenExchange` and `auth.authorizationServer` `clientCredentialsSecretRef`) a Secret listed here, whoever writes the MCPServer. Which Secrets an MCPServer may name at all is the chart's admission policy: those its writer may `get` ([CRD reference](crds.md#secret-references)).

```yaml
secretBinding:
  admissionPolicyBinding: muster-mcpserver-secret-references
  protectedSecrets: [muster-oauth]
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `protectedSecrets` | `[]string` | `[]` | Secrets of `namespace` no MCPServer may read. The chart lists every Secret it mounts, the ingress TLS Secrets and the organization principals' client Secrets, which muster protects whether listed or not ([Organization principals](#organization-principals-organizationprincipals)). muster also refuses Secrets of the Helm release, TLS, ServiceAccount token, bootstrap token and image pull types. Secrets named here in `aggregator.providerApps` or `tokenExchangeBroker` are not protected: an MCPServer may share one. Helm: `muster.secretBinding.protectedSecrets` (added to the chart's list). |
| `admissionPolicyBinding` | `string` | `""` | The ValidatingAdmissionPolicyBinding of the policy on MCPServer Secret references. In Kubernetes mode muster reads no Secret for an MCPServer unless this binding denies for every MCPServer and its policy exists and fails closed; empty, it reads none. The chart sets it while `mcpServerSecretReferences.enabled`. |

A change takes effect when muster restarts: credentials already pinned stay for the process's lifetime.

### Who sees which MCP server

When muster serves MCPServers outside `namespace` (with `mcpServerNamespaceSelector`,
`mcpServerNamespaceSelectors` or [`organizationPrincipals`](#organization-principals-organizationprincipals)),
muster lists the MCPServer objects as the caller, with the session's own Dex ID token, once per namespace that holds
servers, and keeps the answer for a few seconds per token. The caller sees the
servers of every namespace where the Kubernetes API lets them `list`
`mcpservers.muster.giantswarm.io`: their organizations' namespaces, and
`namespace` through the binding the installation gives every signed-in person
(agent-platform's `agent-platform:mcpserver-viewer`). muster's ServiceAccount
gets no new right.

- A server the caller may not see is absent: from the tool, resource and prompt
  listings, the servers that wait for a sign-in, `auth://status` and
  `core_auth_status`, `core_mcpserver_list` and `_get`, `core_service_list` and
  `_status`, a family's members and `core_events`. A call to its tools,
  `core_service_start`, `_stop`, `_restart` and `core_auth_login` for it answer
  as for a server that does not exist.
- muster never connects a session to such a server: the SSO fan-out, the
  on-demand connect of a tool call and the adoption of a person's grant skip it,
  so no token is forwarded to it or exchanged for it.
- A session without an ID token, or whose token the API server does not accept,
  sees no server at all, not even those of `namespace`, and its calls say to sign
  in again. muster's login asks for `writesAsCaller.kubernetesAudience`, so a new
  login carries the audience the API server needs. Where no server in
  `namespace` asked for that audience before, every session signs in to muster
  again once.
- Using a server still needs the server's own authorization: a sign-in, or SSO
  for a server in `namespace`.
- A server outside `namespace` that the caller sees but whose sign-in cannot
  start yet (muster may not read its pin's client Secret, or has not connected
  to it) is answered by `core_auth_login` with "the server's sign-in is not
  ready" and the reason, not as a missing server. muster reads such a Secret
  only through a Role in the server's namespace that gives its ServiceAccount
  `get` on that Secret alone ([Its client Secret](../how-to/connecting-non-rfc9728-mcp-servers.md#servers-outside-musters-namespace)).
- The sign-ins of such a server go with its namespace's servers: a server that
  appears later in a namespace of the same name starts with none of the old
  namespace's tokens, grants, client registrations or flows.

### Workflow runs

Every run of a Workflow is kept in muster's run store ([Workflow runs](../explanation/components/workflows.md#workflow-runs)):
in Postgres when `postgres` names a database, else in memory. With Postgres, runs survive a
restart and move between replicas; in memory, one replica keeps its own runs and loses them when
it restarts.

```yaml
postgres:
  dsnFile: /etc/muster/secrets/postgres-dsn
  migrateDsnFile: /etc/muster/secrets/postgres-migrate-dsn
workflowRuns:
  retention: 720h
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `postgres.dsn` | `string` | `""` | The DSN of muster's runtime role, which reads and writes runs. Prefer `dsnFile`. Without `dsn` and `dsnFile`, `MUSTER_POSTGRES_DSN`. |
| `postgres.dsnFile` | `string` | `""` | A file holding that DSN, such as a mounted Secret key; read at start. A missing or empty file stops the start. Helm: `muster.postgres.existingSecret` and `secretKey`. |
| `postgres.migrateDsn` | `string` | `""` | The DSN of the role that owns the schema: it applies the migrations at start and creates and drops the monthly partitions of the runs' steps and events; the runtime role then creates nothing and is granted what it does. Without it, the runtime role does both. Without `migrateDsn` and `migrateDsnFile`, `MUSTER_POSTGRES_MIGRATE_DSN`. Needs a runtime DSN. |
| `postgres.migrateDsnFile` | `string` | `""` | A file holding that DSN. A file that does not exist means no migrate DSN (the chart mounts the Secret key optionally); an empty one stops the start. Helm: `muster.postgres.migrateSecretKey`. |
| `workflowRuns.retention` | duration | `720h` | How long ended runs and their history are kept. Open runs are never deleted. Helm: `muster.workflowRuns.retention`. |

A configured database is never replaced by memory: muster retries its first connection (1 s
doubling to 30 s) and fails its start after eight attempts. A database whose run store schema is
newer than this build stops muster at once.

### Toolset Presets

Presets are named selections of the tool catalogue that a request's `X-muster-Toolset` header
(or the `filter_tools` `toolset` argument) references as `preset:<name>`. They are evaluated
against the live catalogue on every request. Each rule sets exactly one of `tool`, `pattern`,
`server`, `workflow`, `readOnly: true`, `preset` (composition, include only) or `label`
(presets only; see [Toolsets](toolsets.md)).

```yaml
toolsetPresets:
  infrastructure:
    description: Every infrastructure server, without deletes
    icon: "data:image/svg+xml;base64,PHN2Zy..."  # optional
    include:
      - server: mcp-kubernetes
      - server: mcp-prometheus
    exclude:
      - pattern: "*_delete"
```

`icon` is optional: a `data:` URI (`image/svg+xml`, `png`, `jpeg` or `webp`), at most 65536
characters. SVGs are sanitised.

`read-only`, `none` and `full` are built in; configuration that redefines one, sets a rule with
no key or more than one, uses an invalid `pattern` or `icon`, composes an unknown preset or
cycles fails `muster serve` at startup with the preset named. The Helm chart exposes this block as
`muster.toolsetPresets`.

### Aggregator Configuration

The aggregator manages the unified MCP interface and tool aggregation.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `port` | `int` | `8090` | Port for the aggregator HTTP/WebSocket server |
| `host` | `string` | `"localhost"` | Host address to bind the server to |
| `transport` | `string` | `"streamable-http"` | MCP transport protocol |
| `serverReadyWait` | `string` | `"3s"` | How long a request waits for the session's MCP servers to be ready (connected, the person's grant adopted, the tool list fresh) before it answers with what is ready, as a Go duration. It bounds the listings (`list_tools`, `filter_tools`, `describe_tool`, resources, prompts, `call_tool` with a toolset, a workflow's availability check) and a call's tool resolution. A server the session's capability store already holds is listed from it without a wait, and the session's start holds its listings for one wait in all. What is still running past it finishes in the background. `"0"` waits without a bound. Helm: `muster.aggregator.serverReadyWait`. |
| `enabled` | `bool` | `true` | Whether to enable the aggregator service |

A session's tool catalogue is served from a cache for at most `MUSTER_SESSION_CATALOGUE_TTL` (environment, a Go duration, default `30s`). Every input of the catalogue (the person, their sign-ins, the servers they see and their tool lists) is part of the cache key, so a change misses the cache at once; the duration bounds only a catalogue nothing changed. Helm: `muster.aggregator.sessionCatalogueTTL`.

#### Transport Options

| Transport | Description | Use Case |
|-----------|-------------|----------|
| `streamable-http` | HTTP with streaming support | **Recommended** - Most compatible |
| `sse` | Server-Sent Events | Real-time updates |
| `stdio` | Standard I/O | Command-line clients |

#### Admin Listener

`aggregator.admin` starts a small web UI for sessions on a separate listener. It is bound
to the loopback address by default and reached with `kubectl port-forward` or from the
host. See [HTTP endpoints](api.md#admin-listener) for the pages it serves and how a client
authenticates.

```yaml
aggregator:
  admin:
    enabled: true                            # default: false
    port: 9999                               # default: 9999
    bindAddress: 127.0.0.1                   # default: 127.0.0.1
    tokenFile: /etc/muster/admin/token       # required when enabled
    allowedHosts: [muster-admin.example.com] # default: none besides the loopback names
```

- `tokenFile` is the path of a file that holds the shared admin token, for example a key
  of a mounted Kubernetes Secret. Every request to the listener carries this token,
  also on the loopback address. Muster reads the file at start and refuses to start when
  the admin listener is enabled and `tokenFile` is unset, missing or empty. Whitespace
  around the token is ignored. To change the token, restart muster.
- `allowedHosts` lists the host names that a request may name in its `Host` header besides
  `localhost`, `127.0.0.1` and `::1` (any port). The listener refuses other hosts, so a web
  page cannot reach it through DNS rebinding. Add a name only when the listener is
  reached under it, for example through a Service.

#### Credential Provider for Substrate's Egress Gateway

`aggregator.credentialProvider` makes muster a credential provider of Substrate's egress
gateway: a sandbox's git and gh requests to a provider's hosts are sent with the access
token of the person who started the Session, without the token ever reaching the sandbox.
The data path stays the gateway's; muster only answers whose token, and only to the gateway.

- **Session bindings.** The component that starts a Session (agent-manager) calls muster as
  the person (their bearer, validated as on the aggregator port) on the session bindings
  API's own plain-HTTP listener, `credentialProvider.sessionBindings.listenAddress` (default
  `:8091`; `-` for none), so a network policy can admit agent-manager alone (chart
  `muster.credentialProvider.sessionBindings.{port, allowedFrom}`).
  `credentialProvider.sessionBindings.onMainPort` (default `true`, deprecated) also serves it
  on the aggregator port; turn it off once agent-manager uses the new port.
  `PUT /session-bindings` with `{"actor": "spiffe://substrate-actor.local/actor/<atespace>/<actor>",
  "session": "<namespace>/<name>", "providers": ["github"], "toolset": ["preset:read-only"]}`
  binds the Session's sandbox actor to the caller (`204`; `403` when the actor is bound to
  another person; `400` for a provider that is not releasable or a toolset that is not one).
  `providers` is optional: a binding without it allows every provider, and the egress policy
  the actor runs under, which decides which providers the gateway asks muster for, is the
  only gate; a binding that lists providers allows only those, and an empty list is refused
  (`400`). `toolset` is optional, see
  [the toolset bound to a Session](toolsets.md#the-toolset-bound-to-a-session).
  `DELETE /session-bindings?actor=<id>` removes the caller's
  binding (`204`, also when there is none; `403` for another person's). A binding lives for
  `bindingTTL` after its last bind or answered fetch, in Valkey when muster runs on Valkey.
- **FetchSecret.** On its own gRPC port, muster serves `CredentialProvider.FetchSecret` over
  mutual TLS and answers only a client certificate that chains to `clientCAFile` and names
  `gatewayIdentity`. A URI names the provider and its use, optionally after a namespace:
  `ate-secret://<authority>/[<namespace>/]<provider>/<git|api>`. kagent compiles an
  EgressPolicy's `credentialProvider` with the policy's namespace first; muster answers it
  only for an actor of that namespace (the atespace of its SPIFFE id), since only Agents of
  the policy's own namespace reference it. For `ate-secret://<authority>/<provider>/git` it answers
  `base64("<user>:<token>")` (the gateway's rule adds `Basic `), `<user>` the provider's
  `gitUsers` entry or `x-access-token`, GitHub's; a GitLab instance sets `oauth2`, for
  `.../<provider>/api` the token itself (the rule adds `Bearer `), when the actor is bound,
  its binding lists no providers or this one, the provider is listed in `releasable`, and the person holds the grant.
  Anything else is refused (`PERMISSION_DENIED`, or `NOT_FOUND` without a grant). For a
  provider App, the `NOT_FOUND` reason, which the gateway shows the actor, names the call that
  starts the person's sign-in: `core_auth_login` with `app "<provider>"`. Only the
  access token leaves muster, never the refresh token. Every answer and refusal is logged
  (`credential_released`, `credential_refused`: person, Session, actor, provider, use).
- **Freshness.** muster refreshes a subject-scoped grant 15 minutes before it expires, so a
  token the gateway caches (five minutes per actor and URI) is never used past its expiry.
  A disconnected grant or a removed binding is refused at the gateway's next fetch.
- **Actor bearer.** With `actorBearer.enabled`, a bound Session's sandbox calls muster itself
  as its person, with no credential in the sandbox: the gateway's rule for the muster host
  injects the actor's JWT (`actor_jwt`, audience `actorBearer.audience`), and muster serves an
  MCP request (`/mcp`, `/sse`, `/message`) whose bearer names `actorBearer.issuer` as the
  person the actor is bound to. The JWT must be signed by a key of the issuer's key set
  (`jwksUrl`, default `<issuer>/openid/v1/jwks`), unexpired, for that audience, with the
  subject `actor/<atespace>/<actor>`; a binding that lists providers must list the reserved
  provider `muster`, which a bind accepts only with the actor bearer on and `FetchSecret` never
  releases. A bad token is `401`, an unbound actor or a binding that lists providers but not
  `muster` is `403`, a binding store
  outage is `503`. Every accepted or refused request is an audit event
  (`[AUDIT] action=actor_bearer outcome=success|failure`) naming the person's truncated subject,
  the actor, the bound Session and its bound toolset, and, on a refusal, the reason. All requests of one actor are
  one muster session, and every accepted request restarts the binding's TTL. The actor JWT is
  never forwarded downstream. Servers that forward (`forwardToken`, `forwardIdentity`) or
  exchange (`tokenExchange`) the person's ID token get the login ID token of the session the
  binding pins instead. The bind request's bearer is the ID token muster forwarded to the
  component that started the Session, and it names the session that filed it: the person's
  muster login (a login family, whose token muster obtained at its own sign-in), or the
  session a client forwarded its own token in (`trustedAudiences`, `trustedIssuers`). No other
  token of the person ever serves the actor: not another login, not a token another client or
  another issuer forwarded. A login family's expired token is renewed by refreshing that family
  at muster's identity provider (never a revoked one), at most once every 30 seconds per family. A forwarded session's token is the
  latest one that client sent, it serves only when it carries the `iss` and `sub` of the token
  that bound the actor, and muster cannot renew it. It is read on every request, so a
  sign-out or revocation of the pinned session takes its token out at once and the actor gets
  the sign-in answer. A binding that pins no session (one stored before muster recorded it)
  serves no token until the Session is bound again, and so does a bind whose bearer is a
  forwarded token muster never filed. Every accepted request's audit line names
  the kind of login it carries (`login=family|forwarded|none`). Pinning a forwarded session
  hands the actor a token muster did not obtain itself; it stays until the component that
  starts Sessions signs in to muster as its own OAuth client.

- **Local runners.** A person's own runner on their machine runs a Session's sandbox there and
  plays the egress gateway's part for it: it adds the person's token to the sandbox's git and
  gh requests, and the sandbox never sees it. `credentialProvider.localRunners.clients` names
  the Dex clients such runners sign in through. On the aggregator's port, `POST
  /local-runner/credentials` with `{"session": "<runner's name for the Session>", "provider":
  "github", "use": "git"}` answers the caller's current access token of a releasable provider,
  `{"provider", "use", "username", "token", "expiresAt"}` (`username` the provider's `gitUsers`
  entry or `x-access-token`, for `git` only), when the bearer is an ID token of muster's Dex
  issued to one of those clients (its `azp`, for a trusted audience in `oauth.server.trustedAudiences`)
  and the person holds the grant. A muster login, another client's ID token, another
  issuer's token or one naming an acting party is refused (`403`), and a missing grant is
  `404`, naming its sign-in as `FetchSecret` does. The runner asks again at least every five
  minutes, as the gateway does, so a disconnected grant stops reaching it. Only the access token
  leaves muster, never the refresh token. Every answer and refusal is logged
  (`credential_released`, `credential_refused`, with `runner`: the client) and the answer is
  `Cache-Control: no-store`. The runner holds the person's sign-in, so whoever holds that
  sign-in gets the person's tokens of every releasable provider: give the client a sign-in that
  stays on the person's machine, and an audience no other service receives. Off unless a client
  is named; needs the Dex sign-in (`oauth.server.provider: dex`).

```yaml
aggregator:
  credentialProvider:
    enabled: true                    # default: false; needs oauth.server
    listenAddress: ":50051"          # default
    serverCredBundle: /run/servicedns.podcert.ate.dev/credential-bundle.pem
    clientCAFile: /run/podidentity.podcert.ate.dev/trust-bundle.pem
    gatewayIdentity: spiffe://cluster.local/ns/substrate/sa/substrate-atenet-egress
    authority: muster.giantswarm.io  # default
    bindingTTL: 336h                 # default: 14 days, the Session idle TTL
    releasable:                      # provider instance -> grant issuer (grantScope: subject)
      github: https://github.com/apps/my-workspaces-app
      gitlab: https://gitlab.example.com
    gitUsers:                        # releasable instance -> git user name (default: x-access-token)
      gitlab: oauth2                 # GitLab accepts an OAuth token over git only as oauth2
    localRunners:
      clients: [beekeeper-runner]    # Dex clients of people's local runners (azp); none: off
    actorBearer:
      enabled: true                  # default: false
      issuer: https://idp.substrate.svc   # ate-api's --actor-jwt-issuer
      audience: https://muster.example.com
      caFile: /run/servicedns.podcert.ate.dev/trust-bundle.pem
      allowPrivateIPJWKSHosts: [idp.substrate.svc]
```

The Helm chart renders this from `muster.credentialProvider` and mounts Substrate's pod
certificates; register muster with Substrate as
`credentialProvider.additionalProviders: [{uriAuthority: muster.giantswarm.io, host: <muster service>.<namespace>.svc:50051}]`.

#### Provider Apps

`aggregator.providerApps` lists the OAuth App of each provider instance a person grants once
in muster, apart from any MCPServer: a GitHub App, a GitLab OAuth application, one per
instance. GitHub and GitLab, or github.com and a GitHub Enterprise Server, can be granted
side by side at one installation.

- **Granting.** `core_auth_login app=<name>` answers the App's sign-in link, or that muster
  already holds the person's grant. A client declaring `elicitation.url` is asked to open the
  link instead (a URL elicitation, as for a server's sign-in), and the elicitation completes
  when the App's OAuth callback runs. The grant belongs to the person (`grantScope: subject`):
  one sign-in serves every session and every server that receives it. `core_auth_logout
  app=<name>` revokes the grant at the App's revocation endpoint and drops it; no other grant
  is touched.
- **Attaching.** An MCPServer in muster's namespace that connects as the person
  (`forwardToken: true` or `forwardIdentity: true`) names the Apps whose grants it receives in
  `spec.auth.providerApps`. On every request muster sends the access token of each named App
  the person granted in the header `X-Muster-Grant-<app>`; an App the person has not granted
  sends no header.
- **Asking.** A tool result whose `structuredContent` is `{"status": "grant_required",
  "apps": ["gitlab"]}` is answered `auth_required` with each named App's sign-in link
  (`structuredContent.apps[].authUrl`). Every other result is returned unchanged.
- **Reaching a server for an organization's principal (`serverURLs`).** A server for an
  organization's principal (`spec.auth.principalAudience`, in the organization's namespace)
  that names the App in `spec.auth.grantApp` is reached by the people who see it too, each on
  a connection of their own with their own grant: `Authorization: Bearer <access token>` on
  every request, the handshake included, refreshed by muster when it is due. No Dex token of
  the person goes to it, and the principal's connection and token are not shared. A person
  who has not granted the App is answered `auth_required` with the App's sign-in
  (`core_auth_login app=<name>`, a URL elicitation where the client declares one); once they
  have granted it, the server connects on their next call or listing, without a restart.
  muster sends the grant only to a URL listed in the App's `serverURLs`, written and compared
  as the URLs of `principalAudiences` are ([Organization principals](#organization-principals-organizationprincipals));
  the server's URL must be listed for its audience there too. A server naming an App that is
  not configured, or at a URL the App does not list, is `Failed` with the reason
  `GrantAppNotAllowed` (`grantApp "my-workspaces-app" may not be sent to <url>: not in
  aggregator.providerApps[].serverURLs`), muster reads no grant for it, and a person's call
  to it fails with the same message. muster stops on HTTP redirects. The Helm chart's
  installation rules refuse such a server when it is written.
- **Releasing.** Every App is releasable to the egress gateway under its name, with its
  `gitUser`, next to any `credentialProvider.releasable` entry (one that names the App
  differently fails the start). Each App's issuer is pinned from muster's start, so a grant is
  released whether or not any MCPServer has answered.
- **Existing grants.** Grants are filed under the App's `issuer`, as an MCPServer pinned with
  `grantScope: subject` files them. An App that names the issuer of such a registration finds
  the grants people already hold; its pin wins over the MCPServer's.

```yaml
aggregator:
  providerApps:
    - name: github                   # lower-case letters, digits, dashes
      issuer: https://github.com/apps/my-workspaces-app
      authorizationEndpoint: https://github.com/login/oauth/authorize
      tokenEndpoint: https://github.com/login/oauth/access_token
      expectedIssuer: https://github.com/login/oauth
      clientCredentialsSecretRef:
        name: github-workspaces-app  # namespace defaults to muster's
      serverURLs:                    # servers naming this App in spec.auth.grantApp
        - https://beekeeper.example.com/mcp
    - name: gitlab
      issuer: https://gitlab.example.com   # discovered
      revocationEndpoint: https://gitlab.example.com/oauth/revoke
      clientCredentialsSecretRef:
        name: gitlab-workspaces-app
      scopes: api read_user
      gitUser: oauth2
    - name: chatgpt
      flow: chatgptDeviceCode        # OpenAI's device-code sign-in
```

The Helm chart renders this from `muster.providerApps`; it needs `muster.oauth.mcpClient`.

##### A person's ChatGPT subscription (`flow: chatgptDeviceCode`)

An App with `flow: chatgptDeviceCode` connects a person's ChatGPT subscription with
OpenAI's device-code sign-in, the one `codex login --device-auth` runs. A server cannot take
codex's browser sign-in, which redirects to a listener on the person's machine.

- **Defaults.** `issuer: https://auth.openai.com`, the Codex CLI's public client
  (`clientID: app_EMoamEEZ73f0CkXaXp7hrann`, no secret), the endpoints
  `<issuer>/oauth/authorize` and `<issuer>/oauth/token`, and the scope codex signs in with.
  A `clientCredentialsSecretRef` is refused: the client is public.
- **Connecting.** `core_auth_login app=chatgpt` asks OpenAI for a one-time code and answers
  it with OpenAI's device page (`structuredContent`: `status: pending`, `userCode`,
  `verificationUrl`, `expiresAt`). muster polls OpenAI at the interval OpenAI names, redeems
  the authorization code it is handed with its PKCE verifier, and files the tokens as the
  person's grant. A code not entered within 15 minutes is given up. While a code is
  outstanding, `core_auth_login` answers the same code.
- **Status.** `auth://status` and `core_auth_status` report the App `pending` with the code,
  the page and the code's expiry while one is outstanding, `connected` once the grant is
  filed, and `auth_required` otherwise, with `last_failure` saying why the last sign-in ended
  without a grant (the code expired; device-code sign-in is not enabled for the account,
  which OpenAI answers with 404 and the person enables in ChatGPT under Settings → Security,
  or their workspace admin in the workspace permissions). Reading the status never starts a
  sign-in. With `oauth.server.storage.type: valkey` the outstanding code, its poll lease
  and the last failure are in the shared store (the code encrypted with the store's key):
  every replica answers the same code, one replica polls it under a lease it renews every
  10 seconds, and when that replica stops, the next one asked about the code
  (`core_auth_login` or the status) polls it once the lease has lapsed, within 30 seconds. The grant is in the shared token store,
  where every replica finds it.
- **Refreshing and releasing.** The grant is refreshed with the same client under the
  cross-replica refresh lock: OpenAI rotates the refresh token on every use, so muster must
  be the login's only refresher. The access token's lifetime is read from its `exp`, since
  OpenAI's answer carries no `expires_in`. The credential provider releases the access token
  as `ate-secret://<authority>/[<namespace>/]chatgpt/api`; the refresh token never leaves muster. The
  ChatGPT account id is in the grant's ID token (`https://api.openai.com/auth` →
  `chatgpt_account_id`).
- **Disconnecting.** `core_auth_logout app=chatgpt` ends an outstanding code, on every
  replica, and drops the grant; OpenAI publishes no revocation endpoint for this client.
- **Encryption.** The chart refuses the App without `muster.oauth.server.encryptionKey`: a
  person's ChatGPT login is stored only encrypted.

### Auth Configuration

#### Session Duration

The `sessionDuration` field controls how long a user's session remains valid before
re-authentication is required. This sets the server-side refresh token TTL (the muster
refresh token's lifetime).

```yaml
aggregator:
  oauth:
    server:
      sessionDuration: "720h"  # 30 days (default)
```

| Value | Duration | Notes |
|-------|----------|-------|
| `720h` | 30 days | Default, aligned with Dex's `absoluteLifetime` |
| `168h` | 7 days | More restrictive for high-security environments |
| `2160h` | 90 days | Longer sessions (ensure Dex `absoluteLifetime` matches) |

> **Important:** muster uses a **rolling** refresh token TTL (reset on each token
> rotation), while Dex's `absoluteLifetime` is an **absolute** limit measured from the
> original login that does **not** reset on rotation. If you increase `sessionDuration`
> beyond Dex's `absoluteLifetime`, the effective session will still be limited by Dex --
> the next token refresh after the absolute lifetime expires will fail, forcing
> re-authentication even if muster's session estimate shows time remaining.
>
> Always ensure `sessionDuration` does not exceed Dex's `absoluteLifetime`.

#### Provider Token Refresh Threshold

muster holds each signed-in person's provider (Dex) token and hands it out as
is while it has more than `providerTokenRefreshThreshold` of lifetime left; a
token closer to its expiry is refreshed at the provider first. The threshold
therefore sets the minimum lifetime of the token muster forwards to downstream
servers (`forwardToken`, `forwardIdentity`, token exchange) and of the one a
client's refresh returns.

```yaml
aggregator:
  oauth:
    server:
      providerTokenRefreshThreshold: "25m"  # empty: the mcp-oauth default, 5m
```

Raise it when a caller needs a forwarded token that outlives a long operation:
an agent turn of 20 minutes whose tool calls all carry the token of its first
call needs a threshold of at least 20 minutes, or a refresh can return a token
with only a few minutes left and every tool fails mid-turn once it expires.

| Value | Behaviour |
|-------|-----------|
| empty | 5 minutes, the mcp-oauth default |
| `25m` | A handed-out token has at least 25 of Dex's 30 minutes left; muster refreshes at Dex at most every 5 minutes per person |

The value is a Go duration of at least `1s`; anything else fails startup.
Keep it below the provider's token lifetime (Dex `expiry.idTokens`, 30m by
default): at or above it, every token muster holds counts as expiring and
every request refreshes at the provider.

#### Access Token TTL

The access token TTL is not directly configurable; it defaults to 30 minutes
(`DefaultAccessTokenTTL`), matching Dex's `idTokens` expiry. The mcp-oauth library's
`capTokenExpiry` function automatically caps the effective access token lifetime to never
exceed the provider's token lifetime, so even if the default were higher, the actual
expiry would be capped to what Dex issues.

Access tokens are refreshed automatically using the refresh token -- users do not need to
re-authenticate when they expire. The CLI's `muster auth status` shows the current access
token expiry under "Expires" and the session duration under "Session".

For the full token lifecycle and how muster and Dex tokens interact, see the
[Security Configuration](../operations/security.md#token-lifecycle) guide.

The CLI's `muster auth status` displays an approximate session estimate based on the
default 30-day duration. Custom server-side values are not yet reflected in the CLI
estimate.

#### Resource Identifier

muster issues only opaque access tokens. muster is not an identity provider:
it never signs tokens, and downstream MCP servers validate identity against
dex (or their own IdP), never against muster.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `resourceIdentifier` | `string` | `""` | RFC 8707 canonical URI for this muster instance as a resource server. Access tokens carry this value in their `aud` claim; tokens bound to a different resource are rejected, preventing replay across resource servers sharing the same IdP. Defaults to `baseUrl` when empty. |

#### Browser Origins and MCP Discovery

`oauth.server.allowedOrigins` is a comma-separated list of exact browser origins, for example `https://portal.example.com,https://client.example.com`. The Helm value is `muster.oauth.server.allowedOrigins`. Same-origin requests and clients without an `Origin` header are accepted. Unlisted, null, empty, repeated or malformed Origin values get 403 Forbidden on `/mcp`, `/sse` and `/message`, before authentication. Entries have no path, credentials, query, fragment or wildcard. Without `oauth.server.baseUrl` and `oauth.server.allowedOrigins`, same-origin is the request's own `Host`. This field also configures the existing CORS headers.

MCP authentication challenges point to the metadata endpoint for the configured `resourceIdentifier`. Default OAuth challenges advertise `openid profile email`, and `/mcp` protected-resource metadata lists those scopes. These defaults do not restrict the authorization server's accepted scopes or replace a delegated caller's toolset. A caller-specific insufficient-toolset challenge carries no fixed scope list.

When discovering a backend, missing resources, same-origin aliases and cross-origin resource identifiers emit `DEPRECATED:` warnings. Valid cross-origin identifiers remain accepted for operator-managed backends whose private tunnel URL differs from their canonical identity. This compatibility exception does not satisfy RFC 9728 resource matching: verify the backend's ownership and the tunnel-to-resource mapping. Malformed cross-origin identifiers, cross-origin metadata pointers, tenant resource checks and discovered subject-scoped grant binding remain enforced; TLS verification is unchanged. Exact resource matching is deferred without a scheduled enforcement release, and this exception is excluded from the warning-free release gate. This release does not change an existing resource identifier or force re-authorization. The decision and review triggers are tracked in giantswarm/giantswarm#39505.

#### DPoP and Trusted Proxies


| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `clientSecretFailureLimit` | `bool` | `false` | Refuses a confidential client's secret checks that are not cached with 429 once a source has failed 10 checks of that client's secret, refilling one a second. muster takes the source from the connection's address: behind a shared proxy every client shares one source, and anyone who knows a client ID can keep that client's uncached checks refused. Checked secrets are cached for 5 minutes either way. |
| `trustedProxyCIDRs` | `[]string` | `[]` | CIDRs from which `X-Forwarded-Proto` and `X-Forwarded-Host` headers are trusted for DPoP htu URL reconstruction. Required when muster runs behind a reverse proxy that terminates TLS. |

#### RFC 8693 Token Exchange

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `trustedIssuers` | `[]TrustedIssuerConfig` | `[]` | Trusted Dex issuers: their ID tokens are accepted as bearer tokens and as the broker's subject tokens. |

**TrustedIssuerConfig fields:**

| Field | Type | Description |
|-------|------|-------------|
| `issuer` | `string` | Expected `iss` claim value. |
| `jwksUrl` | `string` | JWKS endpoint. Independent of `issuer`. |
| `allowedAudiences` | `[]string` | Accepted `aud` values. Empty accepts any audience. |
| `allowedScopes` | `[]string` | Scope ceiling for tokens from this issuer. Nil means no restriction. |
| `allowPrivateIPJWKS` | `bool` | Allow `jwksUrl` to resolve to a private or loopback address, for a Dex on a private network. Prefer `allowPrivateIPJWKSHosts`. Emits a startup warning when set. Default: `false`. |
| `allowPrivateIPJWKSHosts` | `[]string` | Host-scoped alternative to `allowPrivateIPJWKS`: `jwksUrl` may resolve to a private IP only when its hostname is listed; every other host keeps the SSRF guard. |
| `subjectClaim` | `string` | Verified claim whose value becomes the canonical subject. Empty keeps `sub`. Use `email` for Dex, whose `sub` is opaque. A token without the claim is rejected. |
| `acceptedTypHeaders` | `[]string` | Accepted JWT `typ` header values. Empty keeps the RFC 9068 default (`at+jwt`). Dex sets no `typ` on ID tokens: use `[""]`. |
| `delegation.actorIssuers` | `[]string` | Issuers this issuer may name as the current actor (the outermost `act`, RFC 8693 §4.1) of a delegated token; a token naming another actor issuer is refused. Without `delegation`, `act` is unchecked and a token carrying it keeps the on-behalf-of path. |
| `delegation.actorSubjects` | `map[string]string` | Per actor issuer, a glob pattern (`*` spans `/`) the current actor's `sub` must match; a token whose actor does not match is refused. An actor issuer without an entry accepts any `sub`, so an issuer that also signs other workloads' tokens, such as a cluster's ServiceAccount issuer, needs one. Every key must be listed in `actorIssuers`. |

#### Delegated callers (`delegation`)

A delegated token comes from a trusted issuer with a `delegation` block: `sub` names the person, `act` the party acting for them. Dex issues such tokens only with RFC 8693 delegation (`actor_token`), proposed upstream in [dexidp/dex#5119](https://github.com/dexidp/dex/pull/5119). muster serves the call as the person (the raw `sub`, never the `subjectClaim` mapping) in a session of its own per person and actor chain. The toolset is the token's `scope`: its selectors (`preset:`, `server:`, `workflow:`, `tool:`) bind the session's toolset, and `X-Muster-Toolset` can only narrow it. A token without a selector is refused with `403` and `WWW-Authenticate: Bearer error="insufficient_scope"`. The scope bounds muster's core tools as well: `server:<name>` grants that server's tools only, so a delegated caller that needs a `core_*` tool needs it named or a preset that includes it ([Toolsets](toolsets.md#what-the-meta-tools-do-with-a-toolset)). A token that may use the Kubernetes server, list the MCP servers it can reach and read its own sign-in status, for example, carries

```text
scope: "openid server:mcp-kubernetes tool:core_mcpserver_list tool:core_auth_status"
```

The token is never filed as a login and never forwarded: an MCPServer with `forwardToken` (without `tokenExchange`) or `forwardIdentity` refuses a delegated caller, and a `tokenExchange` MCPServer gets a token exchanged at the issuer of the delegated token, with `subject_token` = the delegated token, `actor_token` = muster's workload token, `audience` = the server's single `requiredAudiences` entry, and no `connector_id`.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `delegation.actorTokenFile` | `string` | `""` | Path of muster's workload token (a projected ServiceAccount token), read on every exchange. Empty: delegated callers reach no `tokenExchange` MCPServer and, with MCPServer visibility on, see no server. The chart sets it from `muster.oauth.server.delegation.actorToken`. |

With MCPServer visibility on, a delegated caller's servers are listed with a token exchanged for it: an RFC 8693 delegation of the delegated token at muster's Dex (`dex.issuerUrl` + `/token`, muster's `dex.clientId`), with `actor_token` = muster's workload token and `audience` = the visibility audience. The delegated token never reaches the Kubernetes API server. The exchanged token is cached per session and audience until it expires. The delegated token must come from muster's Dex and name muster's Dex client in its `aud`; an exchange that fails shows the caller no server, with the reason.

#### Organization principals (`organizationPrincipals`)

An organization principal is the machine identity of an organization: what its automation calls muster as when no person calls. Each organization that opts in has a confidential client of muster's Dex with the `client_credentials` grant, and muster accepts that client's own ID token for the organization only. The principal is a machine subject: muster never signs it in, never files its token as a login, and never forwards or exchanges a token for it.

```yaml
aggregator:
  oauth:
    server:
      organizationPrincipals:
        - organization: bumblebee
          namespace: org-bumblebee
          clientId: bumblebee-principal
          toolset: ["server:org-bumblebee/beekeeper", "tool:core_mcpserver_list"]
          clientSecret:
            name: bumblebee-principal
```

| Field | Type | Description |
|-------|------|-------------|
| `organization` | `string` | The organization's name, a DNS label. Required, unique. |
| `namespace` | `string` | The organization's namespace. The principal sees the MCP servers of this namespace and of no other. Required, unique. |
| `clientId` | `string` | The Dex client. Required, unique, and not muster's own `dex.clientId`. |
| `toolset` | `[]string` | Inline selectors (`preset:`, `server:`, `workflow:`, `tool:`) bound to every request of the principal and to every call made as it. Required; `["preset:none"]` gives a principal no tools. |
| `clientSecret.name` | `string` | Optional. A Secret in muster's own namespace with the client's ID and secret, which muster reads to act as the principal itself. Without it, muster accepts the principal's tokens but cannot act as it. |
| `clientSecret.clientIdKey`, `clientSecret.clientSecretKey` | `string` | The Secret's keys. Default: `client-id` and `client-secret`. |

Organization principals need the `dex` provider and `dex.issuerUrl`. muster refuses to start with an entry that does not validate. The Helm chart exposes the list as `muster.oauth.server.organizationPrincipals`.

**Its namespace's servers are served.** muster serves the MCPServers of every principal's namespace, whatever `mcpServerNamespaceSelector` or `mcpServerNamespaceSelectors` say, and watches them there as it watches the namespace's Workflows. It knows the namespace by its name: it reads no Namespace object for it, so the namespace needs no label and muster's ServiceAccount no right on `namespaces`. Everything else that holds for a selected namespace holds for it: keys and tool names with the namespace, no identity fields outside `namespace`, and [who sees which MCP server](#who-sees-which-mcp-server), with the need for the `dex` provider. On an installation without a namespace selector, the first principal makes muster list servers as the caller: bind `list` on `mcpservers` in `namespace` to every person who must keep seeing the servers for everyone before you add it. The Helm chart binds its MCPServer admission policy to these namespaces too ([CRD reference](crds.md)). A principal whose namespace is `namespace` adds nothing.

**The token muster accepts.** On `/mcp`, `/sse` and `/message`, muster checks a bearer from muster's Dex before mcp-oauth sees it. A token issued to a principal's client (`azp`, or its single `aud`) is accepted when all of these hold:

- it is signed by a key of muster's Dex, found through its discovery document;
- it has not expired;
- its `aud` names the client;
- its `sub` is the client's own: Dex's `client_credentials` grant encodes the client ID with no connector;
- it carries no `act`.

Two kinds of client token are refused with `403` and `WWW-Authenticate: Bearer error="insufficient_scope"`:

- a token the principal's client obtained for a person;
- any Dex client's own token that no entry names.

A client's own token never passes as a person. That holds on the MCP endpoints, on the endpoints that act as a person (`/session-bindings`, `/user-tokens`, `/auth/{server}`), and as the token broker's subject token. Principal verification uses the same Dex signing-key address policy as forwarded ID tokens. A configuration error, including a blocked signing-key address, returns `500` and records the cause in the audit log. A network failure, rate limit or Dex 5xx returns `503` with `Retry-After`.

**What the principal gets.**

- Its subject is `client:<clientId>`. It has one muster session per client, the same on every replica and for every token the client obtains. The session ends when the latest token muster saw expires.
- It sees the servers of `namespace` and nothing else, in every listing and call: a server elsewhere is absent, as for a person who may not see it. The configuration is the grant: muster does not send the principal's token to the Kubernetes API.
- Its `toolset` is bound like a Session binding's toolset: `X-Muster-Toolset` can narrow it and never widen it ([Toolsets](toolsets.md#the-toolset-bound-to-a-session)). Unlike a person's toolset, it also bounds the tools a workflow's steps call and every call muster makes as the principal.
- muster refuses it, with the reason and before anything runs, whatever needs a person:
  - a server that uses per-session authentication: a person's sign-in, `forwardToken`, `forwardIdentity`, `tokenExchange` or `providerApps`;
  - every core tool except muster's reads. That covers `core_auth_*` and every tool that changes muster's servers, workflows, services or configuration.
  - a call whose effective approval is `Ask` (a workflow that asks included): no person can approve it. The listings report such a tool's `approval.unavailable`.
- Those servers and core tools are absent from its listings and from `servers_requiring_auth`.
- A refused `call_tool` returns `isError: true`, the reason as text, and `needs-person`, `principal-audience-not-allowed`, or `outside-toolset` in the result's `_meta["io.giantswarm.muster/refusalKind"]`. muster checks the server’s authentication and destination before the toolset.
- A refusal fails the same until muster's configuration or the toolset changes. A call to a server for the principal that has no connection on the principal's session (it is down, or muster could not connect to it) is no refusal: it fails with `server <name> is unavailable, so tool "<tool>" did not run: <why>` and no refusal kind, and the same call can run once muster connects the server.
- The refusal reads, for example: `server org-bumblebee/agent-manager needs a person's sign-in, which needs a person: client:bumblebee-principal, the principal of organization bumblebee, is no person`.
- A server of `namespace` that sets `spec.auth.principalAudience` is a server for the principal: muster reaches it on the principal's session with the principal's own Dex token for that server's audience (see below). A person reaches it only when it names a provider App in `spec.auth.grantApp`, with the person's own grant of that App ([Provider Apps](#provider-apps)); without one, muster has no credential for a person and refuses their calls.
- Each downstream server still makes its own authorization decision.

**Audit.**

- `[AUDIT] action=organization_principal_bearer` is logged for each request, accepted or refused, with the organization, the namespace and the toolset.
- `action=organization_principal_call` is logged for each refused call.
- `action=client_own_token` is logged for a client token refused on an endpoint for people.
- The `tool dispatched` line of a call made as the principal carries `principal=client:<clientId>`, `organization` and `namespace`.

**Acting as the principal.** For its own work in an organization, such as a trigger's poll or a run's step, muster acts as the principal:

- It obtains the principal's ID token at Dex with the `client_credentials` grant: `scope=openid`, with the client authenticated with HTTP basic.
- It holds the same rules to that token as to one it receives.
- It obtains a new token 5 minutes before the held one expires, or at half the lifetime of a shorter token. No person's token is involved.

muster reads the Secret with one `get` by name, in its own namespace, as it reads its other Secrets: no Role in the organization's namespace is needed. Every `clientSecret.name` is one of muster's protected Secrets, which muster reads for no MCPServer ([Protected Secrets](#protected-secrets)); the Helm chart lists them there too.

**Its token for a tool server (`spec.auth.principalAudience`).** Some tool servers learn which organization calls them only from a token they verify. An MCPServer of the principal's namespace names its own Dex client ID in `spec.auth.principalAudience`, and muster then reaches it with the principal's token on the principal's connection, and with a person's own grant of `spec.auth.grantApp` on that person's connection ([CRD reference](crds.md#server-for-an-organizations-principal)):

- muster obtains the token at Dex as the principal, with the client Secret: `grant_type=client_credentials`, `scope=openid audience:server:client_id:<principalAudience>`. It holds the token to the rules of one it receives, requires `aud` to name the audience, and renews it as above. The inbound token is never forwarded, so this needs `clientSecret`.
- The token goes in `Authorization: Bearer` on every request of the principal's own connection to the server, the handshake and `tools/list` included. muster sends it nothing before, and the principal's token goes on no other connection: a person's connection, if the server names a `grantApp`, carries that person's grant of the App instead.
- Its claims: `iss` is muster's Dex; `aud` is `[<principalAudience>, <clientId>]`; `azp` is `clientId`; `sub` is Dex's encoding of the client (base64url of the protobuf `{user_id: <clientId>}`, no connector); `exp` and `iat`. No `email`, no `act` and no organization claim: the server maps `azp` to the organization in its own configuration, and checks that `sub` is the encoding of `azp`.
- The server's Dex client must list `clientId` in its `trustedPeers`. Otherwise Dex refuses the scope with `invalid_scope`, and the principal's calls to that server fail with it.
- muster sends the token only to a URL the platform lists for the audience in `principalAudiences` (below). It refuses any other server before it asks Dex.

Go callers reach the same token with `api.GetOrganizationPrincipals().TokenFor(ctx, namespace, audience, serverURL)`. It refuses a pair that `principalAudiences` does not list.

**Where the token may go (`principalAudiences`).** Namespace writers choose the audience and URL on an MCPServer. Dex’s `trustedPeers` controls which audience a client can request. The platform controls delivery separately by listing the approved endpoint URLs for each audience in muster configuration. Use the final MCP endpoint. muster stops on HTTP redirects and cancels the request if it cannot obtain the token.

```yaml
aggregator:
  oauth:
    server:
      principalAudiences:
        - audience: pro
          urls: ["https://pro.example.com/mcp"]
        - audience: devctl
          urls: ["https://devctl.example.com/mcp"]
        - audience: beekeeper
          urls: ["https://beekeeper.example.com/mcp", "https://beekeeper-eu.example.com/mcp"]
```

| Field | Type | Description |
|-------|------|-------------|
| `audience` | `string` | A tool server's client ID at muster's Dex, as MCPServers name it in `spec.auth.principalAudience`. Required, unique. It may not be muster's own `dex.clientId` or a principal's `clientId`. |
| `urls` | `[]string` | The MCP server URLs (`spec.url`) the principal's token for `audience` may be sent to. Required. Each is an absolute `https` URL, or `http` for `localhost`, `127.0.0.1`, `::1`, a Service's cluster DNS name (`<name>.<namespace>.svc` or `<name>.<namespace>.svc.cluster.local`) or a host that `outbound.privateHosts` lists for every namespace (an entry with `namespaces` does not count), with no user info, query or fragment, and listed once. The guard of organization destinations reaches a Service's `http` URL from the organization principals' namespaces without an `outbound.privateHosts` entry ([Outbound calls](../operations/outbound.md#private-hosts-of-some-namespaces-only)). |

A server's URL matches a listed one when the two are equal after normalising both. The scheme and host are lower-cased, the default port (`443` for `https`, `80` for `http`) is dropped, and a trailing slash is trimmed from the path. Nothing else is rewritten: another path, port, scheme or host is another URL. A server URL with a query or a fragment matches nothing.

An MCPServer with a `principalAudience` the list does not name, or a URL the list does not name for its audience, gets no token:

- muster asks Dex for nothing and connects to it for no one.
- The server is `Failed`, and not retried. The `Ready` condition's reason is `PrincipalAudienceNotAllowed`. Its message reads, for example: `principalAudience "pro" may not be sent to https://attacker.example.com/mcp: not in aggregator.oauth.server.principalAudiences`.
- The principal's calls to the server's tools fail with the same message.

The list needs `organizationPrincipals`, and muster refuses to start with an entry that does not validate. Without the list, no principal's token goes to any tool server. The Helm chart exposes it as `muster.oauth.server.principalAudiences`.

**On Dex.**

- The client is a confidential static client with no redirect URIs.
- `client_credentials` must be in Dex's `oauth2.grantTypes`.
- The client requests a token for itself. A cross-client audience is accepted too, as long as `aud` also names the client.
- Each tool server that serves principals (`principalAudience`) lists their clients in its own client's `trustedPeers`. `trustedPeers` decide which audiences Dex issues the principal's token for; `principalAudiences` decides where muster sends each.

#### Brokered Token Exchange (`tokenExchangeBroker`)

Exposes muster's RFC 8693 token exchange to external confidential clients: a broker client POSTs a token-exchange request with an `audience` parameter to `/oauth/token` and receives a token minted by the audience's downstream Dex (muster issues no JWTs). Subject tokens are validated against `trustedIssuers`, so at least one issuer entry covering the broker client's tokens is required.

Policy enforced by the broker path (mcp-oauth): client authentication is mandatory and only confidential clients are accepted; audiences are gated by the per-client allowlist; no refresh tokens are issued (`expires_in` is bounded by the downstream token's expiry — clients re-exchange); DPoP is rejected.

The broker reports the effective downstream scopes in its response. If Dex omits `scope`, the grant has the scopes Muster requested for that target. Replies granting different scopes retain their returned scope and are not cached; unchanged grants remain cached with their configured scope. Cache entries are isolated by the subject token, client credentials, requested scopes, issuer policy and any delegation actor or audience, so different exchange requests cannot reuse another grant's permissions.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `clientAudiences` | `map[string][]string` | `{}` | Per-client audience allowlist: broker client ID → audiences it may request. A miss returns `invalid_target`. |
| `targets` | `map[string]BrokerTargetConfig` | `{}` | Audience name (e.g. a cluster name) → downstream target: a Dex exchange (`dexTokenEndpoint`) or the release of the person's own grant (`grantIssuer`). |
| `brokerClients` | `map[string]BrokerClientConfig` | `{}` | Confidential broker clients seeded at startup, keyed by client id: `clientCredentialsSecretRef` (a Kubernetes Secret with `client-id`/`client-secret`) or `clientSecretFile` (a file holding the secret, for deployments without a Kubernetes Secret store), plus optional informational `scopes`. The secret must have at least 32 characters (`openssl rand -base64 32`): muster logs an error, does not seed a shorter one, and still starts. Replace a shorter secret before upgrading: a client already in Valkey keeps working, uncached, but with the in-memory store or a new Valkey the client is gone and its token requests fail with `invalid_client`. |
| `allowPrivateIP` | `bool` | `false` | Deprecated: lets a target's token endpoint be a private IP literal (`https://10.0.0.1/token`). A hostname needs no setting: the broker dials any address a target's hostname resolves to. Name each endpoint by hostname, then remove it. Still accepted; logs a startup warning. |

**BrokerTargetConfig fields (Dex exchange target):**

| Field | Type | Description |
|-------|------|-------------|
| `dexTokenEndpoint` | `string` | Downstream Dex token endpoint URL (HTTPS). Required unless `grantIssuer` is set. |
| `expectedIssuer` | `string` | Expected `iss` claim of the exchanged token. Derived from `dexTokenEndpoint` when empty. |
| `connectorId` | `string` | Downstream Dex OIDC connector that trusts the subject token's issuer. Required. |
| `scopes` | `string` | Space-separated downstream scopes (default: `openid profile email groups`). Kubernetes-bound audiences must include the Dex cross-client scope for the apiserver's client, e.g. `audience:server:client_id:dex-k8s-authenticator` — without it the exchanged token's `aud` is the exchange client only, which the kube-apiserver rejects. The client-supplied RFC 8693 `scope` parameter is intentionally ignored. |
| `clientCredentialsSecretRef` | `object` | Kubernetes Secret with the downstream exchange client credentials: `name` (required), `namespace` (defaults to the muster namespace), `clientIdKey` (default `client-id`), `clientSecretKey` (default `client-secret`). |

**BrokerTargetConfig fields (grant target):**

Grant lookup uses the bearer identity supplied by mcp-oauth's broker validation,
without validating the subject token again. A subject without bearer
classification cannot release a grant. Forwarded and delegated tokens use their
raw subject; other trusted-issuer tokens use their mapped username.

| Field | Type | Description |
|-------|------|-------------|
| `grantIssuer` | `string` | HTTPS issuer of an authorization server an MCPServer pins with `spec.auth.authorizationServer` and `grantScope: subject`, or of a provider App (`aggregator.providerApps`), e.g. `https://github.com/login/oauth`. The exchange answers the person's own access token from that issuer -- the grant filed under the subject an MCP request presenting the subject token is served as -- refreshed first when it is due, with `expires_in` its remaining lifetime and never the refresh token. A person without a grant gets `invalid_target`. Mutually exclusive with `dexTokenEndpoint`; takes none of the exchange fields. See [Releasing a person's grant to a trusted relying party](../how-to/connecting-non-rfc9728-mcp-servers.md#releasing-a-persons-grant-to-a-trusted-relying-party). |
| `subjectIssuers` | `[]string` | Issuers whose subject tokens may release the grant; each must be a `trustedIssuers` issuer. Default: muster's own Dex issuer (`dex.issuerUrl`); required with another provider. A subject token of another issuer gets `invalid_target` (`subject_issuer_not_allowed`). Grant targets only. |

Example:

```yaml
aggregator:
  oauth:
    server:
      trustedIssuers:
        - issuer: https://dex.main.example.com
          jwksUrl: https://dex.main.example.com/keys
          allowedAudiences: ["portal-frontend"]
      tokenExchangeBroker:
        clientAudiences:
          portal-backend: ["cluster-a", "github"]
        targets:
          cluster-a:
            dexTokenEndpoint: https://dex.cluster-a.example.com/token
            connectorId: main-dex
            scopes: "openid profile email groups audience:server:client_id:dex-k8s-authenticator"
            clientCredentialsSecretRef:
              name: muster-token-exchange-cluster-a
          github:
            grantIssuer: https://github.com/login/oauth
```

#### Private-IP JWKS fetches for forwarded ID tokens (Dex)

The JWKS fetch that validates forwarded ID tokens through `trustedAudiences` may reach the Dex issuer host, which also serves Dex's `jwks_uri`, at an RFC 1918 or RFC 4193 address. Every other host, and loopback or link-local addresses on any host, are refused. Dex discovery, token and userinfo calls are not guarded: they reach private addresses and honor `HTTPS_PROXY` and `NO_PROXY`. TLS certificate verification remains enabled on both paths.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `dex.allowPrivateIPJWKS` | `bool` | `false` | Deprecated. Lets the forwarded-token JWKS fetch reach any private, loopback or link-local address. Remove it unless Dex resolves to loopback or link-local. Logs a startup warning. It goes when muster stops accepting forwarded ID tokens. |

`dex.allowPrivateIPOIDC` is the former name of `dex.allowPrivateIPJWKS`: either key set to `true` enables it, and setting it logs a startup warning. Its removal waits until no installation sets it. The ignored `allowLocalhostRedirectURIs` chart value is removed in v5.64.0, scheduled for 2027-02-17; loopback redirects need no setting.

#### Sign-in check connectors (Dex)

Before a person signs in to a server through the OAuth proxy, muster checks that the person in the browser is the person the sign-in link was issued to: the browser signs in at muster's Dex, and the issuer and `sub` must match the session's. Dex issues one person a different `sub` for every connector, so a session from another connector than `dex.connectorId` (a Dev Portal session signed in through another login method, forwarded as a trusted issuer's token) can only match through its own connector.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `dex.identityCheckConnectors` | `[]string` | `[]` | Dex connectors besides `dex.connectorId` that the sign-in check may sign in through. A session whose `sub` was issued through a listed connector is checked there; every other session through `dex.connectorId`. A session of an unlisted connector, of another issuer than muster's (a trusted issuer), or without a subject cannot pass the check: `core_auth_login` (for a server or a provider App), a gated tool call, `auth://status`, `core_auth_status` and the `servers_requiring_auth` of `list_tools` and `filter_tools` answer it with an error naming the reason and no sign-in link, and muster logs the connector it would have needed. Nothing is recorded against the session, so the next sign-in after a configuration change gets its link. The check is as strong as the weakest connector it may use: a connector that signs any browser in as the same user (a mock connector, a shared static account) lets anyone pass the check for a link issued through it, so list only connectors that authenticate a person. muster's Dex client must be allowed to use each listed connector, and each must be able to sign a browser in; a connector Dex refuses stops the browser on Dex's error page. muster cannot tell from its configuration whether a connector can: one that exists for token exchange only (an `oidc` connector without `clientID`, so the upstream issuer is sent `client_id=`) ends on the upstream Dex's `Invalid client_id ("")` page, so list it only once it has a client at its issuer. muster refuses to start with a connector ID outside `[a-zA-Z0-9_-]` or over 64 characters, or without the `dex` provider. Helm: `muster.oauth.server.dex.identityCheckConnectors`. |

```yaml
aggregator:
  oauth:
    server:
      provider: dex
      dex:
        connectorId: giantswarm-github
        identityCheckConnectors: [giantswarm-ad]
```

#### Private-IP Token Exchange Endpoints

The same guard applies to the token endpoint of a remote Dex that muster exchanges tokens with (`spec.auth.tokenExchange.dexTokenEndpoint` on an MCPServer). When that Dex sits behind an internal-only load balancer, the exchange fails with a DNS-rebinding error although the endpoint is reachable.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `mcpClient.tokenExchange.allowPrivateIPTokenEndpointHosts` | `[]string` | `[]` | Token endpoint hostnames that may resolve to RFC 1918 or RFC 4193 addresses. [ID-JAG](../operations/id-jag.md) needs no entry for muster's own Dex or the MCP server. Loopback and link-local stay refused, and every other host keeps the SSRF guard. Exact match, no port, no wildcard. With `--extra-ca-file` the listed hosts also trust that CA; with `--extra-ca-file` and no host listed, every token endpoint may resolve to any private address and a startup warning says so. The client tunnels through `HTTPS_PROXY` to the checked address, so list a host only when `NO_PROXY` covers it or the proxy accepts a CONNECT to an IP. Helm: `muster.oauth.mcpClient.tokenExchange.allowPrivateIPTokenEndpointHosts`. |
| `mcpClient.tokenExchange.allowPrivateIP` | `bool` | `false` | Deprecated: list the hosts in `allowPrivateIPTokenEndpointHosts`. Lets every token endpoint resolve to any private, loopback or link-local address and overrides the host list. Implied by `--extra-ca-file` (in-cluster TLS endpoints). Logs a startup warning. TLS verification is unchanged. |

#### Private-IP CIMD Clients

The SSRF guard also covers Client ID Metadata Documents (CIMD): a `client_id` that is a URL is fetched by the OAuth server, and by default that URL must not resolve to a private, loopback or link-local address. On a cluster whose own hostnames resolve to an internal load balancer, a CIMD client hosted on the platform itself (klaus-gateway's `/auth/slack/client.json`, for example) is rejected with `invalid_client: ... client_id metadata URL resolves to private/internal IP address`. Lift the guard only for that host.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `allowPrivateIPClientMetadataHosts` | `[]string` | `[]` | Deprecated: pin the clients in `preRegisteredClientMetadata`. A CIMD `client_id` URL may resolve to an RFC 1918 or RFC 4193 address only when its hostname is listed (exact match, no port, no wildcard); loopback and link-local stay refused, and every other host keeps the SSRF guard, at validation and at connection time. Logs a startup warning. Helm: `muster.oauth.server.allowPrivateIPClientMetadataHosts`. |
| `allowPrivateIPClientMetadata` | `bool` | `false` | Deprecated: pin the clients in `preRegisteredClientMetadata`. Allows every CIMD `client_id` URL to resolve to a private/loopback/link-local IP. Logs a startup warning. PKCE and redirect-URI validation are unchanged. Helm: `muster.oauth.server.allowPrivateIPClientMetadata`. |

The CIMD fetch verifies the client's TLS certificate against the system roots, plus the CA of `--extra-ca-file` when it is set (Helm: `muster.extraCaFile`), so a CIMD client served under an internal CA needs no further setting. The same pool verifies the JWKS of a private-IP Dex.

#### Pinned CIMD Clients

A pinned client is served from a document in muster's configuration and never fetched (CIMD draft 03 section 9.2). Pin a client whose document muster cannot or must not fetch: one on a private address (klaus-gateway), or any client where egress goes through a proxy that allows by domain, which refuses the CIMD fetch's CONNECT to an IP. Pinning replaces `allowPrivateIPClientMetadata` and `allowPrivateIPClientMetadataHosts`, both deprecated.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `preRegisteredClientMetadata` | `[]object` | `[]` | Pinned documents, each with its JSON field names (`client_id`, `redirect_uris`, `grant_types`, ...). Pin only a document reviewed against its live URL; a change to the live document needs a new pin and a restart. Helm: `muster.oauth.server.preRegisteredClientMetadata`, plus `preRegisterPublicClients: true` to add the chart's documents for claude.ai, Claude Code and VS Code (`publicClientMetadata`). |
| `restrictClientMetadata` | `bool` | `false` | Accept a URL `client_id` only when it is pinned or its host is in `clientMetadataHosts`; every other one is refused as `invalid_client` before any DNS lookup. With neither a pin nor a host the OAuth server is not created: muster stays in degraded mode, answers protected requests with 503 and logs the error. Helm: `muster.oauth.server.restrictClientMetadata`. |
| `clientMetadataHosts` | `[]string` | `[]` | Hosts whose documents `restrictClientMetadata` still lets muster fetch, under the SSRF guard (no private-address allowance). Exact hostnames. Requires `restrictClientMetadata`; the chart refuses to render either inconsistent combination. Helm: `muster.oauth.server.clientMetadataHosts`. |

#### Private-IP Redirect URIs

A client's redirect URI is validated again when the authorization flow starts: a hostname that resolves to a private address is rejected with `redirect_uri: hostname resolves to private IP address (DNS rebinding protection)`, even after the client itself (for example a CIMD client allowed through `allowPrivateIPClientMetadata`) was accepted. On a cluster whose own hostnames resolve to an internal load balancer, every platform-hosted client's callback trips this check.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `allowPrivateIPRedirectURIHosts` | `[]string` | `[]` | Host-scoped allowance: a redirect URI may resolve to an RFC 1918 or RFC 4193 address only when its hostname is listed (exact match, no port, no wildcard). `allowPrivateIPRedirectURIs` overrides it. Helm: `muster.oauth.server.allowPrivateIPRedirectURIHosts`. |
| `allowPrivateIPRedirectURIs` | `bool` | `false` | Deprecated: list the hosts in `allowPrivateIPRedirectURIHosts`. Allows every redirect URI that is, or resolves to, a private IP address. Logs a startup warning. Exact redirect-URI matching against the client's registration is unchanged. Helm: `muster.oauth.server.allowPrivateIPRedirectURIs`. |

#### Silent Re-Authentication (CLI Flag)

Silent re-authentication is controlled via CLI flags only, not configuration file.

By default, muster uses interactive authentication. If your IdP supports OIDC `prompt=none` (note: Dex does not), you can enable silent re-authentication with the `--silent` flag:

```bash
muster auth login --silent     # Attempt silent re-auth before interactive
muster agent --silent          # Enable silent auth for agent
```

When `--silent` is used:

1. If you have a previous session, muster opens the browser with OIDC `prompt=none`
2. If your IdP session is still valid, authentication completes without user interaction
3. If the IdP session has expired, muster falls back to interactive login

**Note:** Silent auth is disabled by default because Dex (the default IdP) does not support `prompt=none`. When silent auth fails with Dex, it causes two browser tabs to open.

**Security:** When enabled, silent re-authentication maintains full security:
- PKCE is enforced on every flow
- State parameter prevents CSRF attacks
- The IdP validates the session, not muster
- Any failure falls back to interactive authentication

### Example Configurations

#### Minimal Configuration
```yaml
# Uses all defaults (namespace: "default", aggregator defaults)
aggregator: {}
```

#### Development Configuration
```yaml
aggregator:
  port: 8091
  host: "0.0.0.0"
  transport: "streamable-http"
  enabled: true
```

#### Production Configuration (Kubernetes)
```yaml
namespace: "muster-system"      # Use dedicated namespace for muster CRs
kubernetes: true                # Use Kubernetes CRDs instead of filesystem
aggregator:
  port: 80
  host: "0.0.0.0"
  transport: "streamable-http"
  enabled: true
```

#### Multi-Tenant Configuration
```yaml
namespace: "team-alpha"         # Each team uses their own namespace
aggregator:
  port: 8090
  host: "localhost"
  transport: "streamable-http"
```

#### Writes-as-Caller

In Kubernetes mode, session-initiated MCPServer spec mutations
(`core_mcpserver_create` / `_update` / `_delete`) are written against the
Kubernetes API with the caller's own OIDC id_token as the bearer instead of
muster's ServiceAccount: the apiserver authenticates the real user, Kubernetes
RBAC authorizes the write, and the audit log records the true subject.
Reads, `core_mcpserver_validate`, and muster's own controller writes (status
reconciliation, service registration) are unaffected.

Service lifecycle actions on MCPServer-backed services are covered the same
way: `core_service_stop` writes `spec.suspended: true`, `core_service_start`
clears it (and also writes `spec.restartRequestedAt` when the service is
down), and `core_service_restart` writes `spec.restartRequestedAt` — all as
the caller, with the reconciler performing the actual start/stop/restart.
Lifecycle of muster's own internal services (e.g. the aggregator) keeps the
imperative path.

Workflow spec mutations (`core_workflow_create` / `_update` / `_delete`) go
through the same gate: the write happens with the caller's identity, and the
chart ships a `workflow-editor` Role/RoleBinding mirroring `mcpserver-editor`
(bound to `system:authenticated` by default; narrow
`rbac.workflowEditor.subjects` for admin-only workflow authoring).
`core_workflow_validate`, reads, and workflow execution are unaffected.

Caller-identity writes are always active in Kubernetes mode
(`kubernetes: true`); in filesystem mode there is no apiserver and mutations
write through the local client. The only knob is the audience override:

```yaml
writesAsCaller:
  kubernetesAudience: "dex-k8s-authenticator"  # Audience the session token must carry (default shown)
```

Preconditions: the login scope set must request the `kubernetesAudience`
cross-client audience, and the apiserver must trust the OIDC issuer. Sessions
whose token lacks the audience receive an actionable re-login error; callers
without RBAC permission receive a permission error naming the missing verb,
resource, and namespace.

## MCP Server Configuration

MCP servers can be configured through YAML files or Kubernetes CRDs. Each server requires:

```yaml
# Local server example
mcpservers:
  - name: filesystem-tools
    description: File system operations
    toolPrefix: fs
    type: stdio              # Server execution type
    autoStart: true
    command: ["npx", "@modelcontextprotocol/server-filesystem", "/workspace"]
    env:
      DEBUG: "1"

  # Streamable HTTP server example
  - name: api-server
    description: Remote API tools
    toolPrefix: api
    type: streamable-http
    url: "https://api.example.com/mcp"
    timeout: 30
    headers:
      Authorization: "Bearer token"

  # SSE server example
  - name: sse-server
    description: SSE-based MCP server
    toolPrefix: sse
    type: sse
    url: "https://api.example.com/sse"
    timeout: 45
```

#### MCP Server Fields

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| `name` | `string` | ✅ | - | Unique server identifier |
| `description` | `string` | ❌ | - | Human-readable description |
| `toolPrefix` | `string` | ❌ | - | Tool name prefix |
| `type` | `string` | ✅ | - | Server type (`stdio`, `streamable-http`, or `sse`) |
| `autoStart` | `boolean` | ❌ | `false` | Auto-start server (stdio only) |
| `command` | `[]string` | ✅* | - | Command and args (*required for stdio) |
| `args` | `[]string` | ❌ | - | Command arguments (stdio only) |
| `env` | `map[string]string` | ❌ | `{}` | Environment variables (stdio only; refused on a remote server) |
| `url` | `string` | ✅* | - | Server URL (*required for streamable-http and sse) |
| `timeout` | `integer` | ❌ | `30` | Connection timeout in seconds |
| `progress.maxDuration` | `integer` | ❌ | `3600` | Seconds a tool call that reports progress may run in all; each progress notification restarts `timeout` up to it |
| `headers` | `map[string]string` | ❌ | `{}` | HTTP headers (streamable-http and sse only) |

### Workflow Configuration

**Location**: `workflows/*.yaml`

```yaml
apiVersion: muster.giantswarm.io/v1alpha1
kind: Workflow
metadata:
  name: deploy-application
  namespace: default
spec:
  description: "Deploy application with health checks"
  args:                          # Workflow arguments
    appName:
      type: string
      required: true
      description: "Application name to deploy"
    environment:
      type: string
      default: "staging"
      description: "Target environment"
  steps:                         # Workflow steps
    - id: "build"
      tool: "build_application"
      args:
        name: "{{ .input.appName }}"
        env: "{{ .input.environment }}"
      store: true
      description: "Build the application"

    - id: "deploy"
      tool: "deploy_application"
      args:
        name: "{{ .input.appName }}"
        image: "{{ .results.build.image }}"
        env: "{{ .input.environment }}"
      condition:
        fromStep: "build"
        expect:
          success: true
      description: "Deploy to target environment"

    - id: "health-check"
      tool: "health_check"
      args:
        url: "{{ .results.deploy.url }}"
      allowFailure: false
      description: "Verify deployment health"
```

#### Workflow Fields

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `description` | `string` | ❌ | Human-readable description |
| `args` | `map[string]ArgDefinition` | ❌ | Workflow argument schema |
| `steps` | `[]WorkflowStep` | ✅ | Sequence of execution steps |

#### Workflow Step Fields

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `id` | `string` | ✅ | Unique step identifier |
| `tool` | `string` | ✅ | Tool name to execute |
| `args` | `map[string]any` | ❌ | Tool arguments (supports templating) |
| `condition` | `WorkflowCondition` | ❌ | Execution condition |
| `store` | `bool` | ❌ | Store result for later steps |
| `allowFailure` | `bool` | ❌ | Continue on failure |
| `outputs` | `map[string]any` | ❌ | Output mappings |
| `description` | `string` | ❌ | Step documentation |

## Configuration Loading

### Loading Order

1. **Defaults**: Built-in default values
2. **Main Config**: `config.yaml` overrides defaults
3. **Resource Files**: Individual resource definitions

### Custom Configuration Path

Use `--config-path` to specify a custom configuration directory:

```bash
muster serve --config-path /etc/muster
muster list mcpserver --config-path ./project-config
```

### Environment-Specific Configuration

Create different configuration directories for different environments:

```bash
# Development
muster serve --config-path ~/.config/muster-dev

# Staging
muster serve --config-path ~/.config/muster-staging

# Production
muster serve --config-path /etc/muster-prod
```

## Configuration Validation

### Automatic Validation

muster validates configuration on startup and when resources are created:

- **Syntax**: YAML syntax validation
- **Schema**: Field types and required values
- **References**: Tool availability and dependencies

### Manual Validation

Check resource availability:

```bash
# Check specific resources
muster check mcpserver kubernetes
muster check workflow deploy-app
```

## Templating

### Template Syntax

Use Go template syntax for dynamic values. Workflow inputs are under `.input`,
stored step results under `.results` (the engine renders with `missingkey=error`,
so a bare `{{ .environment }}` errors at runtime):

```yaml
args:
  url: "https://{{ .input.environment }}.example.com"
  replicas: "{{ .input.replicas }}"
  config: "{{ .input.baseConfig }}/{{ .input.serviceName }}"
```

### Available Variables

In workflow templates, these context roots are available:

| Context | Reference | Description |
|---------|-----------|-------------|
| Workflow inputs | `.input.<arg>` | Values passed to the workflow |
| Step results | `.results.<step-id>` | Output of a previous `store: true` step (`.context.<step-id>` is an alias) |
| Loop/user variables | `.vars.<name>` | `forEach` item/index and other bound variables |

## CLI Commands

### Available Commands

| Command | Description |
|---------|-------------|
| `muster serve` | Start the muster aggregator server |
| `muster agent` | MCP client for the aggregator server |
| `muster create` | Create resources (service, workflow) |
| `muster get` | Get detailed information about resources |
| `muster list` | List resources |
| `muster start` | Start services or execute workflows |
| `muster stop` | Stop services |
| `muster check` | Check resource availability |
| `muster test` | Execute test scenarios |

### Resource Types

| Resource Type | Create | Get | List | Check | Start |
|---------------|--------|-----|------|-------|-------|
| `service` | ✅ | ✅ | ✅ | ❌ | ✅ |
| `mcpserver` | ❌ | ✅ | ✅ | ✅ | ❌ |
| `workflow` | ✅ | ✅ | ✅ | ✅ | ✅ |
| `workflow-run` | ❌ | ✅ | ✅ | ❌ | ❌ |

## See Also

- [CLI Reference](cli/README.md) - Command-line interface documentation
- [CRDs Reference](crds.md) - Kubernetes resource specifications
- [MCP Tools Reference](mcp-tools.md) - Available tools and usage
- [API Reference](api.md) - HTTP and MCP API documentation
