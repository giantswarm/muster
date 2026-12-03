package aggregator

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// The Server ready wait (AggregatorConfig.ServerReadyWait) bounds how long a
// request waits for the session's MCP servers to be ready: the session's
// fan-out connected them, the person's grants are adopted and their tool
// lists are fresh. Each entry point (a listing, a call) starts its own
// readyWait and hands it to the functions that wait; past its deadline the
// connects and re-listings go on in the background and the request answers
// with what is ready: a listing names the servers still connecting
// (ListServersConnecting) and a call to one of them is answered with
// api.ServerConnectingError.

// readyWait is one request's Server ready wait. The zero value waits
// without a bound.
type readyWait struct {
	deadline time.Time
}

// startReadyWait starts a request's Server ready wait: ServerReadyWait from
// now, or no bound when ServerReadyWait is zero.
func (a *AggregatorServer) startReadyWait() readyWait {
	if a.config.ServerReadyWait <= 0 {
		return readyWait{}
	}
	return readyWait{deadline: time.Now().Add(a.config.ServerReadyWait)}
}

// bounded reports whether the wait ends at a deadline.
func (w readyWait) bounded() bool {
	return !w.deadline.IsZero()
}

// within returns ctx ended at the wait's deadline, or ctx itself when the
// wait is unbounded.
func (w readyWait) within(ctx context.Context) (context.Context, context.CancelFunc) {
	if !w.bounded() {
		return ctx, func() {}
	}
	return context.WithDeadline(ctx, w.deadline)
}

// sessionServer names one server of one session.
type sessionServer struct {
	sessionID string
	server    string
}

// sessionConnects tracks the connects in flight per session and server: the
// session's fan-out and the connects with the person's grant register in it.
// It is the one record of which servers a session is still connecting to.
// The zero value is ready to use.
type sessionConnects struct {
	mu       sync.Mutex
	inFlight map[sessionServer]int
}

// begin records a connect of the session to the server and returns the
// function that records its end. The returned function may be called more
// than once; only its first call counts.
func (c *sessionConnects) begin(key sessionServer) func() {
	c.mu.Lock()
	if c.inFlight == nil {
		c.inFlight = make(map[sessionServer]int)
	}
	c.inFlight[key]++
	c.mu.Unlock()
	return sync.OnceFunc(func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.inFlight[key] <= 1 {
			delete(c.inFlight, key)
			return
		}
		c.inFlight[key]--
	})
}

// connecting reports whether a connect of the session to the server is in
// flight.
func (c *sessionConnects) connecting(key sessionServer) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inFlight[key] > 0
}

// servers names, sorted, the servers the session has a connect in flight to.
func (c *sessionConnects) servers(sessionID string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var names []string
	for key := range c.inFlight {
		if key.sessionID == sessionID {
			names = append(names, key.server)
		}
	}
	slices.Sort(names)
	return names
}

// awaitUnseenServers waits, until deadline, for the fan-out's connects to the
// servers the session's capability store holds no entry of, and reports how
// long it waited and whether those connects finished. A server with an entry
// is listed from it while its connect runs.
func (a *AggregatorServer) awaitUnseenServers(ctx context.Context, b *ssoBootstrap, deadline time.Time) (time.Duration, bool) {
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	var stored map[string]bool
	if a.capabilityStore != nil {
		stored = make(map[string]bool)
		for name := range sessionCapabilities(ctx, a.capabilityStore, b.sessionID) {
			stored[name] = true
		}
	}
	var waited time.Duration
	for _, name := range b.serverNames() {
		if stored[name] {
			continue
		}
		waited += b.waitServer(waitCtx, name)
		if waitCtx.Err() != nil {
			return waited, false
		}
	}
	return waited, true
}

// adoptSubjectGrantsWithin is adoptSubjectGrants awaited no longer than the
// request's Server ready wait. Past it the adoption goes on in the
// background, on a context the request's end does not cancel, its servers
// stay registered in sessionConnects, and 0 is returned. Concurrent requests
// of the session and person share one run (subjectGrantRuns).
func (a *AggregatorServer) adoptSubjectGrantsWithin(ctx context.Context, sessionID, sub string, wait readyWait) int {
	if !wait.bounded() {
		return a.adoptSubjectGrants(ctx, sessionID, sub)
	}
	if sessionID == "" || sub == "" || a.authStore == nil {
		return 0
	}
	background := context.WithoutCancel(ctx)
	run := a.subjectGrantRuns.DoChan(sessionID+"\x00"+sub, func() (any, error) {
		return a.adoptSubjectGrants(background, sessionID, sub), nil
	})
	waitCtx, cancel := wait.within(ctx)
	defer cancel()
	select {
	case result := <-run:
		adopted, _ := result.Val.(int)
		return adopted
	case <-waitCtx.Done():
		logging.InfoWithAttrs("Aggregator", "Grant adoption goes on past the Server ready wait",
			slog.String("sessionID", logging.TruncateIdentifier(sessionID)),
			slog.Any("connecting", a.connects.servers(sessionID)))
		return 0
	}
}

// serverConnecting reports whether the session is still connecting to the
// server (sessionConnects).
func (a *AggregatorServer) serverConnecting(sessionID, server string) bool {
	return a.connects.connecting(sessionServer{sessionID: sessionID, server: server})
}

// ListServersConnecting names, sorted, the servers the caller may see that
// its session is still connecting to: the servers of its fan-out that have
// not finished and those a connect with the person's grant is in flight to.
// A listing that names one is incomplete, and listing again once the name is
// gone shows the server's tools. Nil when the Server ready wait is
// unbounded: a listing then waits for every connect.
func (a *AggregatorServer) ListServersConnecting(ctx context.Context) []string {
	if a.config.ServerReadyWait <= 0 {
		return nil
	}
	sessionID := getSessionIDFromContext(ctx)
	if sessionID == "" {
		return nil
	}
	view := api.CallerVisibility(ctx)
	return slices.DeleteFunc(a.connects.servers(sessionID), func(name string) bool { return !view.Sees(name) })
}

// ConnectingOwnerOf returns the server the session is still connecting to
// that could own the exposed tool name: a call to the name cannot be
// resolved until that connect finishes. ok is false when the Server ready
// wait is unbounded, or when no owner the caller may see is connecting.
func (a *AggregatorServer) ConnectingOwnerOf(ctx context.Context, name string, args map[string]any) (string, bool) {
	if a.config.ServerReadyWait <= 0 {
		return "", false
	}
	sessionID := getSessionIDFromContext(ctx)
	if sessionID == "" {
		return "", false
	}
	view := api.CallerVisibility(ctx)
	for _, owner := range a.registry.ServersInNameSpaceOf(name, args) {
		if view.Sees(owner) && a.serverConnecting(sessionID, owner) {
			return owner, true
		}
	}
	return "", false
}
