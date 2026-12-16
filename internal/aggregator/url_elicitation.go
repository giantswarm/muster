package aggregator

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/approval"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// signInElicitationTTL is how long a sign-in elicitation can still complete:
// the OAuth state behind its link lives 10 minutes (the state stores' expiry).
const signInElicitationTTL = 10 * time.Minute

// signInRetryWait is how long a retry that accepted the sign-in elicitation
// waits for the sign-in's callback before asking again. The client retries
// as soon as the person agreed to open the link, before they signed in.
const signInRetryWait = 5 * time.Minute

// signInPollInterval is how often a waiting retry reads the session's
// authentication and the sign-in's callback outcome, which the callback
// records on whichever replica it reaches.
const signInPollInterval = time.Second

// signInInputKey is the inputRequests key of the sign-in elicitation in an
// input_required answer.
const signInInputKey = "muster_sign_in"

// signInChallenge is the sign-in link muster answered a tool call with
// because the session is not authenticated to the server.
type signInChallenge struct {
	sessionID   string
	server      string
	authURL     string
	reason      string
	loginTarget string
}

// signInRequestState is the state of a sign-in elicitation, sealed into the
// requestState the client echoes on its retry: the server whose sign-in the
// retry waits for and the sign-in link, which names the OAuth flow whose
// callback ends the wait. Explicit server login also seals the destination
// key for the retry. The retried call passes the normal access checks.
type signInRequestState struct {
	Server      string `json:"server"`
	Link        string `json:"link"`
	LoginTarget string `json:"loginTarget,omitempty"`
}

type loginRetryTargetKey struct{}

// urlElicitationID is the elicitationId muster gives a URL elicitation that
// has none, the same for every answer carrying one link. The 2026-07-28
// schema defines no elicitationId and its clients ignore one, but rmcp, the
// Rust SDK the Codex CLI is built on, refuses a URL elicitation without it.
func urlElicitationID(link string) string {
	sum := sha256.Sum256([]byte(link))
	return hex.EncodeToString(sum[:16])
}

type challengeRecorderKey struct{}

// challengeRecorder holds the sign-in challenge muster issued while handling
// one tool call: a gated call's auth_required answer or core_auth_login's
// challenge. It lives in the call's context, so only muster's own answer is
// ever turned into an elicitation: a backend that returns a result of the
// same shape records nothing. It holds a backend's input request as well,
// which only muster's dispatch records (backend_elicitation.go).
type challengeRecorder struct {
	challenge    atomic.Pointer[signInChallenge]
	backendInput atomic.Pointer[recordedBackendInput]
	approval     atomic.Pointer[approvalChallenge]
	usedApproval atomic.Pointer[api.ApprovalRequest]
}

func withChallengeRecorder(ctx context.Context) (context.Context, *challengeRecorder) {
	recorder := &challengeRecorder{}
	return context.WithValue(ctx, challengeRecorderKey{}, recorder), recorder
}

// recordSignInChallenge notes the sign-in challenge a tool call is answered
// with, for the URL elicitation middleware. Outside a tool call it does
// nothing.
func recordSignInChallenge(ctx context.Context, challenge signInChallenge) {
	if recorder, ok := ctx.Value(challengeRecorderKey{}).(*challengeRecorder); ok {
		recorder.challenge.Store(&challenge)
	}
}

// urlElicitation returns the ToolHandlerMiddleware that asks a client which
// supports URL mode elicitation to open the sign-in link of muster's
// auth_required answer or core_auth_login challenge, instead of handing the
// link over as tool output (MCP elicitation, URL mode). The link then never
// passes through the model's context.
//
// A request on protocol 2026-07-28 or later gets an input_required result
// carrying the elicitation, with the server and the link sealed for the caller
// and the call as its requestState (signInRequestState, request_state.go); a
// caller it cannot be bound to fails the call. A retry's requestState that muster did not seal for that caller and call is refused
// with -32602; a lapsed one is ignored. The client retries the call once the person agreed
// to open the link: that retry first waits for the sign-in (awaitSignIn),
// then runs as any other call, so a sign-in that did not complete is asked
// again. A retry carrying a declined or cancelled elicitation runs nothing and
// is answered with a tool error. A request on an earlier
// protocol gets URLElicitationRequiredError (-32042), and the session is sent
// notifications/elicitation/complete when the sign-in completes
// (signInElicitations). A client that does not declare elicitation.url keeps
// the auth_required answer.
//
// A 2026-07-28 backend's input request (backend_elicitation.go) reaches every
// client, whatever it declared: the backend was told what the client
// supports. A retry whose requestState muster wrapped a backend's in carries
// its answer to that backend (prepareBackendCall). The approval the call ran
// on, if any, is restored for that retry (restoreApproval).
func (a *AggregatorServer) urlElicitation() mcpserver.ToolHandlerMiddleware {
	return func(next mcpserver.ToolHandlerFunc) mcpserver.ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			// The client's call, as sent: requestState is sealed for and
			// opened against it, whatever the call is routed to.
			call := req
			state, err := a.openRequestState(ctx, call)
			if err != nil {
				return nil, err
			}
			if state == nil || state.Kind == stateKindApproval {
				if answer, answered := approvalPromptAnswer(&req); answered {
					return answer, nil
				}
			}
			supportsURL := clientSupportsURLElicitation(ctx)
			if supportsURL && api.IsAgentCaller(api.CallerKind(ctx, getSessionIDFromContext(ctx))) {
				ctx = api.WithSignInPrompt(ctx)
			}
			if state != nil && state.Kind == stateKindBackend {
				ctx = withBackendRoundTrip(ctx, *state.Backend, req.Params.InputResponses)
			} else if answer := mcpserver.ElicitationResponse(req.Params.InputResponses, signInInputKey); (supportsURL || state != nil) && answer != nil {
				var signIn signInRequestState
				if state != nil && state.SignIn != nil {
					signIn = *state.SignIn
					if signIn.LoginTarget == "" {
						// Older replicas accepted only exact keys. The
						// sealed call binds the original server argument.
						signIn.LoginTarget = explicitLoginKey(call)
					}
				}
				if answer.Action != mcp.ElicitationResponseActionAccept {
					return declinedSignInResult(answer.Action, signIn.Server), nil
				}
				a.awaitSignIn(ctx, getSessionIDFromContext(ctx), signIn)
				if signIn.LoginTarget != "" {
					ctx = context.WithValue(ctx, loginRetryTargetKey{}, signIn.LoginTarget)
				}
			}
			req.Params.MultiRoundTripParams = mcp.MultiRoundTripParams{}

			callCtx, recorder := withChallengeRecorder(ctx)
			result, err := next(callCtx, req)
			if err != nil {
				return result, err
			}
			if input := recorder.backendInput.Load(); input != nil && backendInputMarker(result) == input.marker {
				a.restoreApproval(callCtx, recorder.usedApproval.Load())
				return a.passBackendInput(callCtx, call, input)
			}
			if !supportsURL {
				return result, err
			}
			if challenge := recorder.approval.Load(); challenge != nil && approvalLink(result) == challenge.link {
				a.approvalElicitations.add(challenge.request.ID, getTransportSessionID(callCtx),
					challenge.request.ElicitationID, challenge.request.ExpiresAt)
				return a.elicitApproval(callCtx, call, *challenge)
			}
			if challenge := recorder.challenge.Load(); challenge != nil && signInLink(result) == challenge.authURL {
				return a.elicitSignIn(callCtx, call, *challenge)
			}
			return result, err
		}
	}
}

// explicitLoginKey reads an explicit server login from a sealed call, directly
// or through call_tool.
func explicitLoginKey(call mcp.CallToolRequest) string {
	name, args := call.Params.Name, call.GetArguments()
	if name == "call_tool" {
		name, _ = args["name"].(string)
		args, _ = args["arguments"].(map[string]any)
	}
	if name != "core_auth_login" {
		return ""
	}
	key, _ := args[resourceServerArg].(string)
	return key
}

// declinedSignInResult answers a retry whose sign-in elicitation the person
// declined or cancelled. server is from the client's echo of requestState.
func declinedSignInResult(action mcp.ElicitationResponseAction, server string) *mcp.CallToolResult {
	if server == "" {
		return mcp.NewToolResultError(fmt.Sprintf("The tool did not run: the person answered %s to signing in.", action))
	}
	return mcp.NewToolResultError(fmt.Sprintf("The tool did not run: the person answered %s to signing in to %s.", action, server))
}

// awaitSignIn waits, at most signInRetryWait and while ctx lasts, until the
// session is authenticated to the server or the callback of the sign-in link
// ran to its end without authenticating it: the server was suspended
// meanwhile, the connection failed, the person was refused. The callback
// marks the session authenticated before it records its end, so a finished
// callback leaves nothing to wait for, and its link's state is used up: the
// session's pending challenge is forgotten here too, as the callback may have
// reached another replica, so the call is answered with a new link.
func (a *AggregatorServer) awaitSignIn(ctx context.Context, sessionID string, state signInRequestState) {
	if a.authStore == nil || sessionID == "" || state.Server == "" {
		return
	}
	oauthHandler := api.GetOAuthHandler()
	ctx, cancel := context.WithTimeout(ctx, signInRetryWait)
	defer cancel()
	ticker := time.NewTicker(signInPollInterval)
	defer ticker.Stop()
	for {
		if authenticated, _ := a.authStore.IsAuthenticated(ctx, sessionID, state.Server); authenticated {
			return
		}
		if oauthHandler != nil && state.Link != "" && oauthHandler.SignInFinished(ctx, sessionID, state.Link) {
			a.pendingSignIns.forget(sessionID, state.Server)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// elicitSignIn answers a tool call with a URL elicitation of the challenge's
// sign-in link, in the shape of the request's protocol version.
func (a *AggregatorServer) elicitSignIn(ctx context.Context, call mcp.CallToolRequest, challenge signInChallenge) (*mcp.CallToolResult, error) {
	name := challenge.server
	if app, ok := providerAppOfFlow(name); ok {
		name = app
		if challenge.loginTarget != "" {
			name = fmt.Sprintf("provider App %s for %s", app, challenge.loginTarget)
		}
	}
	message := fmt.Sprintf("Sign in to %s to continue.", name)
	if challenge.reason != "" {
		message = fmt.Sprintf("Sign in to %s to continue: %s.", name, challenge.reason)
	}

	if mcp.IsModernProtocol(mcpserver.RequestProtocolVersion(ctx)) {
		kind := stateKindSignIn
		signIn := &signInRequestState{Server: challenge.server, Link: challenge.authURL}
		if challenge.loginTarget != "" && challenge.loginTarget != explicitLoginKey(call) {
			// Only an alias needs a new kind. An older replica can honor
			// the exact key already bound to the legacy state by the call.
			kind = stateKindServerSignIn
			signIn.LoginTarget = challenge.loginTarget
		}
		sealed, err := a.sealRequestState(ctx, call, sealedRequestState{
			Kind:   kind,
			SignIn: signIn,
		})
		if err != nil {
			return nil, err
		}
		return mcpserver.NewInputRequestBuilder(sealed).Elicit(signInInputKey, mcp.ElicitationParams{
			Mode:          mcp.ElicitationModeURL,
			Message:       message,
			URL:           challenge.authURL,
			ElicitationID: urlElicitationID(challenge.authURL),
		}).ToolResult(), nil
	}

	elicitationID := a.signInElicitations.add(challenge.sessionID, challenge.server, getTransportSessionID(ctx), challenge.authURL)
	logging.InfoWithAttrs("Aggregator", "Answering a tool call with a sign-in URL elicitation",
		slog.String("server", challenge.server),
		slog.String("sessionID", logging.TruncateIdentifier(challenge.sessionID)))
	return nil, mcp.URLElicitationRequiredError{
		Elicitations: []mcp.ElicitationParams{{
			Mode:          mcp.ElicitationModeURL,
			Message:       message,
			ElicitationID: elicitationID,
			URL:           challenge.authURL,
		}},
	}
}

// signInLink returns the sign-in link a tool result carries in
// structuredContent.authUrl -- an auth_required answer or a core_auth_login
// challenge, directly or relayed by call_tool, which carries the wrapped
// tool's structuredContent -- or "".
func signInLink(result *mcp.CallToolResult) string {
	if result == nil {
		return ""
	}
	structured, _ := result.StructuredContent.(map[string]any)
	link, _ := structured["authUrl"].(string)
	return link
}

// callerCapabilities returns the capabilities muster's client declared: on
// the request itself from protocol 2026-07-28, at the session's initialize
// before that. Outside a client's request it is the zero value.
func callerCapabilities(ctx context.Context) mcp.ClientCapabilities {
	if info := mcpserver.RequestProtocolInfoFromContext(ctx); info != nil && info.Modern {
		if info.ClientCapabilities == nil {
			return mcp.ClientCapabilities{}
		}
		return *info.ClientCapabilities
	}
	if session, ok := mcpserver.ClientSessionFromContext(ctx).(mcpserver.SessionWithClientInfo); ok {
		return session.GetClientCapabilities()
	}
	return mcp.ClientCapabilities{}
}

// clientSupportsURLElicitation reports whether the client declared URL mode
// elicitation (callerCapabilities).
func clientSupportsURLElicitation(ctx context.Context) bool {
	capabilities := callerCapabilities(ctx)
	return capabilities.Elicitation != nil && capabilities.Elicitation.URL != nil
}

// signInElicitations remembers the URL elicitations sent as -32042 per
// session, server, transport session and sign-in link, so the transport
// sessions that received them are sent notifications/elicitation/complete
// when the sign-in completes. A transport session asked again with the same
// link gets the same elicitationId: it is one elicitation, completed once. A
// new link is a new elicitation.
//
// The zero value is ready to use. The entries are local to the replica that
// answered the asking call; a sign-in that completes on another replica
// reaches it as a completion notice (approval_completion.go).
type signInElicitations struct {
	mu      sync.Mutex
	entries map[signInElicitationKey]signInElicitation
}

type signInElicitationKey struct {
	pendingSignInKey
	transportID string
	authURL     string
}

type signInElicitation struct {
	elicitationID string
	expiresAt     time.Time
}

// sentElicitation is an elicitation sent to a transport session.
type sentElicitation struct {
	transportID   string
	elicitationID string
}

// add returns the elicitationId the transport session is asked to open the
// session's sign-in link for the server with: the pending one for that link,
// or a new one. A request without a transport session gets an id that
// nothing completes.
func (s *signInElicitations) add(sessionID, server, transportID, authURL string) string {
	if transportID == "" {
		return rand.Text()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for key, e := range s.entries {
		if !now.Before(e.expiresAt) {
			delete(s.entries, key)
		}
	}
	key := signInElicitationKey{pendingSignInKey{sessionID: sessionID, server: server}, transportID, authURL}
	if e, ok := s.entries[key]; ok {
		return e.elicitationID
	}
	if s.entries == nil {
		s.entries = make(map[signInElicitationKey]signInElicitation)
	}
	e := signInElicitation{elicitationID: rand.Text(), expiresAt: now.Add(signInElicitationTTL)}
	s.entries[key] = e
	return e.elicitationID
}

// take removes the elicitations of the session's sign-in to the server and
// returns the unexpired ones.
func (s *signInElicitations) take(sessionID, server string) []sentElicitation {
	return s.takeMatching(func(k pendingSignInKey) bool { return k == pendingSignInKey{sessionID: sessionID, server: server} })
}

// takeKey is take for a sign-in named by approval.SignInKey, as a completion
// notice from another replica names it.
func (s *signInElicitations) takeKey(signInKey string) []sentElicitation {
	return s.takeMatching(func(k pendingSignInKey) bool { return approval.SignInKey(k.sessionID, k.server) == signInKey })
}

func (s *signInElicitations) takeMatching(match func(pendingSignInKey) bool) []sentElicitation {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var taken []sentElicitation
	for key, e := range s.entries {
		if !match(key.pendingSignInKey) {
			continue
		}
		delete(s.entries, key)
		if now.Before(e.expiresAt) {
			taken = append(taken, sentElicitation{transportID: key.transportID, elicitationID: e.elicitationID})
		}
	}
	return taken
}

// completeSignInElicitations tells that the session's sign-in to the server
// ended: this replica's asked sessions at once, and every other replica
// through the completion bus.
func (a *AggregatorServer) completeSignInElicitations(sessionID, server string) {
	if a.mcpServer != nil {
		for _, sent := range a.signInElicitations.take(sessionID, server) {
			a.sendElicitationComplete(sent, "sign-in")
		}
	}
	a.publishCompletion(approval.Completion{Kind: approval.CompletionSignIn, Key: approval.SignInKey(sessionID, server)})
}
