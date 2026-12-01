package aggregator

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// The stored sign-ins of an organization namespace belong to the MCPServer
// objects that made them, not to the namespace's name. A namespace deleted
// and created again with the same name, or a server of it deleted, must
// never hand the people's tokens and grants, the client registrations or
// the flows of the old servers to a new one (D9).
//
// muster keys that state by (namespace, issuer) (api.IssuerKey), so it
// records which objects own a namespace's state: their Kubernetes UIDs and
// the issuer keys each one's sign-ins are filed under
// (oauthstore.TenantOwnerStore). sweepTenantNamespace compares the record
// with the MCPServer objects that exist:
//
//   - no recorded server exists any more (or none is recorded): everything
//     of the namespace goes;
//   - some are gone: the issuer keys only gone servers used go.
//
// It runs when a tenant server's service is removed (forgetTenantServer,
// retried until it succeeds) and before a server with an unrecorded UID
// registers (adoptTenantServer).
// The second makes it safe: no new server can reach the old state, even
// when muster never saw the deletion (it was down, or the delete and the
// create reached it as one update). A restart registers recorded UIDs and
// forgets nothing of them; the sweep at start (tenant_sweep_start.go)
// forgets the recorded servers that went while muster was down. Servers of
// muster's namespace have no namespace in their key and are never touched.
//
// Replicas share the record. Each one removes only the UIDs it read, so a
// server another replica recorded meanwhile stays recorded; a replica that
// lists the objects late can still forget a namespace another one just
// adopted a server in, which signs people out, never in.

// tenantForgetTimeout bounds one adoption or forget: a listing of the
// MCPServers and the store writes behind it.
const tenantForgetTimeout = 30 * time.Second

// pendingIssuerKeys returns the issuer keys a pending-auth registration
// names: its pinned authorization server and the one its endpoint's 401
// named.
func pendingIssuerKeys(reg PendingAuthRegistration) []string {
	info := &ServerInfo{Name: reg.Name, AuthConfig: reg.AuthConfig, AuthInfo: reg.AuthInfo}
	return serverIssuerKeys(reg.Name, info)
}

// adoptTenantServer records a server outside muster's namespace as an owner
// of its namespace's stored state, with the issuer keys it names, after
// sweeping the namespace when its UID is not recorded yet. An error leaves
// the server unregistered (the caller's registration fails and is retried),
// so a server never serves on state that might be another namespace's.
//
// destination is where the server's sign-ins are made for
// (tenantDestination), "" when the caller does not know it. A recorded
// server whose destination changed loses the people's grants first
// (dropGrantsOnNewDestination).
func (a *AggregatorServer) adoptTenantServer(ctx context.Context, reg ServerRegistration, issuerKeys []string, destination string) error {
	namespace, _ := api.SplitMCPServerKey(reg.Name)
	if namespace == "" || a.tenantOwners == nil {
		return nil
	}
	if reg.UID == "" {
		return fmt.Errorf("server %s outside muster's namespace has no UID: its sign-ins cannot be told apart from those of an earlier server of the same name", reg.Name)
	}
	owners, err := a.tenantOwners.Owners(ctx, namespace)
	if err != nil {
		return fmt.Errorf("read the owners of namespace %s: %w", namespace, err)
	}
	if owner, ok := owners[reg.UID]; ok {
		if err := a.dropGrantsOnNewDestination(ctx, namespace, reg, owners, issuerKeys, destination); err != nil {
			return err
		}
		// Written again even with no new key: the write indexes the
		// namespace for the sweep at start, also when an earlier write
		// recorded it and failed before indexing it, or a muster without
		// the index recorded it.
		return a.recordIssuerKeys(ctx, namespace, reg.UID, owner, issuerKeys, true)
	}
	live, err := tenantDefinitionUIDs(ctx, namespace)
	if err != nil {
		return fmt.Errorf("list the MCPServers of namespace %s: %w", namespace, err)
	}
	if !live[reg.UID] {
		// A registration of an object that is gone already (a retry, a late
		// 401 of a replaced object's service).
		return fmt.Errorf("server %s: the MCPServer object %s no longer exists", reg.Name, reg.UID)
	}
	if err := a.sweepTenantNamespace(ctx, namespace, owners, live, reg.Name); err != nil {
		return err
	}
	if err := a.recordIssuerKeys(ctx, namespace, reg.UID, oauthstore.TenantOwner{Server: reg.Name}, issuerKeys, true); err != nil {
		return err
	}
	if destination == "" {
		return nil
	}
	return a.tenantOwners.SetDestination(ctx, namespace, reg.UID, destination)
}

// tenantDestination is where a server's sign-ins are made for: the origin of
// its endpoint, and its pinned authorization server (spec.auth.
// authorizationServer) as its issuer and the digest of the endpoints its
// tokens are sent to (api.AuthorizationServerDigest: issuer, authorization,
// token and revocation endpoint; not the client Secret, so a rotated secret
// keeps the grants). Both are "" for a server that discovers its
// authorization server; "" without an endpoint. The people's tokens of the
// server go to that origin and to those endpoints.
func tenantDestination(serverURL string, auth *api.MCPServerAuth) string {
	u, err := url.Parse(serverURL)
	if err != nil || u.Host == "" {
		return ""
	}
	origin := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
	issuer, digest := "", ""
	if as := authorizationServerOf(auth); as != nil {
		issuer = strings.TrimSuffix(as.Issuer, "/")
		digest = api.AuthorizationServerDigest(as)
	}
	return strings.Join([]string{origin, issuer, digest}, destinationSeparator)
}

// destinationSeparator separates the origin, the issuer and the digest of a
// destination; none holds a space.
const destinationSeparator = " "

// destinationParts splits a destination of tenantDestination.
func destinationParts(destination string) (origin, issuer, digest string) {
	parts := strings.SplitN(destination, destinationSeparator, 3)
	for len(parts) < 3 {
		parts = append(parts, "")
	}
	return parts[0], parts[1], parts[2]
}

// dropGrantsOnNewDestination forgets the people's grants of a recorded
// server whose destination changed since it was recorded, then records the
// new one. The record is durable and shared by the replicas, so a change made
// while muster was down, or seen first by another replica, is found at the
// next registration.
//
//   - A new origin, or new endpoints of the same pinned issuer: every issuer
//     key the server's sign-ins are filed under is forgotten, also one
//     another server of the namespace shares: the people's tokens under it
//     would now be sent to the new origin or the new endpoints.
//   - A new authorization server (another issuer) at the same origin: the
//     keys of the old one that no other server of the namespace uses are
//     forgotten; the new one's key holds no grant of the old.
//   - No destination recorded for a server that is recorded already (it was
//     recorded by a muster before destinations, owner's decision of
//     2026-12-01): its destination cannot be verified, so every issuer key
//     of the server is forgotten once, as for a new origin.
//
// The sessions' connections, marks and capabilities of the server go too, so
// the people sign in again. An unknown new destination ("") forgets nothing.
func (a *AggregatorServer) dropGrantsOnNewDestination(ctx context.Context, namespace string, reg ServerRegistration, owners map[string]oauthstore.TenantOwner, issuerKeys []string, destination string) error {
	if destination == "" {
		return nil
	}
	recorded, err := a.tenantOwners.Destination(ctx, namespace, reg.UID)
	if err != nil {
		return fmt.Errorf("read the destination of %s: %w", reg.Name, err)
	}
	if recorded == destination {
		return nil
	}
	oldOrigin, oldIssuer, _ := destinationParts(recorded)
	newOrigin, newIssuer, _ := destinationParts(destination)
	owned := owners[reg.UID].IssuerKeys
	var forget []string
	if recorded == "" || oldOrigin != newOrigin || oldIssuer == newIssuer {
		for _, key := range slices.Concat(owned, issuerKeys) {
			if !slices.Contains(forget, key) {
				forget = append(forget, key)
			}
		}
	} else {
		usedElsewhere := make(map[string]bool)
		for uid, owner := range owners {
			if uid != reg.UID {
				for _, key := range owner.IssuerKeys {
					usedElsewhere[key] = true
				}
			}
		}
		for _, key := range owned {
			if !slices.Contains(issuerKeys, key) && !usedElsewhere[key] {
				forget = append(forget, key)
			}
		}
	}
	// An empty list forgets the whole namespace: never ask for that here.
	if len(forget) > 0 {
		if err := forgetTenantIssuers(ctx, namespace, forget); err != nil {
			return err
		}
	}
	if err := a.forgetServerSessions(ctx, reg.Name); err != nil {
		return err
	}
	logging.InfoWithAttrs("Aggregator", "tenant_signins_forgotten",
		slog.String("namespace", namespace),
		slog.String("server", reg.Name),
		slog.String("issuerKeys", strings.Join(forget, ",")),
		slog.Bool("originChanged", oldOrigin != newOrigin),
		slog.Bool("unverified", recorded == ""),
		slog.String("reason", "destination changed"))
	return a.tenantOwners.SetDestination(ctx, namespace, reg.UID, destination)
}

// recordTenantIssuer records that a tenant server's sign-ins are filed under
// issuerKey, before a flow or a token can be stored under it: a key learned
// at the login (discovered, not pinned) is forgotten with the server too.
func (a *AggregatorServer) recordTenantIssuer(ctx context.Context, info *ServerInfo, issuerKey string) error {
	namespace, _ := api.SplitMCPServerKey(info.Name)
	if namespace == "" || a.tenantOwners == nil {
		return nil
	}
	owners, err := a.tenantOwners.Owners(ctx, namespace)
	if err != nil {
		return fmt.Errorf("read the owners of namespace %s: %w", namespace, err)
	}
	owner, ok := owners[info.UID]
	if !ok {
		// Another replica's sweep removed the record (it listed the objects
		// before this one existed): adopt the server again.
		return a.adoptTenantServer(ctx, ServerRegistration{Name: info.Name, UID: info.UID}, []string{issuerKey}, tenantDestination(info.URL, info.AuthConfig))
	}
	return a.recordIssuerKeys(ctx, namespace, info.UID, owner, []string{issuerKey}, false)
}

// recordIssuerKeys adds the keys the record does not hold yet (all of a new
// record's) to a server's record. Without a key to add it writes nothing,
// unless always is set.
func (a *AggregatorServer) recordIssuerKeys(ctx context.Context, namespace, uid string, owner oauthstore.TenantOwner, keys []string, always bool) error {
	add := oauthstore.TenantOwner{Server: owner.Server}
	for _, key := range keys {
		if key != "" && !slices.Contains(owner.IssuerKeys, key) && !slices.Contains(add.IssuerKeys, key) {
			add.IssuerKeys = append(add.IssuerKeys, key)
		}
	}
	if !always && owner.IssuerKeys != nil && len(add.IssuerKeys) == 0 {
		return nil
	}
	if err := a.tenantOwners.AddOwner(ctx, namespace, uid, add); err != nil {
		return fmt.Errorf("record %s as an owner of namespace %s: %w", owner.Server, namespace, err)
	}
	return nil
}

// forgetTenantServer runs when the service of a server outside muster's
// namespace was removed (its definition deleted or refused). A sweep that
// fails is retried with backoff until it succeeds (tenantSweepRetries): the
// namespace may never be adopted again.
func (a *AggregatorServer) forgetTenantServer(ctx context.Context, name string) {
	namespace, _ := api.SplitMCPServerKey(name)
	if namespace == "" || a.tenantOwners == nil {
		return
	}
	if err := a.sweepGoneTenantServers(ctx, namespace, name); err != nil {
		a.tenantSweeps.schedule(namespace, name, err, func(ctx context.Context) error {
			return a.sweepGoneTenantServers(ctx, namespace, "")
		})
	}
}

// sweepGoneTenantServers sweeps a namespace against the MCPServer objects
// that exist now; server is the removed one ("" for a retry, which names
// none: the key may be live again).
func (a *AggregatorServer) sweepGoneTenantServers(ctx context.Context, namespace, server string) error {
	live, err := tenantDefinitionUIDs(ctx, namespace)
	if err != nil {
		return fmt.Errorf("list the MCPServers of namespace %s: %w", namespace, err)
	}
	owners, err := a.tenantOwners.Owners(ctx, namespace)
	if err != nil {
		return fmt.Errorf("read the owners of namespace %s: %w", namespace, err)
	}
	return a.sweepTenantNamespace(ctx, namespace, owners, live, server)
}

// sweepTenantNamespace forgets the state of the recorded servers that no
// longer exist (live holds the UIDs that do). With none left, everything of
// the namespace goes, also under keys no record names; otherwise the issuer
// keys only gone servers used. The sessions' marks, capabilities and pooled
// clients of the gone servers go too, and of server, the one being
// registered or removed (if any). Then the gone servers are no owners any more.
func (a *AggregatorServer) sweepTenantNamespace(ctx context.Context, namespace string, owners map[string]oauthstore.TenantOwner, live map[string]bool, server string) error {
	var gone []string
	kept := make(map[string]bool)
	liveServers := make(map[string]bool)
	for uid, owner := range owners {
		if live[uid] {
			liveServers[owner.Server] = true
			for _, key := range owner.IssuerKeys {
				kept[key] = true
			}
		} else {
			gone = append(gone, uid)
		}
	}

	var forget []string
	reason := "server deleted"
	if len(liveServers) == 0 {
		forget, reason = nil, "no recorded server of the namespace exists"
	} else {
		if len(gone) == 0 {
			return nil
		}
		for _, uid := range gone {
			for _, key := range owners[uid].IssuerKeys {
				if !kept[key] && !slices.Contains(forget, key) {
					forget = append(forget, key)
				}
			}
		}
	}
	if len(liveServers) == 0 || len(forget) > 0 {
		if err := forgetTenantIssuers(ctx, namespace, forget); err != nil {
			return err
		}
	}

	var servers []string
	if server != "" {
		servers = append(servers, server)
	}
	for _, uid := range gone {
		if s := owners[uid].Server; s != "" && !liveServers[s] && !slices.Contains(servers, s) {
			servers = append(servers, s)
		}
	}
	for _, s := range servers {
		if err := a.forgetServerSessions(ctx, s); err != nil {
			return err
		}
	}
	if err := a.tenantOwners.RemoveOwners(ctx, namespace, gone...); err != nil {
		return fmt.Errorf("forget the gone owners of namespace %s: %w", namespace, err)
	}
	logging.InfoWithAttrs("Aggregator", "tenant_signins_forgotten",
		slog.String("namespace", namespace),
		slog.String("issuerKeys", strings.Join(forget, ",")),
		slog.Bool("wholeNamespace", len(liveServers) == 0),
		slog.String("reason", reason))
	return nil
}

// forgetServerSessions forgets what the sessions hold for a server key: the
// sign-in marks, the capabilities, the pooled clients and the SSO records.
func (a *AggregatorServer) forgetServerSessions(ctx context.Context, server string) error {
	a.revokeServerSessions(ctx, server)
	if a.capabilityStore != nil {
		if err := a.capabilityStore.DeleteServer(ctx, server); err != nil {
			return fmt.Errorf("forget the capabilities of %s: %w", server, err)
		}
	}
	if a.ssoTracker != nil {
		a.ssoTracker.ClearServer(server)
	}
	return nil
}

// forgetTenantIssuers asks the OAuth handler to forget the state filed under
// a namespace's issuer keys (all of them when keys is empty). Without OAuth
// nothing is stored.
func forgetTenantIssuers(ctx context.Context, namespace string, keys []string) error {
	handler := api.GetOAuthHandler()
	if handler == nil {
		return nil
	}
	forgetter, ok := handler.(api.TenantIssuerForgetter)
	if !ok {
		return nil
	}
	return forgetter.ForgetTenantIssuers(ctx, namespace, keys)
}

// serverIssuerKeys returns the issuer keys a server's state is filed under:
// that of its pinned authorization server and that of the one its endpoint
// named.
func serverIssuerKeys(name string, info *ServerInfo) []string {
	var keys []string
	add := func(issuer string) {
		if issuer == "" {
			return
		}
		if key := api.ServerIssuerKey(name, strings.TrimSuffix(issuer, "/")); key != "" && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	if as := authorizationServerOf(info.AuthConfig); as != nil {
		add(as.Issuer)
	}
	if authInfo := info.GetAuthInfo(); authInfo != nil {
		add(authInfo.Issuer)
	}
	return keys
}

// tenantDefinitionUIDs returns the UIDs of the MCPServer objects of a
// namespace.
func tenantDefinitionUIDs(ctx context.Context, namespace string) (map[string]bool, error) {
	manager := api.GetMCPServerManager()
	if manager == nil {
		return nil, fmt.Errorf("no MCPServer manager")
	}
	servers, err := manager.ListMCPServers(ctx)
	if err != nil {
		return nil, err
	}
	uids := make(map[string]bool)
	for _, server := range servers {
		if server.Namespace == namespace && server.UID != "" {
			uids[server.UID] = true
		}
	}
	return uids, nil
}
