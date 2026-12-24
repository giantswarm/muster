# muster

muster, the aggregating MCP server - one authenticated endpoint for every MCP server a platform runs, with MCPServer and Workflow custom resources

**Homepage:** <https://github.com/giantswarm/muster>

## Maintainers

| Name | Email | Url |
| ---- | ------ | --- |
| Giant Swarm | <team-bumblebee@giantswarm.io> |  |

## Source Code

* <https://github.com/giantswarm/muster>

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| enabled | bool | `true` |  |
| replicaCount | int | `1` |  |
| image.registry | string | `"gsoci.azurecr.io"` |  |
| image.repository | string | `"giantswarm/muster"` |  |
| image.pullPolicy | string | `"IfNotPresent"` |  |
| image.tag | string | `""` |  |
| imagePullSecrets | list | `[]` |  |
| nameOverride | string | `""` |  |
| fullnameOverride | string | `""` |  |
| serviceAccount.create | bool | `true` |  |
| serviceAccount.automount | bool | `false` |  |
| serviceAccount.annotations | object | `{}` |  |
| serviceAccount.name | string | `""` |  |
| rbac.create | bool | `true` |  |
| rbac.additionalSecretNamespaces | list | `[]` |  |
| rbac.mcpServerEditor.create | bool | `true` |  |
| rbac.mcpServerEditor.subjects | list | `[]` |  |
| rbac.mcpServerEditor.allowRemovingBinding | bool | `false` |  |
| rbac.approvalBinder.create | bool | `true` |  |
| rbac.approvalBinder.reviews | bool | `true` |  |
| rbac.approvalBinder.subjects | list | `[]` |  |
| rbac.approvalDecider.create | bool | `true` |  |
| rbac.approvalDecider.subjects | list | `[]` |  |
| rbac.workflowEditor.create | bool | `true` |  |
| rbac.workflowEditor.subjects[0].apiGroup | string | `"rbac.authorization.k8s.io"` |  |
| rbac.workflowEditor.subjects[0].kind | string | `"Group"` |  |
| rbac.workflowEditor.subjects[0].name | string | `"system:authenticated"` |  |
| mcpServerSecretReferences.enabled | bool | `true` |  |
| mcpServerClientSecrets.enabled | bool | `true` |  |
| procedures.admissionPolicy.enabled | bool | `true` |  |
| procedures.admissionPolicy.definitionWriters[0] | string | `"system:serviceaccount:flux-system:kustomize-controller"` |  |
| procedures.admissionPolicy.runWriters | list | `[]` |  |
| podAnnotations | object | `{}` |  |
| podLabels | object | `{}` |  |
| podSecurityContext.runAsUser | int | `1000` |  |
| podSecurityContext.runAsGroup | int | `1000` |  |
| podSecurityContext.runAsNonRoot | bool | `true` |  |
| podSecurityContext.fsGroup | int | `1000` |  |
| securityContext.readOnlyRootFilesystem | bool | `true` |  |
| securityContext.allowPrivilegeEscalation | bool | `false` |  |
| securityContext.runAsUser | int | `1000` |  |
| securityContext.runAsGroup | int | `1000` |  |
| securityContext.runAsNonRoot | bool | `true` |  |
| securityContext.seccompProfile.type | string | `"RuntimeDefault"` |  |
| securityContext.capabilities.drop[0] | string | `"ALL"` |  |
| service.type | string | `"ClusterIP"` |  |
| service.port | int | `8090` |  |
| ingress.enabled | bool | `false` |  |
| ingress.className | string | `""` |  |
| ingress.annotations | object | `{}` |  |
| ingress.hosts[0].host | string | `"muster.local"` |  |
| ingress.hosts[0].paths[0].path | string | `"/"` |  |
| ingress.hosts[0].paths[0].pathType | string | `"Prefix"` |  |
| ingress.tls | list | `[]` |  |
| gatewayAPI.enabled | bool | `false` |  |
| gatewayAPI.httpRoute.parentRefs | list | `[]` |  |
| gatewayAPI.httpRoute.hostnames | list | `[]` |  |
| gatewayAPI.httpRoute.rules | list | `[]` |  |
| gatewayAPI.httpRoute.annotations | object | `{}` |  |
| gatewayAPI.httpRoute.labels | object | `{}` |  |
| gatewayAPI.backendTrafficPolicy.enabled | bool | `false` |  |
| gatewayAPI.backendTrafficPolicy.timeout | string | `"0s"` |  |
| gatewayAPI.backendTrafficPolicy.annotations | object | `{}` |  |
| gatewayAPI.backendTrafficPolicy.labels | object | `{}` |  |
| revisionHistoryLimit | int | `3` |  |
| strategy.type | string | `"RollingUpdate"` |  |
| strategy.rollingUpdate.maxSurge | int | `1` |  |
| strategy.rollingUpdate.maxUnavailable | int | `0` |  |
| resources.limits.cpu | string | `"500m"` |  |
| resources.limits.memory | string | `"1Gi"` |  |
| resources.limits.ephemeral-storage | string | `"100Mi"` |  |
| resources.requests.cpu | string | `"100m"` |  |
| resources.requests.memory | string | `"128Mi"` |  |
| resources.requests.ephemeral-storage | string | `"50Mi"` |  |
| autoscaling.enabled | bool | `false` |  |
| autoscaling.minReplicas | int | `1` |  |
| autoscaling.maxReplicas | int | `10` |  |
| autoscaling.targetCPUUtilizationPercentage | int | `80` |  |
| podDisruptionBudget.enabled | bool | `false` |  |
| podDisruptionBudget.minAvailable | int | `1` |  |
| podDisruptionBudget.maxUnavailable | string | `nil` |  |
| volumes | list | `[]` |  |
| volumeMounts | list | `[]` |  |
| nodeSelector | object | `{}` |  |
| tolerations | list | `[]` |  |
| affinity | object | `{}` |  |
| muster.aggregator.port | int | `8090` |  |
| muster.aggregator.transport | string | `"streamable-http"` |  |
| muster.aggregator.serverReadyWait | string | `"3s"` | How long a request waits for the session's MCP servers to be ready (connected, the person's grant adopted, the tool list fresh) before it answers with what is ready, as a Go duration. It bounds the listings (list_tools, filter_tools, describe_tool, resources, prompts, call_tool with a toolset) and a call's tool resolution; what is still running finishes in the background. "0" waits without a bound. |
| muster.aggregator.sessionCatalogueTTL | string | `""` | How long a session's tool catalogue is served from the cache at most, as a Go duration (`MUSTER_SESSION_CATALOGUE_TTL`). Every input of the catalogue (the person, their sign-ins, the servers they see and their tool lists) is part of the cache key, so a change misses the cache at once; this bounds only a catalogue nothing changed. Empty keeps the binary's default of 30s. |
| muster.namespace | string | `""` |  |
| muster.debug | bool | `false` |  |
| muster.writesAsCaller.kubernetesAudience | string | `""` |  |
| muster.mcpServerNamespaceSelector | string | `nil` |  |
| muster.mcpServerNamespaceSelectors | list | `[]` |  |
| muster.platformNamespaces | list | `[]` |  |
| muster.mcpServerSelector | string | `nil` |  |
| muster.coreTools.mcpserver.readOnly | bool | `false` |  |
| muster.coreTools.mcpserver.message | string | `""` |  |
| muster.secretBinding.protectedSecrets | list | `[]` |  |
| muster.governance | object | `{}` |  |
| muster.approval | object | `{}` |  |
| muster.observations.interval.min | string | `"1s"` |  |
| muster.observations.interval.max | string | `"10m"` |  |
| muster.procedures.enabled | bool | `false` |  |
| muster.procedures.dryRun.trustedServers | list | `[]` |  |
| muster.procedures.postgres.existingSecret | string | `""` |  |
| muster.procedures.postgres.secretKey | string | `"dsn"` |  |
| muster.procedures.postgres.migrateSecretKey | string | `"migrate-dsn"` |  |
| muster.procedures.postgres.existingSecretChecksum | string | `""` |  |
| muster.toolsetPresets | object | `{}` |  |
| muster.providerApps | list | `[]` |  |
| muster.credentialProvider.enabled | bool | `false` |  |
| muster.credentialProvider.port | int | `50051` |  |
| muster.credentialProvider.gatewayIdentity | string | `""` |  |
| muster.credentialProvider.authority | string | `"muster.giantswarm.io"` |  |
| muster.credentialProvider.bindingTTL | string | `"336h"` |  |
| muster.credentialProvider.releasable | object | `{}` |  |
| muster.credentialProvider.gitUsers | object | `{}` |  |
| muster.credentialProvider.actorBearer.enabled | bool | `false` |  |
| muster.credentialProvider.actorBearer.issuer | string | `""` |  |
| muster.credentialProvider.actorBearer.jwksUrl | string | `""` |  |
| muster.credentialProvider.actorBearer.audience | string | `""` |  |
| muster.credentialProvider.actorBearer.allowPrivateIPJWKSHosts | list | `[]` |  |
| muster.credentialProvider.sessionBindings.port | int | `8091` |  |
| muster.credentialProvider.sessionBindings.onMainPort | bool | `true` |  |
| muster.credentialProvider.sessionBindings.allowedFrom | list | `[]` |  |
| muster.extraCaFile.path | string | `"/etc/muster/ca/extra-ca.pem"` |  |
| muster.extraCaFile.secret.name | string | `""` |  |
| muster.extraCaFile.secret.key | string | `"ca.pem"` |  |
| muster.outbound.privateHosts | list | `[]` |  |
| muster.outbound.proxy.httpsProxy | string | `""` |  |
| muster.outbound.proxy.httpProxy | string | `""` |  |
| muster.outbound.proxy.noProxy | string | `""` |  |
| muster.outbound.interceptingProxyCA.path | string | `"/etc/muster/intercepting-proxy-ca/ca.pem"` |  |
| muster.outbound.interceptingProxyCA.secret.name | string | `""` |  |
| muster.outbound.interceptingProxyCA.secret.key | string | `"ca.pem"` |  |
| muster.oauth.mcpClient.enabled | bool | `false` |  |
| muster.oauth.mcpClient.clientAssertionKeyVersion | int | `1` |  |
| muster.oauth.mcpClient.publicUrl | string | `""` |  |
| muster.oauth.mcpClient.clientId | string | `""` |  |
| muster.oauth.mcpClient.callbackPath | string | `"/oauth/proxy/callback"` |  |
| muster.oauth.mcpClient.cimd.path | string | `"/.well-known/oauth-client.json"` |  |
| muster.oauth.mcpClient.cimd.scopes | string | `""` |  |
| muster.oauth.mcpClient.postLoginRedirectAllowlist | list | `[]` |  |
| muster.oauth.mcpClient.tokenExchange.allowPrivateIP | bool | `false` | Deprecated: list the hosts in allowPrivateIPTokenEndpointHosts. Lets every token endpoint resolve to any private, loopback or link-local address and overrides allowPrivateIPTokenEndpointHosts. Implied when extraCaFile is set and no host is listed. Still accepted; logs a startup warning. |
| muster.oauth.mcpClient.tokenExchange.allowPrivateIPTokenEndpointHosts | list | `[]` | Token endpoint hostnames that may resolve to RFC 1918 or RFC 4193 addresses: a remote Dex behind an internal-only load balancer. ID-JAG needs no entry for muster's own Dex or the MCP server. Loopback and link-local stay refused, and every other host keeps the SSRF guard. Exact match, no port, no wildcard. With extraCaFile the listed hosts also trust that CA; with extraCaFile and no host listed every token endpoint may resolve to any private address (warned). Example:   - dex.example.internal |
| muster.oauth.server.enabled | bool | `false` |  |
| muster.oauth.server.acknowledgeUnauthenticatedExposure | bool | `false` | Publish muster through ingress or gatewayAPI while enabled is false. Without OAuth every request is served as the synthetic default-user, so the chart refuses to render an Ingress or HTTPRoute unless this is set. Only for a deliberately unauthenticated install behind a trusted proxy that authenticates every request itself. |
| muster.oauth.server.baseUrl | string | `""` |  |
| muster.oauth.server.allowedOrigins | string | `""` | Comma-separated browser origins allowed to call the MCP transports. Same-origin and requests without Origin are allowed. Other Origins log DEPRECATED without changing the response during the overlap. List exact origins with no path; wildcards and null are not allowed. |
| muster.oauth.server.provider | string | `"dex"` |  |
| muster.oauth.server.dex.issuerUrl | string | `""` |  |
| muster.oauth.server.dex.clientId | string | `""` |  |
| muster.oauth.server.dex.clientSecret | string | `""` |  |
| muster.oauth.server.dex.connectorId | string | `""` |  |
| muster.oauth.server.dex.identityCheckConnectors | list | `[]` |  |
| muster.oauth.server.dex.allowPrivateIPJWKS | bool | `false` | Deprecated: let the JWKS fetch that validates forwarded ID tokens (trustedAudiences) reach any private, loopback or link-local address. Without it the Dex issuer host may still resolve to an RFC 1918 or RFC 4193 address, so remove it unless Dex resolves to loopback or link-local. Logs a startup warning. |
| muster.oauth.server.dex.allowPrivateIPOIDC | bool | `false` | Deprecated: the former name of allowPrivateIPJWKS; either true value enables it. Logs a startup warning. |
| muster.oauth.server.google.clientId | string | `""` |  |
| muster.oauth.server.google.clientSecret | string | `""` |  |
| muster.oauth.server.existingSecret | string | `""` |  |
| muster.oauth.server.existingSecretChecksum | string | `""` |  |
| muster.oauth.server.storage.type | string | `"memory"` |  |
| muster.oauth.server.storage.valkey.url | string | `""` |  |
| muster.oauth.server.storage.valkey.username | string | `""` |  |
| muster.oauth.server.storage.valkey.password | string | `""` |  |
| muster.oauth.server.storage.valkey.tls.enabled | bool | `false` |  |
| muster.oauth.server.storage.valkey.keyPrefix | string | `"muster:"` |  |
| muster.oauth.server.storage.valkey.db | int | `0` |  |
| muster.oauth.server.storage.valkey.tracing | bool | `false` |  |
| muster.oauth.server.storage.valkey.existingSecret | string | `""` |  |
| muster.oauth.server.storage.valkey.existingSecretChecksum | string | `""` |  |
| muster.oauth.server.storage.valkey.secretKeyPassword | string | `"valkey-password"` |  |
| muster.oauth.server.initialAccessToken | string | `""` | Shared secret a client must present at the DCR endpoint to register. Supply via existingSecret (key: registration-token) in production so the value never appears in Helm release history. |
| muster.oauth.server.registrationToken | string | `""` | Deprecated: use initialAccessToken. The new key wins when both are set. |
| muster.oauth.server.allowPublicClientRegistration | bool | `false` |  |
| muster.oauth.server.enableClientManagementEndpoint | bool | `false` |  |
| muster.oauth.server.encryptionKey | bool | `true` |  |
| muster.oauth.server.encryptionKeyValue | string | `""` |  |
| muster.oauth.server.encryptionKeySecret.name | string | `""` |  |
| muster.oauth.server.encryptionKeySecret.key | string | `"oauth-encryption-key"` |  |
| muster.oauth.server.encryptionKeySecret.checksum | string | `""` |  |
| muster.oauth.server.trustedPublicRegistrationSchemes | list | `[]` |  |
| muster.oauth.server.trustedPublicRegistrationRedirectURIs | list | `[]` |  |
| muster.oauth.server.enableCIMD | bool | `true` |  |
| muster.oauth.server.allowLocalhostRedirectURIs | bool | `true` | Deprecated, no effect: loopback redirect URIs are always allowed on any port (RFC 8252 §7.3). Accepted so existing values keep rendering; removed in v5.64.0, scheduled for 2027-02-17. |
| muster.oauth.server.providerTokenRefreshThreshold | string | `""` | How much lifetime the provider (Dex) token muster holds for a user must have left before muster hands it out as is; a token closer to its expiry is refreshed at the provider first. Governs the token forwarded to downstream servers and the one a client's refresh returns. Raise it when a caller needs a forwarded token that outlives a long operation (e.g. "25m" for agent turns of 20 minutes); keep it below the provider's token lifetime (Dex idTokens, 30m by default), or every request refreshes at the provider. Go duration of at least 1s. Empty: the mcp-oauth default of 5m. |
| muster.oauth.server.allowPrivateIPClientMetadata | bool | `false` | Deprecated: pin the clients in preRegisteredClientMetadata. Lets every CIMD client_id URL resolve to a private, loopback or link-local address. Still accepted; logs a startup warning. |
| muster.oauth.server.allowPrivateIPClientMetadataHosts | list | `[]` | Deprecated: pin the clients in preRegisteredClientMetadata; a pinned client needs no fetch. Lets the listed CIMD client_id hosts resolve to an RFC 1918 or RFC 4193 address. Still accepted; logs a startup warning. |
| muster.oauth.server.preRegisteredClientMetadata | list | `[]` | Pinned Client ID Metadata Documents for this installation (CIMD draft 03 section 9.2): a pinned client is served from its document here and never fetched. Use it for a client on a private address (klaus-gateway's agentgateway.<domain>/auth/slack/client.json) or behind an egress proxy that allows by domain. Pin only a document reviewed against its live URL. Each entry is the document with its JSON field names (client_id, redirect_uris, ...). |
| muster.oauth.server.preRegisterPublicClients | bool | `false` | Also pin the public clients in publicClientMetadata (claude.ai, Claude Code, VS Code), so muster never fetches their documents. Needed where egress goes through a proxy that allows by domain. |
| muster.oauth.server.publicClientMetadata | list | `[{"client_id":"https://claude.ai/oauth/mcp-oauth-client-metadata","client_name":"Claude","client_uri":"https://claude.ai","grant_types":["authorization_code","refresh_token","urn:ietf:params:oauth:grant-type:jwt-bearer"],"redirect_uris":["https://claude.ai/api/mcp/auth_callback"],"response_types":["code"],"token_endpoint_auth_method":"none"},{"client_id":"https://claude.ai/oauth/claude-code-client-metadata","client_name":"Claude Code","client_uri":"https://claude.ai","grant_types":["authorization_code","refresh_token"],"redirect_uris":["http://localhost/callback","http://127.0.0.1/callback"],"response_types":["code"],"token_endpoint_auth_method":"none"},{"application_type":"native","client_id":"https://vscode.dev/oauth/client-metadata.json","client_name":"Visual Studio Code","client_uri":"https://vscode.dev/product","grant_types":["authorization_code","refresh_token","urn:ietf:params:oauth:grant-type:device_code"],"logo_uri":"https://code.visualstudio.com/assets/branding/code-stable.png","redirect_uris":["http://127.0.0.1:33418/","https://vscode.dev/redirect"],"response_types":["code"],"token_endpoint_auth_method":"none"},{"application_type":"native","client_id":"https://insiders.vscode.dev/oauth/client-metadata.json","client_name":"Visual Studio Code","client_uri":"https://insiders.vscode.dev/product","grant_types":["authorization_code","refresh_token","urn:ietf:params:oauth:grant-type:device_code"],"logo_uri":"https://code.visualstudio.com/assets/branding/code-stable.png","redirect_uris":["http://127.0.0.1:33418/","https://insiders.vscode.dev/redirect"],"response_types":["code"],"token_endpoint_auth_method":"none"}]` | The public clients' documents, as fetched from their client_id URLs. Pinned only when preRegisterPublicClients is true. Override an entry here if a live document changed before a chart release carries it. |
| muster.oauth.server.restrictClientMetadata | bool | `false` | Accept a URL client_id only when it is pinned or its host is in clientMetadataHosts; every other one is refused before any DNS lookup. Needs at least one pin or host. |
| muster.oauth.server.clientMetadataHosts | list | `[]` | Hosts whose documents restrictClientMetadata still lets muster fetch, under the SSRF guard (no private-address allowance). Exact hostnames. Requires restrictClientMetadata. |
| muster.oauth.server.allowPrivateIPRedirectURIs | bool | `false` | Deprecated: list the hosts in allowPrivateIPRedirectURIHosts. Lets every redirect URI resolve to a private address and overrides allowPrivateIPRedirectURIHosts. Still accepted; logs a startup warning. |
| muster.oauth.server.allowPrivateIPRedirectURIHosts | list | `[]` | The host-scoped alternative to allowPrivateIPRedirectURIs: a redirect URI may resolve to an RFC 1918 or RFC 4193 address only when its hostname is listed (exact match, no port, no wildcard). allowPrivateIPRedirectURIs overrides it. Default: empty. Example:   - agentgateway.internal.example |
| muster.oauth.server.trustedAudiences | list | `[]` | ------------------------------------------------------------------------- OIDC client IDs (audiences) whose JWTs muster accepts directly as bearer tokens without the client completing muster's own OAuth flow.  The token's aud claim must match one of these values and the signature must validate against the provider's JWKS. SECURITY: only list client IDs you fully trust. |
| muster.oauth.server.trustedIssuers | list | `[]` |  |
| muster.oauth.server.delegation.actorToken.enabled | bool | `false` |  |
| muster.oauth.server.delegation.actorToken.audience | string | `""` |  |
| muster.oauth.server.delegation.actorToken.expirationSeconds | int | `3600` |  |
| muster.oauth.server.organizationPrincipals | list | `[]` |  |
| muster.oauth.server.principalAudiences | list | `[]` |  |
| muster.oauth.server.tokenExchangeBroker | object | `{}` |  |
| muster.oauth.server.trustedProxyCIDRs | list | `[]` |  |
| muster.oauth.server.clientSecretFailureLimit | bool | `false` |  |
| muster.oauth.server.resourceIdentifier | string | `""` |  |
| muster.observability.otel.endpoint | string | `""` |  |
| muster.observability.otel.protocol | string | `"grpc"` |  |
| muster.observability.otel.headers | string | `""` |  |
| muster.observability.otel.resourceAttributes | string | `""` |  |
| muster.observability.metrics.exporter | string | `""` |  |
| muster.observability.metrics.prometheus.port | int | `9464` |  |
| muster.observability.metrics.prometheus.serviceMonitor.enabled | bool | `false` |  |
| muster.observability.metrics.prometheus.serviceMonitor.interval | string | `""` |  |
| muster.observability.metrics.prometheus.serviceMonitor.labels | object | `{}` |  |
| muster.observability.metrics.prometheus.prometheusRule.enabled | bool | `false` |  |
| muster.observability.metrics.prometheus.prometheusRule.labels | object | `{}` |  |
| muster.observability.profiling.bindAddress | string | `""` |  |
| muster.observability.grafanaDashboard.enabled | bool | `false` |  |
| muster.observability.grafanaDashboard.namespace | string | `""` |  |
| muster.observability.grafanaDashboard.folder | string | `"muster"` |  |
| muster.observability.grafanaDashboard.giantswarm.enabled | bool | `false` |  |
| muster.observability.grafanaDashboard.giantswarm.organization | string | `"Giant Swarm"` |  |
| muster.observability.grafanaDashboard.labels | object | `{}` |  |
| muster.observability.grafanaDashboard.annotations | object | `{}` |  |
| crds.install | bool | `false` |  |
| crds.annotations."helm.sh/resource-policy" | string | `"keep"` |  |
| networkPolicy.enabled | bool | `false` | Install the network policy for the selected flavor. Off by default: an installation turns it on once its destinations below are set. |
| networkPolicy.flavor | string | `"cilium"` |  |
| networkPolicy.labels | object | `{}` |  |
| networkPolicy.annotations | object | `{}` |  |
| networkPolicy.postgres | object | `{"cidr":"","namespace":"","podLabels":{"cnpg.io/cluster":"muster-history"},"port":5432}` | Destination for run history, used only with durable runs and a Postgres Secret. |
| networkPolicy.postgres.cidr | string | `""` | External database CIDR. When set, this replaces namespace and podLabels. |
| networkPolicy.postgres.namespace | string | `""` | Database pod namespace. An empty value uses the Helm release namespace. |
| networkPolicy.postgres.podLabels | object | `{"cnpg.io/cluster":"muster-history"}` | Labels of the database pods. The default selects a CloudNativePG cluster. |
| networkPolicy.principalDex | object | `{"enabled":true,"namespace":"dex","podLabels":{"app.kubernetes.io/name":"dex"},"port":5554}` | Direct Dex token endpoint for client_credentials when muster uses Dex as its OAuth provider. Set enabled to false when the issuer is reached through an ingress gateway. |
| networkPolicy.principalAudienceServers | list | `[]` | In-cluster MCP servers muster calls with spec.auth.principalAudience. Give each backend its own namespace, pod labels and TCP target port. |
| networkPolicy.mcpServerPorts | list | `[8080,8443]` | TCP ports muster may reach on every in-cluster peer. Organizations register MCPServers at runtime, so the chart can't name their pods; these ports cover the backends behind them. An empty list removes the rule. |
| networkPolicy.outboundProxy | object | `{"cidr":"","enabled":false,"namespace":"","podLabels":{},"port":3128}` | Egress to the internet through the outbound proxy (muster.outbound.proxy) only. When enabled, the rule that lets muster reach any public address on 80 and 443 is replaced by a rule to the proxy below: muster then reaches the proxy, DNS, the Kubernetes API and the in-cluster destinations of the rules above, and no other address. Needs networkPolicy.enabled and muster.outbound.proxy.httpsProxy; the kubernetes flavor also needs kubernetes.apiServerCIDR narrower than 0.0.0.0/0. A host listed in muster.outbound.proxy.noProxy is dialled directly: allow it with additionalEgress, or it is cut off. Name the proxy by cidr, or by namespace (empty: the release namespace) and podLabels, with its TCP port. See docs/operations/outbound.md. |
| networkPolicy.cilium.allowClusterIngress | bool | `false` |  |
| networkPolicy.cilium.ingressAuthenticationMode | string | `""` | Cilium mutual authentication required of the pods that call muster: empty or "required". When set, kubelet probes from the host and the remote nodes still reach the aggregator port without it. |
| networkPolicy.cilium.ingressGateway.endpointSelector."k8s:io.kubernetes.pod.namespace" | string | `"envoy-gateway-system"` |  |
| networkPolicy.cilium.ingressGateway.endpointSelector."app.kubernetes.io/component" | string | `"proxy"` |  |
| networkPolicy.cilium.ingressGateway.ports[0] | int | `10080` |  |
| networkPolicy.cilium.ingressGateway.ports[1] | int | `10443` |  |
| networkPolicy.cilium.additionalEgress | list | `[]` |  |
| networkPolicy.kubernetes.apiServerCIDR | string | `"0.0.0.0/0"` | Set this to the API server address range before using default-deny egress. The compatibility default allows all IPv4 destinations on every port. |
| networkPolicy.kubernetes.apiServerPorts | list | `[]` | TCP ports of apiServerCIDR, usually 443 and 6443. Empty allows every port. On Cilium an ipBlock doesn't select the cluster's nodes, so it never reaches an API server on the control-plane nodes: use the cilium flavor there. |
| networkPolicy.kubernetes.ingressGateway | object | `{"namespace":"envoy-gateway-system","podLabels":{"app.kubernetes.io/component":"proxy"},"ports":[10080,10443]}` | The in-cluster ingress gateway that fronts Dex, OIDC and HTTP MCP servers, reached on its target ports after the load balancer's address is translated. Set to null to remove the rule. |
| networkPolicy.kubernetes.clusterCIDR | string | `""` |  |
| networkPolicy.kubernetes.worldExcludedCIDRs[0] | string | `"10.0.0.0/8"` |  |
| networkPolicy.kubernetes.worldExcludedCIDRs[1] | string | `"172.16.0.0/12"` |  |
| networkPolicy.kubernetes.worldExcludedCIDRs[2] | string | `"192.168.0.0/16"` |  |
| networkPolicy.kubernetes.worldExcludedCIDRs[3] | string | `"169.254.0.0/16"` |  |
| networkPolicy.kubernetes.additionalEgress | list | `[]` |  |

## MCP server types

`MCPServer` resources support `type: streamable-http` and `type: sse` in a
deployed muster. Both reach the MCP server over HTTP, so the server runs as its
own workload with its own identity and its own RBAC.

`type: stdio` is **CLI-only** and is rejected by this deployment. A stdio server
is started as a subprocess of the muster process, so accepting one here would
let anyone who may write `MCPServer` resources execute code inside the muster
pod as muster's ServiceAccount. muster refuses it in three places:

* `mcpserver_validate`, `mcpserver_create`, and `mcpserver_update` fail the tool
  call with a message naming the remote alternatives.
* a stdio `MCPServer` applied straight through the API server (bypassing the
  aggregator) is reconciled to `status.state: Failed` with the same message,
  and no subprocess is started.
* the service layer refuses to build a stdio client at all.

stdio keeps working when muster runs as a local CLI (`muster serve` against a
config directory), which is what it exists for. To use an existing stdio MCP
server from a deployed muster, run it as a Deployment behind a Service and
register it with `type: streamable-http`.

## Who should hold mcpserver-editor and workflow-editor

Session-initiated writes to `MCPServer` and `Workflow` resources go through the
Kubernetes API **as the calling user** (writes-as-caller), so Kubernetes RBAC is
the authorization gate. The chart ships that gate as two namespaced Role +
RoleBinding pairs in muster's install namespace:

* `mcpserver-editor` — create/update/patch/delete on `mcpservers`, and
  create (only) on `secrets` for a connector's client entered in the portal
  (`rbac.mcpServerEditor`); the `mcpServerClientSecrets` policy holds that
  create to such client Secrets for a writer who may not get Secrets
* `workflow-editor` — create/update/patch/delete on `workflows`
  (`rbac.workflowEditor`)

These grants are wider than they read, because the aggregator is **shared**:
a registered MCP server is visible to every user of the instance, and other
users' sessions are routed through it. A workflow authored by one user is
listed for and runnable by others.

Pick the bindings' subjects to match how the instance is used:

* **Shared / multi-team installs** should narrow `subjects` to an admin group,
  so only platform administrators curate what everyone else is exposed to.
* **Single-team installs**, where every authenticated SSO user is trusted to
  register servers and author workflows, may bind `system:authenticated`.

Whoever holds `mcpserver-editor` is a **connector admin**: they set a connector's
tool approval (`spec.approval`) and may let an agent skip a tool's `Ask` (see
[tool approval](../../docs/how-to/mcp-server-management.md#tool-approval)).
`rbac.mcpServerEditor.subjects` therefore binds **nobody by default**: the Role
ships, the RoleBinding renders only for a non-empty list. Name the connector
admins there (an admin group, or `system:authenticated` for the chart's earlier
"everyone registers" behaviour).

- **Upgrading** from a chart that bound `system:authenticated`: with `subjects`
  empty the render fails while the cluster still holds the old RoleBinding. Set
  `subjects`, or `rbac.mcpServerEditor.allowRemovingBinding: true` to drop it.
- `workflow-editor` still defaults to `system:authenticated`; an empty
  `rbac.workflowEditor.subjects` fails the render.
- To manage the grants out of band, set `rbac.mcpServerEditor.create: false` /
  `rbac.workflowEditor.create: false` and bind the verbs yourself.

## Approval permissions (muster-approval-binder, muster-approval-decider)

Both Roles are bound to nobody by default, live in muster's namespace
(`muster.namespace`, default the release namespace) and are checked by muster with
a `TokenReview` of the caller's projected ServiceAccount token (audience `muster`)
and a `LocalSubjectAccessReview`. The chart grants muster's ServiceAccount `create`
on `localsubjectaccessreviews` in that namespace and on `tokenreviews` (a
ClusterRole `<fullname>-<release namespace>-token-reviewer`, the API is
cluster-scoped), controlled by `rbac.approvalBinder.reviews`.

| Role | Verb on `toolapprovals` (group `muster.giantswarm.io`) | Allows | Bind |
|---|---|---|---|
| `muster-approval-binder` (`rbac.approvalBinder.subjects`) | `bind` | sending an agent's per-entry settings, `default` and grant marks with a Session binding | agent-manager's ServiceAccount only |
| `muster-approval-decider` (`rbac.approvalDecider.subjects`) | `decide` | a trusted client (`approval.trustedClients`) deciding a person's approvals and requesting sign-in handoff tickets, with the person's bearer plus the `X-Muster-Approval-Client` token | the trusted client backend's ServiceAccount only (the portal) |

Every subject bound to the binder is trusted to send grant marks, and every subject
bound to the decider can approve for any person whose token it holds. Never bind a
group "to make it work".

## Durable runs RBAC

When `muster.procedures.enabled` is true (the default) and `rbac.create` is true,
the chart grants muster's ServiceAccount:

* Through the `ClusterRole`: `get`, `list`, `watch` on `procedures`,
  `procedureruns`, `triggers` and `queues`; `get` and `list` on `observations`
  (a new term reads back the Observations it published); `update` and `patch`
  on `procedures` and `procedureruns` (for finalizers, child cancellation and
  the run cancel tool); `get`, `update`, `patch` on `procedures/status`,
  `procedureruns/status` (also the run signal tool), `triggers/status` and
  `queues/status`; and the writes it makes in the namespaces it drives:
  `create` on `procedureruns` for triggered, child and tool-started runs,
  `create` and `delete` on `observations` and `update` on `observations/status`.
  muster drives its own namespace and each organization namespace configured in
  `muster.oauth.server.organizationPrincipals`, and no other: the engine scopes
  these writes by principal. The chart binds nothing in an organization's
  namespace, since a platform may refuse a RoleBinding there to another
  namespace's ServiceAccount.
* Through the `<fullname>-leader-election` `Role` and `RoleBinding` in
  `muster.namespace`: `get`, `create`, `update` on `leases` (`coordination.k8s.io`).

## Rolling on credential rotation

Token encryption and a shared requestState sealing key are enabled by default, even with inbound OAuth
disabled. The chart generates a random 32-byte key in `<fullname>-encryption-key`, with its own mount
and checksum. It reuses that key through Helm/Flux upgrades and retains the Secret while encryption
is disabled and on uninstall. Multiple replicas and autoscaling above one replica require encryption.

OAuth credentials and encryption keys have separate lifecycles. An `existingSecret` without a key
receives a dedicated generated key; the chart never modifies the external Secret. A key already in
the external credentials Secret remains in use, while a chart-owned `<fullname>-oauth` key is copied
unchanged into the dedicated Secret on upgrade. An existing dedicated key takes precedence over
automatic detection in the credentials Secret. `encryptionKeyValue` supplies the chart-managed key.

`muster.oauth.server.encryptionKeySecret.name` explicitly selects an external key Secret, with `.key`
defaulting to `oauth-encryption-key`. It overrides all automatic selection and inline key values.
`checksum/encryption-key` hashes the selected key during a live render, or uses
`encryptionKeySecret.checksum` when supplied. Change that mark with an external key rotation; Flux
can feed it through `valuesFrom`. A missing or empty key in an existing dedicated Secret fails the render.

Upgrades from `encryptionKey: false` require fresh sign-ins because stored tokens are unreadable with
the new key. Unreadable actor bindings grant no credentials and are treated as absent; bind and unbind
can replace or remove them without waiting for their TTL. Complete the rollout before rebinding.
Single-replica installations can explicitly retain `encryptionKey: false` to defer that transition.

Key reuse uses Helm's cluster-connected `lookup`: offline `helm template` renders generate a fresh key.
Use Helm install/upgrade or Flux helm-controller to preserve it; for render-and-apply deployment, supply
an externally managed key. Restore the encryption key with any backup of encrypted token storage.

muster reads its OAuth credentials (the Dex or Google client secret, the registration token, the token
encryption key), the Valkey password and the Postgres DSNs of durable runs from Secrets projected into the
pod at start and never again. The pod template carries a checksum over them beside `checksum/config`, so a
rotated credential restarts muster:

- With `muster.oauth.server.existingSecret` empty the chart renders the Secret `<fullname>-oauth` from the
  values; `checksum/oauth-secret` is the SHA-256 of that Secret's data and follows every change of those
  values, an inline Valkey password included.
- With `muster.oauth.server.existingSecret` set the chart cannot read the Secret; `checksum/oauth-secret` is
  `muster.oauth.server.existingSecretChecksum` verbatim. A Valkey password in a Secret of its own
  (`muster.oauth.server.storage.valkey.existingSecret`) is marked the same way by
  `muster.oauth.server.storage.valkey.existingSecretChecksum`, rendered as `checksum/valkey-secret`, and the
  Postgres DSNs (`muster.procedures.postgres.existingSecret`) by
  `muster.procedures.postgres.existingSecretChecksum`, rendered as `checksum/postgres-secret`. Change the
  mark in the same change that rotates the Secret (a hash over the new data, a counter, a date); a Flux
  `HelmRelease` can feed it from a Secret or ConfigMap key through a `valuesFrom` entry with `targetPath`, so it
  changes with the rotation on its own. While a mark is empty, a rotation of that Secret alone leaves the
  running muster on the old values.

## CRD lifecycle

This chart owns its CRDs. They live in the Helm 3 `crds/` directory, so
`helm install` creates them and `helm upgrade` never touches them again. The
`crds.install` and `crds.annotations` values are an inert shim from an earlier
design and change nothing.

Two supported ways exist to upgrade the CRDs with the app:

* Flux: set `install.crds` and `upgrade.crds` to `CreateReplace` on the muster
  `HelmRelease`. This is the default path on Giant Swarm installations.
* Plain Helm: install the standalone `muster-crds` chart before this one, then
  upgrade it first on every release. Its CRDs are templated, so they upgrade.
  See `helm/muster-crds/README.md`.
