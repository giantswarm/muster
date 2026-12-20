# Installation

muster ships as a single static binary, a container image and a Helm chart. Pick the form that
matches how it will be used.

| Form | Use it for |
|---|---|
| Release binary | A laptop: `muster serve` or `muster standalone` for an IDE, the CLI against any muster |
| Container image | muster as a service outside Kubernetes, or a custom deployment |
| Helm chart | muster as a shared service on Kubernetes, with MCP servers and workflows as custom resources |

The quick start and the how-to guides apply to all three; only the way definitions are stored
differs (files locally, custom resources on Kubernetes).

## Release binary

Every release publishes binaries for Linux, macOS and Windows on `amd64` and `arm64`, each with a
Sigstore bundle next to it.

With Homebrew on macOS or Linux, the [tap](https://github.com/giantswarm/homebrew-muster) installs
the binary with shell completions for bash, zsh and fish. Homebrew loads formulae from a
third-party tap only after the tap has been trusted:

```bash
brew trust giantswarm/muster
brew install giantswarm/muster/muster
```

`brew upgrade muster` moves to a newer release. The tap follows every release: the release
pipeline notifies it once the binaries are uploaded, and its workflow verifies each binary against
its Sigstore bundle before it regenerates the formula.

Without Homebrew, download the binary for the platform:

```bash
os="$(uname -s | tr '[:upper:]' '[:lower:]')"
arch="$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')"
curl -fsSL -o muster "https://github.com/giantswarm/muster/releases/latest/download/muster-${os}-${arch}"
chmod +x muster && sudo mv muster /usr/local/bin/
muster version
```

A specific version is under `releases/download/v<version>/`; the Windows binaries are
`muster-windows-amd64.exe` and `muster-windows-arm64.exe`.

A binary installed this way updates itself: `muster self-update` replaces it with the latest
release after verifying its bundle against a CircleCI build of `giantswarm/muster` (the shared
[`selfupdate-cosign`](https://github.com/giantswarm/selfupdate-cosign) validator, the one agentlab
and the other Giant Swarm CLIs use). A release without a bundle, or a download that does not match
its signature, is refused and the installed binary stays. `muster self-update --check` only reports
the running and the latest version, with exit status 125 when a newer one exists (for scripts). A
binary without a release version (`muster version` says `dev`) is refused: reinstall it from a
release or with `go install`. A `go build` from a checkout carries Go's pseudo-version
(`v5.23.6-0.20260915…-977012d0`) and is treated as what it is: after the tag before it, before the
tag after it. A Homebrew install is updated with `brew upgrade` instead.

```bash
muster self-update
```

Every other command starts with a one-line hint on stderr while a newer release is out -- a hint,
never a gate: an outdated muster runs every command the same. The GitHub round trip behind it is
capped at two seconds and its answer is cached for an hour under the user cache directory
(`~/.cache/muster/latest-release.json` on Linux, `~/Library/Caches/muster/` on macOS); a failed
attempt is remembered for ten minutes, so a machine without internet is not held up on every
command. `MUSTER_NO_UPDATE_CHECK=1` silences the hint (`self-update` itself always works); the
aggregator (`serve`, `standalone`), the agent and the test runner never print it, and `dev` builds
never check.

With a Go toolchain, `go install github.com/giantswarm/muster/v5@latest` builds from source.

### Running as a user service

The repository ships systemd units for a per-user aggregator that starts on login:
[`muster.service`](https://github.com/giantswarm/muster/blob/main/muster.service) and
[`muster.socket`](https://github.com/giantswarm/muster/blob/main/muster.socket). Adjust the binary
path in the service unit, then:

```bash
mkdir -p ~/.config/systemd/user
cp muster.service muster.socket ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now muster.socket muster.service
journalctl --user -u muster -f
```

The socket unit binds `127.0.0.1:8090`; clients use `muster agent --mcp-server` or connect to
`http://localhost:8090/mcp`.

## Container image

The image is `gsoci.azurecr.io/giantswarm/muster:<version>` (without a `v`), built for `amd64`
and `arm64`. It runs `muster` as its entrypoint; mount a configuration directory and bind the
aggregator to all interfaces of the container:

```bash
mkdir -p ./muster-config/mcpservers ./muster-config/workflows
cat > ./muster-config/config.yaml <<'YAML'
aggregator:
  host: 0.0.0.0
  port: 8090
YAML

docker run --rm -p 8090:8090 -v "$PWD/muster-config:/config" \
  gsoci.azurecr.io/giantswarm/muster:5.21.0 serve --config-path /config
```

Inside a container the `stdio` server type is of limited use because the server's binary would
have to be in the image; register remote servers (`streamable-http`, `sse`) instead.

## Helm chart

The chart is published in the Giant Swarm catalog. It deploys muster in *Kubernetes mode*:
`MCPServer` and `Workflow` are custom resources in the release namespace,
reconciled by muster, and the CRDs ship with the chart.

The chart installs a CiliumNetworkPolicy by default. On clusters without the Cilium CRD,
set `networkPolicy.flavor: kubernetes`. For default-deny egress, also set
`networkPolicy.kubernetes.apiServerCIDR` to the cluster's API server address range and
`networkPolicy.kubernetes.apiServerPorts` to its ports, usually `[443, 6443]`.
Its compatibility default of `0.0.0.0/0` permits all IPv4 egress on every port.
On Cilium, a Kubernetes `ipBlock` doesn't select the cluster's nodes, so it never reaches
an API server on the control-plane nodes: use the cilium flavor there.

Organizations register MCPServers at runtime, so the chart can't name the pods behind them.
`networkPolicy.mcpServerPorts` (default `[8080, 8443]`) lets muster reach every in-cluster
peer on those ports; set it to `[]` and list each backend instead (see
`networkPolicy.principalAudienceServers` and the `additionalEgress` values) for a closed
list. Both flavors reach the ingress gateway's proxies (envoy-gateway's
`app.kubernetes.io/component: proxy` pods by default) on their target ports, because the
load balancer's address is translated before egress policy applies.

On Cilium with mutual authentication, set `networkPolicy.cilium.ingressAuthenticationMode:
required`: pods that call muster must then authenticate, while kubelet probes from the host
and the remote nodes still reach the aggregator port.

```bash
helm repo add giantswarm https://giantswarm.github.io/giantswarm-catalog/
helm repo update
helm install muster giantswarm/muster --namespace muster --create-namespace
kubectl -n muster get pods
```

Register a first server and watch it come up:

```yaml
apiVersion: muster.giantswarm.io/v1alpha1
kind: MCPServer
metadata:
  name: kubernetes
  namespace: muster
spec:
  type: streamable-http
  url: https://mcp-kubernetes.example.com/mcp
```

```bash
kubectl -n muster get mcpservers
kubectl -n muster describe mcpserver kubernetes
```

In Kubernetes mode `type: stdio` is rejected: a stdio server would run as a child process of the
muster pod under its service account. Run MCP servers as their own workloads and register them
by URL.

### Reaching the endpoint

The chart creates a `ClusterIP` service on the aggregator port (`8090`). Expose it with the
chart's `ingress` values or, on clusters with the Gateway API, with `gatewayAPI` (an `HTTPRoute`
and a `BackendTrafficPolicy`). Point the CLI at it:

```bash
muster context add prod --endpoint https://muster.example.com/mcp --use
muster list mcpserver
```

### Protecting the endpoint with Dex

A shared muster runs with OAuth 2.1 protection so that every request carries a person's
identity. muster is the resource server; Dex is the identity provider and the only issuer of
identity. The values below are the minimum; `helm/muster/values-oauth-valkey-example.yaml` in
the repository is a complete example.

```yaml
muster:
  oauth:
    server:
      enabled: true
      baseUrl: https://muster.example.com
      provider: dex
      dex:
        issuerUrl: https://dex.example.com
        clientId: muster
      existingSecret: muster-oauth        # dex-client-secret, registration-token, oauth-encryption-key
      encryptionKey: true
```

```bash
kubectl -n muster create secret generic muster-oauth \
  --from-literal=dex-client-secret=<dex client secret> \
  --from-literal=registration-token="$(openssl rand -hex 32)" \
  --from-literal=oauth-encryption-key="$(openssl rand -base64 32)"
```

Dex needs a client `muster` with `https://muster.example.com/oauth/callback` as redirect URI.
Clients then log in through the browser (the CLI with `muster auth login`, IDEs through the stdio
bridge or their own OAuth support); MCP servers that trust the same Dex receive the person's
identity token when their `MCPServer` sets `auth.forwardToken: true`.

### More than one replica

Sessions, grants and OAuth state live in memory by default. For more than one replica, or to
survive a pod restart without every client logging in again, back them with Valkey. The chart also
enables `encryptionKey` by default, including with inbound OAuth disabled: muster derives the key that seals a
client's `requestState` from it, so a retry of a sign-in or a server's question can reach any replica.
Helm generates a random 32-byte key in `<fullname>-encryption-key` and reuses it on upgrades,
including when scaling down to one replica. The key has its own mount and checksum, independently
of OAuth credentials. The Secret is retained when encryption is disabled and on uninstall so
re-enabling encryption or reinstalling the same release can decrypt stored tokens.
An OAuth `existingSecret` without `oauth-encryption-key` receives a separate generated key;
the credentials Secret is never modified. A key already in that Secret remains in use. An existing
chart-owned `<fullname>-oauth` key is copied unchanged into the dedicated Secret on upgrade.
Once provisioned, a dedicated key remains authoritative even if the credentials Secret gains a key later.
`encryptionKeyValue` supplies the chart-managed key; an existing external credentials key retains
precedence until an explicit `encryptionKeySecret` is configured.
Disabling encryption is refused with multiple replicas or autoscaling above one replica.

To provide a key independently of OAuth credentials, set an explicit Secret reference. It takes
precedence over the generated key, `encryptionKeyValue` and the key in the credentials Secret:

```yaml
muster:
  oauth:
    server:
      encryptionKeySecret:
        name: muster-encryption
        key: oauth-encryption-key
```

The referenced entry holds a base64-encoded 32-byte key. A live lookup hashes its content for
`checksum/encryption-key`; `encryptionKeySecret.checksum` can supply a revision mark instead,
including through Flux `valuesFrom`. Offline render-and-apply deployments must configure an
explicit key reference because `helm template` cannot discover or preserve live key material.
Back up the key with any encrypted token storage; a missing or empty entry in an existing dedicated
Secret fails the render instead of rotating the key.

When upgrading an installation that had `encryptionKey: false`, stored tokens cannot be read
with the new key and users must sign in again. Actor bindings that cannot be decrypted are treated
as absent: actors have no credential grants until a fresh bind. Bind and unbind can replace or
remove the unreadable binding immediately without waiting for its TTL. Complete the rollout before
rebinding so all replicas use the same encryption configuration. To defer this change on a
single-replica installation, keep `encryptionKey: false` explicitly.

For shared session storage:

```yaml
replicaCount: 2
muster:
  oauth:
    server:
      storage:
        type: valkey
        valkey:
          url: valkey.muster.svc.cluster.local:6379
          existingSecret: muster-oauth   # key valkey-password
```

To keep muster away from other clients' keys on a shared Valkey, give it its own ACL user and set
`muster.oauth.server.storage.valkey.username`. Every key muster writes is under its `keyPrefix`
(default `muster:`), and it uses one pub/sub channel, `<keyPrefix>approval:{a}:completed`. With the
default prefix:

```text
ACL SETUSER muster on >PASSWORD resetkeys ~muster:* resetchannels &muster:approval:{a}:completed
  -@all +hello +client|setinfo +ping +info
  +get +set +del +exists +getdel +incr +expire +pexpire +pttl +persist +scan
  +hget +hset +hdel +hexists +hgetall +hkeys +hlen
  +sadd +srem +smembers +sismember +zadd +zrem +zrange +zcard +zremrangebyscore
  +eval +evalsha +publish +subscribe +unsubscribe +punsubscribe +sunsubscribe +discard
```

Add `+select` when `db` is not 0. `INFO` serves the family revocation index migration
([Confidential OAuth clients](../how-to/confidential-clients.md)).

A muster whose configured Valkey is unreachable at startup waits for it and exits if it does not
come; it never falls back to in-memory stores, because that would split sessions across replicas.

Workflow runs need a database to move between replicas. Without `muster.postgres`, each replica
keeps the runs it started in memory: a run is lost when its replica restarts, and the run tools of
one replica do not see another's runs. The chart does not refuse several replicas without a
database. With Postgres, any replica resumes a run whose replica stopped
([Workflow runs](../explanation/components/workflows.md#workflow-runs)):

```yaml
muster:
  postgres:
    existingSecret: muster-postgres   # keys dsn and, optionally, migrate-dsn
  workflowRuns:
    retention: 720h                   # ended runs and their history; open runs stay
```

The Secret holds the DSN of muster's runtime role under `dsn` and, recommended, the DSN of the
schema's owner under `migrate-dsn`: the owner applies the migrations at start and creates and drops
the monthly partitions of the runs' history; the runtime role then owns nothing. Change
`muster.postgres.existingSecretChecksum` with the Secret so muster restarts when the DSNs rotate.

The live key-lifecycle check installs into a disposable namespace, sends MCP requests to both
replicas, and verifies upgrades, scale-down, disabling/re-enabling encryption, external keys and
reinstall without key rotation. Set `MUSTER_HELM_TEST_PREVIOUS_CHART` to a prior unpacked chart
to also verify migration of its chart-owned OAuth key:

```bash
MUSTER_HELM_TEST_KUBECONFIG=/path/to/lab.kubeconfig \
MUSTER_HELM_TEST_IMAGE_TAG=your-image-tag \
  bash helm/muster/tests/encryption-key/run.sh
```

### Toolsets, metrics and policies

- `muster.toolsetPresets` defines named tool selections that clients reference as
  `preset:<name>` in the `X-muster-Toolset` header; see [Toolsets](../reference/toolsets.md).
- `muster.observability.metrics.prometheus.serviceMonitor.enabled: true` exposes Prometheus
  metrics and creates the `ServiceMonitor`; `prometheusRule.enabled` adds alert rules and
  `grafanaDashboard.enabled` the dashboard. `muster.observability.otel.endpoint` sends traces,
  metrics and logs to an OpenTelemetry collector. See [Observability](../explanation/observability.md).
- The network policy selects muster pods in the release namespace. It is off by default: set
  `networkPolicy.enabled: true` unless the installation supplies its own policy.
- `muster.extraCaFile` mounts additional CA certificates for MCP servers behind a private CA.

### Egress for the database

When `muster.postgres.existingSecret` names the DSN Secret, the policy allows TCP 5432 to pods labeled
`cnpg.io/cluster: muster-history` in the release namespace. Configure `networkPolicy.postgres`
to match the database behind the DSNs. For an external database, set `cidr` and `port`.
A CIDR replaces the pod selector. When changing pod label keys in Helm values, set any
unwanted default key to `null` so Helm removes it during the values merge.

### Egress for organization principals

List each in-cluster MCP backend called with `spec.auth.principalAudience` under
`networkPolicy.principalAudienceServers`. Each entry allows one TCP pod port in one namespace.
The list is empty by default. This example adds the catalog server.

```yaml
networkPolicy:
  principalAudienceServers:
    - namespace: tools
      podLabels:
        app.kubernetes.io/name: catalog
      port: 8443
```

When muster's OAuth server uses Dex, `networkPolicy.principalDex` allows the principal's
`client_credentials` request to Dex pods on their HTTPS port (5554 by default). Set its
namespace, pod labels and target port to match the issuer. For an issuer reached through
an ingress gateway, set `networkPolicy.principalDex.enabled: false` and allow the gateway path.

### Upgrades and CRDs

Helm installs the CRDs from the chart's `crds/` directory on a fresh install and does not
update them on `helm upgrade`. When a release changes the CRD schema, apply the new definitions
first:

```bash
helm show crds giantswarm/muster | kubectl apply --server-side -f -
helm upgrade muster giantswarm/muster --namespace muster
```

Flux users set `install.crds: CreateReplace` and `upgrade.crds: CreateReplace` on the
`HelmRelease` instead. The separate `muster-crds` chart is an alternative when the CRD
lifecycle should be managed as its own release.

Earlier releases shipped a `WorkflowExecution` CRD; muster now keeps workflow runs in its run
store instead. The CRD carries `helm.sh/resource-policy: keep`, so an upgrade leaves it and the
records muster wrote in the cluster. Nothing reads them any more; once you no longer need them,
`kubectl delete crd workflowexecutions.muster.giantswarm.io` removes both.

#### Organization principals without a namespace selector (6.0.0)

From 6.0.0, muster serves the MCPServers of every organization principal's namespace
(`muster.oauth.server.organizationPrincipals`), whether or not `muster.mcpServerNamespaceSelector`
or `muster.mcpServerNamespaceSelectors` selects it
([Organization principals](../reference/configuration.md#organization-principals-organizationprincipals)).
Before, an installation with organization principals and neither selector served none of the
organizations' servers, so a principal could call none of them. Upgraded, such an installation
serves servers outside muster's namespace for the first time, and muster decides
[who sees which MCP server](../reference/configuration.md#who-sees-which-mcp-server) as it does
with a selector:

- A person sees a server only when Kubernetes RBAC lets them `list`
  `mcpservers.muster.giantswarm.io` in its namespace, muster's own included. Before you upgrade,
  bind that in muster's namespace for every person who must keep seeing its servers. agent-platform
  does it with `musterMcpServerViewers`, which binds its `agent-platform:mcpserver-viewer` Role
  there.
- muster's login asks for `writesAsCaller.kubernetesAudience`, so that the API server accepts the
  session's ID token. Where no server in muster's namespace asked for that audience before, every
  session signs in to muster again once.

An installation that already sets a namespace selector, or has no organization principals, sees
no change.

## Configuration outside the chart

All chart values under `muster.*` render into `config.yaml`; the same keys work in a file for
the binary and the container. [Configuration](../reference/configuration.md) is the complete
reference, [Security](security.md) explains the token lifecycle a protected deployment runs on.
