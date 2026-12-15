package aggregator

import (
	"context"
	"log/slog"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// recordUsedApproval notes the approval a tool call ran on, for the URL
// elicitation middleware. Outside a tool call it does nothing.
func recordUsedApproval(ctx context.Context, request *api.ApprovalRequest) {
	if recorder, ok := ctx.Value(challengeRecorderKey{}).(*challengeRecorder); ok {
		recorder.usedApproval.Store(request)
	}
}

// restoreApproval puts back the approval a call used when its server
// answered the run with an input request (MCP input_required, or -32042 for
// a 2025-11-25 client): an approval is used up only by a run that completes.
// The retry carrying the person's answer consumes it as any approval, bound
// to the same caller, session, agent, target and arguments, for another
// approval.ttl, so it stays single use. A call that ran on no approval
// restores nothing; a restore that fails only means the retry asks again.
func (a *AggregatorServer) restoreApproval(ctx context.Context, used *api.ApprovalRequest) {
	store := api.GetApprovalStore()
	if used == nil || store == nil {
		return
	}
	restored := *used
	restored.Restored = true
	restored.ExpiresAt = clock.Now().Add(a.approval.ttl)
	if err := store.Restore(ctx, &restored); err != nil {
		logging.WarnWithAttrsCtx(ctx, "Aggregator", "The approval a call used was not restored for its retry, which asks again",
			slog.String("approval", logging.TruncateIdentifier(restored.ID)),
			slog.String("error", err.Error()))
	}
}
