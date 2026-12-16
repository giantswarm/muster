package aggregator

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"syscall"
	"time"

	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
	"github.com/giantswarm/muster/v5/pkg/logging"

	"github.com/mark3labs/mcp-go/mcp"
)

// refreshContext returns the aggregator's lifecycle context for notification
// refresh operations. Falls back to context.Background() for test code that
// constructs partial AggregatorServer instances without calling Start().
func (a *AggregatorServer) refreshContext() context.Context {
	if a.ctx != nil {
		return a.ctx
	}
	return context.Background()
}

// refreshTrigger names what asked for a capability re-fetch: a list_changed
// notification from the server, the capability poller
// (capability_poller.go), or one of the signs of a redeployed backend
// (catalogue_freshness.go). It is in the log lines, so what changed a
// server's tools can be told from the log.
type refreshTrigger string

const (
	refreshByNotification refreshTrigger = "notification"
	refreshByPoll         refreshTrigger = "poll"
	// refreshByRetry is muster's own re-listing of a session whose fresh
	// forwarded token the backend refused (relistSession).
	refreshByRetry refreshTrigger = "retry"
	// refreshByRecovery re-lists a connection whose MCP session the backend
	// had forgotten and that was re-established with a fresh handshake: a new
	// process answers behind the address.
	refreshByRecovery refreshTrigger = "recovery"
	// refreshByConnect re-lists a per-session server through the connection
	// a tool call just opened for the session, whose cached entry came from
	// an earlier connection.
	refreshByConnect refreshTrigger = "connect"
	// refreshByRefusal re-lists a server that refused a call's arguments as
	// invalid: the schema the caller read may be the old process's.
	refreshByRefusal refreshTrigger = "refusal"
	// refreshByRead re-lists a session's entry that predates the change last
	// seen on the server, before the session's catalogue is served.
	refreshByRead refreshTrigger = "read"
)

// nonOAuthRefreshKey is the singleflight key of a shared-client server's
// re-fetch, sessionRefreshKey that of one session's re-fetch of a
// per-session server. Notification and poll share them, so a poll that
// overlaps a notification-driven refresh is one re-fetch.
func nonOAuthRefreshKey(serverName string) string { return "notif-caps/" + serverName }

func sessionRefreshKey(sessionID, serverName string) string { return sessionID + "/" + serverName }

// isCapabilityNotification returns true if the notification method indicates
// a server-side capability change (tools, resources, or prompts).
func isCapabilityNotification(method string) bool {
	for _, category := range capabilityCategories {
		if category.method == method {
			return true
		}
	}
	return false
}

// capabilityCategories pairs each capability count with its list_changed method
// so isCapabilityNotification and capabilityNotifications share one source.
var capabilityCategories = []struct {
	count  func(*ConnectionResult) int
	method string
}{
	{func(r *ConnectionResult) int { return r.ToolCount }, "notifications/tools/list_changed"},
	{func(r *ConnectionResult) int { return r.ResourceCount }, "notifications/resources/list_changed"},
	{func(r *ConnectionResult) int { return r.PromptCount }, "notifications/prompts/list_changed"},
}

// capabilityNotifications returns the list_changed methods warranted by a
// successful connection result. Empty categories are skipped so clients are not
// woken for capabilities that did not appear.
func capabilityNotifications(result *ConnectionResult) []string {
	if result == nil {
		return nil
	}
	return capabilityMethodsFor(
		capabilityCategories[0].count(result) > 0,
		capabilityCategories[1].count(result) > 0,
		capabilityCategories[2].count(result) > 0,
	)
}

// capabilityMethodsFor returns the list_changed methods for the capability
// categories flagged as changed, in the order of capabilityCategories.
func capabilityMethodsFor(tools, resources, prompts bool) []string {
	changed := [...]bool{tools, resources, prompts}
	var methods []string
	for i, category := range capabilityCategories {
		if changed[i] {
			methods = append(methods, category.method)
		}
	}
	return methods
}

// notifySubjectCapabilitiesChanged pushes list_changed notifications to every
// live transport session for sub. A backend that connects after the client has
// already listed and cached its capabilities would otherwise stay invisible for
// the session's lifetime.
//
// The notification is subject-wide rather than scoped to the one session whose
// capabilityStore entry changed: SendNotificationToSpecificClient addresses a
// transport (Mcp-Session-Id) client, and from a background connect we hold only
// the bearer-derived connection-context session ID, which has no reverse map to
// a transport ID. subjectSessions resolves sub to its transport IDs instead. For
// a subject with multiple concurrent transport sessions this over-broadcasts:
// siblings re-list a server they have no entry for and get nothing new. Harmless,
// and the common agent case is one transport session per subject.
func (a *AggregatorServer) notifySubjectCapabilitiesChanged(sub string, result *ConnectionResult) {
	a.notifySubjectMethods(sub, capabilityNotifications(result))
}

// notifySubjectMethods sends each of the given notification methods to every
// live transport session of sub. It is the shared delivery step for
// capability lists that grew (a server connected) and lists that shrank (a
// server re-listed fewer capabilities, or its cached entry was dropped).
func (a *AggregatorServer) notifySubjectMethods(sub string, methods []string) {
	if a.mcpServer == nil || a.subjectSessions == nil || sub == "" || len(methods) == 0 {
		return
	}
	for _, sessionID := range a.subjectSessions.GetSessionIDs(sub) {
		for _, method := range methods {
			if err := a.mcpServer.SendNotificationToSpecificClient(sessionID, method, nil); err != nil {
				logging.Debug("Aggregator", "%s to session %s failed: %v",
					method, logging.TruncateIdentifier(sessionID), err)
			}
		}
	}
}

// handleNonOAuthCapabilityChanged handles a capability-change notification
// from a non-OAuth server. Concurrent re-fetches for the same server are
// deduplicated via singleflight.
func (a *AggregatorServer) handleNonOAuthCapabilityChanged(serverName string) {
	a.refreshSharedServer(serverName, refreshByNotification)
}

// refreshSharedServer re-lists a shared-client server in the background,
// coalesced with every other re-listing of it in flight (one re-fetch per
// server at a time, whatever asked for it).
func (a *AggregatorServer) refreshSharedServer(serverName string, trigger refreshTrigger) {
	go func() {
		_, _, _ = a.notifRefreshGroup.Do(nonOAuthRefreshKey(serverName), func() (any, error) {
			a.refreshNonOAuthCapabilities(serverName, trigger)
			return nil, nil
		})
	}()
}

// closedConnection reports whether err is a request lost on a connection its
// peer closed: reset, broken pipe, end of stream, or a closed connection.
func closedConnection(err error) bool {
	return errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed)
}

// relistDeclared lists what client serves. It skips tools on resource-only
// servers and uses the last handshake to decide whether to list resources and
// prompts. The protocol reserves resources/list and prompts/list for servers that offer
// them, and most servers muster aggregates offer tools alone, so their
// re-listing is one request instead of three. A failed tools listing is the
// error; a failed resources or prompts listing, and one not asked for, leaves
// that list nil, which the callers read as unknown and keep the cached one.
// subject names the connection in the log (the server, or the server and the
// session).
//
// The declaration is the one from the connection's last handshake. A
// redeploy that adds a capability the old process lacked is seen at the next
// handshake, which the session recovery performs when the new process
// refuses the old session.
func relistDeclared(ctx context.Context, client MCPClient, subject string, trigger refreshTrigger) ([]mcp.Tool, []mcp.Resource, []mcp.Prompt, error) {
	declared := client.ServerCapabilities()
	skippedTools := declaresResourcesWithoutTools(declared)
	var tools []mcp.Tool
	var err error
	if !skippedTools {
		tools, err = relistConnectorTools(ctx, client, subject, trigger)
		if err != nil {
			return nil, nil, nil, err
		}
		declared = client.ServerCapabilities()
	}

	var resources []mcp.Resource
	if declared.Resources != nil {
		if resources, err = client.ListResources(ctx); err != nil {
			logging.Debug("Aggregator", "Capability refresh (%s): failed to list resources for %s: %v", trigger, subject, err)
			resources = nil
		}
	}
	var prompts []mcp.Prompt
	if declared.Prompts != nil {
		if prompts, err = client.ListPrompts(ctx); err != nil {
			logging.Debug("Aggregator", "Capability refresh (%s): failed to list prompts for %s: %v", trigger, subject, err)
			prompts = nil
		}
	}
	// Either optional listing can recover a lost session. Check the new
	// declaration before recording the connector as resource-only.
	if skippedTools && client.ServerCapabilities().Tools != nil {
		tools, err = relistConnectorTools(ctx, client, subject, trigger)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	return tools, resources, prompts, nil
}

// A tools listing lost on a kept-alive connection can be repeated safely.
// net/http will not repeat the JSON-RPC POST on its own.
func relistConnectorTools(ctx context.Context, client MCPClient, subject string, trigger refreshTrigger) ([]mcp.Tool, error) {
	tools, err := listConnectorTools(ctx, client)
	if err != nil && closedConnection(err) && ctx.Err() == nil {
		logging.Debug("Aggregator", "Capability refresh (%s): listing tools for %s met a closed connection, listing again: %v", trigger, subject, err)
		return listConnectorTools(ctx, client)
	}
	return tools, err
}

// refreshNonOAuthCapabilities re-fetches tools, resources, and prompts from a
// non-OAuth server and updates the registry if anything changed. A listing
// that fails leaves the cached capabilities as they are.
func (a *AggregatorServer) refreshNonOAuthCapabilities(serverName string, trigger refreshTrigger) {
	info, exists := a.registry.GetServerInfo(serverName)
	if !exists || info.Client == nil {
		logging.Warn("Aggregator", "Capability refresh (%s): server %s not found or has no client", trigger, serverName)
		return
	}

	ctx := a.refreshContext()

	newTools, newResources, newPrompts, err := relistDeclared(ctx, info.Client, serverName, trigger)
	if err != nil {
		logging.Warn("Aggregator", "Capability refresh (%s): failed to list tools for %s: %v", trigger, serverName, err)
		return
	}

	info.mu.RLock()
	toolsChanged := !toolListsEqual(info.Tools, newTools)
	resourcesChanged := newResources != nil && !resourceListsEqual(info.Resources, newResources)
	promptsChanged := newPrompts != nil && !promptListsEqual(info.Prompts, newPrompts)
	info.mu.RUnlock()

	if !toolsChanged && !resourcesChanged && !promptsChanged {
		logging.Debug("Aggregator", "Capability refresh (%s): no capability changes for %s", trigger, serverName)
		return
	}

	if toolsChanged {
		info.UpdateTools(newTools)
		logging.Info("Aggregator", "Capability refresh (%s): updated %d tools for %s", trigger, len(newTools), serverName)
	}
	if resourcesChanged {
		info.UpdateResources(newResources)
		logging.Info("Aggregator", "Capability refresh (%s): updated %d resources for %s", trigger, len(newResources), serverName)
	}
	if promptsChanged {
		info.UpdatePrompts(newPrompts)
		logging.Info("Aggregator", "Capability refresh (%s): updated %d prompts for %s", trigger, len(newPrompts), serverName)
	}

	a.registry.notifyUpdate()
}

// handleSessionCapabilityChanged handles a capability-change notification
// from an authenticated server for a specific session. Concurrent re-fetches
// for the same (sessionID, serverName) pair are deduplicated via singleflight.
func (a *AggregatorServer) handleSessionCapabilityChanged(serverName, sessionID string, client MCPClient) {
	a.refreshSessionServer(serverName, sessionID, client, refreshByNotification)
}

// refreshSessionServer re-lists a per-session server through the session's
// client in the background, coalesced with every other re-listing of the
// pair in flight.
func (a *AggregatorServer) refreshSessionServer(serverName, sessionID string, client MCPClient, trigger refreshTrigger) {
	go func() {
		_, _, _ = a.notifRefreshGroup.Do(sessionRefreshKey(sessionID, serverName), func() (any, error) {
			a.relistSession(serverName, sessionID, client, trigger, 0)
			return nil, nil
		})
	}()
}

// refreshSessionCapabilities re-fetches capabilities for a single session
// using that session's own client, and updates the CapabilityStore if anything
// changed. A listing that fails leaves the session's entry as it is and is
// returned for the caller to judge (relistSession).
//
// A listing that answers differently from an entry listed after the change
// last seen on the server is itself the sign of a change: the server is
// marked rolled, so every other session's entry from before is re-listed on
// its next read (catalogue_freshness.go). An entry that already predates the
// mark is expected to differ and marks nothing: the sessions re-listing after
// one roll must not keep each other re-listing. An unchanged listing of such
// an entry stamps it as listed now, so the next read does not list it again.
func (a *AggregatorServer) refreshSessionCapabilities(ctx context.Context, serverName, sessionID string, client MCPClient, trigger refreshTrigger) error {
	newTools, newResources, newPrompts, err := relistDeclared(ctx, client,
		serverName+" (session "+logging.TruncateIdentifier(sessionID)+")", trigger)
	if err != nil {
		return err
	}

	info, _ := a.registry.GetServerInfo(serverName)
	toolsChanged, resourcesChanged, promptsChanged := true, true, true
	cached, _ := a.capabilityStore.Get(ctx, sessionID, serverName)
	if cached != nil {
		toolsChanged = !toolListsEqual(cached.Tools, newTools)
		resourcesChanged = newResources != nil && !resourceListsEqual(cached.Resources, newResources)
		promptsChanged = newPrompts != nil && !promptListsEqual(cached.Prompts, newPrompts)
		if !toolsChanged && !resourcesChanged && !promptsChanged {
			if info != nil && info.PredatesRoll(cached.ListedAt) {
				cached.ListedAt = time.Time{}
				if err := a.capabilityStore.Set(ctx, sessionID, serverName, cached); err != nil {
					logging.Warn("Aggregator", "Session capability refresh (%s): failed to stamp the entry of %s (session %s): %v",
						trigger, serverName, logging.TruncateIdentifier(sessionID), err)
				}
			}
			return nil
		}
		if info != nil && !info.PredatesRoll(cached.ListedAt) && info.MarkRolled() {
			logging.Info("Aggregator", "Backend of %s changed (%s, session %s listed it differently): entries listed before are re-listed on their next read",
				serverName, trigger, logging.TruncateIdentifier(sessionID))
		}
	}

	caps := &oauthstore.Capabilities{
		Tools:     newTools,
		Resources: newResources,
		Prompts:   newPrompts,
	}

	if err := a.capabilityStore.Set(ctx, sessionID, serverName, caps); err != nil {
		logging.Warn("Aggregator", "Session capability refresh (%s): failed to update store for %s (session %s): %v",
			trigger, serverName, logging.TruncateIdentifier(sessionID), err)
		return nil
	}

	logging.Info("Aggregator", "Session capability refresh (%s): updated capabilities for %s (session %s: %d tools, %d resources, %d prompts)",
		trigger, serverName, logging.TruncateIdentifier(sessionID), len(newTools), len(newResources), len(newPrompts))

	// Tell the person's transport sessions which lists changed, whether they
	// grew or shrank: a client that listed before the server re-listed would
	// otherwise keep offering tools the server dropped (#1162). The store is
	// keyed by the OAuth session; the tracker maps it back to the subject
	// whose transport sessions can be addressed.
	if a.subjectSessions != nil {
		a.notifySubjectMethods(a.subjectSessions.OAuthSubject(sessionID),
			capabilityMethodsFor(toolsChanged, resourcesChanged, promptsChanged))
	}
	return nil
}

// toolListsEqual compares two tool lists by name, description, and
// JSON-marshaled InputSchema.
func toolListsEqual(a, b []mcp.Tool) bool {
	if len(a) != len(b) {
		return false
	}

	byName := make(map[string]mcp.Tool, len(a))
	for _, t := range a {
		byName[t.Name] = t
	}

	for _, t := range b {
		prev, ok := byName[t.Name]
		if !ok {
			return false
		}
		if t.Description != prev.Description {
			return false
		}
		newSchema, _ := json.Marshal(t.InputSchema)
		oldSchema, _ := json.Marshal(prev.InputSchema)
		if string(newSchema) != string(oldSchema) {
			return false
		}
	}
	return true
}

// resourceListsEqual compares two resource lists by URI, name, and description.
// Fields like MimeType are intentionally excluded because they don't affect
// the tool/resource contract exposed to clients.
func resourceListsEqual(a, b []mcp.Resource) bool {
	if len(a) != len(b) {
		return false
	}

	byURI := make(map[string]mcp.Resource, len(a))
	for _, r := range a {
		byURI[r.URI] = r
	}

	for _, r := range b {
		prev, ok := byURI[r.URI]
		if !ok {
			return false
		}
		if r.Name != prev.Name || r.Description != prev.Description {
			return false
		}
	}
	return true
}

// promptListsEqual compares two prompt lists by name and description.
// The Arguments field is excluded because argument metadata changes don't
// alter which prompts are available or their identity.
func promptListsEqual(a, b []mcp.Prompt) bool {
	if len(a) != len(b) {
		return false
	}

	byName := make(map[string]mcp.Prompt, len(a))
	for _, p := range a {
		byName[p.Name] = p
	}

	for _, p := range b {
		prev, ok := byName[p.Name]
		if !ok {
			return false
		}
		if p.Description != prev.Description {
			return false
		}
	}
	return true
}
