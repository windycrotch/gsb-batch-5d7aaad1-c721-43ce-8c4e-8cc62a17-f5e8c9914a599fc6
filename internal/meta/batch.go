package meta

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/claytono/go-unifi-mcp/internal/resolve"
	"github.com/claytono/go-unifi-mcp/internal/tools/generated"
	"github.com/filipowm/go-unifi/unifi"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func callHandlerWithRecovery(ctx context.Context, req mcp.CallToolRequest, handler server.ToolHandlerFunc) (result *mcp.CallToolResult, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("panic recovered in %s tool handler: %v", req.Params.Name, recovered)
		}
	}()

	return handler(ctx, req)
}

// BatchHandler returns a handler that executes multiple tools in parallel.
// Name resolution is shared with ExecuteHandler via the catalog; each call is
// resolved and executed independently, so an invalid name for one call only
// fails that call's result entry while the others run normally. Results are
// returned in the same order as the submitted calls.
func BatchHandler(client unifi.Client, registry map[string]generated.HandlerFunc, resolver *resolve.Resolver) server.ToolHandlerFunc {
	return BatchHandlerWithCatalog(client, NewCatalog(nil, registry), resolver)
}

// BatchHandlerWithCatalog returns a batch handler resolving tool names through
// catalog. RegisterMetaTools wires the same catalog instance into all three
// meta-tools.
func BatchHandlerWithCatalog(client unifi.Client, catalog *Catalog, resolver *resolve.Resolver) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		calls, ok := args["calls"].([]any)
		if !ok || len(calls) == 0 {
			return mcp.NewToolResultError("calls array is required and must not be empty"), nil
		}

		results := make([]map[string]any, len(calls))
		var wg sync.WaitGroup
		var mu sync.Mutex

		// setResult stores item result idx safely. Each goroutine owns its
		// own result map and a distinct slice slot; the mutex keeps the
		// shared slice writes race-free under -race.
		setResult := func(idx int, result map[string]any) {
			mu.Lock()
			results[idx] = result
			mu.Unlock()
		}

		for i, call := range calls {
			wg.Add(1)
			go func(idx int, c any) {
				defer wg.Done()

				result := map[string]any{
					"index": idx,
				}

				callMap, ok := c.(map[string]any)
				if !ok {
					result["error"] = "invalid call format: expected object with 'tool' and 'arguments'"
					setResult(idx, result)
					return
				}

				toolName, ok := callMap["tool"].(string)
				if !ok || toolName == "" {
					result["error"] = "tool name is required"
					setResult(idx, result)
					return
				}
				result["tool"] = toolName

				toolArgs, _ := callMap["arguments"].(map[string]any)
				if toolArgs == nil {
					toolArgs = make(map[string]any)
				}

				// Shared name resolution with execute. A missing name only
				// affects this item; sibling calls continue.
				handlerFactory, ok := catalog.Resolve(toolName)
				if !ok {
					result["error"] = "unknown tool: " + toolName
					setResult(idx, result)
					return
				}

				// Build inner request
				innerReq := mcp.CallToolRequest{}
				innerReq.Params.Name = toolName
				innerReq.Params.Arguments = toolArgs

				handler := buildToolHandler(client, resolver, toolName, handlerFactory)
				toolResult, err := callHandlerWithRecovery(ctx, innerReq, handler)
				if err != nil {
					result["error"] = err.Error()
					setResult(idx, result)
					return
				}

				// Extract the result content
				if toolResult != nil && len(toolResult.Content) > 0 {
					if textContent, ok := toolResult.Content[0].(mcp.TextContent); ok {
						// Try to parse as JSON for cleaner output
						var parsed any
						if err := json.Unmarshal([]byte(textContent.Text), &parsed); err == nil {
							result["result"] = parsed
						} else {
							result["result"] = textContent.Text
						}
					}
					result["isError"] = toolResult.IsError
				}

				setResult(idx, result)
			}(i, call)
		}

		wg.Wait()

		data, err := json.MarshalIndent(results, "", "  ")
		if err != nil {
			return mcp.NewToolResultError("failed to marshal results: " + err.Error()), nil
		}
		return mcp.NewToolResultText(string(data)), nil
	}
}
