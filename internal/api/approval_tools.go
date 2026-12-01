package api

import (
	"context"
	"sync"
)

const (
	ApprovalGet          = "approval_get"
	ApprovalDecide       = "approval_decide"
	ApprovalClientHeader = "X-Muster-Approval-Client"
)

var approvalTools struct {
	sync.RWMutex
	provider ToolProvider
}

func RegisterApprovalTools(provider ToolProvider) {
	approvalTools.Lock()
	defer approvalTools.Unlock()
	approvalTools.provider = provider
}

func GetApprovalTools() ToolProvider {
	approvalTools.RLock()
	defer approvalTools.RUnlock()
	return approvalTools.provider
}

type approvalClientTokenKey struct{}

// ContextWithApprovalClientToken carries only the current HTTP request's workload proof.
func ContextWithApprovalClientToken(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, approvalClientTokenKey{}, token)
}

func ApprovalClientTokenFromContext(ctx context.Context) string {
	token, _ := ctx.Value(approvalClientTokenKey{}).(string)
	return token
}
