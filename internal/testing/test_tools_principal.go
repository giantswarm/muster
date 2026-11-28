package testing

import (
	"context"
	"fmt"
	"time"
)

// principalTokenRenewal is how long before its expiry (on the mock Dex's
// clock) a principal's connection is replaced with one on a new token, as
// muster renews its own.
const principalTokenRenewal = 5 * time.Minute

// principalClient is a connection to muster as an organization's principal
// and when its token expires (Unix seconds, the Dex's clock).
type principalClient struct {
	client MCPTestClient
	exp    int64
}

// ClientForPrincipal returns the connection a step with as_principal calls
// through: to replica's endpoint, presenting the ID token the
// organization's principal gets at muster's mock Dex with the
// client_credentials grant. muster keeps one session per principal, so a
// connection on a new token is the same session to it.
func (h *TestToolsHandler) ClientForPrincipal(ctx context.Context, organization string, replica int) (MCPTestClient, error) {
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	if count := replicaCount(h.currentInstance); replica < 0 || replica >= count {
		return nil, fmt.Errorf("replica %d is out of range: the instance runs %d (pre_configuration.replicas)", replica, count)
	}
	key := fmt.Sprintf("%s#%d", organization, replica)
	if pc := h.principalClients[key]; pc != nil {
		if now, ok := h.instanceManager.dexNow(h.currentInstance.ID); ok && now.Add(principalTokenRenewal).Unix() < pc.exp {
			return pc.client, nil
		}
		_ = pc.client.Close()
		delete(h.principalClients, key)
	}
	token, exp, err := h.instanceManager.PrincipalToken(h.currentInstance.ID, organization)
	if err != nil {
		return nil, err
	}
	endpoint := replicaView(h.currentInstance, replica).Endpoint
	client := NewMCPTestClientWithLogger(h.debug, h.logger)
	if err := client.ConnectWithAuth(ctx, endpoint, token); err != nil {
		return nil, fmt.Errorf("connecting to muster as the principal of %s: %w", organization, err)
	}
	if h.principalClients == nil {
		h.principalClients = make(map[string]*principalClient)
	}
	h.principalClients[key] = &principalClient{client: client, exp: exp}
	return client, nil
}

// dropPrincipalClients closes every principal's connection; the next step
// as a principal connects again.
func (h *TestToolsHandler) dropPrincipalClients() {
	for key, pc := range h.principalClients {
		_ = pc.client.Close()
		delete(h.principalClients, key)
	}
}

// dropSideClients closes the replicas' and the principals' connections,
// whose processes a restart, an upgrade or a leader loss replaced; the steps
// after connect again.
func (h *TestToolsHandler) dropSideClients() {
	h.dropReplicaClients()
	h.dropPrincipalClients()
}

// dexNow is the time on the clock of the instance's mock Dex.
func (m *musterInstanceManager) dexNow(instanceID string) (time.Time, bool) {
	orgs := m.organizationsFor(instanceID)
	if orgs == nil {
		return time.Time{}, false
	}
	dex := m.GetMockOAuthServer(instanceID, orgs.dex)
	if dex == nil {
		return time.Time{}, false
	}
	return dex.GetClock().Now(), true
}
