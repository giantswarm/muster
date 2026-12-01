package approval

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

func (d *DecisionAPI) authorize(ctx context.Context, workloadToken string) (trustedCaller, *callerRefusal) {
	return (callerCheck{clients: d.Clients, clientOf: d.ClientOf, agentCredential: d.AgentCredential, workload: d.Workload}).checkContext(ctx, workloadToken)
}

func decisionRefusal(caller trustedCaller, status int, code, reason, message string) *callerRefusal {
	return &callerRefusal{status: status, code: code, reason: reason, message: message, subject: caller.identity.Subject, client: caller.client}
}

func (d *DecisionAPI) loadApproval(ctx context.Context, caller trustedCaller, id string) (*api.ApprovalRequest, api.ApprovalStore, *callerRefusal) {
	var store api.ApprovalStore
	if d.Store != nil {
		store = d.Store()
	}
	if store == nil {
		return nil, nil, decisionRefusal(caller, http.StatusServiceUnavailable, apiErrUnavailable, "no approval store", "Approval is unavailable: muster's shared store is not set up.")
	}
	request, err := store.Get(ctx, id)
	switch {
	case errors.Is(err, api.ErrApprovalNotFound):
		return nil, nil, decisionRefusal(caller, http.StatusNotFound, apiErrNotFound, "unknown, expired or used", "Nothing to decide: this request expired or was already used. If the tool still needs to run, run it again; it will ask anew.")
	case err != nil:
		logging.Warn("Approval", "Approval store unavailable for the decision API: %v", err)
		return nil, nil, decisionRefusal(caller, http.StatusServiceUnavailable, apiErrUnavailable, "store unavailable", "Approval is unavailable right now. Try again in a moment.")
	case request.Identity != caller.identity:
		return nil, nil, decisionRefusal(caller, http.StatusForbidden, apiErrForeign, "another person's request", "This request was made for someone else; only they can decide it.")
	}
	return request, store, nil
}

func (d *DecisionAPI) decideApproval(ctx context.Context, caller trustedCaller, id, decision, digest string) (string, *callerRefusal) {
	if decision != "approve" && decision != "decline" {
		return "", decisionRefusal(caller, http.StatusBadRequest, apiErrBadRequest, "decision neither approve nor decline", "decision must be approve or decline.")
	}
	request, store, refusal := d.loadApproval(ctx, caller, id)
	if refusal != nil {
		return "", refusal
	}
	if request.Status != api.ApprovalStatusPending {
		return "", decidedRefusal(caller, request)
	}
	if !d.now().Before(request.ExpiresAt) {
		return "", decisionRefusal(caller, http.StatusGone, apiErrExpired, "expired", "Nothing was decided: this request expired. If the tool still needs to run, run it again; it will ask anew.")
	}
	if digest == "" || digest != DisplayDigest(request, d.Installation) {
		return "", decisionRefusal(caller, http.StatusConflict, apiErrChanged, "digest does not match", "Nothing was decided: the request is not the one shown. Look at it again before deciding.")
	}
	approve := decision == "approve"
	if err := store.Decide(ctx, request.ID, approve, caller.identity); err != nil {
		if errors.Is(err, api.ErrApprovalDecided) {
			if current, getErr := store.Get(ctx, request.ID); getErr == nil {
				return "", decidedRefusal(caller, current)
			}
		}
		if errors.Is(err, api.ErrApprovalNotFound) {
			return "", decisionRefusal(caller, http.StatusNotFound, apiErrNotFound, "gone meanwhile", "Nothing was decided: this request expired or was already used.")
		}
		logging.Warn("Approval", "Approval store unavailable for the decision API: %v", err)
		return "", decisionRefusal(caller, http.StatusServiceUnavailable, apiErrUnavailable, "store unavailable", "Nothing was decided: approval is unavailable right now. Try again in a moment.")
	}
	auditDecision(ctx, request, approve, caller.identity, PathAPI, caller.client)
	recordDecision(ctx, request, approve, d.now(), PathAPI)
	if d.OnDecided != nil {
		d.OnDecided(request)
	}
	if approve {
		return api.ApprovalStatusApproved, nil
	}
	return api.ApprovalStatusDeclined, nil
}

func decidedRefusal(caller trustedCaller, request *api.ApprovalRequest) *callerRefusal {
	refusal := decisionRefusal(caller, http.StatusConflict, apiErrDecided, "already decided", "This request was already "+request.Status+"; this answer changes nothing.")
	refusal.decided = request.Status
	refusal.callerKind = request.CallerKind
	return refusal
}

func recordRefusal(ctx context.Context, id, kind string, refusal *callerRefusal) {
	DefaultMetrics().DecisionRefused(ctx, refusalReason(refusal.code), refusal.callerKind, PathAPI)
	logging.WarnWithAttrs("Approval", "decision API refused: nothing was decided",
		slog.String("approval", logging.TruncateIdentifier(id)), slog.String("request", kind), slog.String("reason", refusal.reason))
	if audited(refusal.code) {
		auditRefusal(ctx, id, kind, refusalReason(refusal.code), refusal.reason, refusal.subject, refusal.client)
	}
}
