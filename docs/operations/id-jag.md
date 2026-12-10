# Per-server ID-JAG authorization

For a backend that does not act at the Kubernetes API as the person, muster can request an Identity Assertion JWT Authorization Grant (ID-JAG) from Dex and exchange it for an access token at the backend's authorization server (the ID-JAG draft's Access Token Request). The protocol client is supplied by mcp-oauth. This is the single-resource bearer-token profile of [ID-JAG draft-06](https://www.ietf.org/archive/id/draft-ietf-oauth-identity-assertion-authz-grant-06.html), used by MCP's [Enterprise-Managed Authorization extension](https://modelcontextprotocol.io/extensions/auth/enterprise-managed-authorization). It does not implement A2A discovery or delegated actor chains. Kubernetes backends keep their own OAuth sign-in with `grantScope: subject` until Dex supports delegated exchanges.

Muster authenticates to each backend's authorization server with `private_key_jwt` (RFC 7523 section 2.2). It derives the ES256 signing key from `oauth.server.encryptionKey` with mcp-oauth (`security.Encryptor.ClientAssertionSigningKey`), so every replica sharing that key signs with the same key and no private key is provisioned or mounted. The key signs OAuth client authentication JWTs, not ID-JAGs; Dex signs ID-JAGs with its own issuer key. Without `oauth.server.encryptionKey`, muster serves no ID-JAG document and does not exchange ID-JAGs for access tokens.

## Client registration at the backend

With `oauth.mcpClient.publicUrl` and `oauth.server.encryptionKey` set, muster serves its own [Client ID Metadata Document](https://www.ietf.org/archive/id/draft-ietf-oauth-client-id-metadata-document-03.html) at `<publicUrl>/oauth/id-jag-client.json`. The path stays outside `/.well-known/`, which [RFC 8615](https://www.rfc-editor.org/rfc/rfc8615) reserves for IANA-registered names. Muster uses that URL as its client ID at every Resource Authorization Server whose MCPServer sets no `clientId`. The document is separate from muster's public sign-in document at `/.well-known/oauth-client.json` and names no redirect URI. It contains:

- `token_endpoint_auth_methods_supported: ["private_key_jwt"]` and `token_endpoint_auth_signing_alg: ES256` (CIMD draft-03 section 5).
- `jwks`, the public keys of version `oauth.mcpClient.clientAssertionKeyVersion` (default 1), which signs, and of the next version. Each has a `kid` equal to the key's RFC 7638 SHA-256 thumbprint (base64url, no padding), which is the `kid` of the client assertions it signs.
- `grant_types` with the token exchange and JWT bearer grants, and `authorization_grant_profiles_supported: ["urn:ietf:params:oauth:grant-profile:id-jag"]` ([ID-JAG draft-06 section 8](https://www.ietf.org/archive/id/draft-ietf-oauth-identity-assertion-authz-grant-06.html#section-8)).

A backend that supports Client ID Metadata Documents with `private_key_jwt` (mcp-oauth v1.28.0-rc.4 or later) needs no per-client configuration: it fetches the document on first use. A backend that cannot reach muster pins a reviewed copy of the document instead (mcp-oauth `PreRegisteredClientIDMetadataDocuments`). A backend that registered muster under another client ID keeps working with an explicit `clientId`.

The document is served with `Cache-Control: public, max-age=300`. The client ID stays the same across rotations, so neither Dex nor the backends need a change. Because muster always publishes the next version before signing with it ([OpenID Connect Core 1.0 section 10.1.1](https://openid.net/specs/openid-connect-core-1_0.html#RotateSigKeys)), rotating is one step: raise `clientAssertionKeyVersion` by one. Wait five minutes (`max-age`) after the previous rotation so fetched backends hold the new key; update pinned backends with the new document first. Rotating `oauth.server.encryptionKey` replaces every derived key at once and gives fetched backends no notice, so plan it like a key compromise.

The Dex policy names this client ID in `audienceClientIDs` for each backend issuer, so the ID-JAG's `client_id` claim identifies the authenticated client (ID-JAG draft-06 section 4.4.1).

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
      scopes: mcp
      idJAG:
        issuer: https://authorization.example.com/
        resource: https://api.example.com/mcp
```

ID-JAG mode reuses `oauth.server.dex`, the Dex client to which the person's muster login ID token was issued. It discovers Dex's token endpoint from that installation configuration. Per-server Dex endpoints and credential references are refused, so an MCPServer cannot send muster's client secret elsewhere. Configure the Dex client's ID-JAG policy for the backend issuer and scopes. Omit `scopes` to use the IdP's default policy; otherwise name backend permissions explicitly. Existing definitions that already store OIDC scope defaults must update that field to the backend's scopes. Use the backend's advertised protected resource identifier, which may differ from its MCP transport URL. The client ID muster authenticates as, by default its metadata document URL, must match the ID-JAG's `client_id`, including any Dex audience-specific client mapping. The backend must use JWT access tokens when running mcp-oauth's ID-JAG server implementation.

Muster refreshes an expired or expiring login ID token before acquisition. It rejects a token from another issuer, subject or client and does not use a resource bearer as the Dex subject. ID-JAG mode does not accept delegated callers, forward the login token, request cross-client audience scopes or present an ID-JAG back at Dex.

Authorization-server metadata discovery and token requests use the same SSRF-safe transport by default. For private issuers or token endpoints, list their hosts in `oauth.mcpClient.tokenExchange.allowPrivateIPTokenEndpointHosts`; custom CA and proxy settings follow the existing [outbound policy](outbound.md). The installation's Dex client secret is sent only to its own discovered token endpoint, never to the backend.

Before acquiring a token, Muster uses RFC 9728 Protected Resource Metadata discovery on the backend. The configured `resource` must match the advertised resource unchanged, and the configured `issuer` must appear in `authorization_servers`, including any trailing slash. These fields constrain discovered metadata; they do not bypass MCP discovery. Backends without protected resource metadata cannot use this mode.

The final access token is cached by person, namespaced MCPServer, source credential, configuration and installation key. The ID-JAG itself is never cached. The requested scopes name backend permissions, not OIDC identity claims; narrowing by either authorization server is preserved. Connections renew through their authenticated request headers at half the token's remaining lifetime or five minutes before expiry, whichever is later, without a backend refresh token. A backend 401 causes one acquisition bypassing the cached credential, with no fallback to forwarding.

`muster_forwarded_tokens_total`, labelled `mcpserver_name`, counts outgoing requests with the person's identity token in `Authorization` or `X-Muster-Id-Token`, including legacy Dex exchanges. ID-JAG resource tokens do not increment it. Use a zero rate over a representative traffic window when checking whether a backend's callers have stopped forwarding.

`idJAG`, `clientAssertionKeyVersion` and the metric are Muster configuration and instrumentation names. `issuer`, `resource`, `client_id`, `scope`, `private_key_jwt` and the JWT bearer grant come from the linked OAuth specifications. `connectorId` selects Dex's `connector_id` extension. It is optional: without it, requests send no `connector_id` and Dex reads the connector from the subject ID token, so people signed in through any connector are served. That needs Dex 2.46.1-gs.9 or later; an older Dex refuses the request with `missing_connector_id`. Dex refuses a connector other than the one the subject token was issued through, so set `connectorId` only to serve people signed in through that one connector. This mode requires Dex's ID-JAG support and matching issuer/client policy; it is not supported by every OAuth provider.
