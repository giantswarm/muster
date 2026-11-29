package testing

import (
	"context"
	"fmt"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

const (
	scenarioCallerName    = "scenario-caller"
	kubernetesAPIAudience = "https://kubernetes.default.svc"
)

type callerIssuer struct {
	url string
	ca  []byte
}

// The ready check, default client and replica clients all use the same
// bearer. A scenario with its own muster OAuth server keeps its mock login.
func usesScenarioCaller(config *MusterPreConfiguration) bool {
	if instanceMode(config) != ModeKubernetes {
		return false
	}
	for _, server := range config.MockOAuthServers {
		if server.UseAsMusterOAuthServer {
			return false
		}
	}
	return true
}

func callerObjects(namespace string) (*corev1.ServiceAccount, *rbacv1.Role, *rbacv1.RoleBinding) {
	meta := metav1.ObjectMeta{Name: scenarioCallerName, Namespace: namespace}
	account := &corev1.ServiceAccount{ObjectMeta: meta}
	role := &rbacv1.Role{ObjectMeta: meta, Rules: []rbacv1.PolicyRule{{
		APIGroups: []string{musterv1alpha1.GroupVersion.Group}, Resources: []string{"procedureruns"},
		Verbs: []string{"create", "get", "list", "patch"},
	}}}
	binding := &rbacv1.RoleBinding{ObjectMeta: meta,
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
		Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: account.Name, Namespace: namespace}},
	}
	return account, role, binding
}

func mintScenarioCaller(ctx context.Context, kube client.Client, namespace, audience string) (string, error) {
	account, role, binding := callerObjects(namespace)
	for _, obj := range []client.Object{account, role, binding} {
		if err := kube.Create(ctx, obj); err != nil {
			return "", fmt.Errorf("create scenario caller %T in %s: %w", obj, namespace, err)
		}
	}
	req := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{
		Audiences: []string{kubernetesAPIAudience, audience},
	}}
	if err := kube.SubResource("token").Create(ctx, account, req); err != nil {
		return "", fmt.Errorf("request scenario caller token in %s: %w", namespace, err)
	}
	if req.Status.Token == "" {
		return "", fmt.Errorf("TokenRequest returned an empty token for %s/%s", namespace, account.Name)
	}
	return req.Status.Token, nil
}

// TrustedAudiences treats a verified upstream bearer as the session's ID
// token. TrustedIssuers alone authenticates the session without setting one.
func (i *callerIssuer) oauthConfig(audience string) map[string]any {
	return map[string]any{
		keyEnabled: true, "provider": "dex", "baseUrl": audience,
		"trustedAudiences": []string{audience},
		"dex": map[string]any{
			"issuerUrl": i.url, "clientId": "scenario-runner", "clientSecret": "unused",
			"allowPrivateIPJWKS": true,
		},
		"storage": map[string]any{"type": "memory"},
	}
}
