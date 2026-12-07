package v1alpha1

// IDJAGConfig identifies the backend authorization server, resource and registered client.
type IDJAGConfig struct {
	// Issuer is the exact backend issuer, including any trailing slash.
	// +kubebuilder:validation:Pattern=`^https://`
	Issuer string `json:"issuer" yaml:"issuer"`

	// Resource is the RFC 8707 identifier served by this backend.
	// +kubebuilder:validation:Pattern=`^https://`
	Resource string `json:"resource" yaml:"resource"`

	// ClientID is muster's private_key_jwt client at the backend. It defaults to
	// the URL of muster's ID-JAG Client ID Metadata Document; set it only for a
	// backend that registered muster under another client ID.
	// +optional
	ClientID string `json:"clientId,omitempty" yaml:"clientId,omitempty"`
}
