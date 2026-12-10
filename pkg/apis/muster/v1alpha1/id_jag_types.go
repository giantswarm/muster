package v1alpha1

// IDJAGConfig identifies the backend authorization server, resource and registered client.
type IDJAGConfig struct {
	// Issuer is the exact backend issuer, including any trailing slash. When
	// unset, it is the only authorization server listed in the backend's
	// RFC 9728 protected resource metadata, which must be on the backend's
	// origin. When set, it pins the issuer: the metadata must list it.
	// +kubebuilder:validation:Pattern=`^https://`
	// +optional
	Issuer string `json:"issuer,omitempty" yaml:"issuer,omitempty"`

	// Resource is the RFC 8707 identifier served by this backend. When unset,
	// it is the resource named in the backend's RFC 9728 protected resource
	// metadata. When set, it pins the resource: the metadata must name it.
	// +kubebuilder:validation:Pattern=`^https://`
	// +optional
	Resource string `json:"resource,omitempty" yaml:"resource,omitempty"`

	// ClientID is muster's private_key_jwt client at the backend. It defaults to
	// the URL of muster's ID-JAG Client ID Metadata Document; set it only for a
	// backend that registered muster under another client ID.
	// +optional
	ClientID string `json:"clientId,omitempty" yaml:"clientId,omitempty"`
}
