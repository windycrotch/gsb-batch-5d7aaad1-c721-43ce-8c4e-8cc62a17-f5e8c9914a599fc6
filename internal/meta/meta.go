// Package meta provides meta-tools for lazy mode operation.
// In lazy mode, only 3 meta-tools are registered instead of 252 direct tools,
// reducing context size from ~55K tokens to ~200 tokens.
package meta

import (
	"github.com/claytono/go-unifi-mcp/internal/resolve"
	"github.com/claytono/go-unifi-mcp/internal/tools/generated"
	"github.com/filipowm/go-unifi/unifi"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// RegisterMetaTools registers the 3 meta-tools for lazy mode operation.
//
// All three meta-tools share one Catalog built from the generated metadata
// and the generated handler registry: tool_index filters the catalog metadata,
// while execute and batch resolve the returned names through the same
// registry. This keeps the directory a trustworthy entry point — every name
// tool_index returns is executable, and every executable tool is discoverable
// by a filter.
func RegisterMetaTools(s *server.MCPServer, client unifi.Client, resolver *resolve.Resolver) {
	registry := generated.GetHandlerRegistry()
	catalog := NewCatalog(generated.AllToolMetadata, registry)

	// tool_index - Returns filtered tool catalog
	s.AddTool(mcp.NewTool("tool_index",
		mcp.WithDescription("Returns the catalog of all available UniFi tools. Use this to discover tools before calling execute."),
		mcp.WithString("category", mcp.Description("Filter by operation type: list, get, create, update, delete (case-insensitive)")),
		mcp.WithString("resource", mcp.Description("Filter by resource name (case-insensitive partial match; accepts PascalCase like 'APGroup' or snake_case like 'ap_group')")),
	), ToolIndexHandlerWithCatalog(catalog))

	// execute - Dispatches to any tool by name
	s.AddTool(mcp.NewTool("execute",
		mcp.WithDescription("Executes any UniFi tool by name. Use tool_index first to discover available tools."),
		mcp.WithString("tool", mcp.Required(), mcp.Description("Name of the tool to execute (e.g., 'list_network')")),
		mcp.WithObject("arguments", mcp.Description("Arguments to pass to the tool")),
	), ExecuteHandlerWithCatalog(client, catalog, resolver))

	// batch - Executes multiple tools in parallel
	s.AddTool(mcp.NewTool("batch",
		mcp.WithDescription("Executes multiple UniFi tools in parallel. Each call specifies a tool name and its arguments. Each call is resolved and reported independently; results are returned in submission order."),
		mcp.WithArray("calls", mcp.Required(), mcp.Description("Array of tool calls, each with 'tool' (string) and 'arguments' (object)")),
	), BatchHandlerWithCatalog(client, catalog, resolver))
}
