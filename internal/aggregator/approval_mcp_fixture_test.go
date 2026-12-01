package aggregator

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	josejwt "github.com/go-jose/go-jose/v4/jwt"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/approval"
	"github.com/giantswarm/muster/v5/internal/config"
	internalmcp "github.com/giantswarm/muster/v5/internal/mcpserver"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

const (
	approvalTestClient         = "backstage"
	approvalTestResource       = "https://muster.example.com/mcp"
	approvalTestActorIssuer    = "https://actors.example.com"
	approvalTestWorkload       = "portal-workload-token"
	approvalTestDeniedWorkload = "unauthorized-workload-token"
)

type approvalMCPFixture struct {
	aggregator         *AggregatorServer
	endpoint           *httptest.Server
	store              *approval.MemoryStore
	issuer             string
	signingKey         *ecdsa.PrivateKey
	personBearer       string
	accessTokens       []string
	logs               lockedBuffer
	downstreamRequests lockedBuffer
	downstreamCalls    atomic.Int32
}

func newApprovalMCPFixture(t *testing.T) *approvalMCPFixture {
	t.Helper()
	issuer, caFile, signingKey := startSigningDex(t)
	fixture := &approvalMCPFixture{issuer: issuer, signingKey: signingKey, store: approval.NewMemoryStore()}
	logging.InitForCLI(logging.LevelInfo, &fixture.logs)
	t.Cleanup(func() { logging.InitForCLI(logging.LevelInfo, os.Stderr) })
	configureApprovalKubernetes(t)
	previousStore, previousTools := api.GetApprovalStore(), api.GetApprovalTools()
	previousIdentity, previousSubjects := api.GetBrowserIdentity(), api.GetSessionSubjectResolver()
	t.Cleanup(func() {
		api.RegisterApprovalStore(previousStore)
		api.RegisterApprovalTools(previousTools)
		api.RegisterBrowserIdentity(previousIdentity)
		api.RegisterSessionSubjectResolver(previousSubjects)
		api.RegisterHandoffRedeemer(nil)
	})
	api.RegisterApprovalStore(fixture.store)
	aggregator := &AggregatorServer{
		ctx: t.Context(), registry: NewServerRegistry("x"), core: newCoreCatalogue(),
		config: AggregatorConfig{
			ApprovalTrustedClients: []string{approvalTestClient}, MusterNamespace: "muster",
			OAuthServer: OAuthServerConfig{Enabled: true, Config: config.OAuthServerConfig{
				Enabled: true, BaseURL: "https://muster.example.com", ResourceIdentifier: approvalTestResource,
				Provider: "google", Google: config.GoogleConfig{ClientID: "muster", ClientSecret: "fixture-secret"}, ExtraCAFile: caFile,
				TrustedIssuers: []config.TrustedIssuerConfig{{
					Issuer: issuer, JwksURL: issuer + "/keys", AllowedAudiences: []string{approvalTestResource},
					AllowPrivateIPJWKS: true, //nolint:staticcheck // SA1019: a host allowlist cannot admit the loopback JWKS fixture
					Delegation:         &config.TrustedIssuerDelegationConfig{ActorIssuers: []string{approvalTestActorIssuer}},
				}},
			}},
		},
	}
	fixture.registerBackend(t, aggregator)
	server := publicPrincipalTestServer(t, aggregator)
	aggregator.mcpServer = server
	fixture.aggregator = aggregator
	transport := mcpserver.NewStreamableHTTPServer(server, mcpserver.WithHTTPContextFunc(httpRequestContext))
	handler, err := aggregator.createHTTPMux(transport)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, aggregator.oauthHTTPServer.Shutdown(context.WithoutCancel(t.Context()))) })
	fixture.endpoint = httptest.NewServer(handler)
	t.Cleanup(fixture.endpoint.Close)
	fixture.personBearer = fixture.accessToken(t, "alice", approvalTestClient, nil)
	return fixture
}

func configureApprovalKubernetes(t *testing.T) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		body, err := io.ReadAll(request.Body)
		if !assert.NoError(t, err) {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		switch request.URL.Path {
		case "/apis/authentication.k8s.io/v1/tokenreviews":
			var review authenticationv1.TokenReview
			if _, _, err := scheme.Codecs.UniversalDeserializer().Decode(body, nil, &review); err != nil {
				t.Error(err)
				writer.WriteHeader(http.StatusBadRequest)
				return
			}
			assert.Equal(t, []string{"muster"}, review.Spec.Audiences)
			username := "system:serviceaccount:portal:backstage"
			if review.Spec.Token == approvalTestDeniedWorkload {
				username = "system:serviceaccount:other:workload"
			}
			review.Status = authenticationv1.TokenReviewStatus{
				Authenticated: review.Spec.Token == approvalTestWorkload || review.Spec.Token == approvalTestDeniedWorkload,
				Audiences:     []string{"muster"}, User: authenticationv1.UserInfo{Username: username},
			}
			assert.NoError(t, json.NewEncoder(writer).Encode(review))
		case "/apis/authorization.k8s.io/v1/namespaces/muster/localsubjectaccessreviews":
			var review authorizationv1.LocalSubjectAccessReview
			if _, _, err := scheme.Codecs.UniversalDeserializer().Decode(body, nil, &review); err != nil {
				t.Error(err)
				writer.WriteHeader(http.StatusBadRequest)
				return
			}
			assert.Equal(t, &authorizationv1.ResourceAttributes{Namespace: "muster", Verb: "decide", Group: "muster.giantswarm.io", Resource: "toolapprovals"}, review.Spec.ResourceAttributes)
			review.Status.Allowed = review.Spec.User == "system:serviceaccount:portal:backstage"
			assert.NoError(t, json.NewEncoder(writer).Encode(review))
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	kubeconfig := clientcmdapi.Config{
		Clusters: map[string]*clientcmdapi.Cluster{"fixture": {Server: server.URL}},
		Contexts: map[string]*clientcmdapi.Context{"fixture": {Cluster: "fixture"}}, CurrentContext: "fixture",
	}
	path := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, clientcmd.WriteToFile(kubeconfig, path))
	t.Setenv("KUBECONFIG", path)
}

func (fixture *approvalMCPFixture) accessToken(t *testing.T, subject, client string, extra map[string]any) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: fixture.signingKey},
		(&jose.SignerOptions{}).WithType("at+jwt").WithHeader("kid", auditTestKeyID))
	require.NoError(t, err)
	claims := map[string]any{
		"iss": fixture.issuer, "sub": subject, "aud": approvalTestResource, "client_id": client,
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(), "jti": rand.Text(),
	}
	maps.Copy(claims, extra)
	token, err := josejwt.Signed(signer).Claims(claims).Serialize()
	require.NoError(t, err)
	fixture.accessTokens = append(fixture.accessTokens, token)
	return token
}

func (fixture *approvalMCPFixture) pending(t *testing.T) *api.ApprovalRequest {
	t.Helper()
	request, err := fixture.store.Create(t.Context(), &api.ApprovalRequest{
		ID: rand.Text(), ElicitationID: rand.Text(), Identity: api.SignInIdentity{Issuer: fixture.issuer, Subject: "alice"},
		SessionID: "agent-session/" + rand.Text(), Arguments: "{}", Target: api.ApprovalTarget{Kind: api.ApprovalTargetTool, Server: "backend", Name: "change"},
		CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute),
	})
	require.NoError(t, err)
	return request
}

type approvalMCPResponse struct {
	status  int
	headers http.Header
	body    []byte
}

func (response approvalMCPResponse) result(t *testing.T) *mcp.CallToolResult {
	t.Helper()
	var message struct {
		Result *mcp.CallToolResult `json:"result"`
		Error  any                 `json:"error"`
	}
	require.NoError(t, json.Unmarshal(response.body, &message))
	require.Nil(t, message.Error, string(response.body))
	require.NotNil(t, message.Result, string(response.body))
	return message.Result
}

func (fixture *approvalMCPFixture) request(t *testing.T, bearer, workload, name string, arguments map[string]any) approvalMCPResponse {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{
		"name": name, "arguments": arguments, "_meta": map[string]any{
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
			"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "portal", "version": "test"},
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		},
	}})
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fixture.endpoint.URL+"/mcp", bytes.NewReader(payload))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("MCP-Protocol-Version", "2026-07-28")
	request.Header.Set("Mcp-Method", "tools/call")
	request.Header.Set("Mcp-Name", name)
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	if workload != "" {
		request.Header.Set(api.ApprovalWorkloadHeader, workload)
	}
	response, err := fixture.endpoint.Client().Do(request)
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return approvalMCPResponse{status: response.StatusCode, headers: response.Header, body: body}
}

func (fixture *approvalMCPFixture) call(t *testing.T, bearer, workload, name string, arguments map[string]any) *mcp.CallToolResult {
	t.Helper()
	metaTool := name
	if name != "describe_tool" {
		metaTool, arguments = "call_tool", map[string]any{"name": name, "arguments": arguments}
	}
	response := fixture.request(t, bearer, workload, metaTool, arguments)
	require.Equal(t, http.StatusOK, response.status, string(response.body))
	return response.result(t)
}

func (fixture *approvalMCPFixture) registerBackend(t *testing.T, aggregator *AggregatorServer) {
	t.Helper()
	backend := mcpserver.NewMCPServer("backend", "test", mcpserver.WithToolCapabilities(true))
	backend.AddTool(mcp.NewTool("read"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		fixture.downstreamCalls.Add(1)
		return mcp.NewToolResultText("read"), nil
	})
	transport := mcpserver.NewStreamableHTTPServer(backend)
	endpoint := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		assert.NoError(t, err)
		assert.NoError(t, json.NewEncoder(&fixture.downstreamRequests).Encode(request.Header))
		_, err = fixture.downstreamRequests.Write(body)
		assert.NoError(t, err)
		request.Body = io.NopCloser(bytes.NewReader(body))
		transport.ServeHTTP(writer, request)
	}))
	t.Cleanup(endpoint.Close)
	client := internalmcp.NewStreamableHTTPClientWithHeaders(endpoint.URL, nil)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	require.NoError(t, client.Initialize(t.Context()))
	require.NoError(t, aggregator.RegisterServer(t.Context(), ServerRegistration{Name: "backend"}, client))
	registerApprovals(t, map[string]*api.MCPServerApproval{"backend": nil})
}

func (fixture *approvalMCPFixture) requireNoCredentialLeaks(t *testing.T) {
	t.Helper()
	for _, token := range append(fixture.accessTokens, approvalTestWorkload, approvalTestDeniedWorkload, "invalid-workload-token", "invalid-approval-access-token") {
		require.NotContains(t, fixture.logs.String(), token)
		require.NotContains(t, fixture.downstreamRequests.String(), token)
	}
}
