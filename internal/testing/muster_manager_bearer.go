package testing

import (
	"context"
	"crypto/rand"
	"fmt"
)

// testResourceBearer authenticates the harness without creating provider grants.
func (m *musterInstanceManager) testResourceBearer(instanceID, serverName string, port int) (string, error) {
	issuer := m.GetMockOAuthServer(instanceID, serverName)
	if issuer == nil {
		return "", fmt.Errorf("mock issuer %q is unavailable", serverName)
	}
	return issuer.MintSignedJWT(map[string]any{
		"sub": "test-user-123", "aud": fmt.Sprintf("http://localhost:%d", port),
		"client_id": "muster-test-harness", "jti": rand.Text(),
		"email": "test@example.com", "email_verified": true,
		"scope": "openid profile email",
	}, "at+jwt")
}

func (m *musterInstanceManager) defaultClientBearer(ctx context.Context, instanceID string, port int, servers map[string]*MockOAuthServerInfo) (string, error) {
	for name, info := range servers {
		if info.UseAsMusterOAuthServer {
			return m.testResourceBearer(instanceID, name, port)
		}
	}
	if ik := m.kubernetesFor(instanceID); ik != nil && ik.callerIssuer != nil {
		return mintScenarioCaller(ctx, m.controlPlane.client, ik.namespace, fmt.Sprintf("http://localhost:%d", port))
	}
	return "", nil
}
