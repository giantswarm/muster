# Test Scenario Authoring Guide

## Overview

This guide provides comprehensive documentation for authoring YAML-based test scenarios for the muster test framework. Test scenarios define the complete lifecycle of a test, including setup, execution, validation, and cleanup.

**Key Architecture Points:**
- Each test scenario runs against its own isolated muster serve instance
- Mock MCP servers are essential for testing muster's core MCP server management and tool aggregation features
- Mock servers enable testing muster concepts (workflows, capabilities, services) that depend on MCP server tools
- Mock servers are managed as separate processes by muster serve, so we can test the complete functionality of muster serve through the scenarios
- Tools follow specific naming conventions based on their source (core vs. mock)

## YAML Schema Reference

### Complete Scenario Structure

```yaml
# Required fields
name: "scenario-unique-name"           # Unique identifier for the scenario
category: "behavioral"                 # "behavioral" or "integration"
concept: "workflow"                    # Core muster concept being tested
description: "Human-readable description of what this scenario tests"

# Optional metadata
tags: ["basic", "crud", "smoke"]       # Tags for filtering and organization
timeout: "5m"                          # Global scenario timeout (default: 30m)

# Pre-configuration for the isolated muster instance
# This generates the necessary configs and definitions before starting muster serve
pre_configuration:
  fixture: "scale"                     # Optional: boot from a committed installation-shaped fixture
                                       # (87 servers, 282 workflows); the lists below are added to it
  mcp_servers:                         # Mock MCP servers (uses muster's standard MCP server management)
    - name: "mock-server-name"
      config:
        tools:
          - name: "tool-name"          # Simple name in mock config
            description: "Tool description"
            annotations:                 # Optional MCP tool annotations the mock declares
              read_only_hint: true       # (read_only_hint, destructive_hint, idempotent_hint, open_world_hint)
            input_schema:
              type: "object"
              properties:
                param1:
                  type: "string"
            responses:
              - response:
                  status: "success"

  workflows:                           # Workflows to pre-create
    - name: "test-workflow"
      config:
        # Workflow definition

  storage:                             # Store backend the instance runs on (default: memory)
    type: "valkey"                     # "memory" | "valkey" (in-process stand-in per instance)
    start_delay: "3s"                  # Optional: the store answers this long after muster serve started

  mode: "kubernetes"                   # Definition source (default: filesystem): "kubernetes" applies the
                                       # definitions as CRs to the run's k8senv API server and runs muster
                                       # serve in Kubernetes mode; skipped without the k8senv build and binaries
  apiserver:                           # Kubernetes mode only
    reachable_after: "5s"              # Optional: the API server refuses connections this long after muster serve started

# Test execution steps
steps:
  - id: "step-unique-name"             # Unique step identifier
    description: "What this step does" # Human-readable step description
    tool: "core_workflow_create"       # MCP tool name to invoke
    args:                              # Tool args (renamed from 'args')
      yaml: |                          # YAML content (for tools that accept YAML)
        name: test-resource
        description: "Test resource"
    expected:                          # Validation rules
      success: true                    # Expected success/failure
      contains: ["created", "success"] # Response must contain these strings
      json_path:                       # JSON path assertions
        status: "created"
        available: true
    timeout: "1m"                      # Step-specific timeout

# Required cleanup steps (always run, even on failure)
cleanup:
  - id: "cleanup-resources"            # Changed from 'name' to 'id'
    description: "Remove test resources"
    tool: "core_workflow_delete"
    args:                              # Changed from 'args' to 'args'
      name: "test-resource"
    expected:
      success: true
    timeout: "30s"

# Optional assertions on muster serve's own stdout/stderr, captured at debug
# level for the whole scenario and evaluated once after steps and cleanup ran
# (and background work they started has logged)
instance_logs:
  not_contains: ["eyJ"]                # e.g. no JWT ever reached the logs
  occurrences:                         # exact line counts for once-only actions
    "Suspending MCPServer service my-server (spec.suspended=true)": 1
```

### Key Schema Changes

#### Updated Field Names
- Step identifiers use `id` instead of `name` (aligns with workflow step format)
- Tool args use `args` instead of `args` (aligns with workflow step format)
- Cleanup steps also use `id` and `args` for consistency

#### Tool Naming Conventions

**Core muster Tools**: Use standard names
```yaml
steps:
  - id: "create-workflow"
    tool: "core_workflow_create"       # Standard core tool
```

**Mock MCP Server Tools**: Use `x_<server-name>_<tool-name>` pattern
```yaml
# Pre-configuration defines mock server:
pre_configuration:
  mcp_servers:
    - name: "kubernetes-mock"
      config:
        tools:
          - name: "get_pods"           # Simple name in config

# Steps reference with prefix:
steps:
  - id: "test-k8s-pods"
    tool: "x_kubernetes-mock_get_pods" # Prefixed name in usage
```

**Workflow Tools**: Use `workflow_<workflow-name>` pattern
```yaml
# Pre-configuration defines workflow:
pre_configuration:
  workflows:
    - name: "backup-data"
      config:
        # workflow definition

# Steps reference workflows:
steps:
  - id: "run-backup"
    tool: "workflow_backup-data"     # workflow_ prefix (NOT action_)
```

### Schema Validation Rules

#### Required Fields

- **name**: Must be unique across all scenarios, use kebab-case
- **category**: Must be either "behavioral" or "integration"
- **concept**: Must be one of the supported concepts (workflow, mcpserver, service)
- **description**: Human-readable description of the test purpose
- **steps**: At least one test step must be defined

#### Optional Fields

- **tags**: Array of strings for categorization and filtering
- **timeout**: Global timeout in Go duration format (e.g., "5m", "30s", "1h")
- **pre_configuration**: Setup for the isolated muster instance
- **cleanup**: Teardown steps run after test completion
- **instance_logs**: Assertions on the muster serve instance's captured output; see [Instance log assertions](#instance-log-assertions)
- **pending**: `"<slice>: <reason>"` marks the scenario as the specification of a feature that does not exist yet; see [Pending scenarios](#pending-scenarios)

Settings under `pre_configuration.main_config.config.aggregator` override individual
aggregator fields while preserving the generated port and OAuth configuration.
For example, `serverReadyWait: "0"` lets a scenario wait until its backends connect;
omitting it uses the production default of three seconds.

#### Step Schema

Each step must define:
- **id**: Unique identifier within the scenario
- **tool**: Valid MCP tool name (core, mock, or workflow)
- **expected**: At least one validation rule (success, contains, json_path, etc.)

## Authoring Best Practices

### 1. Naming Conventions

#### Scenario Names
Use descriptive, kebab-case names:

```yaml
# ✅ Good examples
name: "workflow-basic-crud-operations"
name: "workflow-arg-templating-validation"
name: "mcpserver-connection-recovery-handling"

# ❌ Bad examples
name: "test1"
name: "Workflow_Test"
```

#### Step Names
Use action-oriented names with `id` field:

```yaml
# ✅ Good examples
  - id: "create-test-workflow"
  - id: "verify-workflow-availability"
  - id: "execute-workflow"

# ❌ Bad examples
  - id: "step1"
  - id: "test-stuff"
```

### 2. Tool Reference Patterns

#### Core Tools
```yaml
steps:
  - id: "list-workflows"
    tool: "core_workflow_list"        # Direct core tool usage
```

#### Mock Server Tools
```yaml
# Define in pre_configuration:
pre_configuration:
  mcp_servers:
    - name: "storage-mock"
      config:
        tools:
          - name: "create_volume"      # Simple name in mock config

# Reference in steps:
steps:
  - id: "test-storage"
    tool: "x_storage-mock_create_volume"  # x_<server>_<tool> pattern
```

#### Workflow Tools
```yaml
# Define in pre_configuration:
pre_configuration:
  workflows:
    - name: "backup-data"
      config:
        # workflow definition

# Reference in steps:
steps:
  - id: "run-backup"
    tool: "workflow_backup-data"     # workflow_<name> pattern (NOT action_)
```

### 3. Arg Patterns

#### YAML Args
For tools that accept YAML configurations:

```yaml
args:
  yaml: |
    name: test-workflow
    description: "Test Workflow for scenario"
    args:
      replicas:
        type: integer
        default: 1
      image:
        type: string
        required: true
    steps:
      - id: "list-services"
        tool: "core_service_list"
```


#### Key-Value Args
For simple arg passing:

```yaml
args:
  name: "test-workflow"
  timeout: "5m"
  parallel: true
```

### 4. Validation Patterns

#### Success Validation
Basic validation - ensure the operation succeeded:

```yaml
expected:
  success: true
```

#### Content Validation
Verify response contains expected content:

```yaml
expected:
  success: true
  contains: ["created successfully", "test-workflow"]
```

What `contains` and `not_contains` compare against depends on the step's tool:

- An MCP tool (`x_<server>_<tool>`, `core_*`, `workflow_*`) is matched against the text content of
  its result, joined with spaces: the JSON text the tool returned. Plain words (`total`,
  `truncated`) or `json_path` hold up better than JSON syntax such as `'"total":'`.
- A `test_*` tool returns a plain map, and its text is the map's Go rendering
  (`fmt.Sprintf("%v", response)`, keys sorted): `map[kind:tool name:x_files_read_file server:files]`.
  The pretty JSON that `--verbose` prints is not what is compared, so
  `contains: ['"server": "files"']` never matches and `not_contains: ['"server":']` passes
  whatever the response. Write `server:files`, or use `json_path` (an array index is a path
  segment: `tools.0.server`).

#### JSON Path Validation
For structured responses:

```yaml
expected:
  success: true
  json_path:
    status: "running"
    available: true
    metadata.name: "test-workflow"
    metadata.resourceVersion: "{{ .before.metadata.resourceVersion }}"
    status.conditions.type=Ready.status: "True"
```

A dot separates path segments. In an array, `0` selects the first element and
`type=Ready` selects the first object whose `type` field equals `Ready`.
A missing match fails the assertion. Values in `expected.json_path` use the
same templates as step arguments. In the example, `before` is the ID of an
earlier step that read the object.

#### Error Validation
For testing error conditions:

```yaml
expected:
  success: false
  error_contains: ["not found", "resource does not exist"]
```

#### Absence Validation
Assert that something is *not* in the response:

```yaml
expected:
  success: true
  not_contains: ["x_server-beta_beta_tool"]
```

#### Supported expectation kinds

Every kind below means the same thing on every step, whether the step calls an
MCP tool or a `test_*` tool -- both go through one evaluator, and
`TestEveryExpectationKindIsEnforcedOnBothStepKinds` fails the build if a kind is
ever honoured on one path and dropped on the other.

| Kind | Checks |
|---|---|
| `success` | the step succeeded (or failed, when `false`), including a `success: false` payload |
| `contains` | the response text contains every listed string |
| `not_contains` | the response text contains none of the listed strings |
| `error_contains` | the error text contains every listed string |
| `json_path` | the named paths resolve to the given values |
| `json_path_max` | the named paths resolve to numbers no greater than the given limits -- a budget; the failure names the path, the measured value and the limit |
| `wait_for_state` | retry policy: re-invoke the tool until the above hold, or the timeout elapses |

`status_code` is **not** supported and is rejected at load time. Test tools that
perform HTTP put the status in their result payload, so assert it with
`json_path` instead:

```yaml
expected:
  success: true
  json_path:
    status_code: 200
```

#### There is no per-step `retry`

A step-level `retry:` block (`count`, `delay`, `backoff_multiplier`) used to be
accepted and validated, but the runner never read it -- a step declaring it got
exactly one attempt. It is now rejected at load time. `wait_for_state` covers the
same need and is the mechanism that works, so poll with it instead:

```yaml
# Wrong: rejected at load time.
expected:
  success: true
  contains: ["obo-backend"]
retry:
  count: 5
  delay: "1s"

# Right: re-invokes the tool every second for up to 30s.
expected:
  success: true
  contains: ["obo-backend"]
  wait_for_state: "30s"
```

Set `wait_for_state` *or* a step `timeout:`, not both -- two deadlines on the
same step race, and the poll should own the bound.

A poll (or any step's call) that never returns -- the budget runs out while the
call is still waiting for muster serve's response -- fails the step as
*stalled* rather than as "state not yet achieved": nothing came back to judge,
and the instance's log cannot show why a request never returned. The runner
then records where everything was: `muster serve` gets `SIGQUIT`, so its
goroutines end the instance stderr in the JSON report (`instance_logs.stderr`),
and the harness's own goroutines are stored as `harness_goroutines`. The
failure line in the CI log points at both.

#### Bounding a step's duration

A step-level `max_duration:` fails the step when its single invocation took
longer. It is the assertion for "this request is answered while background
work runs" -- a new session's first request returning while muster connects
the session's SSO servers, a listing that must not wait for a slow backend.
It is judged on the invocation the runner made, so it cannot be combined with
`expected.wait_for_state` (rejected at load time: polling would count towards
it). Leave a wide margin between the bound and the background work it proves
the step does not wait for -- a 2 s bound against a backend that takes 4 s to
connect -- so a loaded machine cannot turn the proof into a flake:

```yaml
- id: "connect-as-agent"
  tool: "test_reconnect_with_token"
  args: { token_ref: "obo-token" }
  max_duration: "2s"
  expected:
    success: true
```

#### Instance log assertions

Step expectations only see what a tool call returns. `instance_logs` is the one
expectation that sees the other side: the stdout and stderr of the `muster serve`
instance the scenario ran against, captured at debug level for the whole run and
checked once after the last step and cleanup step. It is scenario-level, not
per-step, and takes `contains` and/or `not_contains` lists and/or an
`occurrences` map (at least one is required; an empty block is rejected at
load time):

```yaml
instance_logs:
  contains: ["SSO: initSSOForSession called"]
  not_contains: ["eyJ"]   # the base64url prefix every JWT header shares
  occurrences:
    "Suspending MCPServer service my-server (spec.suspended=true)": 1
```

The typical use is proving a credential never reached the logs, so a
`not_contains` hit is reported by line number and the text of that line *up to*
the match -- never the match itself or what follows it. `occurrences` maps a
substring to the exact number of lines that must contain it: the assertion for
an action that has to happen once and only once, such as a lifecycle step the
reconciler must not repeat on its resync ticks (the harness runs instances with
a 2 s resync, so a step that waits 5 s sees at least two of them). Use
`contains` and `occurrences` sparingly: log lines are not an API, and a
scenario pinned to log wording breaks on harmless rewording.

A line can be logged after the last step answered: work a call started in the
background (the core catalogue's age-triggered rebuild) logs when it lands, and
every line reaches the capture through a pipe the harness drains
asynchronously. While a `contains` substring is missing or an `occurrences`
count is below its value, the runner keeps reading the running instance's
output, for up to ten seconds, before it evaluates the block; a scenario needs
no step that waits for background work it asserts on only in the log. An
expectation that more output cannot fix -- a `not_contains` hit, a count
already exceeded -- is reported at once.

#### Storage backend and process restart

Every store muster keeps outside the process -- the session auth store, the
capability store, the OAuth token, state and client-credential stores and the
OAuth server's own store -- follows `oauth.server.storage`. On an installation
that is Valkey, and it outlives the pod; by default a scenario's instance runs
on memory, where every store dies with the process. `pre_configuration.storage`
switches the instance to a Valkey stand-in:

```yaml
pre_configuration:
  storage:
    type: "valkey"          # one in-process miniredis per instance, on a harness port
    start_delay: "3s"       # optional: refuse connections until 3 s after muster serve started
```

The stand-in answers every command muster issues (hashes, sets, scans, expiry,
Lua scripts, pipelines) and the `CLIENT TRACKING` handshake of a valkey-go
client with client-side caching on. It is content the OAuth server needs to
mint sessions on, so a scenario with `use_as_muster_oauth_server` keeps its
bearers valid across a restart. `start_delay` models a Valkey pod that is not
scheduled yet: connects are refused until the delay passes, so a scenario can
assert which backend muster came up on (`muster_session_store_backend` via
`test_scrape_metrics`, and the serve log).

Three test tools drive the process and the store while a scenario runs:

| Tool | Args | Effect |
|------|------|--------|
| `test_restart_instance` | `crash` (optional, default false) | SIGTERMs `muster serve`, starts it again on the same configuration, ports and environment while the store and every mock server keep running, waits for readiness, and reconnects every client the scenario holds (the default one and every `test_create_user` one) with the bearer it held. Same bearer, same session: the steps after it act as the sessions that lived through a rollout, without a new sign-in. With `crash: true` the process group is SIGKILLed instead -- a force-deleted pod, a lost node, an OOM kill: no shutdown runs, nothing is drained or flushed, and every connection to a backend ends mid-request (a call a `hang` fault holds ends with it) -- and the rest is the same. Result: `pid_before`, `pid_after`, `crash`, `reconnected_users`. The instance's captured output spans both lives, so `instance_logs` sees the whole scenario. |
| `test_stop_valkey` | none | Takes the store off its port, data kept -- a Valkey pod being rescheduled while muster keeps running. Requires `storage.type: valkey`. |
| `test_start_valkey` | none | Brings the store back on its port with its data; also starts a `start_delay` store early. |

A restart scenario has three parts: build the state (sign in, list, call),
`test_restart_instance`, then assert the behaviour the new process owes the
old sessions -- a tool call that must still route, a grant that must still
be revocable, a sign-in that must still be known. What the new process must
*not* do (fall back to memory, re-run a one-shot action) is an `instance_logs`
assertion over both lives. Keep the memory default for everything else: the
stand-in is one more listener per instance, and only scenarios about
persistence or restarts learn anything from it.

#### Kubernetes mode: CRs, informers, reconciler and boot pass

An installation runs muster in Kubernetes mode: the MCPServer and Workflow
definitions are CRs read through informers, the reconciler and the
orchestrator's boot pass both drive service lifecycle, status goes to the CR's
status subresource, and the API server can be late or gone. By default a
scenario's instance runs in filesystem mode, where none of that exists.
`pre_configuration.mode: kubernetes` runs the scenario the way an installation
runs muster:

```yaml
pre_configuration:
  mode: "kubernetes"
  apiserver:
    reachable_after: "5s"   # optional: the API server refuses connections until 5 s after muster serve started
  mcp_servers:
    - name: "srv"
      config:
        type: "streamable-http"   # required: Kubernetes mode refuses stdio servers
        tools: [...]
```

The harness starts one [giantswarm/k8senv](https://github.com/giantswarm/k8senv)
control plane per `muster test` run: a kube-apiserver on kine and SQLite, no
etcd. It installs the CRDs from `helm/muster-crds/files/crds` (cached by their
hash, so a second run starts faster), and shares it between every
Kubernetes-mode scenario of the run. Each instance gets its own namespace,
its `mcp_servers` and `workflows` applied there as CRs (the same documents a
filesystem instance reads from its config directory; that directory holds no
definitions in Kubernetes mode, so a process that fell back to the filesystem
finds it empty), a kubeconfig, and `muster serve` with `kubernetes: true` and
`namespace: <its namespace>`. Between muster and the API server sits a TCP
proxy the harness owns; the kubeconfig names the proxy, so the API server can
be absent for one instance while the others keep theirs -- `reachable_after`
keeps the proxy closed for that long after the process started, the shape of
a kube-apiserver that restarted together with the muster pod.

Mock servers must be remote (`type: streamable-http` or `sse`): muster in
Kubernetes mode refuses stdio definitions, and the loader rejects such a
scenario. Use `test_patch_cr` to drive the reconciler directly. `core_events`
returns the Kubernetes Events of the instance's namespace.

The default session connects to muster with a short-lived TokenRequest JWT for
the `scenario-caller` ServiceAccount in the instance's namespace. Its audiences
are the instance's muster URL and the Kubernetes API. The harness starts
kube-apiserver through a launcher that puts a loopback issuer first, so the
token's `iss` is `https://127.0.0.1:<port>`, where the harness serves the
issuer's discovery and a copy of the API server's public keys. Muster verifies
the signature against those keys and uses that same token for the writes it
makes with the caller's identity, so `core_mcpserver_update` succeeds as this
caller. The k8senv API server authenticates the ServiceAccount and uses the
`AlwaysAllow` authorizer, so the control plane permits every authenticated
operation.

Scenarios using a mock as muster's OAuth server (`use_as_muster_oauth_server`,
including the Dex added for organizations) keep their mock-issued default
bearer. It authenticates to muster as a resource access token. A tool
requiring a caller ID token reports that the session carries no token.

The control plane needs two binaries:

- `kine`, from `MUSTER_TEST_KINE` or `PATH`. `make kine` fetches the release
  k8senv pins (a static binary, checksum-verified) into
  `~/.local/share/k8senv/kine-<version>/`.
- `kube-apiserver`, from `MUSTER_TEST_KUBE_APISERVER`, `KUBEBUILDER_ASSETS`
  (where setup-envtest puts it) or `PATH`.

Where either is missing, or the binary was built without the `k8senv` tag,
every Kubernetes-mode scenario is reported as **skipped** with that reason --
never as passed. `make test` (the go-build CI job) runs the suite without
them; `make test-envtest` (the test-envtest CI job) provisions both and runs
`muster test --mode kubernetes`. The control plane is compiled in only with
the `k8senv` build tag, which keeps k8senv and its SQLite driver out of the
release binary and its scratch image. Locally:

```bash
make kine
export KUBEBUILDER_ASSETS="$(go run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.24 use -p path)"
export MUSTER_TEST_KINE="$HOME/.local/share/k8senv/kine-v0.14.12/kine"
go build -tags k8senv -o muster-k8senv .
./muster-k8senv test --mode kubernetes --parallel 8 --base-port 21000
```

The object tools discover the kinds served by the scenario's API server.
Use a kind such as `ConfigMap` or `Workflow`, a resource name such as
`configmaps`, or a group-qualified name such as `Lease.coordination.k8s.io`.
For namespaced objects the default namespace is the instance's. With a
manifest, the step's `namespace` overrides `metadata.namespace`.

| Tool | Arguments | Result |
|------|-----------|--------|
| `test_apply` | Exactly one of `manifest` or `file`, optional `namespace` | Creates or replaces objects. A file is relative to `internal/testing/` and can contain multiple YAML documents. Returns `count` and `applied` with each kind, name and namespace in document order. A single manifest also returns the stored object's fields. |
| `test_get_cr` | `name`, optional `kind` (default `MCPServer`) and `namespace` | Reads the stored object, including metadata, data, spec and status where present. A step with `replica` reads through that replica's API server connection. |
| `test_list_crs` | `kind`, optional `namespace` and `labels` | Returns `{count, items}` in creation order, sorted by name for equal timestamps. A label map requires every entry to match. |
| `test_patch_cr` | `name`, `patch`, optional `kind` (default `MCPServer`) and `namespace` | Applies a JSON merge patch and returns the stored object. Nested objects merge and `null` removes a field. |
| `test_delete_cr` | `kind`, `name`, optional `namespace` | Requests deletion and returns `deleted: true`. Use `test_list_crs` with `wait_for_state` to wait for finalizers. |
| `test_set_apiserver_reachable` | `reachable` (boolean), optional `replica` index in the arguments | Closes or opens the selected replica's API server relay. Omitting the index changes every replica of this instance. |

`test_set_mcpserver_labels` and `test_pin_mcpserver_authorization_server` work
in both modes: they update the CR in Kubernetes mode and the definition file in
filesystem mode.

A Kubernetes-mode scenario states what the reconciler and the boot pass owe
the CRs: which services exist after a boot (`core_service_status`), what the
CR's status reads (`test_get_cr`), how often a lifecycle action ran
(`instance_logs.occurrences`), and that the client that came up is the
Kubernetes one (`instance_logs.contains: "Initialized reconciliation manager
in kubernetes mode"`, `not_contains: "falling back to filesystem mode"`).
Keep the filesystem default for everything that does not concern definitions,
their source or the API server: a Kubernetes-mode instance costs a namespace
and a proxy on the shared control plane, and only scenarios about the CR
lifecycle learn anything from it.

#### Postgres: a database per scenario

`pre_configuration.postgres: true` gives a scenario a database of its own on
the run's Postgres server:

```yaml
pre_configuration:
  postgres: true
```

The run has **one server**, started on the first scenario that asks for one
and shared by every such scenario of the run (filesystem and Kubernetes mode
alike). It comes from one of two places:

- **A running server**, named by an admin DSN: `muster test --postgres-dsn
  <dsn>`, or `MUSTER_TEST_POSTGRES_DSN`. The DSN's role must be a superuser
  (it creates a role and a database per scenario), the server Postgres 13 or
  later, its host a TCP address (the relays dial it; not a Unix socket
  directory), and the server must accept password logins of new roles there.
  This is how CI runs: the test-envtest job has a `postgres:18.7-alpine`
  container next to the build container (Postgres 18 is what CloudNativePG
  runs on the installations), and `MUSTER_TEST_POSTGRES_DSN` names it. The
  harness cannot start a server there: the architect image runs as root, and
  Postgres refuses to.
- **A server the harness starts**, when no DSN is given: `initdb` and
  `postgres` from `MUSTER_TEST_POSTGRES_BIN` (a directory, e.g.
  `/usr/lib/postgresql/18/bin` on Debian, where they are not on `PATH`) or
  `PATH`. Its data, its log (`postgres.log`) and its Unix socket are in the
  run's temporary directory, under `postgres/`; it listens on 127.0.0.1 on a
  port from the harness's port window, is tuned small (`shared_buffers`
  16MB, `max_connections` 50) and without the durability a run never needs
  (`fsync`, `synchronous_commit` and `full_page_writes` off), and is stopped
  by its PID at the end of the run. A run that was killed leaves it running;
  the next `muster test` stops it, the way it stops the instances such a run
  left behind.

With neither (or as root without a DSN) every scenario with `postgres: true`
is reported as **skipped** with the reason -- never as passed. A DSN whose
server is unreachable, or refuses the admin, fails the scenarios instead.
`make test` (the go-build CI job) has no Postgres and skips them;
`make test-envtest` runs every one of them once: the Kubernetes-mode ones with
`--mode kubernetes`, the filesystem-mode ones with `--mode filesystem
--postgres-only` (`--postgres-only` runs only the scenarios with
`postgres: true`). Locally, either path:

```bash
go build -o ./muster .

# A running server: a container (stop it by its ID afterwards)
pw="$(openssl rand -hex 16)"
id="$(docker run -d --rm -p 127.0.0.1::5432 -e POSTGRES_PASSWORD="$pw" postgres:18.7-alpine \
  -c shared_buffers=16MB -c max_connections=50 -c fsync=off -c synchronous_commit=off -c full_page_writes=off)"
port="$(docker port "$id" 5432 | cut -d: -f2)"
./muster test --postgres-only --postgres-dsn "postgres://postgres:$pw@127.0.0.1:$port/postgres?sslmode=disable"
docker stop "$id"

# A server the harness starts: initdb and postgres on PATH, or their directory
MUSTER_TEST_POSTGRES_BIN=/usr/lib/postgresql/18/bin ./muster test --postgres-only
```

Each scenario gets, created before `muster serve` starts and dropped when the
instance is destroyed (its connections ended first):

- a **database** that only its own roles may connect to;
- an **owner role**, which owns the database and its `public` schema. muster's
  migrations run as it;
- a **runtime role**, which owns nothing and may create nothing. muster's
  runtime runs as it, with what the migrations grant it. A scenario proves
  that history is append-only by what this role is refused;
- a **relay**: a TCP relay the harness owns, on a port from its window,
  between muster and the server.

`muster serve` gets two DSNs, both through the relay:
`MUSTER_POSTGRES_DSN` (the runtime role) and `MUSTER_POSTGRES_MIGRATE_DSN`
(the owner role). The harness's own environment never reaches it: a
`MUSTER_POSTGRES_DSN` set where `muster test` runs is not passed on, nor is
the admin DSN. The names are unique per scenario (`mt_<instance>_<hash>`, the
roles with `_owner` and `_muster` appended), so runs can share a server, and
a scenario's templates know them: `{{ .postgres.database }}`,
`{{ .postgres.owner_role }}` and `{{ .postgres.muster_role }}`. The database
outlives `test_restart_instance`: the new process gets the same DSNs.

Two test tools act on the database while a scenario runs:

| Tool | Args | Effect |
|------|------|--------|
| `test_query_postgres` | `sql` (required), `params` (list), `role` (`admin`, the default: the superuser; `owner`; `muster`: the runtime role) | Runs the statement in the scenario's database, straight on the server, so it works while muster is cut off. Placeholders are `$1`, `$2`, ...; without `params`, `sql` may hold several statements (one transaction), and the answer is the last one's. Answers `{rows: [{column: value}], count, affected}`: `count` is the number of rows, `affected` the command tag's row count (`INSERT 0 2` is 2). Values are JSON-friendly: integers and numerics as numbers, times as RFC 3339 in UTC, `bytea` as base64, `uuid` in its usual form, `json`/`jsonb` and arrays as JSON. A statement the role may not run fails the step with Postgres's message (`permission denied for table run_history (SQLSTATE 42501)`), for `expected.success: false` and `error_contains`. |
| `test_set_postgres_reachable` | `reachable` (bool, required) | Closes (`false`) or opens (`true`) the instance's relay: closed, every connection muster holds (runtime and migrations) breaks and its next connect is refused, so its writes are held back; open again, it connects. The server and the other scenarios' databases are untouched. Answers `{reachable, address}`. |

```yaml
steps:
  - id: "owner-creates-history"
    tool: "test_query_postgres"
    args:
      role: "owner"
      sql: "CREATE TABLE run_history (seq int PRIMARY KEY, state text); GRANT SELECT, INSERT ON run_history TO {{ .postgres.muster_role }}"
    expected: { success: true }
  - id: "runtime-may-not-rewrite-history"
    tool: "test_query_postgres"
    args: { role: "muster", sql: "UPDATE run_history SET state = 'done'" }
    expected:
      success: false
      error_contains: ["permission denied for table run_history"]
```

`harness-postgres-history-survives-cut-and-restart.yaml` is the whole
example: grants, appends, refused rewrites, a cut and a restart.

#### Faults and time

The faults an installation meets are named steps, each a mechanism rather
than a bug, and every one of them acts on the harness's own infrastructure
while `muster serve` runs untouched:

| Fault | Step or setting | What muster sees |
|-------|-----------------|------------------|
| Backend gone | `test_stop_mock_server` / `test_start_mock_server` | Connections refused for a while, then a fresh process on the same port |
| Backend redeployed | `test_redeploy_mock_server: {server, add_tools, remove_tools}` | The port never refuses; a fresh process that knows no session -- the next call with the old session id is answered 404 (a rolled pod behind the same Service). `add_tools` (`[{name, description, input_schema}]`, a tool of a name already served is replaced: a redeploy that changes a tool's schema) and `remove_tools` (`[name]`) give the new process another tool set, the roll of a new image; it announces the change to nobody, having never seen muster's session |
| Gateway in front of the backend failing | `test_set_mock_server_outage: {server, requests, status, retry_after, pings}` | An HTTP status (504 by default) for the next `requests` connection attempts, then normal service; `retry_after` seconds (default 0, none) adds a `Retry-After` header, the way a 429 or 503 names when to come back |
| Backend rolled over between anonymous and OAuth | `test_set_mock_server_auth: {server, required: true\|false}` | The same process answering anonymously, or 401 with the RFC 9728 challenge and resource metadata. The mock needs a token validator (`oauth.mock_oauth_server_ref` or `oauth.trust_issuer_ref`); `oauth.required` is its state at start |
| Backend suspended in its definition | `mcp_servers[].config.suspended: true`, `test_patch_cr` / `core_mcpserver_update` | A server muster boots with but must keep down |
| Authorization server restarted | `test_restart_mock_oauth_server: {server}` (`test_forget_oauth_registrations` for the loss alone) | A fresh process on the same port and issuer; under `mock_oauth_servers[].profile: pro` (or `forget_registrations_on_restart`) every RFC 7591 registration is gone with the old one -- an in-memory client store. The quirks of a named authorization server (GitHub, Dex, pro) are one `profile`, see "Authorization-server profiles" in oauth-testing.md |
| Valkey late at start / gone / back | `storage.start_delay`, `test_stop_valkey` / `test_start_valkey` | Connections refused until the store answers; the data kept (see "Storage backend and process restart") |
| API server late at start / gone / back | `apiserver.reachable_after`, `test_set_apiserver_reachable: false\|true` | Connections refused for this instance alone (see "Kubernetes mode") |
| Backend failing one tool's calls | `test_set_mock_tool_fault: {server, tool, fault, times, message}` | The next `times` calls of the tool (of every tool without `tool`; every call until cleared without `times`) answered by a fault: `transient` (HTTP 503, `Retry-After: 1`), `refusal` (a tool result with `isError`), `bug` (JSON-RPC -32603) or `hang` (no answer). See "Recording fakes" |
| Database gone / back | `test_set_postgres_reachable: false\|true` | Its connections cut and the next connect refused, for this instance alone (see "Postgres") |
| muster restarted | `test_restart_instance` | A new process on the stores of the old one |
| muster killed | `test_restart_instance: {crash: true}` | The same, after a SIGKILL instead of a graceful stop |

Elapsed time is the other dimension. Every instance has a **controllable
clock**: `muster serve` runs with `MUSTER_TEST_CLOCK` naming a Unix socket
the harness owns, and `test_advance_clock` moves the process's
clock forward by the requested `duration` together with the clock of every mock
authorization server of the instance and the clock the mock MCP servers
stamp the calls they record with (see "Recording fakes"), so token
lifetimes on the authorization server, muster's own timers and a recorded
call's `at` agree. The timers on that
clock are the reconnect backoff of a remote MCPServer and the orchestrator's
retry and health-probe ticks (`internal/orchestrator`,
`internal/services/mcpserver`), the age of the aggregator's core
catalogue and the capability poll that re-lists every connected server's
tools (`internal/aggregator`), and the reconciler's requeues and resync
(`internal/reconciler`): a timer that has become due fires at once when the
clock reaches its landing instant. Production binaries never see the
variable and keep the system time.

A plain advance makes one jump. Each due timer fires once at the landing
instant, even when the jump spans hours of the harness's 2 s reconciler
resyncs or 1 s retry and health ticks. Use `test_wait_idle` when the next
assertion depends on the work those timers started.

To fire each interval's timers at its own instant, pass a positive Go
duration in `step`. For example, `args: { duration: "30m", step: "1m" }`
gives a one-minute poll 30 opportunities to run and re-arm. The landings
are measured from the start of the call, with a shorter final step when
needed. Before waking any replica, the runner moves the scenario and mock
clocks to the landing. After each explicit step, including the last, it
waits for idle as `test_wait_idle` does.

The tool returns the number of `landings`, the final `offset` and the
offset of each replica in `replica_offsets`. A request that would need
more than 5000 landings is refused before any clock moves. If a replica
refuses an advance, the runner still attempts every other replica and
reports their offsets. When replica offsets differ, the mock clocks stay
at the published landing because a callback may already have used it.

By default an instance runs on `intervals: short`: the harness shortens
those timers to seconds through environment knobs (a 1 s initial backoff
capped at 3 s, 1 s retry and health ticks, a 3 s catalogue age, a 2 s
reconciler resync), so a scenario sees them act within its `wait_for_state`
budgets without touching the clock. A scenario that asserts the production
schedule itself -- the 2 min backoff cap, the 5 min catalogue age -- selects
`intervals: production` and advances the clock instead:

```yaml
pre_configuration:
  intervals: "production"   # 30 s initial backoff, 2 min cap, 30 s ticks, 5 min catalogue age

steps:
  - id: "two-minutes-pass"
    tool: "test_advance_clock"
    args: { duration: "2m" }      # the retry tick fires now if a retry is due
    expected:
      success: true
```

The reconciler's resync stays at 2 s on both schedules: scenarios on the
production one rely on it to pass within a few seconds. The capability poll keeps its
production interval of 5 min on both: shortened, it would re-list every mock
of every scenario every few seconds and count against the outage gates and
the request budgets scenarios arm; a scenario about it advances the clock.
Token expiry on the
authorization-server side is the mock's clock: `test_advance_oauth_clock`
moves it alone (with `use_mock_clock`, a clock that stands still between
advances), `test_advance_clock` moves it with muster's. The stores'
time-to-live checks -- the OAuth token stores, the capability store, Valkey's
own key expiry -- run on the system time and are not reached by the clock;
scenarios about them use short lifetimes.

A `test_restart_instance` after an advance starts the new process at the
scenario's offset (`MUSTER_TEST_CLOCK_OFFSET`), so time never runs backwards
across a restart and the new process never runs on the system time. Under
`intervals: production` a first connect that fails is retried 30 s later;
keep the default for scenarios that do not assert the production schedule.

**A frozen clock.** `pre_configuration.clock.start` (an RFC 3339 instant)
freezes the instance's clock there (`MUSTER_TEST_CLOCK_START`): `muster
serve`'s clock reads the start plus what the scenario advanced it by, and does
not follow the system time. Its timers, tickers and requeues fire only through
`test_advance_clock`, so every time muster stores on that clock is an exact
string a scenario can assert, and nothing on it happens between two steps
unless a step moves the clock. Every restart keeps the start. Mock MCP calls and mock
authorization tokens use the same frozen instants, including calls made
while an advance is in progress.

```yaml
pre_configuration:
  intervals: "production"
  clock: { start: "2026-11-23T09:00:00Z" }   # frozen; moves only by test_advance_clock

steps:
  - id: "retry-scheduled-on-the-frozen-clock"
    tool: "core_service_status"
    args: { name: "behind-gateway" }
    expected:
      json_path:
        metadata.nextRetryAfter: "2026-11-23T09:00:30Z"   # failed at the start, 30 s backoff
```

What stays on the system time does so on a frozen clock too: request
timeouts, the filesystem detector's debounce and mock HTTP request delays. The
authorization servers' tokens carry the frozen instants, while `muster
serve` checks the expiry of tokens it validates through its OAuth library on
the system time: with an authorization server, choose a start within a token
lifetime of the real time, or the tokens look expired to muster.

**Waiting for quiescence.** `test_wait_idle: {timeout}` (default 30s) returns
once `muster serve` is idle: no reconcile queued or running, no orchestrator
tick, reconnect or health probe, no capability poll listing, no change event
in the filesystem detector's debounce, no timer or ticker of its clock due and
not yet fired or fired and not yet received, and no busy probe a controller
registered answering busy. It asks the clock control socket's `idle` verb
until two answers 50 ms apart say idle, and answers `{idle: true, waited:
"<duration>"}`; at the timeout the step fails naming what was busy. Wait for
it before asserting that nothing more happens -- exactly one run, no second
call:

```yaml
  - id: "nothing-more-happens"
    tool: "test_wait_idle"
    args: { timeout: "30s" }
    expected:
      success: true
```

Idle is about work `muster serve` already has. A watch event still on its way
from the API server or a request in transit is not yet work: wait for its
effect (`wait_for_state`) first. On a clock that follows the system time idle
is a snapshot -- a tick may fall due a moment later -- so assert quiescence on
a frozen clock.

#### Recording fakes: what a backend received

Every in-process HTTP mock MCP server -- `type: streamable-http` or `sse`
under `mcp_servers`, plain or OAuth-protected -- is a recording fake of the
backend it stands for: it records every JSON-RPC message with a method that
muster sends it, requests and notifications, so a scenario asserts what
reached the edge instead of what muster says it sent. A stdio mock is a
subprocess of `muster serve`; the harness never sees its traffic, and
`test_get_mock_calls` on it fails saying so.

A recorded call carries:

| Field | What it is |
|-------|------------|
| `seq` | The server's own count, from 1, in the order it received its messages, every method together |
| `method` | The JSON-RPC method: `tools/call`, `tools/list`, `server/discover`, `initialize`, `subscriptions/listen`, `ping`, `notifications/initialized`, ... |
| `tool`, `arguments` | A `tools/call`'s tool name and arguments; only on a `tools/call` |
| `key` | The idempotency key: the string under `io.giantswarm.muster/idempotencyKey` in the call's `params._meta` (`api.IdempotencyKeyRequestMetaKey`); `""` when the call carries none |
| `meta` | The call's whole `params._meta` |
| `replica` | The calling process’s `MUSTER_REPLICA_ID` for a replicated instance on Linux, determined from its TCP socket. Empty when unavailable. |
| `principal` | For a mock with `oauth.principal_audience`, the verified Dex client ID (`azp`). For other mocks, the `sub` of the bearer the request carried, unverified: a JWT's `sub` claim, or the subject the mock authorization server issued an opaque token to; `""` when the request was anonymous |
| `at` | When the server received it, RFC 3339 in UTC, on the scenario clock: the frozen start (or the system time when no start is set) plus the current offset |
| `answered` | `ok`, or the fault that answered the call (`transient`, `refusal`, `bug`, `hang`); a `hang` stays `hang` when clearing the fault later let the call through |

The record spans the fake's whole life in the scenario: `test_stop_mock_server`
/ `test_start_mock_server`, `test_redeploy_mock_server` and
`test_restart_instance` keep it. A request the server never handled is not in
it: one an outage (`test_set_mock_server_outage`) answered at the gateway, and
on an OAuth-protected fake one answered 401 (`test_get_mock_server_rejections`
counts those).

| Tool | Args | Answers |
|------|------|---------|
| `test_get_mock_calls` | `server` (required); `method` (default `tools/call`, `"*"` for every method), `tool`, `key` (optional filters) | `{calls: [...], count, keys: {<key>: n}, max_per_key, method, server}`: the matching calls in order, how many there are, how many of them carried each idempotency key, and the most any key was carried -- `max_per_key: 1` is "each key reached the tool once", `0` when no call carried a key |
| `test_set_mock_tool_fault` | `server`, `fault` (required); `tool`, `times` (at least 1), `message` (optional) | Arms the fault for the next `times` calls of `tool` -- of every tool of the server without `tool`, every call until cleared without `times`. `{fault, tool, times, until_cleared, server, message}` |
| `test_clear_mock_tool_faults` | `server` (required); `tool` (optional) | Removes the fault of `tool`, every fault of the server without it, and lets the calls a `hang` holds through to the tool's response. `{cleared, released, tool, server, message}`: faults removed, held calls let through |
| `test_mcp_task` | `method` (required: `call`, `get`, `result`, `cancel`, `list`), `tool` and `arguments` (for `call`), `task_id` (for `get`, `result`, `cancel`) | Sends an MCP tasks request (revision 2025-11-25) as the current user's client, which mcp-go's client does not: `call` is a task-augmented `call_tool` of `tool`, the others `tasks/get`, `tasks/result`, `tasks/cancel` and `tasks/list`. A JSON-RPC error fails the step. The request's result (`{task: {taskId, status, ...}}` for `call`) |
| `test_set_mock_tool_responses` | `server`, `tool`, `responses` (required) | Replaces the tool's `responses` -- the same list of `{condition, response, error, delay, meta}` as under `mcp_servers` -- from the next call on, without telling muster: the tool list is the same, as when the world behind a real backend moves on (a board item moved, CI turned green). A redeploy keeps them. `test_add_mock_tool`, in contrast, changes the tool list and notifies. `{responses: n, tool, server, message}` |

The faults are the ways a real edge fails a caller:

- `transient`: HTTP 503 with `Retry-After: 1`, the call fails at the
  transport (the body is `message`), as a flaky backend or its gateway does.
- `refusal`: a well-formed tool result with `isError: true` and `message` --
  the backend's "no": not found, forbidden, conflict.
- `bug`: a JSON-RPC internal error (-32603) with `message`: the backend broke.
- `hang`: no answer. The request is held until its caller gives up (its
  request ends: muster cancels the call, or is killed) or the fault is
  cleared, which lets the call through to the tool's response.

A tool's own fault comes before the server-wide one; when it has answered its
`times` calls, the server-wide one answers again. Arming a tool's fault again
replaces it (a `hang` it replaces lets its held calls through). Faults survive
stops, starts and redeploys of the fake, like an outage.

A response may also carry `meta`, returned as the result's `_meta` and
rendered with the call's arguments like the response -- the way a backend
paces its caller next to the answer:

```yaml
responses:
  - response: { status: "running" }
    meta: { nextPollMs: 60000 }
```

A scenario that reads a fake asserts exact counts, before and after the
thing it is about. `mcpserver-backend-sees-crash-restart-and-capability-poll`
is the worked example: one connect and one listing per `muster serve`
process, a tool call that the process replacing a killed one does not
repeat, and one more listing once the clock passes the five-minute
capability poll. The retries of a call that carries an idempotency key read
like this:

```yaml
- id: "start-fails-twice"
  tool: "test_set_mock_tool_fault"
  args: { server: "fixture", tool: "start", fault: "transient", times: 2 }
  expected:
    success: true
# ... fixture.start is called three times with one key ...
- id: "retried-with-one-key"
  tool: "test_get_mock_calls"
  args: { server: "fixture", tool: "start" }
  expected:
    success: true
    wait_for_state: "30s"
    json_path:
      count: 3
      max_per_key: 3
      calls.0.answered: "transient"
      calls.2.answered: "ok"
```

#### Installation scale: the fixture and the budgets

An installation runs muster over 87 MCPServers -- 84 of them session-
authenticated, in families with an `instanceArg`, one member per installation
-- 282 workflows and about 450 sessions, one per forwarded bearer. Work and
state that grow with those numbers are invisible to a scenario with three
servers, so the harness carries an installation-shaped fixture and asserts
budgets over it.

The **scale fixture** (`internal/testing/fixtures/scale`) is a committed,
generated set of definitions: 87 servers (five families -- `clusters`,
`metrics`, `alerts`, `logs`, `ledger` -- on 28 installations, plus three
in-house servers without authentication), 18 distinct capability documents
shared by the family members (a member's version offers a prefix of its
family's catalogue), 282 workflows over the families' read-only tools and 450
session records. Every name is invented: installations are minerals,
hostnames end in `.invalid`, people are numbered. The generator is the source
of truth; `go generate ./internal/testing/fixtures/scale/` renders
`pre_configuration.yaml` (the harness's view) and `sessions.yaml`, and a test
fails when either drifts from the generator. Change the shape in `shape.go`,
regenerate, commit both.

A scenario boots from the fixture by naming it:

```yaml
pre_configuration:
  fixture: "scale"          # the fixture's servers, workflows and authorization servers come first
  storage: { type: "valkey" }
  mcp_servers:
    - name: "zircon-clusters"          # a fixture server: the config keys overlay that server's
      config: { connect_delay: "4s" }  # (here: one slow backend); a new name adds a server
```

The fixture brings two mock authorization servers -- `fixture-idp`, muster's
own, and `fleet-idp`, the issuer the 84 forwardToken servers trust -- and the
broker trusting the latter, so a session is one `test_mint_token` on
`fleet-idp` and one `test_reconnect_with_token`. The scenario's own
`storage`, `mode`, `intervals` and `main_config` apply as usual.

Two test tools measure what a call costs and what the store holds:

| Tool | Args | Reports |
|------|------|---------|
| `test_measure_meta_tool` | `tool` (required), `arguments`, `repeat` (1..50, default 1) | The meta-tool called through the current session, `repeat` times: `duration_ms` (median), `duration_ms_min`/`_max`, `response_bytes` (the text on the wire), and with `storage.type: valkey` the store commands the instance issued during the call -- `valkey_commands` (the fewest of the repeats, the floor a budget is about), `valkey_commands_max` and `valkey_commands_by_name` for that run -- plus `response`, the last answer decoded |
| `test_valkey_footprint` | none | The Valkey stand-in's content: `keys`, `bytes` and `prefixes` (per key-prefix segment: `cap`, `capblob`, `auth`, `token`, ...), and the capability store's shape -- `sessions`, `capability_entries`, `capability_documents`, `inline_capability_entries`, `capability_bytes`, `capability_bytes_per_session`. Needs `storage.type: valkey` |

A budget is a `json_path_max` on such a report: a hard limit with headroom
over the value measured on CI's medium executor, never "faster than last
run". A failing budget names the path, the measured value and the limit
(`json_path_max "valkey_commands": measured 177, budget 16`), and the
json_path_max bounds of a step are checked before its json_path values.

The budgets in force, each holding the line on a bug first measured on an
installation:

| Budget | Where | Measured | Limit |
|--------|-------|----------|-------|
| Warm meta-tool call, in-process (`list_tools`, `filter_tools`, `describe_tool`, `call_tool`), median | `TestScaleBudgets_WarmMetaToolCalls` in `internal/aggregator` (`make test`; not asserted under the race detector) | 1--2 ms | 100 ms |
| Store commands per warm meta-tool call, in-process | same | 2 (`HGETALL` of the session's capabilities, `HKEYS` of its auth) | 2 |
| Definition reads (API-server requests) per warm meta-tool call | same, through a client that counts the LIST/GET the Kubernetes client would issue | 0 (1 LIST at the cold start) | 0 |
| `list_tools` default page | same and the scenario `scale-fixture-budgets` | 12--14 KB | 40 KB |
| Capability-store bytes per session | same over 450 sessions (7.2 KB), the scenario over 8 (9.9 KB, the shared documents amortised over fewer sessions) | 7.2 / 9.9 KB | 16 KB / 32 KB |
| Store commands per warm meta-tool request on the wire | the scenario | 11 (the two above plus the OAuth middleware's per-request session bookkeeping: `EXPIRE`, `GET`, `HSET`, `SADD`), constant in the catalogue's size | 16 |
| A new session's first request, with two of the 84 backends four seconds slow | the scenario, `max_duration` | 14 ms | 2 s |

To add a budget: measure it with one of the two tools in a scenario that boots
from the fixture (or with the rig in `scale_rig_test.go` in Go), set the limit
with headroom over the medium executor's value, and assert it -- `json_path_max`
in the scenario, a named constant and an `assert.LessOrEqual` whose message
names the metric, the measured value and the limit in Go. Keep the fixture as
it is unless the installation's shape changes; a scenario about one server
does not need 87.

### 5. Mock Server Configuration

#### Complete Mock Server Example
```yaml
pre_configuration:
  mcp_servers:
    - name: "database-mock"
      config:
        tools:
          - name: "create_table"
            description: "Create database table"
            input_schema:
              type: "object"
              properties:
                table_name:
                  type: "string"
                  required: true
                columns:
                  type: "array"
                  items:
                    type: "object"
            responses:
              - condition:
                  table_name: "users"
                response:
                  status: "created"
                  table_id: "tbl_users_123"
                  rows: 0
                delay: "2s"
                meta:                 # optional: the result's _meta
                  nextPollMs: 60000
              - error: "table '{{ .table_name }}' already exists"

# Usage in steps:
steps:
  - id: "create-users-table"
    tool: "x_database-mock_create_table"  # Note the x_ prefix
    args:
      table_name: "users"
      columns:
        - name: "id"
          type: "integer"
        - name: "email"
          type: "string"
    expected:
      success: true
      contains: ["created", "tbl_users_123"]
```

#### A backend that is slow to connect

`connect_delay:` on an OAuth-protected mock (`config.connect_delay`, a
duration) holds every `initialize` request for that long before the mock
answers it. It stands in for a session-authenticated backend whose connect is
still in flight while a scenario's steps run -- the way to prove what muster
does with a session's requests during its SSO fan-out:

```yaml
mcp_servers:
  - name: "slow-sso"
    config:
      type: "streamable-http"
      connect_delay: "4s"
      oauth:
        required: true
        trust_issuer_ref: "workload-idp"
        forward_token: true
      tools: [...]
```

#### MCP events

A streamable-http mock declares MCP event types (SEP-3415) under
`config.events` and serves them by `events/poll` and `events/stream`; it then
declares the extension in its capabilities. Each type holds its occurrences
in order: the cursor after the n-th (from 0) is `c<n+1>`, `c0` is the start,
and a poll with a null cursor answers the cursor after the last one and no
events. A subscription's arguments filter: each must equal the data field of
the same name.

```yaml
mcp_servers:
  - name: "mail"
    config:
      type: "streamable-http"
      tools: [...]
      events:
        - name: "email.received"
          description: "Fires when an email arrives"
          delivery: ["poll", "push"]   # default; webhook may be listed, never served
          input_schema: { type: "object", properties: { from: { type: "string" } } }
          payload_schema: { type: "object" }
          next_poll_ms: 30000           # recommended in every poll result (default 1000)
          retained_from: 1              # a cursor before c1 resumes at c1, truncated
          page_size: 100                # events per poll without maxEvents
          occurrences:
            - { id: "evt-1", data: { from: "ops@example.com", subject: "hello" } }
```

Two test tools drive them through muster as the current user (the scenario
needs `protocol_version: "2026-07-28"`):

| Step | What it does |
|------|--------------|
| `test_events: {method, params}` | Sends `events/list`, `events/poll`, `events/subscribe` or `events/unsubscribe` with `params` and answers the result; a refusal fails the step with `<message> (code <code>, data <data>)` for `error_contains` |
| `test_events: {method: events/stream, params, events, heartbeats, wait, emit, then}` | Holds `events/stream` open until it delivered `events` occurrences (default 1) and `heartbeats` heartbeats, or the server ended it, at most `wait` (default 20s); answers `active`, `events`, `heartbeats`, `cursor` and `terminated`. `emit` (`{server, event, occurrences}`) makes the mock's events happen once the stream is confirmed. `then` (`[{tool, args}]`) calls tools in order once the stream is confirmed, muster's as the current user and test tools as a step would, while the stream is read; a call that cannot be made fails the step (a tool's error result does not) |
| `test_emit_mock_events: {server, event, occurrences}` | Appends occurrences to a mock's event type and wakes its streams |

The `mcp-events-*` scenarios show each of them. muster's own event types
(`core_workflow_run`, `core_schedule`, `core_tool_changed`) need no mock
events: the `mcp-events-own-*` scenarios drive them with workflow calls,
`test_advance_clock` and `test_set_mock_tool_responses`. A stream of one of
them polls while it is not waiting, and that counts as work for
`test_wait_idle`: `then: [test_wait_idle, test_advance_clock]` moves the clock
only once the stream waits for its next poll, so the advance fires it.

### 6. Resource Management

#### Unique Resource Names
Always use unique names to avoid conflicts:

```yaml
args:
  yaml: |
    name: "test-workflow-{{ scenario.name }}"  # Use scenario name for uniqueness
```

#### Comprehensive Cleanup
Always clean up resources:

```yaml
cleanup:
  - id: "delete-test-workflow"
    tool: "core_workflow_delete"
    args:
      name: "test-workflow"
    expected:
      success: true
    continue_on_failure: true
```

## Common Anti-Patterns

### ❌ What to Avoid

#### 1. Incorrect Tool Naming
```yaml
# ❌ Bad: Old workflow naming
steps:
  - id: "run-workflow"
    tool: "action_my-workflow"  # Old naming, doesn't work

# ✅ Good: Current workflow naming
steps:
  - id: "run-workflow"
    tool: "workflow_my-workflow"  # Correct workflow_ prefix
```

#### 2. Missing Mock Tool Prefix
```yaml
# ❌ Bad: Direct mock tool name
steps:
  - id: "test-mock"
    tool: "create_resource"  # Missing x_ prefix

# ✅ Good: Proper mock tool reference
steps:
  - id: "test-mock"
    tool: "x_resource-mock_create_resource"  # Correct x_<server>_<tool> pattern
```

#### 3. Inconsistent Field Names
```yaml
# ❌ Bad: Mixing old and new field names
steps:
  - name: "test-step"         # Should be 'id'
    tool: "core_test"
    args:               # Should be 'args'
      test: true

# ✅ Good: Consistent field naming
steps:
  - id: "test-step"
    tool: "core_test"
    args:
      test: true
```

#### 4. Missing Cleanup
```yaml
# ❌ Bad: No cleanup section
steps:
  - id: "create-resource"
    # ... create something but never clean it up
```

```yaml
# ✅ Good: Always include cleanup
cleanup:
  - id: "delete-resource"
    # ... proper cleanup
```

## Per-Request Headers

A step can send HTTP headers on its own requests to the muster instance with `headers:`. They
apply to that step only — same client, same MCP session as the surrounding steps, including the
`wait_for_state` polls — which is how a scenario proves per-request evaluation of a header such
as `X-muster-Toolset`: two steps on one session with different headers, then one without.

```yaml
steps:
  - id: scoped
    tool: test_call_meta_tool
    args: { tool: "list_tools" }
    headers:
      X-muster-Toolset: "preset:read-only,workflow:incident-triage"
    expected:
      success: true
      not_contains: ["x_kubernetes_delete"]

  - id: unscoped-again
    tool: test_call_meta_tool
    args: { tool: "list_tools" }
    expected:
      success: true
      contains: ["x_kubernetes_delete"]
```

Regular tool steps (`tool: x_server_tool`) carry the headers too, since they go through
`call_tool` on the same client.

## Answering URL Elicitations

The test client asks the muster instance for MCP 2025-11-25. A scenario with
`protocol_version: "2026-07-28"` makes every client it connects ask for 2026-07-28 instead, the
revision whose `input_required` answers carry elicitations. Its clients declare no elicitation
capability, so muster answers a call that needs a sign-in with its `auth_required` result. A step
with `elicitation:`, which needs that `protocol_version`, plays a person who is asked to open a
page: its requests declare `elicitation: {url: {}}`, every URL mode elicitation of an
`input_required` answer gets the step's action (`accept`, `decline` or `cancel`), and the call is
retried with the answers and the `requestState`, echoed verbatim. The expectations judge the
retry's result.

A step with `elicitation:` fails when its call asks for no input, so it cannot pass vacuously; a
step without it fails when its call asks for some. `accept` tells muster the person is done on the
page: muster then waits for its sign-in to complete, so use it for a page that is already done.
The field is not allowed on `test_*` steps, which the runner handles itself.

```yaml
protocol_version: "2026-07-28"
steps:
  - id: sign-in-declined
    tool: x_gh_whoami
    args: {}
    elicitation: decline
    expected:
      success: false
      error_contains: ["The tool did not run: the person answered decline to signing in to gh."]
```

### MCPServer labels

`pre_configuration.mcp_servers[].labels` writes `metadata.labels` on the server's MCPServer
definition — the way a chart labels the resources it ships — and
`test_set_mcpserver_labels {server, labels}` replaces them while muster runs (an empty `labels`
removes them). Together they exercise label-based toolset presets, including "a server gaining
or losing the label changes the resolution without a restart":

```yaml
pre_configuration:
  mcp_servers:
    - name: "k8s"
      labels:
        agent-platform.giantswarm.io/tool-group: infrastructure
      config:
        tools: [ ... ]
steps:
  - id: relabel
    tool: test_set_mcpserver_labels
    args: { server: "k8s", labels: { tier: "gold" } }
    expected: { success: true }
```

## Multi-User Testing

The test framework supports multi-user scenarios to verify session isolation and per-user tool visibility. This is critical for testing OAuth-protected MCP servers where different users may have access to different tools.

### Multi-User Test Tools

| Tool | Description |
|------|-------------|
| `test_create_user` | Creates a new user session with a separate MCP connection. Required arg: `name` |
| `test_switch_user` | Switches to a different user session. Required arg: `name` |
| `test_list_tools_for_user` | Lists tools visible to a specific user. Optional arg: `name` (defaults to current) |
| `test_get_current_user` | Returns the current user name and list of available users |

### Using `as_user` Field

Steps can specify which user session to execute as:

```yaml
steps:
  # Create multiple users
  - id: create-user-a
    tool: test_create_user
    args:
      name: "user-a"
    expected:
      success: true

  - id: create-user-b
    tool: test_create_user
    args:
      name: "user-b"
    expected:
      success: true

  # Execute a step as a specific user
  - id: user-a-authenticates
    as_user: "user-a"
    tool: test_simulate_oauth_callback
    args:
      server: "protected-server"
    expected:
      success: true

  # Verify different users see different tools
  - id: verify-user-a-tools
    tool: test_list_tools_for_user
    args:
      name: "user-a"
    expected:
      success: true
      contains:
        - "x_protected-server_some_tool"

  - id: verify-user-b-no-tools
    tool: test_list_tools_for_user
    args:
      name: "user-b"
    expected:
      success: true
      not_contains:
        - "x_protected-server"
```

### Multi-User Scenario Examples

See these scenarios for complete examples:
- `session-multi-user-tool-isolation.yaml` - Verifies session isolation between users
- `session-multi-user-progressive-auth.yaml` - Tests progressive tool access accumulation

## Pending Scenarios

A scenario can be written, reviewed and merged before the feature it specifies
exists. Mark it pending with the slice whose pull request makes it pass and why
it cannot pass before:

```yaml
name: "workflow-run-survives-a-restart"
pending: "giantswarm/muster#1234: workflow runs are not stored yet"
```

- A pending scenario is loaded and validated, but `muster test` does not run it:
  it is reported as `PENDING` with its reason and does not fail the run.
- It runs when the run includes pending scenarios (`--include-pending`) or names
  it (`--scenario <name>`). When it fails, it stays pending, and the report shows
  the failing step. When it passes, the run fails with "passed while marked
  pending: remove the pending marker", so the pull request that makes it pass
  also removes the marker.
- Its YAML is decoded strictly: a key the scenario format does not know fails at
  load, where a scenario that is not pending has the key silently dropped.
- Schema validation (`--validate-scenarios`, `TestCommittedScenariosValidateAgainstSchema`)
  does not check its `core_*` tools and their arguments against `schema.json`,
  since they may not exist yet. A `test_*` tool the runner does not register yet
  is a note (shown with `--verbose`), unless its name is within an edit distance
  of 2 of a registered one: that is taken for a typo and fails.
- `skip: true` stays for a scenario that is broken and ignored; `pending` is a
  specification that is not built yet.

### Keys of the instance environment

In Kubernetes mode, `replicas` starts several muster processes on the same
namespace, database (when configured) and mocks. Each process has its own MCP
endpoint, metrics port, clock socket and API server relay, and its
`MUSTER_REPLICA_ID` (`replica-<index>`), by which the recording fakes tell the
replicas' calls apart. Replica 0 starts first, and each further replica starts
once the one before it is ready.

```yaml
pre_configuration:
  mode: kubernetes
  replicas: 2
  postgres: true
  clock: {start: "2026-11-23T09:00:00Z"}
  upgrade_from: self
  resources:
    - manifest:
        apiVersion: v1
        kind: ConfigMap
        metadata: {name: settings}
        data: {mode: staging}
steps:
  - id: follower-reads-settings
    tool: test_get_cr
    replica: 1
    args: {kind: ConfigMap, name: settings}
    expected: {success: true, json_path: {data.mode: staging}}
```

- Put `replica: 1` on an MCP step to send the call to the second process.
  Calls default to replica 0. `test_scrape_metrics` also accepts a replica.
  `test_advance_clock` and `test_wait_idle` cover all replicas.
- With `upgrade_from: self`, the runner builds the checkout once with a lower
  version. With `upgrade_from: previous`, pass the previous binary to
  `muster test --upgrade-from ./muster-previous`. Without the binary, the run
  reports that scenario as skipped. `test_upgrade_instance` rolls each replica
  onto the binary under test, waiting for its replacement to become ready
  before stopping the old process. The result includes both versions and the
  old and new replica IDs.
- `resources` applies manifests in order before muster starts. Use `test_apply`
  in a step to exercise reconciliation after startup.

#### Organization principals

An entry in `pre_configuration.organizations` creates `org-<name>` and a
confidential client at the scenario's mock Dex. The client's Secret lives in
muster's namespace with keys `client-id` and `client-secret`. The default
client ID is `<name>-principal` and the default toolset is `["preset:full"]`.
Use `client_id` and `toolset` to override them.

```yaml
pre_configuration:
  mode: kubernetes
  organizations: [{name: team}]
  mcp_servers:
    - name: notes
      namespace: team
      config:
        type: streamable-http
        tools:
          - name: read
            responses: [{response: {note: hello}}]
steps:
  - id: read-note
    as_principal: team
    tool: x_org-team_notes_read
    expected: {success: true, contains: [hello]}
```

The runner sends the principal's signed Dex ID token to muster's MCP endpoint.
A mock with `config.oauth.principal_audience` requires a token for that
audience and records the verified `azp` in `calls[].principal`.

## Validation and Testing

### Schema Validation

Use the built-in validation to check scenario syntax:

```bash
# Validate a single scenario
./muster test --validate-scenario=path/to/scenario.yaml

# Validate all scenarios in a directory
./muster test --validate-scenarios=path/to/scenarios/
```

### Testing Your Scenarios

Test scenarios automatically run against isolated muster instances:

```bash
# Test a specific scenario (creates fresh muster instance automatically)
./muster test --scenario=my-scenario --verbose

# Test with debugging to see instance logs
./muster test --scenario=my-scenario --debug

# Test all scenarios in a concept category
./muster test --concept=workflow --verbose
```

**Benefits of Managed Instances:**
- Each scenario runs against a fresh muster instance
- Mock MCP servers are automatically configured and integrated
- No interference between test scenarios
- Automatic cleanup of instances and configurations
- Complete isolation ensures reliable test results

---

For complete examples implementing these patterns, see the [examples/](examples/workflow-arg-templating.yaml) directory.
For framework documentation, see [README.md](README.md).
For package details, see `internal/testing/doc.go`.
