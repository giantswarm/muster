package api

import (
	"context"
	"sync"
)

const (
	ApprovalGet            = "approval_get"
	ApprovalDecide         = "approval_decide"
	ApprovalWorkloadHeader = "X-Muster-Approval-Client"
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

type approvalWorkloadTokenKey struct{}

// ContextWithApprovalWorkloadToken carries only the current HTTP request's workload bearer token.
func ContextWithApprovalWorkloadToken(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, approvalWorkloadTokenKey{}, token)
}

func ApprovalWorkloadTokenFromContext(ctx context.Context) string {
	token, _ := ctx.Value(approvalWorkloadTokenKey{}).(string)
	return token
}
