package testing

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/muster/v5/internal/testing/mock"
)

const (
	// organizationNamespacePrefix names an organization's namespace:
	// org-<name>, the namespace its principal is bound to.
	organizationNamespacePrefix = "org-"
	// defaultPrincipalToolset is an organization principal's toolset when the
	// scenario names none.
	defaultPrincipalToolset = "preset:full"
	// organizationDexName is the mock Dex the harness adds for a scenario
	// with organizations that declares no muster OAuth server of its own.
	organizationDexName = "muster-dex"
	// principalSecretClientIDKey and principalSecretClientSecretKey are the
	// keys of an organization principal's client Secret.
	principalSecretClientIDKey     = "client-id"
	principalSecretClientSecretKey = "client-secret" //nolint:gosec // a key name
)

// organizationNamespace is the namespace of the organization name.
func organizationNamespace(name string) string {
	return organizationNamespacePrefix + name
}

// isOrganizationNamespace reports whether namespace is an organization's.
func isOrganizationNamespace(namespace string) bool {
	return strings.HasPrefix(namespace, organizationNamespacePrefix)
}

// organizationClientID is the Dex client of org's principal.
func organizationClientID(org OrganizationConfig) string {
	if org.ClientID != "" {
		return org.ClientID
	}
	return org.Name + "-principal"
}

// organizationToolset is the toolset org's principal is bound to.
func organizationToolset(org OrganizationConfig) []string {
	if len(org.Toolset) > 0 {
		return org.Toolset
	}
	return []string{defaultPrincipalToolset}
}

// organizationSecretName is the Secret, in muster's namespace, that holds
// org's principal's client ID and secret.
func organizationSecretName(org OrganizationConfig) string {
	return org.Name + "-principal"
}

// findOrganization returns the organization of config named name.
func findOrganization(config *MusterPreConfiguration, name string) (OrganizationConfig, bool) {
	if config == nil {
		return OrganizationConfig{}, false
	}
	for _, org := range config.Organizations {
		if org.Name == name {
			return org, true
		}
	}
	return OrganizationConfig{}, false
}

// withOrganizationDex returns config with what its organizations need from
// muster's OAuth server: a mock Dex muster's principals sign in at, signing
// its tokens. The scenario's own muster OAuth server (use_as_muster_oauth_server)
// is that Dex when it declares one; otherwise the harness adds one. config
// itself is not changed.
func withOrganizationDex(config *MusterPreConfiguration) *MusterPreConfiguration {
	if config == nil || len(config.Organizations) == 0 {
		return config
	}
	effective := *config
	effective.MockOAuthServers = slices.Clone(config.MockOAuthServers)
	for i := range effective.MockOAuthServers {
		if effective.MockOAuthServers[i].UseAsMusterOAuthServer {
			effective.MockOAuthServers[i].SignTokens = true
			return &effective
		}
	}
	effective.MockOAuthServers = append(effective.MockOAuthServers, MockOAuthServerConfig{
		Name:                   organizationDexName,
		Profile:                string(mock.ProfileDex),
		Scopes:                 []string{"openid", "profile", "email", "groups"},
		AutoApprove:            true,
		ClientID:               "muster-client",
		ClientSecret:           "muster-secret",
		UseAsMusterOAuthServer: true,
		SignTokens:             true,
	})
	return &effective
}

// musterDexName is the mock OAuth server muster's OAuth server signs people
// and principals in at, "" without one.
func musterDexName(config *MusterPreConfiguration) string {
	if config == nil {
		return ""
	}
	for _, server := range config.MockOAuthServers {
		if server.UseAsMusterOAuthServer {
			return server.Name
		}
	}
	return ""
}

// instanceOrganizations is what an instance's organizations hold: their
// principals' client secrets, by organization, and the mock Dex they sign in
// at.
type instanceOrganizations struct {
	dex     string
	secrets map[string]string
	config  *MusterPreConfiguration
}

// registerPrincipals gives every organization of config a principal at
// muster's mock Dex: a confidential client with the client_credentials grant
// and a secret of this instance, trusted by the tool servers of its
// namespace that take a principal's token for their own audience
// (config.oauth.principal_audience; a server outside the organizations'
// namespaces trusts every principal).
func (m *musterInstanceManager) registerPrincipals(instanceID string, config *MusterPreConfiguration) error {
	if config == nil || len(config.Organizations) == 0 {
		return nil
	}
	dexName := musterDexName(config)
	dex := m.GetMockOAuthServer(instanceID, dexName)
	if dex == nil {
		return fmt.Errorf("organizations need muster's mock Dex, and %q is not running", dexName)
	}
	orgs := &instanceOrganizations{dex: dexName, secrets: map[string]string{}, config: config}
	for _, org := range config.Organizations {
		secret, err := randomSecret()
		if err != nil {
			return err
		}
		orgs.secrets[org.Name] = secret
		dex.AddPrincipalClient(organizationClientID(org), secret)
	}
	for _, server := range config.MCPServers {
		audience := principalAudienceOf(server.Config)
		if audience == "" {
			continue
		}
		for _, org := range config.Organizations {
			if server.Namespace == "" || server.Namespace == org.Name {
				dex.TrustPeer(audience, organizationClientID(org))
			}
		}
	}
	m.mu.Lock()
	if m.organizations == nil {
		m.organizations = make(map[string]*instanceOrganizations)
	}
	m.organizations[instanceID] = orgs
	m.mu.Unlock()
	return nil
}

// randomSecret is a client secret of this run.
func randomSecret() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("failed to generate a client secret: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// organizationsFor returns the organizations of instanceID, nil without.
func (m *musterInstanceManager) organizationsFor(instanceID string) *instanceOrganizations {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.organizations[instanceID]
}

// principalAudienceOf reads a mock's config.oauth.principal_audience: the
// server's Dex client ID, for which it takes a principal's token.
func principalAudienceOf(config map[string]interface{}) string {
	oauth, ok := toStringMap(config["oauth"])
	if !ok {
		return ""
	}
	audience, _ := oauth["principal_audience"].(string)
	return audience
}

// verifyPrincipalsOnMocks makes every mock of config with a principal
// audience verify the principals' tokens for it at muster's mock Dex and
// record their azp.
func (m *musterInstanceManager) verifyPrincipalsOnMocks(instanceID string, config *MusterPreConfiguration) error {
	if config == nil {
		return nil
	}
	principals := map[string]bool{}
	for _, org := range config.Organizations {
		principals[organizationClientID(org)] = true
	}
	for _, server := range config.MCPServers {
		audience := principalAudienceOf(server.Config)
		if audience == "" {
			continue
		}
		srv := m.GetMockHTTPServer(instanceID, server.Name)
		if srv == nil {
			return fmt.Errorf("mcp server %s: oauth.principal_audience stands alone: the server takes the principal's token, not a mock OAuth server's", server.Name)
		}
		dexName := musterDexName(config)
		srv.SetPrincipalVerifier(func(token string) (string, error) {
			dex := m.GetMockOAuthServer(instanceID, dexName)
			if dex == nil {
				return "", fmt.Errorf("no Dex to verify the token at: declare pre_configuration.organizations")
			}
			return dex.VerifyPrincipalToken(token, audience, principals)
		})
	}
	return nil
}

// organizationPrincipalsConfig renders the organizations of config as
// muster's aggregator.oauth.server.organizationPrincipals (giantswarm/muster#1730):
// one principal per organization, bound to org-<name> and its toolset, its
// client Secret in muster's own namespace.
func organizationPrincipalsConfig(config *MusterPreConfiguration) []interface{} {
	principals := make([]interface{}, 0, len(config.Organizations))
	for _, org := range config.Organizations {
		toolset := make([]interface{}, 0, len(organizationToolset(org)))
		for _, selector := range organizationToolset(org) {
			toolset = append(toolset, selector)
		}
		principals = append(principals, map[string]interface{}{
			"organization": org.Name,
			keyNamespace:   organizationNamespace(org.Name),
			"clientId":     organizationClientID(org),
			"toolset":      toolset,
			"clientSecret": map[string]interface{}{"name": organizationSecretName(org)},
		})
	}
	return principals
}

// principalAudiencesConfig pairs each audience with the exact URLs of this
// scenario's running mocks that accept a token for it.
func principalAudiencesConfig(config *MusterPreConfiguration, mocks map[string]*MockHTTPServerInfo) []map[string]interface{} {
	urls := map[string][]string{}
	for _, server := range config.MCPServers {
		audience := principalAudienceOf(server.Config)
		if info := mocks[server.Name]; audience != "" && info != nil {
			urls[audience] = append(urls[audience], info.Endpoint)
		}
	}
	var entries []map[string]interface{}
	for _, audience := range sortedPaths(urls) {
		entries = append(entries, map[string]interface{}{"audience": audience, "urls": urls[audience]})
	}
	return entries
}

// startOrganizations gives a Kubernetes-mode instance its organizations on
// the control plane: each organization's namespace, held by this instance
// alone while it runs (the namespaces are shared by name across the run's
// instances, so two scenarios of one organization take turns), and each
// principal's client Secret in the instance's namespace.
func (m *musterInstanceManager) startOrganizations(ctx context.Context, instanceID string, ik *instanceKubernetes, config *MusterPreConfiguration, logger TestLogger) error {
	if config == nil || len(config.Organizations) == 0 {
		return nil
	}
	namespaces := make([]string, 0, len(config.Organizations))
	for _, org := range config.Organizations {
		namespaces = append(namespaces, organizationNamespace(org.Name))
	}
	// Sorted, so two instances never wait on each other's second namespace.
	sort.Strings(namespaces)
	for _, ns := range namespaces {
		if err := m.acquireNamespace(ctx, ns); err != nil {
			return err
		}
		m.mu.Lock()
		ik.organizationNamespaces = append(ik.organizationNamespaces, ns)
		m.mu.Unlock()
		err := m.controlPlane.client.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("failed to create namespace %s: %w", ns, err)
		}
	}
	orgs := m.organizationsFor(instanceID)
	for _, org := range config.Organizations {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: organizationSecretName(org), Namespace: ik.namespace},
			StringData: map[string]string{
				principalSecretClientIDKey:     organizationClientID(org),
				principalSecretClientSecretKey: orgs.secrets[org.Name],
			},
		}
		if err := m.controlPlane.client.Create(ctx, secret); err != nil {
			return fmt.Errorf("failed to create the client Secret of organization %s: %w", org.Name, err)
		}
	}
	if m.debug {
		logger.Debug("🏢 Organizations of %s: namespaces %v, principals' Secrets in %s\n", instanceID, namespaces, ik.namespace)
	}
	return nil
}

// acquireNamespace waits until no other instance holds the organization
// namespace ns and takes it.
func (m *musterInstanceManager) acquireNamespace(ctx context.Context, ns string) error {
	m.mu.Lock()
	if m.namespaceHolds == nil {
		m.namespaceHolds = make(map[string]chan struct{})
	}
	hold := m.namespaceHolds[ns]
	if hold == nil {
		hold = make(chan struct{}, 1)
		m.namespaceHolds[ns] = hold
	}
	m.mu.Unlock()
	select {
	case hold <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for another scenario to release namespace %s: %w", ns, ctx.Err())
	}
}

// releaseNamespace empties the organization namespace ns of every object
// and hands it to the next instance that waits for it. The namespace itself
// stays: the control plane runs no namespace controller, so a deleted
// namespace would stay terminating and could not be used again.
func (m *musterInstanceManager) releaseNamespace(ctx context.Context, ns string, logger TestLogger) {
	if err := m.purgeNamespace(ctx, ns); err != nil {
		logger.Debug("⚠️  Failed to empty namespace %s: %v\n", ns, err)
	}
	m.mu.Lock()
	hold := m.namespaceHolds[ns]
	m.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		default:
		}
	}
}

// PrincipalToken is the ID token of organization's principal, from muster's
// mock Dex with the client_credentials grant, and when it expires on the
// Dex's clock.
func (m *musterInstanceManager) PrincipalToken(instanceID, organization string) (string, int64, error) {
	orgs := m.organizationsFor(instanceID)
	if orgs == nil {
		return "", 0, fmt.Errorf("as_principal %q: the scenario declares no pre_configuration.organizations", organization)
	}
	org, ok := findOrganization(orgs.config, organization)
	if !ok {
		return "", 0, fmt.Errorf("as_principal %q names no organization of pre_configuration.organizations", organization)
	}
	dex := m.GetMockOAuthServer(instanceID, orgs.dex)
	if dex == nil {
		return "", 0, fmt.Errorf("muster's mock Dex %s is not running", orgs.dex)
	}
	resp, err := dex.ClientCredentialsToken(organizationClientID(org), orgs.secrets[org.Name], "openid")
	if err != nil {
		return "", 0, fmt.Errorf("principal of %s at Dex: %w", organization, err)
	}
	return resp.IDToken, dex.GetClock().Now().Unix() + int64(resp.ExpiresIn), nil
}
