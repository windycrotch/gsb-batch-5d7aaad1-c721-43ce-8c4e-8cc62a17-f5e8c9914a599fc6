package meta

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	servermocks "github.com/claytono/go-unifi-mcp/internal/server/mocks"
	"github.com/claytono/go-unifi-mcp/internal/tools/generated"
	"github.com/filipowm/go-unifi/unifi"
	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// invokeIndex calls the tool_index handler and parses the catalog. Unlike
// callIndex it returns errors instead of calling require/FailNow, so it is
// safe to use from spawned goroutines.
func invokeIndex(t *testing.T, h server.ToolHandlerFunc, args map[string]any) (*mcp.CallToolResult, []generated.ToolMetadata, error) {
	t.Helper()

	req := mcp.CallToolRequest{}
	req.Params.Arguments = args

	result, err := h(context.Background(), req)
	if err != nil {
		return result, nil, err
	}
	if result == nil {
		return nil, nil, assert.AnError
	}
	if result.IsError || len(result.Content) == 0 {
		return result, nil, nil
	}
	content, ok := result.Content[0].(mcp.TextContent)
	if !ok {
		return result, nil, nil
	}

	var tools []generated.ToolMetadata
	if err := json.Unmarshal([]byte(content.Text), &tools); err != nil {
		return result, nil, err
	}
	return result, tools, nil
}

// callIndex invokes the tool_index handler and returns the parsed catalog.
// Error results are returned with a nil catalog.
func callIndex(t *testing.T, h server.ToolHandlerFunc, args map[string]any) (*mcp.CallToolResult, []generated.ToolMetadata) {
	t.Helper()

	result, tools, err := invokeIndex(t, h, args)
	require.NoError(t, err)
	require.NotNil(t, result)
	return result, tools
}

func indexText(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	content, ok := result.Content[0].(mcp.TextContent)
	require.True(t, ok)
	return content.Text
}

func resultText(result *mcp.CallToolResult) string {
	if result == nil || len(result.Content) == 0 {
		return ""
	}
	content, ok := result.Content[0].(mcp.TextContent)
	if !ok {
		return ""
	}
	return content.Text
}

// TestAcceptance_A1_CatalogSourcesAreIdentical verifies the foundational
// invariant: the generated metadata catalog and the generated handler
// registry describe exactly the same 252 tools, every category is one of the
// five supported values, and every resource name is non-empty.
func TestAcceptance_A1_CatalogSourcesAreIdentical(t *testing.T) {
	registry := generated.GetHandlerRegistry()
	catalog := NewCatalog(generated.AllToolMetadata, registry)

	require.Len(t, generated.AllToolMetadata, 252)
	assert.Len(t, registry, len(generated.AllToolMetadata))
	assert.Len(t, catalog.Tools(), len(generated.AllToolMetadata))

	for _, meta := range generated.AllToolMetadata {
		// Every catalog entry carries the fields the assistant relies on.
		assert.NotEmpty(t, meta.Name)
		assert.NotEmpty(t, meta.Category)
		assert.NotEmpty(t, meta.Resource)
		assert.NotEmpty(t, meta.Description)

		canonical, err := NormalizeCategory(meta.Category)
		require.NoError(t, err, "generated tool %s has unsupported category %q", meta.Name, meta.Category)
		assert.Equal(t, meta.Category, canonical)

		// Every metadata name is directly resolvable by execute/batch.
		factory, ok := catalog.Resolve(meta.Name)
		require.True(t, ok, "metadata tool %s is missing from handler registry", meta.Name)
		assert.NotNil(t, factory)
	}

	// Every executable registry tool is present in the catalog (the reverse
	// direction of the trust invariant).
	for name := range registry {
		meta, ok := catalog.Metadata(name)
		assert.True(t, ok, "registry tool %s is missing from tool_index metadata", name)
		assert.Equal(t, name, meta.Name)
	}
}

// TestAcceptance_A1_NoFilterReturnsAllMetadataVerbatim checks the unfiltered
// tool_index output has exactly the generated metadata count and serializes
// the same entries in the same order — filtering must only narrow the set,
// never change entry content.
func TestAcceptance_A1_NoFilterReturnsAllMetadataVerbatim(t *testing.T) {
	result, tools := callIndex(t, ToolIndexHandler(), map[string]any{})

	assert.False(t, result.IsError)
	require.Len(t, tools, len(generated.AllToolMetadata))

	// Exact JSON equality with the generated metadata (same indentation and
	// deterministic map key ordering from encoding/json).
	wantJSON, err := json.MarshalIndent(generated.AllToolMetadata, "", "  ")
	require.NoError(t, err)
	assert.Equal(t, string(wantJSON), indexText(t, result))

	for _, tool := range tools {
		assert.NotEmpty(t, tool.Name)
		assert.NotEmpty(t, tool.Category)
		assert.NotEmpty(t, tool.Resource)
	}
}

// TestCatalog_FilterDoesNotMutateEntries verifies filtered results are the
// identical metadata values (not rebuilt copies) for representative filters.
func TestCatalog_FilterDoesNotMutateEntries(t *testing.T) {
	catalog := DefaultCatalog()

	cases := []struct {
		category string
		resource string
	}{
		{"list", ""},
		{"", "network"},
		{"list", "firewall"},
		{"delete", "ap_group"},
		{"", "DNS_RECORD"},
	}
	for _, tc := range cases {
		t.Run(tc.category+"/"+tc.resource, func(t *testing.T) {
			got, err := catalog.Filter(tc.category, tc.resource)
			require.NoError(t, err)
			for _, tool := range got {
				want, ok := catalog.Metadata(tool.Name)
				require.True(t, ok)
				assert.Equal(t, want, tool)
			}
		})
	}
}

// TestAcceptance_A2_CategoryFilterResultsAllExecutable iterates every tool
// returned for each valid category through the real ExecuteHandler backed by
// the production catalog+registry. No indexed name may produce "unknown tool".
func TestAcceptance_A2_CategoryFilterResultsAllExecutable(t *testing.T) {
	registry := generated.GetHandlerRegistry()
	catalog := NewCatalog(generated.AllToolMetadata, registry)
	index := ToolIndexHandlerWithCatalog(catalog)
	exec := ExecuteHandlerWithCatalog(nil, catalog, nil)

	for _, category := range CategoryNames {
		t.Run(category, func(t *testing.T) {
			_, tools := callIndex(t, index, map[string]any{"category": category})
			require.NotEmpty(t, tools, "category %s must return tools", category)

			for _, tool := range tools {
				assert.Equal(t, category, tool.Category)

				// Shared resolution must find the factory.
				factory, ok := catalog.Resolve(tool.Name)
				require.True(t, ok, "indexed tool %s cannot be resolved", tool.Name)
				require.NotNil(t, factory)

				// Drive the actual execute handler. This unit test passes a
				// nil client, so a resolved generated handler may fail
				// downstream (parameter validation or the same reflect panic
				// the real MCP server's WithRecovery middleware converts). We
				// wrap the call in the same recovery boundary batch uses;
				// the invariant under test is purely that name resolution
				// succeeds — the meta-level "unknown tool" result must never
				// appear.
				req := mcp.CallToolRequest{}
				req.Params.Name = tool.Name
				req.Params.Arguments = map[string]any{
					"tool":      tool.Name,
					"arguments": map[string]any{},
				}
				result, callErr := callHandlerWithRecovery(context.Background(), req, exec)
				if callErr != nil {
					assert.NotContains(t, callErr.Error(), "unknown tool",
						"tool_index listed %s but execute resolution failed", tool.Name)
					continue
				}
				require.NotNil(t, result)
				if len(result.Content) > 0 {
					if text, ok := result.Content[0].(mcp.TextContent); ok {
						assert.NotContains(t, text.Text, "unknown tool",
							"tool_index listed %s but execute cannot resolve it", tool.Name)
					}
				}
			}
		})
	}
}

// TestToolIndex_CategoryCaseInsensitive confirms all casings of the five
// categories normalize to the canonical lowercase value.
func TestToolIndex_CategoryCaseInsensitive(t *testing.T) {
	handler := ToolIndexHandler()
	for _, input := range []string{"list", "LIST", "List", "gEt", "CrEaTe", "uPdAtE", "DeLeTe"} {
		t.Run(input, func(t *testing.T) {
			_, tools := callIndex(t, handler, map[string]any{"category": input})
			require.NotEmpty(t, tools)
			canonical, err := NormalizeCategory(input)
			require.NoError(t, err)
			for _, tool := range tools {
				assert.Equal(t, canonical, tool.Category)
			}
		})
	}
}

// TestAcceptance_A3_ResourceSearchCoversEveryExecutableTool proves the
// bidirectional resource invariant: for every generated/executable tool,
// several resource fragments (PascalCase, mixed-case prefix, snake_case
// segment and uppercase snake segment) retrieve that exact tool, and every
// name returned by a resource filter is resolvable.
func TestAcceptance_A3_ResourceSearchCoversEveryExecutableTool(t *testing.T) {
	catalog := DefaultCatalog()
	index := ToolIndexHandler()

	for _, meta := range generated.AllToolMetadata {
		snakeSegment := strings.TrimPrefix(meta.Name, meta.Category+"_")
		prefixLen := 3
		if len(meta.Resource) < prefixLen {
			prefixLen = len(meta.Resource)
		}

		queries := []string{
			meta.Resource, // exact PascalCase resource name
			strings.ToUpper(meta.Resource[:prefixLen]), // upper prefix, matching is case-insensitive
			snakeSegment,                  // snake_case resource segment from the tool name
			strings.ToUpper(snakeSegment), // uppercase snake segment
			"  " + snakeSegment + "  ",    // surrounding whitespace is tolerated
		}

		for _, query := range queries {
			_, tools := callIndex(t, index, map[string]any{"resource": query})

			names := make(map[string]struct{}, len(tools))
			for _, tool := range tools {
				names[tool.Name] = struct{}{}
				_, ok := catalog.Resolve(tool.Name)
				assert.True(t, ok, "resource query %q returned non-executable tool %s", query, tool.Name)
			}
			_, found := names[meta.Name]
			assert.True(t, found,
				"resource query %q (resource=%s, tool=%s) did not return the executable tool",
				query, meta.Resource, meta.Name)
		}
	}
}

// TestAcceptance_A3_ResourceSnakeCaseCaliber pins the specific mismatch from
// the bug report: snake_case fragments derived from tool names used to match
// nothing because filtering only looked at the PascalCase Resource field.
func TestAcceptance_A3_ResourceSnakeCaseCaliber(t *testing.T) {
	index := ToolIndexHandler()

	t.Run("ap_group matches APGroup tools", func(t *testing.T) {
		_, tools := callIndex(t, index, map[string]any{"resource": "ap_group"})
		require.Len(t, tools, 5)
		for _, tool := range tools {
			assert.Equal(t, "APGroup", tool.Resource)
		}
	})

	t.Run("DNS_RECORD uppercase matches DNSRecord tools", func(t *testing.T) {
		_, tools := callIndex(t, index, map[string]any{"resource": "DNS_RECORD"})
		require.Len(t, tools, 5)
		for _, tool := range tools {
			assert.Equal(t, "DNSRecord", tool.Resource)
		}
	})

	t.Run("firewall_zone partial matches zone and zone-policy tools", func(t *testing.T) {
		_, tools := callIndex(t, index, map[string]any{"resource": "firewall_zone"})
		require.Len(t, tools, 10) // FirewallZone (5) + FirewallZonePolicy (5)
		resources := map[string]int{}
		for _, tool := range tools {
			resources[tool.Resource]++
		}
		assert.Equal(t, 5, resources["FirewallZone"])
		assert.Equal(t, 5, resources["FirewallZonePolicy"])
	})

	t.Run("pascal fragment still works", func(t *testing.T) {
		_, tools := callIndex(t, index, map[string]any{"resource": "RADIUS"})
		require.NotEmpty(t, tools)
		for _, tool := range tools {
			assert.Contains(t, strings.ToLower(tool.Resource), "radius")
		}
	})
}

// TestAcceptance_A4_InvalidCategoryReturnsReadableError verifies bad category
// values produce a descriptive error result (not a silent empty catalog) and
// that the message names the supported categories.
func TestAcceptance_A4_InvalidCategoryReturnsReadableError(t *testing.T) {
	handler := ToolIndexHandler()

	for _, bad := range []string{"foo", "FOO", "listx", "delete_all", "unknown", "123", "lis"} {
		t.Run("category="+bad, func(t *testing.T) {
			result, _ := callIndex(t, handler, map[string]any{"category": bad})
			require.True(t, result.IsError, "category %q must be an error result", bad)

			text := indexText(t, result)
			lower := strings.ToLower(text)
			assert.Contains(t, lower, "invalid category")
			assert.Contains(t, lower, "category")
			for _, valid := range CategoryNames {
				assert.Contains(t, lower, valid, "error message should list valid category %q", valid)
			}
		})
	}

	// A non-string category is a parameter-type problem, not an empty catalog.
	result, _ := callIndex(t, handler, map[string]any{"category": 42})
	require.True(t, result.IsError)
	assert.Contains(t, strings.ToLower(indexText(t, result)), "category")

	// The catalog-level validation returns a plain Go error too.
	_, err := DefaultCatalog().Filter("bogus", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid category")
}

// TestAcceptance_A5_CategoryAndResourceIntersection checks the intersection
// semantics and that every surviving name is executable.
func TestAcceptance_A5_CategoryAndResourceIntersection(t *testing.T) {
	catalog := DefaultCatalog()
	index := ToolIndexHandlerWithCatalog(catalog)

	cases := []struct {
		name     string
		category string
		resource string
		minCount int
	}{
		{"list+firewall", "list", "firewall", 4},
		{"delete+network", "delete", "network", 1},
		{"get+setting_ips", "get", "setting_ips", 1},
		{"create+ap_group", "create", "ap_group", 1},
		{"update+wlan", "update", "wlan", 2},
		{"uppercase combo", "LIST", "NETWORK", 1}, // list_network
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, tools := callIndex(t, index, map[string]any{
				"category": tc.category,
				"resource": tc.resource,
			})
			assert.GreaterOrEqual(t, len(tools), tc.minCount)

			canonicalCategory, err := NormalizeCategory(tc.category)
			require.NoError(t, err)
			for _, tool := range tools {
				assert.Equal(t, canonicalCategory, tool.Category)
				assert.True(t, resourceMatches(tool, tc.resource),
					tool.Name+" does not match resource filter "+tc.resource)
				_, ok := catalog.Resolve(tool.Name)
				assert.True(t, ok, "intersection returned non-executable tool %s", tool.Name)
			}
		})
	}

	// A valid but disjoint intersection is an empty catalog serialized as [],
	// not null and not an error.
	result, tools := callIndex(t, index, map[string]any{
		"category": "list",
		"resource": "zzz_no_such_resource",
	})
	assert.False(t, result.IsError)
	assert.Empty(t, tools)
	assert.Equal(t, "[]", indexText(t, result))
}

// TestAcceptance_A6_BatchPartialFailurePreservesSubmissionOrder submits three
// calls where the middle one has an illegal name and the outer two are slow
// enough to run concurrently. The returned array must have length 3, stay in
// submission order with per-item index fields, the bad item must carry the
// error and the others must succeed.
func TestAcceptance_A6_BatchPartialFailurePreservesSubmissionOrder(t *testing.T) {
	mkSlowHandler := func(tag string, delay time.Duration) generated.HandlerFunc {
		return func(_ unifi.Client) server.ToolHandlerFunc {
			return func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				time.Sleep(delay)
				return mcp.NewToolResultText(`{"ok":true,"tag":"` + tag + `"}`), nil
			}
		}
	}

	registry := map[string]generated.HandlerFunc{
		"slow_first": mkSlowHandler("first", 60*time.Millisecond),
		"fast_third": mkSlowHandler("third", 5*time.Millisecond),
	}
	handler := BatchHandler(nil, registry, nil)

	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"calls": []any{
			map[string]any{"tool": "slow_first", "arguments": map[string]any{}},
			map[string]any{"tool": "does_not_exist", "arguments": map[string]any{}},
			map[string]any{"tool": "fast_third", "arguments": map[string]any{}},
		},
	}

	result, err := handler(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.False(t, result.IsError)

	var results []map[string]any
	require.NoError(t, json.Unmarshal([]byte(indexText(t, result)), &results))
	require.Len(t, results, 3)

	// Output order is submission order (index fields match array positions).
	for i, item := range results {
		assert.Equal(t, float64(i), item["index"], "item %d has wrong index", i)
	}

	assert.Equal(t, "slow_first", results[0]["tool"])
	assert.Contains(t, results[0], "result")
	assert.NotContains(t, results[0], "error")
	assert.Equal(t, map[string]any{"ok": true, "tag": "first"}, results[0]["result"])

	assert.Equal(t, "does_not_exist", results[1]["tool"])
	assert.Contains(t, results[1], "error")
	assert.Contains(t, results[1]["error"], "unknown tool: does_not_exist")
	assert.NotContains(t, results[1], "result")

	assert.Equal(t, "fast_third", results[2]["tool"])
	assert.Contains(t, results[2], "result")
	assert.NotContains(t, results[2], "error")
	assert.Equal(t, map[string]any{"ok": true, "tag": "third"}, results[2]["result"])
}

// TestAcceptance_A6_BatchSharesCatalogWithRealRegistry drives Batch through
// the production catalog (real generated registry + mock UniFi client) with
// one real tool and one illegal name, proving batch uses the same resolution
// and handler path as tool_index/execute.
func TestAcceptance_A6_BatchSharesCatalogWithRealRegistry(t *testing.T) {
	client := servermocks.NewClient(t)
	client.On("ListNetwork", mock.Anything, "default").
		Return([]unifi.Network{}, nil).Once()

	catalog := DefaultCatalog()
	handler := BatchHandlerWithCatalog(client, catalog, nil)

	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"calls": []any{
			map[string]any{"tool": "list_network", "arguments": map[string]any{}},
			map[string]any{"tool": "totally_missing_tool", "arguments": map[string]any{}},
		},
	}

	result, err := handler(context.Background(), req)
	require.NoError(t, err)
	require.False(t, result.IsError)

	var results []map[string]any
	require.NoError(t, json.Unmarshal([]byte(indexText(t, result)), &results))
	require.Len(t, results, 2)

	assert.Equal(t, "list_network", results[0]["tool"])
	assert.NotContains(t, results[0], "error")
	assert.Equal(t, []any{}, results[0]["result"])

	assert.Equal(t, "totally_missing_tool", results[1]["tool"])
	assert.Contains(t, results[1]["error"], "unknown tool: totally_missing_tool")
}

// TestAcceptance_A7_ConcurrentIndexExecuteBatch hammers the shared catalog
// and all three meta-handlers from many goroutines with mixed valid, invalid
// and batch calls. Run with -race to verify there is no data race and results
// stay correct.
func TestAcceptance_A7_ConcurrentIndexExecuteBatch(t *testing.T) {
	mockFactory := func() generated.HandlerFunc {
		return func(_ unifi.Client) server.ToolHandlerFunc {
			return func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText(`{"ok":true}`), nil
			}
		}
	}

	registry := map[string]generated.HandlerFunc{
		"work_tool": mockFactory(),
	}
	catalog := NewCatalog([]generated.ToolMetadata{
		{Name: "work_tool", Category: "list", Resource: "Work"},
	}, registry)

	indexHandler := ToolIndexHandlerWithCatalog(catalog)
	executeHandler := ExecuteHandlerWithCatalog(nil, catalog, nil)
	batchHandler := BatchHandlerWithCatalog(nil, catalog, nil)
	defaultIndex := ToolIndexHandler() // read-only generated catalog

	const goroutines = 16
	const iterations = 25

	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			ctx := context.Background()

			for i := 0; i < iterations; i++ {
				// Concurrent catalog queries: valid category and resource.
				category := CategoryNames[(g+i)%len(CategoryNames)]
				res, tools, err := invokeIndex(t, indexHandler, map[string]any{
					"category": category,
					"resource": "work",
				})
				assert.NoError(t, err)
				if assert.NotNil(t, res) {
					assert.False(t, res.IsError)
				}
				for _, tool := range tools {
					assert.Equal(t, category, tool.Category)
					_, ok := catalog.Resolve(tool.Name)
					assert.True(t, ok)
				}

				// An invalid category must keep returning a readable error.
				badRes, badTools, err := invokeIndex(t, indexHandler, map[string]any{"category": "bogus"})
				assert.NoError(t, err)
				if assert.NotNil(t, badRes) {
					assert.True(t, badRes.IsError)
					assert.Contains(t, strings.ToLower(resultText(badRes)), "invalid category")
				}
				assert.Nil(t, badTools)

				// Concurrent execute of the shared stub tool.
				execReq := mcp.CallToolRequest{}
				execReq.Params.Arguments = map[string]any{
					"tool":      "work_tool",
					"arguments": map[string]any{"iteration": i},
				}
				execRes, err := executeHandler(ctx, execReq)
				assert.NoError(t, err)
				if assert.NotNil(t, execRes) {
					assert.False(t, execRes.IsError)
				}

				// Concurrent batch with one good and one bad call.
				batchReq := mcp.CallToolRequest{}
				batchReq.Params.Arguments = map[string]any{
					"calls": []any{
						map[string]any{"tool": "work_tool", "arguments": map[string]any{}},
						map[string]any{"tool": "bad_tool", "arguments": map[string]any{}},
					},
				}
				batchRes, err := batchHandler(ctx, batchReq)
				assert.NoError(t, err)
				if !assert.NotNil(t, batchRes) {
					continue
				}
				assert.False(t, batchRes.IsError)
				var items []map[string]any
				assert.NoError(t, json.Unmarshal([]byte(resultText(batchRes)), &items))
				if assert.Len(t, items, 2) {
					assert.Contains(t, items[0], "result")
					assert.Contains(t, items[1]["error"], "unknown tool: bad_tool")
					assert.Equal(t, float64(0), items[0]["index"])
					assert.Equal(t, float64(1), items[1]["index"])
				}

				// Concurrent reads of the production generated catalog.
				prodRes, prodTools, err := invokeIndex(t, defaultIndex, map[string]any{"resource": "network"})
				assert.NoError(t, err)
				if assert.NotNil(t, prodRes) {
					assert.False(t, prodRes.IsError)
				}
				assert.NotEmpty(t, prodTools)
			}
		}(g)
	}
	wg.Wait()
}

// TestAcceptance_A8_RegisterMetaToolsRegistersExactlyThree verifies lazy
// registration exposes only tool_index/execute/batch via the real MCP server.
func TestAcceptance_A8_RegisterMetaToolsRegistersExactlyThree(t *testing.T) {
	s := server.NewMCPServer("test-lazy", "1.0.0", server.WithToolCapabilities(true))
	RegisterMetaTools(s, nil, nil)

	registered := s.ListTools()
	require.Len(t, registered, 3)

	names := make(map[string]bool, len(registered))
	for name, tool := range registered {
		names[name] = true
		assert.Equal(t, name, tool.Tool.Name)
	}
	assert.True(t, names["tool_index"])
	assert.True(t, names["execute"])
	assert.True(t, names["batch"])
}

// TestLazyMetaTools_InvalidCategoryOverInProcessMCP exercises A4/A3 through
// the full MCP protocol stack (in-process client -> MCPServer -> handler),
// mirroring how an AI assistant in lazy mode actually calls tool_index.
func TestLazyMetaTools_InvalidCategoryOverInProcessMCP(t *testing.T) {
	s := server.NewMCPServer("test-lazy-mcp", "1.0.0", server.WithToolCapabilities(true))
	RegisterMetaTools(s, nil, nil)

	mcpClient, err := mcpclient.NewInProcessClient(s)
	require.NoError(t, err)
	defer func() { _ = mcpClient.Close() }()

	ctx := context.Background()
	require.NoError(t, mcpClient.Start(ctx))
	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcp.Implementation{Name: "meta-consistency-test", Version: "1.0.0"}
	_, err = mcpClient.Initialize(ctx, initReq)
	require.NoError(t, err)

	// Invalid category comes back as a tool error with a readable message.
	badReq := mcp.CallToolRequest{}
	badReq.Params.Name = "tool_index"
	badReq.Params.Arguments = map[string]any{"category": "foo"}
	badResult, err := mcpClient.CallTool(ctx, badReq)
	require.NoError(t, err)
	require.True(t, badResult.IsError)
	badText := badResult.Content[0].(mcp.TextContent).Text
	assert.Contains(t, strings.ToLower(badText), "invalid category")

	// A snake_case resource query works over the wire and returns real tools.
	goodReq := mcp.CallToolRequest{}
	goodReq.Params.Name = "tool_index"
	goodReq.Params.Arguments = map[string]any{"resource": "ap_group"}
	goodResult, err := mcpClient.CallTool(ctx, goodReq)
	require.NoError(t, err)
	require.False(t, goodResult.IsError)
	var tools []generated.ToolMetadata
	require.NoError(t, json.Unmarshal([]byte(goodResult.Content[0].(mcp.TextContent).Text), &tools))
	require.Len(t, tools, 5)
	for _, tool := range tools {
		assert.Equal(t, "APGroup", tool.Resource)
	}
}
