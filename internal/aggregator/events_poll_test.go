package aggregator

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

type eventBackend struct {
	mockMCPClient
	calls int
}

func (b *eventBackend) PollEvents(_ context.Context, name string, _ map[string]any, cursor string) (map[string]any, error) {
	b.calls++
	return map[string]any{"name": name, "cursor": cursor}, nil
}
func TestEventsPollRequiresAnOrganizationAndItsServerGrant(t *testing.T) {
	a := bareAggregator()
	own, other := &eventBackend{}, &eventBackend{}
	require.NoError(t, a.registry.Register(t.Context(), ServerRegistration{Name: "org/mail", Namespace: "org"}, own))
	require.NoError(t, a.registry.Register(t.Context(), ServerRegistration{Name: "mail", Namespace: "muster"}, other))
	p := api.OrganizationPrincipal{ClientID: "client", Namespace: "org", MusterNamespace: "muster", Toolset: []string{"tool:x_mail_send"}}
	poll := func(ctx context.Context, server string) error {
		_, err := a.PollEvents(ctx, server, "received", nil, "c1")
		return err
	}
	require.Error(t, poll(t.Context(), "mail"))
	require.Error(t, poll(api.WithOrganizationPrincipal(t.Context(), p), "mail"))
	p.Toolset = []string{"server:mail"}
	ctx := api.WithOrganizationPrincipal(t.Context(), p)
	require.Error(t, poll(ctx, "another/mail"))
	require.NoError(t, poll(ctx, "mail"))
	require.Equal(t, 1, own.calls)
	require.Zero(t, other.calls)
}
