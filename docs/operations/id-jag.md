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

Configure the backend's MCPServer with an `idJAG` block. Muster discovers the issuer and resource from the backend's protected resource metadata (see [Discovery and pins](#discovery-and-pins)), so a backend that serves its own authorization server needs no more:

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
      idJAG: {}
```

A backend whose authorization server is on another origin, or whose metadata lists several, needs the issuer pinned:

```yaml
      idJAG:
        issuer: https://authorization.example.com/
```

Without `dexTokenEndpoint`, ID-JAG mode reuses `oauth.server.dex`, the Dex client to which the person's muster login ID token was issued. It discovers Dex's token endpoint from that installation configuration, and refuses `expectedIssuer` and `clientCredentialsSecretRef`, so an MCPServer cannot send muster's client secret elsewhere. That serves only people signed in to muster itself: see [Callers of another client or Dex](#callers-of-another-client-or-dex) for the others. Configure the Dex client's ID-JAG policy for the backend issuer and scopes. Omit `scopes` to use the IdP's default policy; otherwise name backend permissions explicitly. Existing definitions that already store OIDC scope defaults must update that field to the backend's scopes. When pinning `resource`, use the backend's advertised protected resource identifier, which may differ from its MCP transport URL. The client ID muster authenticates as, by default its metadata document URL, must match the ID-JAG's `client_id`, including any Dex audience-specific client mapping. The backend must use JWT access tokens when running mcp-oauth's ID-JAG server implementation.

Muster refreshes an expired or expiring login ID token before acquisition. Without an exchange first, it rejects a token from another issuer or client. It always rejects a token of another subject and does not use a resource bearer as the Dex subject. ID-JAG mode does not accept delegated callers, forward the login token, request cross-client audience scopes or present an ID-JAG back at Dex.

Requests to the origin of muster's own Dex and of the MCPServer's `url` may go to a private address and need no setting: the operator chose both. Any other origin, such as a pinned issuer, a token endpoint on another host or a redirect target, must resolve to a public address, unless `oauth.mcpClient.tokenExchange.allowPrivateIPTokenEndpointHosts` lists its host. Custom CA and proxy settings follow the [outbound policy](outbound.md). The installation's Dex client secret is sent only to its own discovered token endpoint, never to the backend.

The final access token is cached by person, namespaced MCPServer, source credential, configuration and installation key. The ID-JAG itself is never cached. The requested scopes name backend permissions, not OIDC identity claims; narrowing by either authorization server is preserved. Connections renew through their authenticated request headers at half the token's remaining lifetime or five minutes before expiry, whichever is later, without a backend refresh token. A backend 401 causes one acquisition bypassing the cached credential, with no fallback to forwarding.

`muster_forwarded_tokens_total`, labelled `mcpserver_name`, counts outgoing requests with the person's identity token in `Authorization` or `X-Muster-Id-Token`, including legacy Dex exchanges. ID-JAG resource tokens do not increment it. Use a zero rate over a representative traffic window when checking whether a backend's callers have stopped forwarding.

`idJAG`, `clientAssertionKeyVersion` and the metric are Muster configuration and instrumentation names. `issuer`, `resource`, `client_id`, `scope`, `private_key_jwt` and the JWT bearer grant come from the linked OAuth specifications. `connectorId` selects Dex's `connector_id` extension. It is optional: without it, requests send no `connector_id` and Dex reads the connector from the subject ID token, so people signed in through any connector are served. That needs Dex 2.46.1-gs.9 or later; an older Dex refuses the request with `missing_connector_id`. Dex refuses a connector other than the one the subject token was issued through, so set `connectorId` only to serve people signed in through that one connector. This mode requires Dex's ID-JAG support and matching issuer/client policy; it is not supported by every OAuth provider.

## Callers of another client or Dex

Dex issues an ID-JAG only for an ID token issued to the client that asks ([ID-JAG draft-06 section 4.3.3](https://www.ietf.org/archive/id/draft-ietf-oauth-identity-assertion-authz-grant-06.html#section-4.3.3) requires the token's audience to match that client). The token of a portal, or of a client that calls muster with its own Dex token, was issued to that client, and a remote Dex knows only its own tokens. For these, set `dexTokenEndpoint`, `connectorId` and `clientCredentialsSecretRef` next to `idJAG`. Muster then exchanges every caller's token at that Dex first (RFC 8693, as for a server without `idJAG`) and requests the ID-JAG there with the exchanged token, as the same client:

```yaml
    tokenExchange:
      enabled: true
      dexTokenEndpoint: https://dex.example.com/token
      connectorId: self
      clientCredentialsSecretRef:
        name: muster-dex-exchange
      idJAG: {}
```

On a remote Dex, `connectorId` is the OIDC connector that trusts muster's Dex. On muster's own Dex it is an OIDC connector whose issuer is that Dex itself. Configure that connector and the clients of that Dex as follows:

- `grantTypes` with `urn:ietf:params:oauth:grant-type:token-exchange` only, so the connector is not on the login page.
- `clientID` set to muster's client and `validateTokenExchangeAudience: true`, so only tokens addressed to muster are exchanged. A portal requests such a token with the scope `audience:server:client_id:<muster's client>` and is listed in the `trustedPeers` of that client.
- `allowedConnectors` on every client that may exchange tokens. A client without the list can use this connector too, and gets a token for any person whose token it holds.

The exchange asks for the identity scopes `openid profile email groups`; `scopes` still names backend permissions. The exchanged token must be a live ID token issued to that client by `expectedIssuer` (by default the endpoint without `/token`). The person's `sub` changes with the exchange, and is the same for one person whichever client they came through only if their token's `sub` is. A backend that stores data by `sub` sees a new person when a server is switched to this mode.

Delegated callers are refused in this mode too. A renewal starts again from the caller's current token, so access ends with the backend token once muster can no longer refresh the caller's login. Muster's own Dex may be on a private address without a setting; a remote one needs an `allowPrivateIPTokenEndpointHosts` entry.

## Discovery and pins

Before every acquisition, muster reads the backend's [RFC 9728](https://www.rfc-editor.org/rfc/rfc9728) protected resource metadata, as the [MCP authorization specification](https://modelcontextprotocol.io/specification/2025-11-25/basic/authorization) requires of a client. `issuer` and `resource` are optional; each one that is set is a pin on that metadata, never a way around it. Backends without protected resource metadata cannot use this mode.

- `resource` unset: the metadata's `resource`, which must be present. Set: it must equal the metadata's `resource` unchanged. Either way the resource must be on the backend's origin and match the URL the metadata was retrieved from (RFC 9728 section 3.3).
- `issuer` unset: the metadata must list exactly one authorization server, on the backend's own origin (scheme, host and port). A backend that lists several, or one on another origin, must have `issuer` pinned: a resource names the authorization server it trusts, but only the operator decides that muster sends that server a person's ID-JAG. Set: it must appear in `authorization_servers` exactly, including any trailing slash.
- The issuer, discovered or pinned, must be an HTTPS issuer URL and never muster's own Dex. Its [RFC 8414](https://www.rfc-editor.org/rfc/rfc8414) metadata must carry an identical `issuer`, trailing slash included ([ID-JAG draft-06 section 9.5](https://www.ietf.org/archive/id/draft-ietf-oauth-identity-assertion-authz-grant-06.html#section-9.5)), and list `urn:ietf:params:oauth:grant-type:jwt-bearer` in `grant_types_supported`. An absent `grant_types_supported` means `authorization_code` and `implicit` only (RFC 8414 section 2), so it is refused too. `authorization_grant_profiles_supported` is not required: the draft makes the ID-JAG profile there a SHOULD (section 7.2). mcp-oauth lists both when it accepts ID-JAGs.

Metadata that cannot supply an issuer or resource, contradicts a pin, or fails one of the authorization server checks above fails every caller's exchange, is audited as a failed `token_exchange`, and puts the server in `Failed` with reason `TokenExchangeMetadata`. It is not retried until the server restarts, its spec changes or an exchange succeeds. Metadata that cannot be fetched (no answer, an error status, no document at the well-known paths) is retried like an unavailable token endpoint (`TokenExchangeEndpoint`).
