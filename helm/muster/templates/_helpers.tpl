{{/*
Expand the name of the chart.
*/}}
{{- define "muster.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "muster.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label. A label value is at
most 63 characters and begins and ends alphanumeric: the cut of a long version
(a branch build's <version>-dev.<branch>.<date>.<time>.<sha>, or the
<version>+<digest> helm-controller installs) can land on any run of ".", "_"
(from "+") and "-", so the whole run is trimmed.
*/}}
{{- define "muster.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimAll "-._" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "muster.labels" -}}
helm.sh/chart: {{ include "muster.chart" . }}
{{ include "muster.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
application.giantswarm.io/team: {{ index .Chart.Annotations "io.giantswarm.application.team" | quote }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "muster.selectorLabels" -}}
app.kubernetes.io/name: {{ include "muster.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the name of the service account to use
*/}}
{{- define "muster.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "muster.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Create the namespace for muster resource discovery
*/}}
{{- define "muster.namespace" -}}
{{- .Values.muster.namespace | default .Release.Namespace }}
{{- end }}

{{/*
Effective metric exporter list: muster.observability.metrics.exporter,
normalized (whitespace-trimmed, empty elements dropped), with "prometheus"
appended when prometheus.serviceMonitor.enabled is set — asking for a
ServiceMonitor implies serving /metrics, so the "none" no-op sentinel is
dropped in that case too.
*/}}
{{- define "muster.effectiveMetricsExporter" -}}
{{- $exporters := list -}}
{{- range (.Values.muster.observability.metrics.exporter | default "" | toString | splitList ",") -}}
{{- with trim . -}}
{{- $exporters = append $exporters . -}}
{{- end -}}
{{- end -}}
{{- if .Values.muster.observability.metrics.prometheus.serviceMonitor.enabled -}}
{{- $exporters = without $exporters "none" -}}
{{- if not (has "prometheus" $exporters) -}}
{{- $exporters = append $exporters "prometheus" -}}
{{- end -}}
{{- end -}}
{{- join "," $exporters -}}
{{- end }}

{{/*
Render "true" when "prometheus" is an exact comma-separated element of
the effective exporter list. Distinguishes "prometheus" /
"otlp,prometheus" / "otlp, prometheus" (enabled) from "fakeprometheus" /
"prometheus_dev" (not enabled).
*/}}
{{- define "muster.prometheusExporterEnabled" -}}
{{- if has "prometheus" (splitList "," (include "muster.effectiveMetricsExporter" .)) -}}true{{- end -}}
{{- end }}

{{/*
Data of the OAuth credentials Secret the chart renders (templates/oauth-secret.yaml),
one "key: base64" line per entry: the provider's client secret (and Google's
client id), the registration token and, with Valkey
storage and no Valkey Secret of its own, the Valkey password. Its SHA-256 is the
pod template's checksum/oauth-secret annotation, so muster rolls when one of
them changes; the Secret template and the annotation share it so the two
cannot drift. The gates fail the render the way the Secret template did.
*/}}
{{- define "muster.oauthSecretData" -}}
{{- $s := .Values.muster.oauth.server -}}
{{- $lines := list -}}
{{- if $s.enabled -}}
{{- if eq ($s.provider | default "dex") "google" -}}
{{- if $s.google.clientID -}}
{{- $lines = append $lines (printf "google-client-id: %s" ($s.google.clientID | b64enc | quote)) -}}
{{- else -}}
{{- fail "muster.oauth.server.google.clientID is required when Google provider is used and existingSecret is not set" -}}
{{- end -}}
{{- if $s.google.clientSecret -}}
{{- $lines = append $lines (printf "google-client-secret: %s" ($s.google.clientSecret | b64enc | quote)) -}}
{{- else -}}
{{- fail "muster.oauth.server.google.clientSecret is required when Google provider is used and existingSecret is not set" -}}
{{- end -}}
{{- else if eq ($s.provider | default "dex") "dex" -}}
{{- if $s.dex.clientSecret -}}
{{- $lines = append $lines (printf "dex-client-secret: %s" ($s.dex.clientSecret | b64enc | quote)) -}}
{{- else -}}
{{- fail "muster.oauth.server.dex.clientSecret is required when Dex provider is used and existingSecret is not set" -}}
{{- end -}}
{{- end -}}
{{- if or $s.initialAccessToken $s.registrationToken -}}
{{- $lines = append $lines (printf "registration-token: %s" ($s.initialAccessToken | default $s.registrationToken | b64enc | quote)) -}}
{{- else if and (not $s.allowPublicClientRegistration) (not $s.trustedPublicRegistrationSchemes) (not $s.trustedPublicRegistrationRedirectURIs) -}}
{{- fail "OAuth client registration has no gate configured. Set one of: initialAccessToken | allowPublicClientRegistration=true | trustedPublicRegistrationSchemes | trustedPublicRegistrationRedirectURIs | existingSecret." -}}
{{- end -}}
{{- end -}}
{{- if and $s.enabled (eq $s.storage.type "valkey") (not $s.storage.valkey.existingSecret) $s.storage.valkey.password -}}
{{- $lines = append $lines (printf "valkey-password: %s" ($s.storage.valkey.password | b64enc | quote)) -}}
{{- end -}}
{{- join "\n" $lines -}}
{{- end -}}

{{/*
Value of the pod template's checksum/oauth-secret annotation: the SHA-256 of the
chart-rendered Secret's data, or muster.oauth.server.existingSecretChecksum
verbatim when the credentials come from an existing Secret the chart cannot
read. Empty without OAuth, or without an existing Secret's
revision.
*/}}
{{- define "muster.oauthSecretChecksum" -}}
{{- $s := .Values.muster.oauth.server -}}
{{- if $s.enabled -}}
{{- if $s.existingSecret -}}
{{- $s.existingSecretChecksum -}}
{{- else -}}
{{- include "muster.oauthSecretData" . | sha256sum -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Value of the pod template's checksum/valkey-secret annotation:
muster.oauth.server.storage.valkey.existingSecretChecksum verbatim, for a
Valkey password in a Secret of its own that the chart cannot read. Empty
otherwise: a password in the OAuth Secret is covered by checksum/oauth-secret.
*/}}
{{- define "muster.valkeySecretChecksum" -}}
{{- $s := .Values.muster.oauth.server -}}
{{- if and $s.enabled (eq $s.storage.type "valkey") $s.storage.valkey.existingSecret -}}
{{- $s.storage.valkey.existingSecretChecksum -}}
{{- end -}}
{{- end -}}

{{/*
Name of the Secret holding muster's Postgres DSNs
(muster.postgres.existingSecret). Empty without a database: muster then keeps
its workflow runs in memory.
*/}}
{{- define "muster.postgresSecret" -}}
{{- .Values.muster.postgres.existingSecret -}}
{{- end -}}

{{/*
Value of the pod template's checksum/postgres-secret annotation:
muster.postgres.existingSecretChecksum verbatim, for the Postgres DSNs in a
Secret the chart cannot read. Empty without that Secret.
*/}}
{{- define "muster.postgresSecretChecksum" -}}
{{- if include "muster.postgresSecret" . -}}
{{- .Values.muster.postgres.existingSecretChecksum -}}
{{- end -}}
{{- end -}}

{{/*
Refuse a route to muster while OAuth resource-server protection is off: the
server then serves every request as the synthetic default-user. The argument
is the exposing switch, named in the message. The opt-out is
muster.oauth.server.acknowledgeUnauthenticatedExposure.
*/}}
{{- define "muster.requireAuthenticatedExposure" -}}
{{- $root := index . 0 -}}
{{- $switch := index . 1 -}}
{{- $s := $root.Values.muster.oauth.server -}}
{{- if and (not $s.enabled) (not $s.acknowledgeUnauthenticatedExposure) -}}
{{- fail (printf "%s is true while muster.oauth.server.enabled is false: the route would accept every request unauthenticated. Enable muster.oauth.server, or set muster.oauth.server.acknowledgeUnauthenticatedExposure=true for a deliberately unauthenticated install behind a trusted proxy." $switch) -}}
{{- end -}}
{{- end -}}

{{/*
Secrets of muster's namespace no MCPServer may have muster read
(secretBinding.protectedSecrets, giantswarm/giantswarm#38827): every Secret
the chart mounts into muster -- the OAuth, Valkey and Postgres credentials, the
extra CA, Secrets of .Values.volumes --, the ingress TLS Secrets, the client
Secrets of the organization principals, and muster.secretBinding.protectedSecrets.
A JSON list. Other Secrets muster's configuration names (provider Apps, broker
targets) are not protected: an MCPServer may share one.
*/}}
{{- define "muster.protectedSecrets" -}}
{{- $names := list -}}
{{- $s := .Values.muster.oauth.server -}}
{{- if $s.enabled -}}
{{- $names = append $names ($s.existingSecret | default (printf "%s-oauth" (include "muster.fullname" .))) -}}
{{- end -}}
{{- if $s.encryptionKey -}}
{{- $key := include "muster.encryptionKey" . | fromJson -}}
{{- $names = append $names $key.name -}}
{{- end -}}
{{- with $s.storage.valkey.existingSecret -}}
{{- $names = append $names . -}}
{{- end -}}
{{- with include "muster.postgresSecret" . -}}
{{- $names = append $names . -}}
{{- end -}}
{{- with .Values.muster.extraCaFile.secret.name -}}
{{- $names = append $names . -}}
{{- end -}}
{{- range .Values.volumes -}}
{{- with .secret -}}{{- with .secretName -}}{{- $names = append $names . -}}{{- end -}}{{- end -}}
{{- with .projected -}}
{{- range .sources -}}
{{- with .secret -}}{{- with .name -}}{{- $names = append $names . -}}{{- end -}}{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if .Values.ingress.enabled -}}
{{- range .Values.ingress.tls -}}
{{- with .secretName -}}{{- $names = append $names . -}}{{- end -}}
{{- end -}}
{{- end -}}
{{- range $s.organizationPrincipals -}}
{{- with .clientSecret -}}{{- with .name -}}{{- $names = append $names . -}}{{- end -}}{{- end -}}
{{- end -}}
{{- range .Values.muster.secretBinding.protectedSecrets -}}
{{- $names = append $names . -}}
{{- end -}}
{{- $names | uniq | toJson -}}
{{- end }}

{{/*
Name of the ValidatingAdmissionPolicy on MCPServer Secret references and of its
binding. muster's configuration names the binding
(secretBinding.admissionPolicyBinding) and muster may get both.
*/}}
{{- define "muster.mcpServerSecretReferencesName" -}}
{{- printf "%s-mcpserver-secret-references" (include "muster.fullname" .) -}}
{{- end }}

{{/*
Name of the ValidatingAdmissionPolicy and its bindings for the MCPServer rules
that depend on this installation.
*/}}
{{/*
A label selector (matchLabels, matchExpressions) as a CEL expression on the
admitted object's labels, for a ValidatingAdmissionPolicy match condition.
*/}}
{{- define "muster.labelSelectorCEL" -}}
{{- $terms := list -}}
{{- range $key, $value := (.matchLabels | default dict) -}}
{{- $terms = append $terms (printf "(has(object.metadata.labels) && %s in object.metadata.labels && object.metadata.labels[%s] == %s)" ($key | toJson) ($key | toJson) ($value | toString | toJson)) -}}
{{- end -}}
{{- range (.matchExpressions | default list) -}}
{{- $present := printf "(has(object.metadata.labels) && %s in object.metadata.labels)" (.key | toJson) -}}
{{- if eq .operator "In" -}}
{{- $terms = append $terms (printf "(%s && object.metadata.labels[%s] in %s)" $present (.key | toJson) (.values | default list | toJson)) -}}
{{- else if eq .operator "NotIn" -}}
{{- $terms = append $terms (printf "!(%s && object.metadata.labels[%s] in %s)" $present (.key | toJson) (.values | default list | toJson)) -}}
{{- else if eq .operator "Exists" -}}
{{- $terms = append $terms $present -}}
{{- else if eq .operator "DoesNotExist" -}}
{{- $terms = append $terms (printf "!%s" $present) -}}
{{- else -}}
{{- fail (printf "muster.mcpServerSelector: unsupported operator %q" .operator) -}}
{{- end -}}
{{- end -}}
{{- if $terms -}}{{- join " && " $terms -}}{{- else -}}true{{- end -}}
{{- end }}

{{/*
Refuses muster.mcpServerNamespaceSelectors set together with
muster.mcpServerNamespaceSelector, and an entry of the list with neither
matchLabels nor matchExpressions, which would select every namespace. muster
refuses both at start too.
*/}}
{{- define "muster.checkMCPServerNamespaceSelectors" -}}
{{- if and .Values.muster.mcpServerNamespaceSelectors (not (kindIs "invalid" .Values.muster.mcpServerNamespaceSelector)) -}}
{{- fail "muster.mcpServerNamespaceSelector and muster.mcpServerNamespaceSelectors are both set: set one of them" -}}
{{- end -}}
{{- range $i, $entry := .Values.muster.mcpServerNamespaceSelectors -}}
{{- $entry = $entry | default dict -}}
{{- if not (or $entry.matchLabels $entry.matchExpressions) -}}
{{- fail (printf "muster.mcpServerNamespaceSelectors[%d] has no matchLabels and no matchExpressions: it would select every namespace" $i) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
The namespaces of the organization principals besides muster's, sorted, each
once, as a JSON list (config.OrganizationNamespaces): muster serves their
MCPServers whatever the namespace selectors say, since each principal calls
the servers of its namespace. None while muster's OAuth server is disabled:
the configuration then carries no principal.
*/}}
{{- define "muster.organizationNamespaces" -}}
{{- $namespaces := list -}}
{{- if .Values.muster.oauth.server.enabled -}}
{{- $musterNamespace := include "muster.namespace" . -}}
{{- range .Values.muster.oauth.server.organizationPrincipals -}}
{{- if and .namespace (ne (toString .namespace) $musterNamespace) -}}
{{- $namespaces = append $namespaces (toString .namespace) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- $namespaces | uniq | sortAlpha | toJson -}}
{{- end }}

{{- define "muster.mcpServerInstallationRulesName" -}}
{{- printf "%s-mcpserver-installation-rules" (include "muster.fullname" .) -}}
{{- end }}

{{/*
Name of the ValidatingAdmissionPolicy on Secret creates in muster's namespace
(a writer who may not get a Secret creates only a connector's client) and of
its binding.
*/}}
{{- define "muster.mcpServerClientSecretsName" -}}
{{- printf "%s-mcpserver-client-secrets" (include "muster.fullname" .) -}}
{{- end }}

{{/*
muster's built-in governance roles and their floors, as JSON, so the chart
refuses at render what muster would refuse at start (an unknown role, a floor
on a safe list) instead of muster crash-looping. Kept equal to
internal/api/governance.go by TestChartBuiltinRoleFloorsMatch.
*/}}
{{- define "muster.governance.builtinRoleFloors" -}}
{"agentManager":["set_agent_approval","set_organization_connector","add_organization_member","set_organization_model","set_organization_egress_policy","replace_organization_credential"],"clusterManager":[],"connectorManager":["create_connector","update_connector","set_connector_approval"],"infrastructure":[],"modelManager":["add_backend","add_serving_backend","create_model","update_model"],"sessionManager":[],"skillManager":[],"toolchainManager":["approve_source"],"vmManager":[],"workspaceManager":[]}
{{- end -}}

{{/*
Checks muster.governance as muster checks it at start: only mode, roleFloors
and governedServers; each roleFloors entry a non-empty list of tool names;
each governed server's role built in or declared in roleFloors; no floor of
any role on any safe list. Prints nothing.
*/}}
{{- define "muster.governance.validate" -}}
{{- $g := . -}}
{{- range $key, $_ := $g -}}
{{- if eq $key "servers" -}}
{{- fail "muster.governance.servers is no longer read: name each server in muster.governance.governedServers ({server, role, safe}) and declare roles muster does not build in with muster.governance.roleFloors" -}}
{{- end -}}
{{- if not (has $key (list "mode" "roleFloors" "governedServers")) -}}
{{- fail (printf "muster.governance.%s is not a governance key (mode, roleFloors, governedServers): muster would ignore it" $key) -}}
{{- end -}}
{{- end -}}
{{- $floors := include "muster.governance.builtinRoleFloors" . | fromJson -}}
{{- range $role, $tools := ($g.roleFloors | default dict) -}}
{{- if not (kindIs "slice" $tools) -}}
{{- fail (printf "muster.governance.roleFloors.%s must be a list of tool names" $role) -}}
{{- end -}}
{{- if not $tools -}}
{{- fail (printf "muster.governance.roleFloors.%s lists no tools: name the role's floors, or remove the entry" $role) -}}
{{- end -}}
{{- $_ := set $floors $role (concat (get $floors $role | default list) $tools) -}}
{{- end -}}
{{- range $i, $s := ($g.governedServers | default list) -}}
{{- if and $s.role (not (hasKey $floors $s.role)) -}}
{{- fail (printf "muster.governance.governedServers[%d] (%s) has unknown role %q: use a built-in role or declare it in muster.governance.roleFloors" $i $s.server $s.role) -}}
{{- end -}}
{{- range $tool := ($s.safe | default list) -}}
{{- range $role, $tools := $floors -}}
{{- if has $tool $tools -}}
{{- fail (printf "muster.governance.governedServers[%d] (%s) lists %s as safe, but it is a floor of role %s: a floor asks agents and cannot be on a safe list" $i $s.server $tool $role) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* The same destinations and feature gates feed both network policy flavors. */}}
{{- define "muster.runEgressPeers" -}}
{{- $policy := .Values.networkPolicy -}}
{{- $peers := $policy.principalAudienceServers -}}
{{- if include "muster.postgresSecret" . -}}
{{- $peers = append $peers $policy.postgres -}}
{{- end -}}
{{- $oauth := .Values.muster.oauth.server -}}
{{- if and $oauth.enabled (eq ($oauth.provider | default "dex") "dex") $policy.principalDex.enabled -}}
{{- $peers = append $peers $policy.principalDex -}}
{{- end -}}
{{- if $policy.outboundProxy.enabled -}}
{{- $peers = append $peers (include "muster.outboundProxyPeer" . | fromJson) -}}
{{- end -}}
{{- $peers | toJson -}}
{{- end -}}

{{/*
The outbound proxy as an egress peer, for networkPolicy.outboundProxy: the
policy then reaches the internet through the proxy only, so the proxy must be
configured and named.
*/}}
{{- define "muster.outboundProxyPeer" -}}
{{- $peer := .Values.networkPolicy.outboundProxy -}}
{{- $proxy := .Values.muster.outbound.proxy -}}
{{- if not $proxy.httpsProxy -}}
{{- fail "networkPolicy.outboundProxy.enabled needs muster.outbound.proxy.httpsProxy: without it muster's https calls go direct, and the policy cuts them" -}}
{{- end -}}
{{- $k8s := .Values.networkPolicy.kubernetes -}}
{{- if and (eq .Values.networkPolicy.flavor "kubernetes") (has $k8s.apiServerCIDR (list "0.0.0.0/0" "::/0")) -}}
{{- fail "networkPolicy.outboundProxy.enabled with the kubernetes flavor needs networkPolicy.kubernetes.apiServerCIDR set to the API server's address range: 0.0.0.0/0 lets muster reach every address" -}}
{{- end -}}
{{- if and (not $peer.cidr) (not $peer.podLabels) -}}
{{- fail "networkPolicy.outboundProxy needs the proxy's cidr, or its namespace and podLabels" -}}
{{- end -}}
{{- omit $peer "enabled" | toJson -}}
{{- end -}}
