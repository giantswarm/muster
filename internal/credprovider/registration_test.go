package credprovider

import (
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/giantswarm/muster/v5/pkg/proto/credproviderpb"
)

func TestFetchSecretInterceptorSeesRequestedMethod(t *testing.T) {
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(grpc.UnaryInterceptor(func(_ context.Context, _ any, info *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
		return nil, status.Error(codes.PermissionDenied, info.FullMethod)
	}))
	provider, _ := newTestProvider(t, nil)
	registerCredentialProvider(server, provider)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	conn, err := grpc.NewClient("passthrough:///bufconn", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	for _, method := range fetchSecretMethods {
		err := conn.Invoke(t.Context(), method, &credproviderpb.FetchSecretRequest{}, new(credproviderpb.FetchSecretResponse))
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.Equal(t, method, status.Convert(err).Message())
	}
}
