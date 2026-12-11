package aggregator

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/valkey-io/valkey-go"

	"github.com/giantswarm/muster/v5/internal/api"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
)

// gatedCapStore is the Valkey capability store counting the stamped reads
// of a whole session -- one per catalogue build, two for a build that
// re-listed entries -- and, while hold is set,
// holding each such read after it was answered until the test lets it go.
// beforeRead runs before a stamped read, failRead fails it.
type gatedCapStore struct {
	*oauthstore.ValkeyCapabilityStore
	reads      atomic.Int32
	hold       chan struct{}
	release    chan struct{}
	beforeRead func()
	failRead   error
}

func (s *gatedCapStore) GetAllStamped(ctx context.Context, sessionID string) (oauthstore.StampedCapabilities, error) {
	if s.beforeRead != nil {
		s.beforeRead()
	}
	s.reads.Add(1)
	if s.failRead != nil {
		// What a failed read returns beside its error is no promise: here
		// the stamp of the store as it is, which a cache must not keep.
		read, _ := s.ValkeyCapabilityStore.GetAllStamped(ctx, sessionID)
		return oauthstore.StampedCapabilities{Stamp: read.Stamp, ExpiresIn: oauthstore.NoDocumentExpiry}, s.failRead
	}
	read, err := s.ValkeyCapabilityStore.GetAllStamped(ctx, sessionID)
	if s.hold != nil {
		s.hold <- struct{}{}
		<-s.release
	}
	return read, err
}

// holdBuilds makes every build stop after its store read until the test
// calls the returned release; the returned channel receives once per build
// that reached the hold.
func (s *gatedCapStore) holdBuilds(t *testing.T) (held <-chan struct{}, release func()) {
	t.Helper()
	s.hold, s.release = make(chan struct{}, 16), make(chan struct{})
	released := false
	release = func() {
		if !released {
			released = true
			close(s.release)
		}
	}
	t.Cleanup(release)
	return s.hold, release
}

// catalogueRig is an aggregator with the session catalogue cache over a
// Valkey stand-in: a connected server without session auth (tools), two
// servers each session signs in to (github, gitlab), and a second store over
// the same Valkey standing for another replica.
type catalogueRig struct {
	valkey  *miniredis.Miniredis
	agg     *AggregatorServer
	store   *gatedCapStore
	replica *oauthstore.ValkeyCapabilityStore
	states  *stateStubServiceRegistry
	now     *time.Time
}

func newCatalogueRig(t *testing.T) *catalogueRig {
	t.Helper()
	srv := miniredis.RunT(t)
	newClient := func() valkey.Client {
		vk, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{srv.Addr()}, DisableCache: true})
		require.NoError(t, err)
		t.Cleanup(vk.Close)
		return vk
	}
	vk := newClient()
	store := &gatedCapStore{ValkeyCapabilityStore: oauthstore.NewValkeyCapabilityStore(vk, oauthstore.DefaultCapabilityStoreTTL, "muster:")}
	replica := oauthstore.NewValkeyCapabilityStore(newClient(), oauthstore.DefaultCapabilityStoreTTL, "muster:")

	states := &stateStubServiceRegistry{states: map[string]api.ServiceState{}}
	api.RegisterServiceRegistry(states)
	t.Cleanup(func() { api.RegisterServiceRegistry(nil) })

	pool := NewSessionConnectionPool(DefaultConnectionPoolMaxAge)
	t.Cleanup(pool.Stop)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cache := newSessionCatalogue()
	cache.now = func() time.Time { return now }
	agg := &AggregatorServer{
		config:            AggregatorConfig{MusterPrefix: "x"},
		registry:          NewServerRegistry("x"),
		toolManager:       newActiveItemManager(),
		authStore:         oauthstore.NewValkeySessionAuthStore(vk, oauthstore.DefaultCapabilityStoreTTL, "muster:"),
		capabilityStore:   store,
		connPool:          pool,
		ssoTracker:        newSSOTracker(),
		subjectSessions:   newSubjectSessionTracker(),
		authMetrics:       NewAuthMetrics(),
		downstreamMetrics: newDownstreamMetrics(),
		core:              newCoreCatalogue(),
		sessionCatalogue:  cache,
	}
	ctx := context.Background()
	require.NoError(t, agg.registry.Register(ctx, ServerRegistration{Name: "tools"}, &mockMCPClient{tools: []mcp.Tool{{Name: "ping"}}}))
	for _, name := range []string{"github", "gitlab"} {
		require.NoError(t, agg.registry.RegisterPendingAuth(PendingAuthRegistration{
			ServerRegistration: ServerRegistration{Name: name},
			URL:                "https://" + name + ".example",
			AuthConfig:         &api.MCPServerAuth{ForwardToken: true},
		}))
	}
	return &catalogueRig{valkey: srv, agg: agg, store: store, replica: replica, states: states, now: &now}
}

// signIn records what server offered the session, as a sign-in does.
func (r *catalogueRig) signIn(t *testing.T, sessionID, server string, tools ...string) {
	t.Helper()
	r.signInOn(t, r.store.ValkeyCapabilityStore, sessionID, server, tools...)
}

// signInOn is signIn through the given store: r.replica stands for a sign-in
// another replica served.
func (r *catalogueRig) signInOn(t *testing.T, store oauthstore.CapabilityStore, sessionID, server string, tools ...string) {
	t.Helper()
	caps := &oauthstore.Capabilities{}
	for _, name := range tools {
		caps.Tools = append(caps.Tools, mcp.Tool{Name: name})
	}
	require.NoError(t, store.Set(context.Background(), sessionID, server, caps))
}

// sessionCtx is a request of the session by the person.
func sessionCtx(sessionID, subject string) context.Context {
	return api.WithSessionID(api.WithSubject(context.Background(), subject), sessionID)
}

// list returns the names of the session's catalogue.
func (r *catalogueRig) list(sessionID, subject string) []string {
	return r.listCtx(sessionCtx(sessionID, subject))
}

// listCtx returns the names of the servers' tools in the catalogue of the
// request's session; muster's own tools are left out.
func (r *catalogueRig) listCtx(ctx context.Context) []string {
	names := slices.DeleteFunc(toolNames(r.agg.ListToolsForContext(ctx)), func(name string) bool {
		return !strings.HasPrefix(name, "x_")
	})
	slices.Sort(names)
	return names
}

// builds is the number of catalogue builds so far.
func (r *catalogueRig) builds() int {
	return int(r.store.reads.Load())
}
