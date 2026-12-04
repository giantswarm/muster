package api

import "context"

type tokenExchangeRefreshKey struct{}

// WithTokenExchangeRefresh bypasses cached credentials for renewal or a backend refusal.
func WithTokenExchangeRefresh(ctx context.Context) context.Context {
	return context.WithValue(ctx, tokenExchangeRefreshKey{}, true)
}

// TokenExchangeRefreshRequested reports whether the connection requires a fresh credential.
func TokenExchangeRefreshRequested(ctx context.Context) bool {
	refresh, _ := ctx.Value(tokenExchangeRefreshKey{}).(bool)
	return refresh
}
