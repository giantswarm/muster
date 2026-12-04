package api

import "context"

type tokenExchangeRefreshKey struct{}

// WithTokenExchangeRefresh requests a fresh credential after a backend refused the cached one.
func WithTokenExchangeRefresh(ctx context.Context) context.Context {
	return context.WithValue(ctx, tokenExchangeRefreshKey{}, true)
}

// TokenExchangeRefreshRequested reports whether the connection is retrying a refused credential.
func TokenExchangeRefreshRequested(ctx context.Context) bool {
	refresh, _ := ctx.Value(tokenExchangeRefreshKey{}).(bool)
	return refresh
}
