# Per-server ID-JAG authorization

For a backend that does not act at the Kubernetes API as the person, muster can request an Identity Assertion JWT Authorization Grant (ID-JAG) from Dex and redeem it for an access token issued by the backend's authorization server. The protocol client is supplied by mcp-oauth. This is the single-resource bearer-token profile of [ID-JAG draft-06](https://www.ietf.org/archive/id/draft-ietf-oauth-identity-assertion-authz-grant-06.html), used by MCP's [Enterprise-Managed Authorization extension](https://modelcontextprotocol.io/extensions/auth/enterprise-managed-authorization). It does not implement A2A discovery or delegated actor chains. Kubernetes backends keep their own OAuth sign-in with `grantScope: subject` until Dex supports delegated exchanges.

Supply one ES256 P-256 PKCS8 PEM key per installation in a Kubernetes Secret. Every muster replica mounts the same Secret. The chart references it with:

```yaml
muster:
  oauth:
    mcpClient:
      enabled: true
      clientAssertionSigningKey:
        existingSecret: muster-id-jag
        key: private-key.pem
```

Muster reads the key on each acquisition. The `clientAssertionSigningKey` signs OAuth client-authentication JWTs, not ID-JAGs; Dex signs ID-JAGs with its own issuer key. Register the installation's public JWK at each backend with `private_key_jwt`, signing algorithm `ES256`, the JWT bearer grant type and a `kid` equal to the public key's RFC 7638 SHA-256 thumbprint encoded as base64url without padding. Rotating the mounted key changes the assertion's `kid` and the token-cache boundary. Publish the new public key at the backend before rotating the Secret, then retire the previous public key after outstanding assertions expire. File-based installations set `oauth.mcpClient.clientAssertionSigningKeyFile` to the mounted PKCS8 PEM file.

Configure the backend's MCPServer explicitly:

```yaml
apiVersion: muster.giantswarm.io/v1alpha1
kind: MCPServer
metadata:
  name: example
  namespace: agent-platform
spec:
  autoStart: true
  type: streamable-http
  url: https://api.example.com/mcp
  auth:
    type: oauth
    tokenExchange:
      enabled: true
      connectorId: employees
      scopes: mcp
      idJAG:
        issuer: https://authorization.example.com/
        resource: https://api.example.com/mcp
        clientId: muster
```

ID-JAG mode reuses `oauth.server.dex`, the Dex client to which the person's muster login ID token was issued. It discovers Dex's token endpoint from that installation configuration. Per-server Dex endpoints and credential references are refused, so an MCPServer cannot send muster's client secret elsewhere. Configure the Dex client's ID-JAG policy for the backend issuer and scopes. Omit `scopes` to use the IdP's default policy; otherwise name backend permissions explicitly. Existing definitions that already store OIDC scope defaults must update that field to the backend's scopes. Use the backend's advertised protected resource identifier, which may differ from its MCP transport URL. The backend's pre-registered client ID must match the ID-JAG's `client_id`, including any Dex audience-specific client mapping. The backend must use JWT access tokens when running mcp-oauth's ID-JAG server implementation.

Muster refreshes an expired or expiring login ID token before acquisition. It rejects a token from another issuer, subject or client and does not use a resource bearer as the Dex subject. ID-JAG mode does not accept delegated callers, forward the login token, request cross-client audience scopes or redeem an ID-JAG back at Dex.

Authorization-server metadata discovery and token requests use the same SSRF-safe transport by default. For private issuers or token endpoints, list their hosts in `oauth.mcpClient.tokenExchange.allowPrivateIPTokenEndpointHosts`; custom CA and proxy settings follow the existing [outbound policy](outbound.md). The installation's Dex client secret is sent only to its own discovered token endpoint, never to the backend.

Before acquiring a token, Muster uses RFC 9728 Protected Resource Metadata discovery on the backend. The configured `resource` must match the advertised resource unchanged, and the configured `issuer` must appear in `authorization_servers`, including any trailing slash. These fields constrain discovered metadata; they do not bypass MCP discovery. Backends without protected resource metadata cannot use this mode.

The final access token is cached by person, namespaced MCPServer, source credential, configuration and installation key. The ID-JAG itself is never cached. The requested scopes name backend permissions, not OIDC identity claims; narrowing by either authorization server is preserved. Connections renew through their authenticated request headers at half the token's remaining lifetime or five minutes before expiry, whichever is later, without a backend refresh token. A backend 401 causes one acquisition bypassing the cached credential, with no fallback to forwarding.

`muster_forwarded_tokens_total`, labelled `mcpserver_name`, counts outgoing requests with the person's identity token in `Authorization` or `X-Muster-Id-Token`, including legacy Dex exchanges. ID-JAG resource tokens do not increment it. Use a zero rate over a representative traffic window when checking whether a backend's callers have stopped forwarding.

`idJAG`, `clientAssertionSigningKey` and the metric are Muster configuration and instrumentation names. `issuer`, `resource`, `client_id`, `scope`, `private_key_jwt` and the JWT bearer grant come from the linked OAuth specifications. `connectorId` selects Dex's `connector_id` extension. This mode requires Dex's ID-JAG support and matching issuer/client policy; it is not supported by every OAuth provider.
