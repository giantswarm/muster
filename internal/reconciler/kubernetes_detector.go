package reconciler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/muster/v5/internal/config"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"

	"github.com/giantswarm/muster/v5/pkg/logging"
)

// KubernetesDetector implements ChangeDetector using controller-runtime informers.
//
// It watches muster CRDs (MCPServer, Workflow) via Kubernetes informers
// and generates change events when resources are created, updated, or deleted.
//
// This detector provides native Kubernetes integration with proper event handling,
// caching, and efficient watch-based change detection.
type KubernetesDetector struct {
	mu sync.RWMutex

	// restConfig is the Kubernetes REST configuration
	restConfig *rest.Config

	// namespace is the Kubernetes namespace to watch (empty for all namespaces)
	namespace string

	// mcpServersInAllNamespaces widens the watch of MCPServer objects to every
	// namespace; the other types stay in namespace. It is set with
	// mcpServerNamespaces (WatchMCPServerScope).
	mcpServersInAllNamespaces bool

	// organizationNamespaces are the namespaces besides namespace with an
	// organization principal, whose Workflow and MCPServer objects are
	// watched (WatchOrganizationNamespaces).
	organizationNamespaces []string

	// mcpServerNamespaces selects the namespaces besides namespace whose
	// servers are served; empty, none.
	mcpServerNamespaces config.NamespaceSelectors

	// mcpServerSelector selects the served MCPServer objects by their labels;
	// nil, every one.
	mcpServerSelector labels.Selector

	// synced is set once the cache has synced: the initial listing already
	// reconciles every server, so only later changes reconcile a namespace.
	synced atomic.Bool

	// cache is the controller-runtime cache for watching resources
	cache cache.Cache

	// scheme is the runtime scheme with registered types
	scheme *runtime.Scheme

	// resourceTypes is the set of resource types being watched
	resourceTypes map[ResourceType]bool

	// changeChan is the channel to send change events to
	changeChan chan<- ChangeEvent

	// ctx is the detector's context
	ctx context.Context

	// cancelFunc cancels the detector's context
	cancelFunc context.CancelFunc

	// running indicates if the detector is active
	running bool

	// informerRegistrations tracks registered event handlers for cleanup
	informerRegistrations []toolscache.ResourceEventHandlerRegistration

	// wait is the pause between informer setup attempts; tests replace it
	// so a retry does not sleep.
	wait func(context.Context, time.Duration) error
}

// An informer whose setup fails -- the apiserver not answering the REST
// mapping's discovery call yet, a CRD not installed -- is set up again with
// capped backoff for as long as it takes. Start returns only once every
// watched type has its informer, so the reconcile manager, and with it the
// aggregator that binds the port, waits: the pod is not ready while a watch
// is missing, and one line per attempt says which and why. Claiming success
// with a missing informer let a pod go ready that never observed a change
// (giantswarm/muster#1147).
const (
	informerSetupInitialBackoff = time.Second
	informerSetupMaxBackoff     = 8 * time.Second
)

// NewKubernetesDetector creates a new Kubernetes change detector.
//
// Args:
//   - restConfig: Kubernetes REST configuration for API access
//   - namespace: Namespace to watch (empty string watches all namespaces)
//
// Returns:
//   - *KubernetesDetector: The configured detector
//   - error: Error if scheme registration fails
func NewKubernetesDetector(restConfig *rest.Config, namespace string) (*KubernetesDetector, error) {
	// Create scheme with standard Kubernetes types and muster CRDs
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(musterv1alpha1.AddToScheme(scheme))

	return &KubernetesDetector{
		restConfig:            restConfig,
		namespace:             namespace,
		scheme:                scheme,
		resourceTypes:         make(map[ResourceType]bool),
		informerRegistrations: make([]toolscache.ResourceEventHandlerRegistration, 0),
		wait:                  sleepContext,
	}, nil
}

// Start begins watching for Kubernetes resource changes.
func (d *KubernetesDetector) Start(ctx context.Context, changes chan<- ChangeEvent) error {
	d.mu.Lock()
	if d.running {
		d.mu.Unlock()
		return nil
	}

	d.ctx, d.cancelFunc = context.WithCancel(ctx)
	d.changeChan = changes
	d.running = true
	d.mu.Unlock()

	// Create the cache
	c, err := cache.New(d.restConfig, d.cacheOptions())
	if err != nil {
		d.mu.Lock()
		d.running = false
		d.mu.Unlock()
		return fmt.Errorf("failed to create cache: %w", err)
	}

	d.mu.Lock()
	d.cache = c
	d.mu.Unlock()

	// Setup informers for all registered resource types
	if err := d.setupInformers(); err != nil {
		d.mu.Lock()
		d.running = false
		d.mu.Unlock()
		return fmt.Errorf("failed to setup informers: %w", err)
	}
	if err := d.setupScopeInformers(); err != nil {
		d.mu.Lock()
		d.running = false
		d.mu.Unlock()
		return fmt.Errorf("failed to setup informers: %w", err)
	}

	// Start the cache in a goroutine
	go func() {
		if err := d.cache.Start(d.ctx); err != nil {
			logging.Error("KubernetesDetector", err, "Cache stopped with error")
		}
	}()

	// Wait for cache to sync
	if !d.cache.WaitForCacheSync(d.ctx) {
		d.mu.Lock()
		d.running = false
		d.mu.Unlock()
		return fmt.Errorf("failed to sync cache")
	}
	d.synced.Store(true)

	d.mu.RLock()
	informers := len(d.informerRegistrations)
	d.mu.RUnlock()
	logging.Info("KubernetesDetector", "Started watching Kubernetes resources in namespace: %s (%d informers)", d.namespaceDisplay(), informers)
	return nil
}

// cacheOptions scopes the watch per resource type: every type to the
// detector's namespace (all namespaces when it is empty), MCPServer objects
// to all namespaces with a namespace selector, and MCPServer and Workflow
// objects to the organizations' namespaces as well when the detector is told
// so.
func (d *KubernetesDetector) cacheOptions() cache.Options {
	opts := cache.Options{
		Scheme: d.scheme,
	}
	if d.namespace == "" {
		return opts
	}
	opts.DefaultNamespaces = map[string]cache.Config{
		d.namespace: {},
	}
	byObject := func(obj client.Object, namespaces map[string]cache.Config) {
		if opts.ByObject == nil {
			opts.ByObject = map[client.Object]cache.ByObject{}
		}
		opts.ByObject[obj] = cache.ByObject{Namespaces: namespaces}
	}
	// One map per type: the cache writes each type's defaults into it.
	organizations := func() map[string]cache.Config {
		namespaces := map[string]cache.Config{d.namespace: {}}
		for _, ns := range d.organizationNamespaces {
			namespaces[ns] = cache.Config{}
		}
		return namespaces
	}
	switch {
	case d.mcpServersInAllNamespaces:
		// An empty, non-nil map caches the type in all namespaces.
		byObject(&musterv1alpha1.MCPServer{}, map[string]cache.Config{})
	case len(d.organizationNamespaces) > 0:
		byObject(&musterv1alpha1.MCPServer{}, organizations())
	}
	if len(d.organizationNamespaces) > 0 {
		byObject(&musterv1alpha1.Workflow{}, organizations())
	}
	return opts
}

// errUnsupportedResourceType marks a type the detector has no informer for, a
// programming error that no retry fixes.
var errUnsupportedResourceType = errors.New("unsupported resource type")

// setupInformers creates informers for all registered resource types,
// retrying the ones that fail with capped backoff (1 s doubling to 8 s) and
// logging one line per failed attempt. It returns an error only when the
// detector's context ends before every informer is set up.
func (d *KubernetesDetector) setupInformers() error {
	d.mu.RLock()
	pending := make([]ResourceType, 0, len(d.resourceTypes))
	for rt := range d.resourceTypes {
		pending = append(pending, rt)
	}
	d.mu.RUnlock()

	backoff := informerSetupInitialBackoff
	for attempt := 1; ; attempt++ {
		var failed []ResourceType
		var lastErr error
		for _, rt := range pending {
			if err := d.setupInformerForType(rt); err != nil {
				if errors.Is(err, errUnsupportedResourceType) {
					return err
				}
				logging.Warn("KubernetesDetector", "Informer for %s is not set up, retrying in %s (attempt %d): %v", rt, backoff, attempt, err)
				failed = append(failed, rt)
				lastErr = err
			}
		}
		if len(failed) == 0 {
			return nil
		}
		if err := d.wait(d.ctx, backoff); err != nil {
			return fmt.Errorf("informers for %v not set up after %d attempts (last error: %v): %w", failed, attempt, lastErr, err)
		}
		pending = failed
		backoff = min(backoff*2, informerSetupMaxBackoff)
	}
}

// sleepContext pauses for d or until ctx is done, whichever comes first.
func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// setupInformerForType creates an informer for a specific resource type.
func (d *KubernetesDetector) setupInformerForType(resourceType ResourceType) error {
	var obj client.Object
	switch resourceType {
	case ResourceTypeMCPServer:
		obj = &musterv1alpha1.MCPServer{}
	case ResourceTypeWorkflow:
		obj = &musterv1alpha1.Workflow{}
	default:
		return fmt.Errorf("%w: %s", errUnsupportedResourceType, resourceType)
	}

	// Get informer for the object type
	informer, err := d.cache.GetInformer(d.ctx, obj)
	if err != nil {
		return fmt.Errorf("failed to get informer for %s: %w", resourceType, err)
	}

	// Create an event handler for this resource type
	handler := d.createEventHandler(resourceType)

	// Register the event handler with the informer
	registration, err := informer.AddEventHandler(handler)
	if err != nil {
		return fmt.Errorf("failed to add event handler for %s: %w", resourceType, err)
	}

	d.mu.Lock()
	d.informerRegistrations = append(d.informerRegistrations, registration)
	d.mu.Unlock()

	logging.Debug("KubernetesDetector", "Setup informer for resource type: %s", resourceType)
	return nil
}

// createEventHandler creates a ResourceEventHandler for a specific resource type.
func (d *KubernetesDetector) createEventHandler(resourceType ResourceType) toolscache.ResourceEventHandler {
	return toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			d.handleAdd(resourceType, obj)
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			d.handleUpdate(resourceType, oldObj, newObj)
		},
		DeleteFunc: func(obj interface{}) {
			d.handleDelete(resourceType, obj)
		},
	}
}

// handleAdd processes an add event from the informer.
func (d *KubernetesDetector) handleAdd(resourceType ResourceType, obj interface{}) {
	clientObj, ok := obj.(client.Object)
	if !ok {
		logging.Warn("KubernetesDetector", "Failed to extract client.Object from add event")
		return
	}

	changeEvent := ChangeEvent{
		Type:      resourceType,
		Name:      clientObj.GetName(),
		Namespace: clientObj.GetNamespace(),
		Operation: OperationCreate,
		Timestamp: time.Now(),
		Source:    SourceKubernetes,
	}

	d.sendChangeEvent(changeEvent)
	if resourceType == ResourceTypeMCPServer {
		d.reconcileShadowedNamespaces(clientObj)
	}
}

// handleUpdate processes an update event from the informer.
//
// With the status subresource enabled (+kubebuilder:subresource:status),
// only spec changes increment metadata.generation. Status-only updates
// are filtered out to prevent reconciliation loops where syncStatus
// triggers informer events that re-trigger reconciliation.
//
// Metadata-only changes (labels, annotations) do not increment generation
// either and are filtered, except a label change that moves an MCPServer in
// or out of the server selector (WatchMCPServerScope).
func (d *KubernetesDetector) handleUpdate(resourceType ResourceType, oldObj, newObj interface{}) {
	oldClientObj, oldOk := oldObj.(client.Object)
	newClientObj, newOk := newObj.(client.Object)
	if !oldOk || !newOk {
		logging.Warn("KubernetesDetector", "Failed to extract client.Object from update event")
		return
	}

	selectionChanged := resourceType == ResourceTypeMCPServer && d.selectionChanged(oldClientObj, newClientObj)
	if oldClientObj.GetGeneration() == newClientObj.GetGeneration() && !selectionChanged {
		logging.Debug("KubernetesDetector", "Skipping status-only update for %s/%s/%s (generation %d)",
			resourceType, newClientObj.GetNamespace(), newClientObj.GetName(), newClientObj.GetGeneration())
		return
	}

	changeEvent := ChangeEvent{
		Type:      resourceType,
		Name:      newClientObj.GetName(),
		Namespace: newClientObj.GetNamespace(),
		Operation: OperationUpdate,
		Timestamp: time.Now(),
		Source:    SourceKubernetes,
	}

	d.sendChangeEvent(changeEvent)
	if resourceType == ResourceTypeMCPServer {
		d.reconcileShadowedNamespaces(oldClientObj, newClientObj)
	}
}

// handleDelete processes a delete event from the informer.
func (d *KubernetesDetector) handleDelete(resourceType ResourceType, obj interface{}) {
	// Handle DeletedFinalStateUnknown for objects deleted while controller was down
	if deletedState, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		obj = deletedState.Obj
	}

	clientObj, ok := obj.(client.Object)
	if !ok {
		logging.Warn("KubernetesDetector", "Failed to extract client.Object from delete event")
		return
	}

	changeEvent := ChangeEvent{
		Type:      resourceType,
		Name:      clientObj.GetName(),
		Namespace: clientObj.GetNamespace(),
		Operation: OperationDelete,
		Timestamp: time.Now(),
		Source:    SourceKubernetes,
	}

	d.sendChangeEvent(changeEvent)
	if resourceType == ResourceTypeMCPServer {
		d.reconcileShadowedNamespaces(clientObj)
	}
}

// sendChangeEvent sends a change event to the output channel, waiting while
// the channel is full until the detector stops.
//
// Each informer handler runs on its own goroutine behind an unbounded buffer,
// so waiting here only paces that handler: the initial listing of hundreds of
// objects reaches the manager in full, and a change arriving during it queues
// behind the listing instead of being dropped (giantswarm/muster#1469).
func (d *KubernetesDetector) sendChangeEvent(event ChangeEvent) {
	d.mu.RLock()
	changeChan := d.changeChan
	running := d.running
	var stopped <-chan struct{}
	if d.ctx != nil {
		stopped = d.ctx.Done()
	}
	d.mu.RUnlock()

	if !running || changeChan == nil {
		return
	}

	select {
	case changeChan <- event:
		logging.Debug("KubernetesDetector", "Emitted change event: %s %s/%s/%s",
			event.Operation, event.Type, event.Namespace, event.Name)
	case <-stopped:
		logging.Debug("KubernetesDetector", "Detector stopped, not emitting change event for %s/%s/%s",
			event.Type, event.Namespace, event.Name)
	}
}

// Stop gracefully stops the Kubernetes detector.
func (d *KubernetesDetector) Stop() error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if !d.running {
		return nil
	}

	d.running = false

	// Cancel the context to stop the cache and informers
	if d.cancelFunc != nil {
		d.cancelFunc()
	}

	// Clear registrations (they are automatically removed when cache stops)
	d.informerRegistrations = nil

	logging.Info("KubernetesDetector", "Stopped Kubernetes detector")
	return nil
}

// GetSource returns the change source type.
func (d *KubernetesDetector) GetSource() ChangeSource {
	return SourceKubernetes
}

// AddResourceType adds a resource type to watch.
func (d *KubernetesDetector) AddResourceType(resourceType ResourceType) error {
	d.mu.Lock()
	d.resourceTypes[resourceType] = true
	running := d.running
	c := d.cache
	d.mu.Unlock()

	// If already running, add the informer immediately
	if running && c != nil {
		return d.setupInformerForType(resourceType)
	}

	return nil
}

// RemoveResourceType removes a resource type from watching.
func (d *KubernetesDetector) RemoveResourceType(resourceType ResourceType) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	delete(d.resourceTypes, resourceType)

	// Note: controller-runtime cache doesn't support removing individual informers,
	// but since we track resourceTypes, we won't process events for removed types

	return nil
}

// namespaceDisplay returns a display string for the namespace.
func (d *KubernetesDetector) namespaceDisplay() string {
	if d.namespace == "" {
		return "all namespaces"
	}
	if d.mcpServersInAllNamespaces {
		return d.namespace + " (MCPServer objects in all namespaces)"
	}
	if len(d.organizationNamespaces) > 0 {
		return d.namespace + " (and the organizations' " + strings.Join(d.organizationNamespaces, ", ") + ")"
	}
	return d.namespace
}

// GetRestConfig returns the REST config for creating a Kubernetes detector.
// This is a convenience function that uses controller-runtime's config detection.
func GetRestConfig() (*rest.Config, error) {
	return ctrl.GetConfig()
}

// IsKubernetesAvailable checks if Kubernetes cluster access is available.
func IsKubernetesAvailable() bool {
	config, err := ctrl.GetConfig()
	if err != nil {
		return false
	}

	// Try to create a simple client to verify connectivity
	_, err = client.New(config, client.Options{})
	return err == nil
}
