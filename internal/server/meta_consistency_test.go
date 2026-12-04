package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	servermocks "github.com/claytono/go-unifi-mcp/internal/server/mocks"
	"github.com/claytono/go-unifi-mcp/internal/tools/generated"
	"github.com/filipowm/go-unifi/unifi"
	clientpkg "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// TestLazyMetaCatalog_InvalidCategoryAndConsistency exercises the real
// server.New lazy-mode wiring (shared meta catalog, resolver and the MCP
// recovery middleware) over an in-process MCP connection. It covers A4
// (invalid category -> readable error), A3 (snake_case resource lookup) and
// A2 (a catalog-listed name executes through the meta execute tool).
func TestLazyMetaCatalog_InvalidCategoryAndConsistency(t *testing.T) {
	ctx := context.Background()
	client := servermocks.NewClient(t)
	client.On("ListAPGroup", mock.Anything, "default").
		Return([]unifi.APGroup{}, nil).Once()

	s, err := New(Options{Client: client, Mode: ModeLazy})
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Len(t, s.ListTools(), 3)

	mcpClient, err := clientpkg.NewInProcessClient(s)
	require.NoError(t, err)
	defer func() { _ = mcpClient.Close() }()

	require.NoError(t, mcpClient.Start(ctx))
	initRequest := mcp.InitializeRequest{}
	initRequest.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initRequest.Params.ClientInfo = mcp.Implementation{Name: "meta-catalog-consistency", Version: "1.0.0"}
	_, err = mcpClient.Initialize(ctx, initRequest)
	require.NoError(t, err)

	// A4: an illegal category is a readable tool error naming the valid set,
	// not a silent empty catalog.
	badReq := mcp.CallToolRequest{}
	badReq.Params.Name = "tool_index"
	badReq.Params.Arguments = map[string]any{"category": "foo"}
	badResult, err := mcpClient.CallTool(ctx, badReq)
	require.NoError(t, err)
	require.NotNil(t, badResult)
	require.True(t, badResult.IsError)
	badText := badResult.Content[0].(mcp.TextContent).Text
	lowerBad := strings.ToLower(badText)
	assert.Contains(t, lowerBad, "invalid category")
	for _, valid := range []string{"list", "get", "create", "update", "delete"} {
		assert.Contains(t, lowerBad, valid)
	}

	// A3: a snake_case resource fragment derived from a tool name resolves
	// to the matching generated tools through the live server.
	resourceReq := mcp.CallToolRequest{}
	resourceReq.Params.Name = "tool_index"
	resourceReq.Params.Arguments = map[string]any{"resource": "ap_group"}
	resourceResult, err := mcpClient.CallTool(ctx, resourceReq)
	require.NoError(t, err)
	require.NotNil(t, resourceResult)
	require.False(t, resourceResult.IsError)
	var apGroupTools []generated.ToolMetadata
	require.NoError(t, json.Unmarshal(
		[]byte(resourceResult.Content[0].(mcp.TextContent).Text), &apGroupTools))
	require.Len(t, apGroupTools, 5)
	for _, tool := range apGroupTools {
		assert.Equal(t, "APGroup", tool.Resource)
	}

	// A2: one of the catalog-listed names executes through meta execute and
	// reaches the generated handler + mock client without "unknown tool".
	execReq := mcp.CallToolRequest{}
	execReq.Params.Name = "execute"
	execReq.Params.Arguments = map[string]any{
		"tool":      "list_ap_group",
		"arguments": map[string]any{},
	}
	execResult, err := mcpClient.CallTool(ctx, execReq)
	require.NoError(t, err)
	require.NotNil(t, execResult)
	assert.False(t, execResult.IsError)
	execText := execResult.Content[0].(mcp.TextContent).Text
	assert.NotContains(t, execText, "unknown tool")
}

// TestLazyMetaBatch_PartialFailureOverMCP covers A6 through the live lazy
// server: three submitted calls, one illegal name in the middle, with the
// valid calls reaching the mock client. Results stay in submission order.
func TestLazyMetaBatch_PartialFailureOverMCP(t *testing.T) {
	ctx := context.Background()
	client := servermocks.NewClient(t)
	client.On("ListNetwork", mock.Anything, "default").
		Return([]unifi.Network{}, nil).Once()
	client.On("ListDevice", mock.Anything, "default").
		Return([]unifi.Device{}, nil).Once()

	s, err := New(Options{Client: client, Mode: ModeLazy})
	require.NoError(t, err)

	mcpClient, err := clientpkg.NewInProcessClient(s)
	require.NoError(t, err)
	defer func() { _ = mcpClient.Close() }()

	require.NoError(t, mcpClient.Start(ctx))
	initRequest := mcp.InitializeRequest{}
	initRequest.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initRequest.Params.ClientInfo = mcp.Implementation{Name: "meta-batch-partial", Version: "1.0.0"}
	_, err = mcpClient.Initialize(ctx, initRequest)
	require.NoError(t, err)

	batchReq := mcp.CallToolRequest{}
	batchReq.Params.Name = "batch"
	batchReq.Params.Arguments = map[string]any{
		"calls": []any{
			map[string]any{"tool": "list_network", "arguments": map[string]any{}},
			map[string]any{"tool": "no_such_tool", "arguments": map[string]any{}},
			map[string]any{"tool": "list_device", "arguments": map[string]any{}},
		},
	}
	batchResult, err := mcpClient.CallTool(ctx, batchReq)
	require.NoError(t, err)
	require.NotNil(t, batchResult)
	assert.False(t, batchResult.IsError)

	var results []map[string]any
	require.NoError(t, json.Unmarshal(
		[]byte(batchResult.Content[0].(mcp.TextContent).Text), &results))
	require.Len(t, results, 3)

	assert.Equal(t, float64(0), results[0]["index"])
	assert.Equal(t, "list_network", results[0]["tool"])
	assert.NotContains(t, results[0], "error")

	assert.Equal(t, float64(1), results[1]["index"])
	assert.Equal(t, "no_such_tool", results[1]["tool"])
	assert.Contains(t, results[1]["error"], "unknown tool: no_such_tool")

	assert.Equal(t, float64(2), results[2]["index"])
	assert.Equal(t, "list_device", results[2]["tool"])
	assert.NotContains(t, results[2], "error")
}
