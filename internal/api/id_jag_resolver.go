package api

import (
	"context"
	"fmt"
	"sync"
)

// IDJAGResolver resolves a backend's ID-JAG issuer and resource from its
// RFC 9728 protected resource metadata, as every exchange for a caller does.
type IDJAGResolver interface {
	// ResolveIDJAG returns a copy of grant with the issuer and resource the
	// exchange uses. A metadata fetch that got no answer is a
	// TokenEndpointUnavailableError; metadata that names no usable issuer or
	// resource, or contradicts a configured one, is an IDJAGMetadataError.
	ResolveIDJAG(ctx context.Context, serverKey, serverURL string, grant *IDJAGConfig) (*IDJAGConfig, error)
}

// IDJAGMetadataError reports that a backend's metadata cannot serve an ID-JAG
// exchange: its RFC 9728 protected resource metadata supplies no usable issuer
// or resource, or its authorization server's RFC 8414 metadata names another
// issuer or does not offer the JWT bearer grant. Every caller's exchange fails
// the same way until the backend or the MCPServer changes.
type IDJAGMetadataError struct {
	Err error
}

func (e *IDJAGMetadataError) Error() string {
	return fmt.Sprintf("ID-JAG backend metadata: %v", e.Err)
}

func (e *IDJAGMetadataError) Unwrap() error { return e.Err }

var (
	idJAGResolver      IDJAGResolver
	idJAGResolverMutex sync.RWMutex
)

// RegisterIDJAGResolver registers the ID-JAG resolver.
func RegisterIDJAGResolver(r IDJAGResolver) {
	idJAGResolverMutex.Lock()
	defer idJAGResolverMutex.Unlock()
	idJAGResolver = r
}

// GetIDJAGResolver returns the registered resolver, or nil before the
// aggregator registers one.
func GetIDJAGResolver() IDJAGResolver {
	idJAGResolverMutex.RLock()
	defer idJAGResolverMutex.RUnlock()
	return idJAGResolver
}
