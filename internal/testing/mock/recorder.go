package mock

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"

	"github.com/mark3labs/mcp-go/mcp"
)

// AnsweredOK is the Answered value of a call the server answered itself,
// with no fault in the way.
const AnsweredOK = "ok"

// RecordedCall is one JSON-RPC message with a method -- a request or a
// notification -- that an in-process HTTP mock MCP server received: what a
// real backend would have seen of muster, so a scenario asserts what reached
// the edge rather than what muster says it sent.
type RecordedCall struct {
	// Seq numbers the server's messages from 1 in the order it received
	// them, every method together.
	Seq int
	// Method is the JSON-RPC method: tools/call, tools/list, initialize,
	// server/discover, ping, notifications/initialized, ...
	Method string
	// Tool and Arguments are a tools/call's tool name and arguments; empty
	// for every other method.
	Tool      string
	Arguments map[string]interface{}
	// Key is the call's idempotency key, the string under
	// api.IdempotencyKeyRequestMetaKey in params._meta; "" when it carries
	// none.
	Key string
	// Meta is the message's whole params._meta.
	Meta map[string]interface{}
	// Principal is the verified azp for a principal-audience server.
	// For other servers it is the sub of the bearer the request carried:
	// a JWT's sub claim, or the subject the mock authorization server issued
	// an opaque token to. "" when the request was anonymous.
	Principal string
	// Replica is the MUSTER_REPLICA_ID of the muster serve process the
	// request came from, when the instance runs replicas and the harness can
	// tell (see SetReplicaResolver); "" otherwise.
	Replica string
	// At is when the server received the message, on the scenario clock.
	At time.Time
	// Answered is AnsweredOK, or the Fault that answered the call.
	Answered string
}

// callRecorder records the JSON-RPC messages a mock server receives and
// answers the tool faults a scenario armed. It sits in the server's handler
// chain in front of the MCP handler and survives the server's stops, starts
// and redeploys: the record is the scenario's, not the process's.
type callRecorder struct {
	mu    sync.Mutex
	calls []RecordedCall
	// now is the scenario clock; nil reads the system time.
	now func() time.Time
	// subjectOf names whose an opaque bearer is; nil when the server cannot
	// tell. Set at construction only.
	subjectOf func(token string) string
	// replicaOf names the replica whose connection a request came in on,
	// from the request's remote address; nil when the instance runs none.
	replicaOf func(remoteAddr string) string
	// verifier checks a principal's token for the server
	// (config.oauth.principal_audience); nil when it checks none.
	verifier PrincipalVerifier
	faults   faultTable
}

// setPrincipalVerifier makes the server verify principals' tokens with v and
// record their azp as the principal.
func (c *callRecorder) setPrincipalVerifier(v PrincipalVerifier) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.verifier = v
}

// principalVerifier is the verifier principalGate asks, nil for none.
func (c *callRecorder) principalVerifier() PrincipalVerifier {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.verifier
}

// setReplicaResolver makes the recorder name the replica each request came
// from with replicaOf.
func (c *callRecorder) setReplicaResolver(replicaOf func(remoteAddr string) string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.replicaOf = replicaOf
}

// replica names the replica r came from, "" when the recorder has no
// resolver or the resolver cannot tell. The resolver runs outside the lock
// (it reads /proc) while the request, and so its connection, is still open.
func (c *callRecorder) replica(r *http.Request) string {
	c.mu.Lock()
	replicaOf := c.replicaOf
	c.mu.Unlock()
	if replicaOf == nil {
		return ""
	}
	return replicaOf(r.RemoteAddr)
}

// setClock makes the recorder stamp calls with now.
func (c *callRecorder) setClock(now func() time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = now
}

// record appends call, numbered and stamped on the scenario clock.
func (c *callRecorder) record(call RecordedCall) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now
	if now == nil {
		now = time.Now
	}
	call.Seq = len(c.calls) + 1
	call.At = now()
	c.calls = append(c.calls, call)
}

// recorded returns every call recorded so far, in order.
func (c *callRecorder) recorded() []RecordedCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.calls)
}

// principal is the unverified subject of the bearer r carries, "" for an
// anonymous request or a token the server cannot read.
func (c *callRecorder) principal(r *http.Request) string {
	// A server that verifies principals' tokens records the verified azp;
	// a request without a bearer reached it anonymously.
	if azp, ok := verifiedPrincipal(r); ok {
		return azp
	}
	if c.principalVerifier() != nil {
		return ""
	}
	token := ExtractBearerToken(r.Header.Get("Authorization"))
	if token == "" {
		return ""
	}
	if claims := unverifiedClaims(token); claims != nil {
		return claims.Sub
	}
	if c.subjectOf != nil {
		return c.subjectOf(token)
	}
	return ""
}

// wrap returns next with every JSON-RPC message recorded before next sees
// it, and a tools/call that a fault covers answered by the fault:
// FaultTransient here, at the transport, with 503 and Retry-After: 1;
// FaultHang by holding the request until its caller gives up or the fault
// is cleared, which lets it through to next; FaultRefusal and FaultBug by
// the tool handler middleware (answerToolFaults), so they are answered in
// the protocol on every transport.
func (c *callRecorder) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		msg, ok := rpcMessageOf(r)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		call := RecordedCall{
			Method:    msg.Method,
			Meta:      msg.Params.Meta,
			Principal: c.principal(r),
			Replica:   c.replica(r),
			Answered:  AnsweredOK,
		}
		call.Key, _ = msg.Params.Meta[api.IdempotencyKeyRequestMetaKey].(string)
		var fault *toolFault
		if msg.Method == string(mcp.MethodToolsCall) {
			call.Tool, call.Arguments = msg.Params.Name, msg.Params.Arguments
			if fault = c.faults.take(call.Tool); fault != nil {
				call.Answered = string(fault.kind)
			}
		}
		c.record(call)

		switch {
		case fault == nil:
		case fault.kind == FaultTransient:
			w.Header().Set("Retry-After", strconv.Itoa(transientRetryAfterSeconds))
			http.Error(w, fault.message, http.StatusServiceUnavailable)
			return
		case fault.kind == FaultHang:
			if !c.faults.hold(r.Context(), fault) {
				return // the caller gave up: nobody is left to answer
			}
		default:
			r = r.WithContext(withToolFault(r.Context(), fault))
		}
		next.ServeHTTP(w, r)
	})
}

// rpcMessage is the part of a JSON-RPC message the recorder keeps.
type rpcMessage struct {
	Method string
	Params struct {
		Name      string                 `json:"name"`
		Arguments map[string]interface{} `json:"arguments"`
		Meta      map[string]interface{} `json:"_meta"`
	}
}

// rpcMessageOf reads the JSON-RPC message r carries, if it is one with a
// method: a request or a notification, not a response to the server's own
// request, not a GET opening a stream. The body is put back for the handler.
func rpcMessageOf(r *http.Request) (rpcMessage, bool) {
	var msg rpcMessage
	body := peekBody(r)
	if len(body) == 0 {
		return msg, false
	}
	var envelope struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal(body, &envelope) != nil || envelope.Method == "" {
		return msg, false
	}
	msg.Method = envelope.Method
	if len(envelope.Params) > 0 {
		// Params of another shape fill what they can: a method's params are
		// its own, and a message is recorded whatever they are.
		_ = json.Unmarshal(envelope.Params, &msg.Params)
	}
	return msg, true
}

// peekBody returns the body of a POST and puts it back, so the handler
// behind still reads it; nil for any other request.
func peekBody(r *http.Request) []byte {
	if r.Method != http.MethodPost || r.Body == nil {
		return nil
	}
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	return body
}
