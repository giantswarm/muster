// Package credprovider makes muster a credential provider of Substrate's
// egress gateway, so a workspace Session's git and gh act as the person who
// started it without the person's token ever reaching the sandbox.
//
// Three surfaces:
//
//   - Session bindings, on muster's authenticated HTTP port: agent-manager
//     calls PUT /session-bindings as the person (their forwarded ID token)
//     with the Session's sandbox actor SPIFFE id and the providers the Session
//     may use, and DELETE /session-bindings?actor=<id> when the Session goes.
//     A binding belongs to the person who made it; nobody else can replace or
//     remove it. It lives for the Session idle TTL, restarted by every bind
//     and every answered fetch, in Valkey when muster runs on Valkey.
//   - CredentialProvider.FetchSecret, on a gRPC listener of its own that
//     requires the egress gateway's pod certificate (mutual TLS, one SPIFFE
//     id). For ate-secret://<authority>/[<namespace>/]<provider>/<git|api> and
//     the actor the gateway verified, it answers the bound person's current access token
//     of the provider's grant -- base64 of x-access-token:<token> for git
//     (the gateway adds "Basic "), the token itself for the API (it adds
//     "Bearer ") -- when the actor is bound, the provider is in the binding
//     and on the configured releasable list, and a namespace the URI names is
//     the actor's atespace (an EgressPolicy's credentialProvider, which kagent
//     compiles with the policy's namespace first). The refresh token never leaves
//     muster. Every answer and every refusal is logged.
//   - POST /local-runner/credentials, on muster's public port, for a person's
//     own runner on their machine: it runs a Session's sandbox there and adds
//     the person's token to the sandbox's git and gh requests itself, as the
//     egress gateway does. Its bearer is an ID token of muster's Dex issued
//     to a configured local runner client (azp); it gets the calling person's
//     current access token of a releasable provider, never another person's
//     and never the refresh token.
//
// The grant itself is muster's OAuth proxy grant (grantScope: subject),
// looked up and refreshed through the GrantSource the aggregator wires in.
package credprovider
