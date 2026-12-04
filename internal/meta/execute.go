package meta

import (
	"context"
	"strings"

	"github.com/claytono/go-unifi-mcp/internal/resolve"
	"github.com/claytono/go-unifi-mcp/internal/tools/generated"
	"github.com/filipowm/go-unifi/unifi"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// ExecuteHandler returns a handler that dispatches to any tool by name.
//
// The registry map is the same name->factory map produced by
// generated.GetHandlerRegistry (or a test double); name resolution goes
// through Catalog.Resolve, which BatchHandler also uses.
func ExecuteHandler(client unifi.Client, registry map[string]generated.HandlerFunc, resolver *resolve.Resolver) server.ToolHandlerFunc {
	return ExecuteHandlerWithCatalog(client, NewCatalog(nil, registry), resolver)
}

// ExecuteHandlerWithCatalog returns an execute handler that resolves tool
// names through catalog. RegisterMetaTools wires the same catalog instance
// into tool_index, execute and batch.
func ExecuteHandlerWithCatalog(client unifi.Client, catalog *Catalog, resolver *resolve.Resolver) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		toolName, ok := args["tool"].(string)
		if !ok || toolName == "" {
			return mcp.NewToolResultError("tool name is required"), nil
		}

		toolArgs, _ := args["arguments"].(map[string]any)
		if toolArgs == nil {
			toolArgs = make(map[string]any)
		}

		return executeTool(ctx, client, resolver, catalog, toolName, toolArgs)
	}
}

// buildToolHandler constructs the handler for a resolved tool factory and
// applies the shared resolve-wrapper policy: delete_* tools operate on IDs
// directly and are never wrapped in response resolution; every other tool
// gets the ID-reference resolver.
//
// Execute and batch both route through this function so handler construction
// and wrapping behavior stays identical across the two entry points.
func buildToolHandler(client unifi.Client, resolver *resolve.Resolver, toolName string, factory generated.HandlerFunc) server.ToolHandlerFunc {
	handler := factory(client)
	if !strings.HasPrefix(toolName, "delete_") {
		handler = resolve.WrapHandler(handler, resolver)
	}
	return handler
}

// executeTool resolves toolName through catalog and invokes its handler with
// toolArgs as the inner request arguments. It is the single shared dispatch
// path used by the execute meta-tool; batch uses Catalog.Resolve and
// buildToolHandler directly so each call can be reported independently.
func executeTool(
	ctx context.Context,
	client unifi.Client,
	resolver *resolve.Resolver,
	catalog *Catalog,
	toolName string,
	toolArgs map[string]any,
) (*mcp.CallToolResult, error) {
	factory, ok := catalog.Resolve(toolName)
	if !ok {
		return mcp.NewToolResultError("unknown tool: " + toolName), nil
	}

	// Build inner request with the tool arguments
	innerReq := mcp.CallToolRequest{}
	innerReq.Params.Name = toolName
	innerReq.Params.Arguments = toolArgs

	handler := buildToolHandler(client, resolver, toolName, factory)
	return handler(ctx, innerReq)
}
