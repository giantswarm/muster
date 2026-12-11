package credprovider

import (
	"context"

	"google.golang.org/grpc"

	"github.com/giantswarm/muster/v5/pkg/proto/credproviderpb"
)

// The v1 service uses the same protobuf field numbers and types as the legacy service.
const substrateV1ServiceName = "substrate.credprovider.v1.CredentialProvider"

func registerCredentialProvider(server *grpc.Server, provider credproviderpb.CredentialProviderServer) {
	credproviderpb.RegisterCredentialProviderServer(server, provider)
	server.RegisterService(&grpc.ServiceDesc{
		ServiceName: substrateV1ServiceName,
		HandlerType: (*credproviderpb.CredentialProviderServer)(nil),
		Methods: []grpc.MethodDesc{{
			MethodName: "FetchSecret",
			Handler: func(implementation any, ctx context.Context, decode func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
				request := new(credproviderpb.FetchSecretRequest)
				if err := decode(request); err != nil {
					return nil, err
				}
				if interceptor == nil {
					return provider.FetchSecret(ctx, request)
				}
				return interceptor(ctx, request, &grpc.UnaryServerInfo{
					Server: implementation, FullMethod: "/" + substrateV1ServiceName + "/FetchSecret",
				}, func(ctx context.Context, request any) (any, error) {
					return provider.FetchSecret(ctx, request.(*credproviderpb.FetchSecretRequest))
				})
			},
		}},
	}, provider)
}
