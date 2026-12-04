package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

// dexSubject has the shape of a Dex subject: the raw URL-safe base64 of the
// user ID and connector ID.
const dexSubject = "CgcxMjM0NTY3EgZnaXRodWI"

type recordingProviders struct {
	mu        sync.Mutex
	requested []string
}

func (r *recordingProviders) newProvider(sourceIdentity string) aws.CredentialsProvider {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requested = append(r.requested, sourceIdentity)
	return aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: "AKID-" + sourceIdentity, SecretAccessKey: "secret"}, nil
	})
}

func (r *recordingProviders) sourceIdentities() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.requested)
}

func TestSigV4SourceIdentity(t *testing.T) {
	tests := []struct {
		name    string
		subject string
		want    string
		wantErr bool
	}{
		{name: "no caller is muster itself", subject: "", want: "muster-aggregator"},
		{name: "the machine identity is reserved", subject: "muster-aggregator", wantErr: true},
		{name: "a Dex subject", subject: dexSubject, want: dexSubject},
		{name: "an email", subject: "jane.doe@example.com", want: "jane.doe@example.com"},
		{name: "the longest STS accepts", subject: strings.Repeat("a", 256), want: strings.Repeat("a", 256)},
		{name: "too short", subject: "a", wantErr: true},
		{name: "too long", subject: strings.Repeat("a", 257), wantErr: true},
		{name: "a space", subject: "jane doe", wantErr: true},
		{name: "the aws: prefix", subject: "aws:admin", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := sigV4SourceIdentity(tt.subject)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestSourceIdentityCredentialsCachesProviderPerSourceIdentity(t *testing.T) {
	providers := &recordingProviders{}
	credentials := newSourceIdentityCredentials(providers.newProvider, time.Hour)

	for _, subject := range []string{dexSubject, "", dexSubject, "jane.doe@example.com", ""} {
		got, err := credentials.Retrieve(api.WithSubject(t.Context(), subject))
		require.NoError(t, err)
		want, err := sigV4SourceIdentity(subject)
		require.NoError(t, err)
		require.Equal(t, "AKID-"+want, got.AccessKeyID)
	}

	require.Equal(t, []string{dexSubject, "muster-aggregator", "jane.doe@example.com"}, providers.sourceIdentities())
}

func TestSourceIdentityCredentialsRefusesASubjectSTSWouldRefuse(t *testing.T) {
	providers := &recordingProviders{}
	credentials := newSourceIdentityCredentials(providers.newProvider, time.Hour)

	_, err := credentials.Retrieve(api.WithSubject(t.Context(), "jane doe"))
	require.ErrorContains(t, err, "source identity")
	require.Empty(t, providers.sourceIdentities())
}

func TestSourceIdentityCredentialsForgetsIdleCallers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		providers := &recordingProviders{}
		credentials := newSourceIdentityCredentials(providers.newProvider, time.Hour)

		_, err := credentials.Retrieve(api.WithSubject(t.Context(), dexSubject))
		require.NoError(t, err)

		synctest.Sleep(2 * time.Hour)
		_, err = credentials.Retrieve(api.WithSubject(t.Context(), "jane.doe@example.com"))
		require.NoError(t, err)
		require.Len(t, credentials.providers, 1)

		_, err = credentials.Retrieve(api.WithSubject(t.Context(), dexSubject))
		require.NoError(t, err)
		require.Equal(t, []string{dexSubject, "jane.doe@example.com", dexSubject}, providers.sourceIdentities())
	})
}

func TestSourceIdentityCredentialsRefusesReservedCaller(t *testing.T) {
	providers := &recordingProviders{}
	credentials := newSourceIdentityCredentials(providers.newProvider, time.Hour)

	_, err := credentials.Retrieve(t.Context())
	require.NoError(t, err)
	_, err = credentials.Retrieve(api.WithSubject(t.Context(), sigV4MachineSourceIdentity))
	require.ErrorContains(t, err, "reserved")
	require.Equal(t, []string{sigV4MachineSourceIdentity}, providers.sourceIdentities())
	require.Len(t, credentials.providers, 1)
}

func TestSigV4ClientSignsEachCallAsItsCaller(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	backend := server.NewMCPServer("aws", "test", server.WithToolCapabilities(false))
	backend.AddTool(mcp.NewTool("whoami"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	var (
		mu         sync.Mutex
		accessKeys []string
	)
	mcpHandler := server.NewStreamableHTTPServer(backend)
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			auth := r.Header.Get("Authorization")
			start := strings.Index(auth, "Credential=") + len("Credential=")
			mu.Lock()
			accessKeys = append(accessKeys, auth[start:start+strings.Index(auth[start:], "/")])
			mu.Unlock()
		}
		mcpHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(testServer.Close)

	providers := &recordingProviders{}
	client := &StreamableHTTPClient{
		url: testServer.URL,
		httpClientFunc: func(context.Context) (*http.Client, error) {
			return &http.Client{Transport: &sigV4Transport{
				base:    http.DefaultTransport,
				signer:  v4.NewSigner(),
				creds:   newSourceIdentityCredentials(providers.newProvider, time.Hour),
				region:  testSigV4Region,
				service: "aws-mcp",
			}}, nil
		},
	}
	t.Cleanup(func() { _ = client.Close() })

	require.NoError(t, client.Initialize(ctx))
	_, err := client.CallTool(api.WithSubject(ctx, dexSubject), "whoami", nil)
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.Contains(t, accessKeys, "AKID-muster-aggregator")
	require.Equal(t, "AKID-"+dexSubject, accessKeys[len(accessKeys)-1])
	require.Equal(t, []string{"muster-aggregator", dexSubject}, providers.sourceIdentities())
}
