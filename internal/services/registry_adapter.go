package services

import (
	"fmt"

	"github.com/giantswarm/muster/v5/internal/api"
)

// RegistryAdapter adapts the ServiceRegistry to implement api.ServiceRegistryHandler
type RegistryAdapter struct {
	registry ServiceRegistry
}

// NewRegistryAdapter creates a new registry adapter
func NewRegistryAdapter(r ServiceRegistry) *RegistryAdapter {
	return &RegistryAdapter{registry: r}
}

// Get returns a service by name
func (r *RegistryAdapter) Get(name string) (api.ServiceInfo, bool) {
	svc, exists := r.registry.Get(name)
	if !exists {
		return nil, false
	}
	return &serviceInfoAdapter{service: svc}, true
}

// GetAll returns all registered services
func (r *RegistryAdapter) GetAll() []api.ServiceInfo {
	services := r.registry.GetAll()
	result := make([]api.ServiceInfo, 0, len(services))
	for _, svc := range services {
		result = append(result, &serviceInfoAdapter{service: svc})
	}
	return result
}

// GetByType returns all services of a specific type
func (r *RegistryAdapter) GetByType(serviceType api.ServiceType) []api.ServiceInfo {
	services := r.registry.GetByType(ServiceType(serviceType))
	result := make([]api.ServiceInfo, 0, len(services))
	for _, svc := range services {
		result = append(result, &serviceInfoAdapter{service: svc})
	}
	return result
}

// Register registers this adapter with the API package
func (r *RegistryAdapter) Register() {
	api.RegisterServiceRegistry(r)
}

// StateVersion implements api.StateVersioned for a service that counts its
// state changes (every BaseService).
func (a *serviceInfoAdapter) StateVersion() (uint64, bool) {
	versioned, ok := a.service.(interface{ StateVersion() uint64 })
	if !ok {
		return 0, false
	}
	return versioned.StateVersion(), true
}

// serviceInfoAdapter adapts a Service to implement api.ServiceInfo and
// api.ConfigurableService.
type serviceInfoAdapter struct {
	service Service
}

var (
	_ api.ConfigurableService          = (*serviceInfoAdapter)(nil)
	_ api.StateUpdater                 = (*serviceInfoAdapter)(nil)
	_ api.TokenExchangeOutcomeRecorder = (*serviceInfoAdapter)(nil)
)

func (s *serviceInfoAdapter) GetName() string {
	return s.service.GetName()
}

func (s *serviceInfoAdapter) GetType() api.ServiceType {
	return api.ServiceType(s.service.GetType())
}

func (s *serviceInfoAdapter) GetState() api.ServiceState {
	return api.ServiceState(s.service.GetState())
}

func (s *serviceInfoAdapter) GetHealth() api.HealthStatus {
	return api.HealthStatus(s.service.GetHealth())
}

func (s *serviceInfoAdapter) GetLastError() error {
	return s.service.GetLastError()
}

func (s *serviceInfoAdapter) GetServiceData() map[string]interface{} {
	if provider, ok := s.service.(ServiceDataProvider); ok {
		return provider.GetServiceData()
	}
	return nil
}

// UpdateConfiguration implements api.ConfigurableService by delegating to the
// underlying service if it supports configuration updates.
func (s *serviceInfoAdapter) UpdateConfiguration(config interface{}) error {
	if configurable, ok := s.service.(interface{ UpdateConfiguration(interface{}) error }); ok {
		return configurable.UpdateConfiguration(config)
	}
	return fmt.Errorf("service %s does not support configuration updates", s.service.GetName())
}

// ConfigurationChanged implements api.ConfigurableService by delegating to the
// underlying service if it supports configuration comparison. Returns true
// (conservative) if the service does not support comparison.
func (s *serviceInfoAdapter) ConfigurationChanged(newConfig interface{}) bool {
	if configurable, ok := s.service.(interface{ ConfigurationChanged(interface{}) bool }); ok {
		return configurable.ConfigurationChanged(newConfig)
	}
	return true
}

// UpdateState implements api.StateUpdater by delegating to the underlying service
// if it implements services.StateUpdater. This enables external state updates
// (e.g., from SSO authentication success) to propagate to the actual service.
func (s *serviceInfoAdapter) UpdateState(state api.ServiceState, health api.HealthStatus, err error) {
	if updater, ok := s.service.(StateUpdater); ok {
		updater.UpdateState(ServiceState(state), HealthStatus(health), err)
	}
}

// RecordTokenExchangeOutcome implements api.TokenExchangeOutcomeRecorder by
// delegating to the underlying service when it records exchange outcomes (an
// MCPServer service served per session). The aggregator reaches services
// only through this adapter, so every interface the aggregator asserts on a
// registry entry has to be forwarded here, or the call is silently dropped.
func (s *serviceInfoAdapter) RecordTokenExchangeOutcome(err error) {
	if recorder, ok := s.service.(api.TokenExchangeOutcomeRecorder); ok {
		recorder.RecordTokenExchangeOutcome(err)
	}
}
