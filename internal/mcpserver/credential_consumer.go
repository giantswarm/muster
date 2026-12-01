package mcpserver

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/muster/v5/internal/api"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// consumersAnnotation is credential-api's JSON array of confirmed
// Kubernetes consumer identities and destinations, stored beside the value.
const consumersAnnotation = "credential.giantswarm.io/consumers"

const mcpServerKind = "MCPServer"

type credentialConsumer struct {
	APIVersion   string   `json:"apiVersion"`
	Kind         string   `json:"kind"`
	Name         string   `json:"name"`
	UID          string   `json:"uid"`
	Destinations []string `json:"destinations"`
}

// WithBoundCredentialSecretNamePrefix requires an exact prefix plus the
// MCPServer's name, owner UID and confirmed destinations for those Secrets.
func WithBoundCredentialSecretNamePrefix(prefix string) CredentialsOption {
	return func(adapter *CredentialsAdapter) { adapter.binding.boundSecretNamePrefix = prefix }
}

func (b *secretBinding) checkBoundCredential(request *secretRequest, namespace string, secret *corev1.Secret) error {
	encoded, marked := secret.Annotations[consumersAnnotation]
	prefixed := b.boundSecretNamePrefix != "" && strings.HasPrefix(secret.Name, b.boundSecretNamePrefix)
	if !marked && !prefixed {
		return nil
	}
	refuse := func(reason string) error {
		return fmt.Errorf("MCPServer %s may not read Secret %s/%s named in %s: %w (%s)",
			request.owner, namespace, secret.Name, request.field, api.ErrSecretNotBound, reason)
	}
	if prefixed && secret.Name != b.boundSecretNamePrefix+request.owner.Name {
		return refuse("consumer name")
	}
	if secret.Type != corev1.SecretTypeOpaque || !ownedBy(request.owner, namespace, secret) {
		return refuse("consumer ownership or Secret type")
	}
	if request.field != api.SecretFieldHeadersFrom && request.field != api.SecretFieldAuthorizationServer {
		return refuse("credential field")
	}
	var consumers []credentialConsumer
	if !marked || json.Unmarshal([]byte(encoded), &consumers) != nil {
		return refuse("missing or invalid consumer metadata")
	}
	if len(request.owner.Destinations) == 0 {
		return refuse("unresolved destinations")
	}
	for _, consumer := range consumers {
		version, err := schema.ParseGroupVersion(consumer.APIVersion)
		if err != nil || version.Group != musterv1alpha1.GroupVersion.Group || version.Version == "" || consumer.Kind != mcpServerKind ||
			consumer.Name != request.owner.Name || consumer.UID != request.owner.UID {
			continue
		}
		for _, destination := range request.owner.Destinations {
			if destination == "" || !slices.Contains(consumer.Destinations, destination) {
				return refuse("unconfirmed destination")
			}
		}
		return nil
	}
	return refuse("consumer identity")
}
