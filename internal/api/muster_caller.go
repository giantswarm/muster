package api

import (
	"context"
	"errors"
)

// musterCallerKey marks a context whose calls muster makes as itself, for
// its own work rather than for a person or an organization.
type musterCallerKey struct{}

// WithMusterCaller marks ctx as muster calling as itself: the durable-run
// controller's calls in muster's own namespace. Such a call carries no ID
// token. CallerVisibility resolves it to the servers of muster's own
// namespace and no other, so muster's own work never reaches another
// namespace's servers.
func WithMusterCaller(ctx context.Context) context.Context {
	return context.WithValue(ctx, musterCallerKey{}, true)
}

// IsMusterCaller reports whether ctx is marked by WithMusterCaller.
func IsMusterCaller(ctx context.Context) bool {
	marked, _ := ctx.Value(musterCallerKey{}).(bool)
	return marked
}

// MusterVisibilityHandler is implemented by an MCPServerVisibilityHandler
// that knows which servers muster itself may see. A handler without it gives
// muster no server: the view fails closed.
type MusterVisibilityHandler interface {
	// MusterVisibility is the view of muster calling as itself: the servers
	// of muster's own namespace.
	MusterVisibility() ServerVisibility
}

// ErrNotVisible is in the chain of the error for a tool that exists but
// whose server the caller may not see.
var ErrNotVisible = errors.New("the caller may not see the tool's server")

// NotVisible marks err as the error for a tool whose server the caller may
// not see. Its text stays err's; errors.Is(err, ErrNotVisible) holds.
func NotVisible(err error) error {
	if err == nil {
		return nil
	}
	return notVisibleError{err: err}
}

type notVisibleError struct{ err error }

func (e notVisibleError) Error() string   { return e.err.Error() }
func (e notVisibleError) Unwrap() []error { return []error{e.err, ErrNotVisible} }
