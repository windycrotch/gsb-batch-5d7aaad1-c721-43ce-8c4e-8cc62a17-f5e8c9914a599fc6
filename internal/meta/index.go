package meta

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/claytono/go-unifi-mcp/internal/tools/generated"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// ToolIndexHandler returns a handler that returns the filtered tool catalog
// backed by the default generated catalog (generated.AllToolMetadata plus the
// generated handler registry).
func ToolIndexHandler() server.ToolHandlerFunc {
	return ToolIndexHandlerWithCatalog(DefaultCatalog())
}

// ToolIndexHandlerWithCatalog returns a tool_index handler backed by catalog.
// The same catalog instance is normally shared with the execute and batch
// handlers so discovery and dispatch resolve names through one source.
func ToolIndexHandlerWithCatalog(catalog *Catalog) server.ToolHandlerFunc {
	return func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		category, resource, err := filterArgs(req.GetArguments())
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		results, err := catalog.Filter(category, resource)
		if err != nil {
			// Invalid filter parameter: surface a readable tool error rather
			// than silently returning an empty catalog.
			return mcp.NewToolResultError(err.Error()), nil
		}

		data, err := json.MarshalIndent(results, "", "  ")
		if err != nil {
			return mcp.NewToolResultError("failed to marshal results: " + err.Error()), nil
		}
		return mcp.NewToolResultText(string(data)), nil
	}
}

// filterArgs extracts the optional category/resource filter strings from a
// tool call's arguments. A present but non-string filter is a parameter error.
func filterArgs(args map[string]any) (category string, resource string, err error) {
	if raw, ok := args["category"]; ok && raw != nil {
		value, ok := raw.(string)
		if !ok {
			return "", "", fmt.Errorf("category must be a string, got %T", raw)
		}
		category = value
	}
	if raw, ok := args["resource"]; ok && raw != nil {
		value, ok := raw.(string)
		if !ok {
			return "", "", fmt.Errorf("resource must be a string, got %T", raw)
		}
		resource = value
	}
	return category, resource, nil
}

// filterTools filters the tool metadata based on category and resource.
//
// It is the package-level pure helper used by unit tests and is kept with the
// same semantics as Catalog.Filter without the parameter-validation error
// (callers pass already-trusted filter strings). The matching rules live in
// resourceMatches/NormalizeCategory so the handler and the helper never
// drift apart.
func filterTools(tools []generated.ToolMetadata, category, resource string) []generated.ToolMetadata {
	categoryCanonical := strings.ToLower(strings.TrimSpace(category))
	resourceQuery := strings.ToLower(strings.TrimSpace(resource))

	if categoryCanonical == "" && resourceQuery == "" {
		return tools
	}

	var results []generated.ToolMetadata
	for _, tool := range tools {
		if categoryCanonical != "" && strings.ToLower(tool.Category) != categoryCanonical {
			continue
		}
		if !resourceMatches(tool, resourceQuery) {
			continue
		}
		results = append(results, tool)
	}
	return results
}
