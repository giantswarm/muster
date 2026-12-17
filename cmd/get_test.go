package cmd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/giantswarm/muster/v5/internal/cli"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCompleteNames covers the completion of get resource|prompt: a URI the
// listing carries once per server is offered once.
func TestCompleteNames(t *testing.T) {
	names := []string{"proof://docs/readme", "file:///shared", "proof://notes/todo", "file:///shared", "auth://status"}

	assert.Equal(t, []string{"proof://docs/readme", "proof://notes/todo"}, completeNames(names, "PROOF"))
	assert.Equal(t, []string{"auth://status", "file:///shared", "proof://docs/readme", "proof://notes/todo"}, completeNames(names, ""))
	assert.Nil(t, completeNames(names, "x_"))
}

func TestGetResourceReadsFromTheSelectedPlatformServer(t *testing.T) {
	const uri = "slack://guide"
	const blobURI = "slack://logo"
	const key = "public-agents/slack"
	const local = "files"
	server := mcpserver.NewMCPServer("resource fixture", "test")
	var reads atomic.Int32
	server.AddTool(mcp.NewTool("describe_resource", mcp.WithString("uri"), mcp.WithString("server")),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			args := req.GetArguments()
			if args["uri"] != uri {
				return mcp.NewToolResultError("unexpected metadata request"), nil
			}
			switch args["server"] {
			case "slack", key:
				return mcp.NewToolResultText(`{"uri":"slack://guide","server":"public-agents/slack","name":"Slack guide","description":"How to send a message","mimeType":"text/plain"}`), nil
			case local:
				return mcp.NewToolResultText(`{"uri":"slack://guide","server":"files","name":"Slack guide","description":"How to send a message","mimeType":"text/plain"}`), nil
			default:
				return mcp.NewToolResultError("unexpected metadata selector"), nil
			}
		})
	server.AddTool(mcp.NewTool("get_resource", mcp.WithString("uri"), mcp.WithString("server")),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			reads.Add(1)
			args := req.GetArguments()
			if args["uri"] != uri && args["uri"] != blobURI {
				return mcp.NewToolResultError("unknown URI"), nil
			}
			switch args["server"] {
			case "slack", key, local:
				result := mcp.NewToolResultText("Send a message from the selected connector.")
				if args["uri"] == blobURI {
					result = mcp.NewToolResultText("[Binary data]")
					result.Content = append(result.Content, mcp.NewEmbeddedResource(mcp.BlobResourceContents{
						URI: blobURI, MIMEType: "image/png", Blob: "AAH/",
					}))
				}
				resolved := key
				if args["server"] == local {
					resolved = local
				}
				result.Meta = mcp.NewMetaFromMap(map[string]any{"io.giantswarm.muster/resolved-server": resolved})
				return result, nil
			case "org-a/slack":
				return mcp.NewToolResultText("Organization Slack guide."), nil
			default:
				return mcp.NewToolResultError("slack://guide is exposed by public-agents/slack and org-a/slack"), nil
			}
		})
	httpServer := httptest.NewServer(mcpserver.NewStreamableHTTPServer(server))
	t.Cleanup(httpServer.Close)

	previousFlags, previousServer, previousRead := getFlags, getServer, getResourceContents
	serverFlag, readFlag := getCmd.Flags().Lookup("server"), getCmd.Flags().Lookup("read")
	previousServerChanged, previousReadChanged := serverFlag.Changed, readFlag.Changed
	t.Cleanup(func() {
		getFlags, getServer, getResourceContents = previousFlags, previousServer, previousRead
		serverFlag.Changed, readFlag.Changed = previousServerChanged, previousReadChanged
	})
	getFlags = cli.CommandFlags{Endpoint: httpServer.URL + "/mcp", OutputFormat: "json", Quiet: true}
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	var err error
	require.NoError(t, readFlag.Value.Set(readFlag.DefValue))
	selectors := []struct{ selector, key string }{{"slack", key}, {key, key}, {local, local}}
	for _, selection := range selectors {
		require.NoError(t, getCmd.ParseFlags([]string{"--server", selection.selector}))
		out := captureStdout(t, func() { err = runGet(cmd, []string{"resource", uri}) })
		require.NoError(t, err)
		var metadata map[string]string
		require.NoError(t, json.Unmarshal([]byte(out), &metadata))
		assert.Equal(t, "Slack guide", metadata["name"])
		assert.Equal(t, "How to send a message", metadata["description"])
		assert.Equal(t, selection.key, metadata["server"])
	}
	assert.Zero(t, reads.Load(), "the metadata path does not read the resource")
	for _, selection := range selectors {
		require.NoError(t, getCmd.ParseFlags([]string{"--server", selection.selector, "--read"}))
		out := captureStdout(t, func() { err = runGet(cmd, []string{"resource", uri}) })
		require.NoError(t, err)
		var resource map[string]string
		require.NoError(t, json.Unmarshal([]byte(out), &resource))
		assert.Equal(t, map[string]string{
			"uri": uri, "server": selection.key, "content": "Send a message from the selected connector.",
		}, resource)
	}

	require.NoError(t, getCmd.ParseFlags([]string{"--server", "slack", "--read"}))
	out := captureStdout(t, func() { err = runGet(cmd, []string{"resource", blobURI}) })
	require.NoError(t, err)
	var binary struct {
		Server string
		Blobs  []struct{ URI, MIMEType, Blob string }
	}
	require.NoError(t, json.Unmarshal([]byte(out), &binary))
	assert.Equal(t, key, binary.Server)
	require.Len(t, binary.Blobs, 1)
	assert.Equal(t, blobURI, binary.Blobs[0].URI)
	assert.Equal(t, "image/png", binary.Blobs[0].MIMEType)
	bytes, err := base64.StdEncoding.DecodeString(binary.Blobs[0].Blob)
	require.NoError(t, err)
	assert.Equal(t, []byte{0x00, 0x01, 0xff}, bytes)
}

// TestGetDetailShowsServer covers the server an aggregated resource and
// prompt are shown with.
func TestGetDetailShowsServer(t *testing.T) {
	resource := cli.MCPResourceInfo{MCPResource: cli.MCPResource{URI: "proof://docs/readme", Name: "readme"}, Server: "docs"}
	out := captureStdout(t, func() {
		require.NoError(t, cli.FormatMCPResourceDetail(resource, cli.OutputFormatTable))
	})
	assert.Contains(t, out, "Server:       docs")

	out = captureStdout(t, func() {
		require.NoError(t, cli.FormatMCPResourceDetail(cli.MCPResourceInfo{MCPResource: cli.MCPResource{URI: "auth://status"}}, cli.OutputFormatTable))
	})
	assert.NotContains(t, out, "Server:", "muster's own resource has no server")

	prompt := cli.MCPPromptInfo{
		MCPPrompt: cli.MCPPrompt{Name: "x_docs_summarise", Arguments: []mcp.PromptArgument{{Name: "topic", Required: true}}},
		Server:    "docs",
	}
	out = captureStdout(t, func() {
		require.NoError(t, cli.FormatMCPPromptDetail(prompt, cli.OutputFormatJSON))
	})
	assert.Contains(t, out, `"server": "docs"`)
	assert.Contains(t, out, `"name": "topic"`)
}
