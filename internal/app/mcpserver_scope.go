package app

import (
	"fmt"

	"github.com/giantswarm/muster/v5/internal/config"
	mcpserverPkg "github.com/giantswarm/muster/v5/internal/mcpserver"
)

// mcpServerScope returns the MCPServer objects muster serves in Kubernetes
// mode: those of its namespace, of the namespaces the namespace selectors
// select and of the organization principals' namespaces, whose servers the
// principals call, narrowed by the server selector.
func mcpServerScope(cfg *config.MusterConfig, namespace string) (mcpserverPkg.Scope, error) {
	var scope mcpserverPkg.Scope
	var err error
	if scope.Namespaces, err = cfg.MCPServerNamespaces(); err != nil {
		return mcpserverPkg.Scope{}, err
	}
	if scope.Servers, err = cfg.MCPServerSelector.Selector(); err != nil {
		return mcpserverPkg.Scope{}, fmt.Errorf("mcpServerSelector: %w", err)
	}
	scope.Organizations = config.OrganizationNamespaces(cfg.Aggregator.OAuth.Server.OrganizationPrincipals, namespace)
	return scope, nil
}
