package app

import (
	"k8s.io/apimachinery/pkg/types"

	mcpserverPkg "github.com/giantswarm/muster/v5/internal/mcpserver"
)

// credentialsOptions returns the secret binding of the credentials adapter:
// muster's own Secrets (secretBinding.protectedSecrets and the organization
// principals' client Secrets, in its namespace), which no MCPServer may read,
// and, in Kubernetes mode, the admission policy that must be in force for
// muster to read any Secret for an MCPServer
// (secretBinding.admissionPolicyBinding). Other Secrets muster's
// configuration names (provider Apps, broker targets and clients) are not
// protected: an MCPServer may share them (a broker target's token-exchange
// Secret, a provider App's client).
func credentialsOptions(cfg *Config, namespace string, kubernetesMode bool) []mcpserverPkg.CredentialsOption {
	opts := []mcpserverPkg.CredentialsOption{
		mcpserverPkg.WithProtectedSecrets(protectedSecrets(cfg, namespace)...),
	}
	if kubernetesMode {
		opts = append(opts, mcpserverPkg.WithSecretReferencePolicy(cfg.MusterConfig.SecretBinding.AdmissionPolicyBinding))
		opts = append(opts, mcpserverPkg.WithBoundCredentialSecretNamePrefix(cfg.MusterConfig.SecretBinding.BoundCredentialSecretNamePrefix))
	}
	return opts
}

// protectedSecrets lists muster's own Secrets, in muster's namespace: those
// secretBinding.protectedSecrets lists and the client Secrets muster acts as
// an organization's principal with, which would let an MCPServer act as it.
func protectedSecrets(cfg *Config, namespace string) []types.NamespacedName {
	names := append([]string(nil), cfg.MusterConfig.SecretBinding.ProtectedSecrets...)
	for _, p := range cfg.MusterConfig.Aggregator.OAuth.Server.OrganizationPrincipals {
		if p.ClientSecret != nil {
			names = append(names, p.ClientSecret.Name)
		}
	}
	var out []types.NamespacedName
	for _, name := range names {
		if name != "" {
			out = append(out, types.NamespacedName{Namespace: namespace, Name: name})
		}
	}
	return out
}
