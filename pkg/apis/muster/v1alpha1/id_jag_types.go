package v1alpha1

// IDJAGConfig identifies the backend authorization server, resource and registered client.
type IDJAGConfig struct {
	// Issuer is the exact backend issuer, including any trailing slash.
	// +kubebuilder:validation:Pattern=`^https://`
	Issuer string `json:"issuer" yaml:"issuer"`

	// Resource is the RFC 8707 identifier served by this backend.
	// +kubebuilder:validation:Pattern=`^https://`
	Resource string `json:"resource" yaml:"resource"`

	// ClientID is muster's pre-registered private_key_jwt client at the backend.
	// +kubebuilder:validation:MinLength=1
	ClientID string `json:"clientId" yaml:"clientId"`
}
