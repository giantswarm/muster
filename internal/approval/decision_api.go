package approval

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// DecisionSuffix is the path, under an approval's page, where a trusted
// client posts the person's decision.
const DecisionSuffix = "/decision"

// The paths a decision is taken on, the values of the path attribute of the
// decision metrics and of the approval_decision audit event.
const (
	// PathPage is a decision on muster's approval page.
	PathPage = "page"
	// PathAPI is a decision a trusted client posted with the person's bearer.
	PathAPI = "api"
)

// maxDecisionBody caps a decision posted by a trusted client.
const maxDecisionBody = 4 << 10

// Error codes of the decision API, the "error" field of a refusal.
// (untrusted_client, untrusted_workload, acting_party, foreign and
// unavailable are shared with the handoff endpoint: trusted_caller.go.)
const (
	apiErrNotFound   = "not_found"
	apiErrDecided    = "decided"
	apiErrExpired    = "expired"
	apiErrChanged    = "changed"
	apiErrBadRequest = "bad_request"
)

// DecisionAPI lets a trusted client (approval.trustedClients: the portal's
// own OAuth client) show a person's pending approval and decide it with the
// person's own bearer, inline in its UI, instead of opening muster's page:
//
//	GET  /approvals/{id}           (with Authorization: Bearer) -> what the page shows, and its digest
//	POST /approvals/{id}/decision  {"decision": "approve"|"decline", "digest": "<from the GET>"}
//
// ExecuteTool exposes the same operations through MCP. HTTP endpoints sit
// behind the OAuth server's subject check; MCP supplies an authenticated
// context. DecisionAPI independently
// refuses any agent's credential (actor JWT, delegated token, an actor
// Session), organization principals, any bearer whose OAuth client is not trusted, any request without
// the trusted client's own workload token (ClientWorkloadHeader, reviewed by
// Workload), and any person but the request's. The person's bearer proves who
// decides; the workload token proves the portal backend presents it, so a
// person's portal token held elsewhere (the browser, a forwardToken server,
// an agent runtime handed the caller's credential) decides nothing by itself.
// It does not prove whose token the backend presents: the backend presents
// only its signed-in user's own (the portal checks the token's identity
// against its user), or a user of it who holds another person's token
// decides as that person. A decision is taken once, on a pending, unexpired
// request whose digest is the one the client showed; it is audited and counted like
// a page decision, with path=api and the client.
//
// Security: the trusted client's backend (holding both the person's bearer
// and its own workload token) can decide without muster's browser sign-in, so
// it must decide only on the person's click; a script injected into its UI
// (XSS) can ask it to. This is the same exposure as the sign-in handoff
// (Handoffs), which the same backend can turn into a signed-in approval page.
type DecisionAPI struct {
	// Clients are the trusted OAuth client ids (azp, else the single
	// audience). Empty: every request is refused.
	Clients []string
	// Installation names the installation, as on the page.
	Installation string
	// Store returns the approval store, nil when approval is unavailable.
	Store func() api.ApprovalStore
	// ClientOf names the OAuth client the request's bearer was issued to.
	ClientOf func(context.Context) string
	// AgentCredential returns why the request's credential is an agent's
	// (actor JWT, delegated token, an actor Session, the actor issuer), ""
	// for a person's own bearer.
	AgentCredential func(context.Context) string
	// Workload reviews the trusted client's own workload token
	// (ClientWorkloadHeader); nil: every request is refused.
	Workload WorkloadReviewer
	// Now is the clock; nil: muster's clock.
	Now func() time.Time
	// OnDecided is called once for the request a decision decided, as for
	// the page (elicitation/complete to the asked session).
	OnDecided func(*api.ApprovalRequest)
}

type decisionBody struct {
	Decision string `json:"decision"`
	Digest   string `json:"digest"`
}

type apiError struct {
	Error   string `json:"error"`
	Message string `json:"message"`
	// Status is what stands when the request was already answered.
	Status string `json:"status,omitempty"`
}

func (d *DecisionAPI) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return clock.Now()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// audited says which refusals are written to the audit log: who tried to
// decide what they may not (an agent, a foreign client or workload, another
// person) and a decision on something else than was shown. Store outages,
// expiry and malformed bodies are counted and logged, not audited.
func audited(code string) bool {
	switch code {
	case apiErrActingParty, apiErrClient, apiErrWorkload, apiErrForeign, apiErrChanged:
		return true
	}
	return false
}

// auditRefusal records a refused view or decision as an approval_decision
// event with outcome refused: the reason, the caller's subject (truncated),
// its OAuth client and the path.
func auditRefusal(ctx context.Context, id, kind, reason, detail, subject, client string) {
	api.AuditApproval(ctx, "approval_decision",
		slog.String("outcome", "refused"),
		slog.String("approval", logging.TruncateIdentifier(id)),
		slog.String("request", kind),
		slog.String("reason", reason),
		slog.String("detail", detail),
		slog.String("callerSubject", logging.TruncateIdentifier(subject)),
		slog.String("path", PathAPI),
		slog.String("client", client))
}

// refusalReason maps an API error code onto the refusal metric's reasons.
func refusalReason(code string) string {
	switch code {
	case apiErrForeign:
		return ReasonForeign
	case apiErrClient:
		return ReasonUntrustedClient
	case apiErrWorkload:
		return ReasonUntrustedWorkload
	case apiErrActingParty:
		return ReasonActingParty
	case apiErrChanged:
		return ReasonChanged
	case apiErrUnavailable:
		return ReasonStoreUnavailable
	case apiErrNotFound:
		return ReasonNotFound
	case apiErrExpired:
		return ReasonExpired
	case apiErrDecided:
		return ReasonNotPending
	case apiErrBadRequest:
		return ReasonBadRequest
	}
	return ReasonNotPending
}

func (d *DecisionAPI) ServeView(w http.ResponseWriter, r *http.Request) {
	caller, refusal := d.authorize(r.Context(), r.Header.Get(ClientWorkloadHeader))
	if refusal != nil {
		writeDecisionRefusal(w, r, "view", refusal)
		return
	}
	request, _, refusal := d.loadApproval(r.Context(), caller, r.PathValue("id"))
	if refusal != nil {
		writeDecisionRefusal(w, r, "view", refusal)
		return
	}
	writeJSON(w, http.StatusOK, d.view(request))
}

func (d *DecisionAPI) ServeDecision(w http.ResponseWriter, r *http.Request) {
	caller, refusal := d.authorize(r.Context(), r.Header.Get(ClientWorkloadHeader))
	if refusal != nil {
		writeDecisionRefusal(w, r, "decision", refusal)
		return
	}
	var body decisionBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxDecisionBody)).Decode(&body); err != nil {
		writeDecisionRefusal(w, r, "decision", decisionRefusal(caller, http.StatusBadRequest, apiErrBadRequest, "body unreadable", "The body must contain decision and digest."))
		return
	}
	status, refusal := d.decideApproval(r.Context(), caller, r.PathValue("id"), body.Decision, body.Digest)
	if refusal != nil {
		writeDecisionRefusal(w, r, "decision", refusal)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": status})
}

func writeDecisionRefusal(w http.ResponseWriter, r *http.Request, kind string, refusal *callerRefusal) {
	recordRefusal(r.Context(), r.PathValue("id"), kind, refusal)
	writeJSON(w, refusal.status, apiError{Error: refusal.code, Message: refusal.message, Status: refusal.decided})
}

// HasBearer reports whether a request carries an Authorization bearer: the
// approval page's GET hands such requests to the decision API and never
// reads the bearer itself.
func HasBearer(r *http.Request) bool {
	scheme, _, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	return ok && strings.EqualFold(scheme, "Bearer")
}
