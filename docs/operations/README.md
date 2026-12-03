# Operations

Running muster as a service for a team or an organisation.

- [Installation](installation.md): release binaries, the container image, the Helm chart and Kubernetes mode, OAuth protection with Dex, Valkey-backed sessions, metrics.
- [Security](security.md): the token lifecycle between clients, muster and Dex, token storage, and the protections the OAuth server enforces.
- [Outbound calls](outbound.md): the guarded transport of organizations' destinations, private-host exceptions, the proxy and its start-up self-test, egress only through the proxy, a TLS-intercepting proxy's CA, redirects, and grants that follow a connector's destination.

Operational behaviour that is not specific to a deployment is documented elsewhere:
[Monitor servers and workflows](../how-to/monitoring-setup.md), [Events](../reference/events.md)
and [Observability](../explanation/observability.md).
