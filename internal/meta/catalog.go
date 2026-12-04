package meta

import (
	"fmt"
	"strings"

	"github.com/claytono/go-unifi-mcp/internal/tools/generated"
	"github.com/iancoleman/strcase"
)

// CategoryNames lists the operation categories accepted by tool_index.
// Matching is case-insensitive, so "LIST" and "List" are equivalent to "list".
var CategoryNames = []string{"list", "get", "create", "update", "delete"}

// validCategories is the set of normalized (lowercase) category names.
var validCategories = func() map[string]struct{} {
	set := make(map[string]struct{}, len(CategoryNames))
	for _, c := range CategoryNames {
		set[c] = struct{}{}
	}
	return set
}()

// NormalizeCategory validates a category filter and returns its lowercase
// canonical form. An empty category means "no category filter" and returns
// "", nil. A non-empty value outside the five supported categories returns a
// descriptive error so callers can distinguish a bad parameter from an empty
// result set.
func NormalizeCategory(category string) (string, error) {
	canonical := strings.ToLower(strings.TrimSpace(category))
	if canonical == "" {
		return "", nil
	}
	if _, ok := validCategories[canonical]; !ok {
		return "", fmt.Errorf("invalid category %q: category must be one of %s (case-insensitive)",
			category, strings.Join(CategoryNames, ", "))
	}
	return canonical, nil
}

// resourceMatches reports whether query is a case-insensitive partial match
// against the tool's resource name. The resource is matched in both forms it
// appears in the catalog:
//
//   - the PascalCase Resource field from metadata, e.g. "APGroup" -> "apgroup"
//   - the snake_case rendering embedded in the tool name, e.g. "APGroup" -> "ap_group"
//
// Matching both calibers lets a caller discover a tool either by its resource
// type name ("apgroup", "AP") or by the resource segment of the tool name it
// saw ("ap_group", "DNS_RECORD"), and keeps the directory aligned with the
// exact tool names accepted by execute/batch.
func resourceMatches(tool generated.ToolMetadata, query string) bool {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return true
	}
	if strings.Contains(strings.ToLower(tool.Resource), q) {
		return true
	}
	if strings.Contains(strings.ToLower(strcase.ToSnake(tool.Resource)), q) {
		return true
	}
	return false
}

// Catalog is the single source of truth for lazy-mode tool discovery and
// dispatch. ToolIndexHandler filters its metadata, while ExecuteHandler and
// BatchHandler resolve tool names through the same handler registry the
// catalog was built with, so every name the catalog can return is
// executable and every executable tool is present in the catalog.
type Catalog struct {
	tools    []generated.ToolMetadata
	byName   map[string]generated.ToolMetadata
	handlers map[string]generated.HandlerFunc
}

// NewCatalog builds a catalog from tool metadata and a handler registry keyed
// by tool name. Either argument may be nil when only one side is needed
// (e.g. a test registry without metadata).
func NewCatalog(tools []generated.ToolMetadata, handlers map[string]generated.HandlerFunc) *Catalog {
	c := &Catalog{
		tools:    tools,
		byName:   make(map[string]generated.ToolMetadata, len(tools)),
		handlers: handlers,
	}
	for _, tool := range tools {
		c.byName[tool.Name] = tool
	}
	return c
}

// DefaultCatalog returns the production catalog backed by the generated
// metadata and the generated handler registry.
func DefaultCatalog() *Catalog {
	return NewCatalog(generated.AllToolMetadata, generated.GetHandlerRegistry())
}

// Tools returns the catalog entries in their generated order.
func (c *Catalog) Tools() []generated.ToolMetadata {
	if c == nil {
		return nil
	}
	return c.tools
}

// Metadata returns the metadata for the given tool name.
func (c *Catalog) Metadata(name string) (generated.ToolMetadata, bool) {
	if c == nil {
		return generated.ToolMetadata{}, false
	}
	meta, ok := c.byName[name]
	return meta, ok
}

// Resolve is the shared name resolution used by execute and batch: an exact
// lookup in the handler registry. Both meta-tools call this method so their
// executable name range can never diverge.
func (c *Catalog) Resolve(name string) (generated.HandlerFunc, bool) {
	if c == nil || c.handlers == nil {
		return nil, false
	}
	handler, ok := c.handlers[name]
	return handler, ok
}

// Filter returns the catalog entries matching the category and resource
// filters. The two filters are intersected. Category validation happens
// before filtering: an invalid category returns an error instead of an empty
// slice. When neither filter is set the original metadata slice is returned
// unchanged; otherwise the returned slice contains the same metadata values
// (filtering only narrows the set, never alters entry content). An empty
// intersection is returned as a non-nil empty slice so it serializes as [].
func (c *Catalog) Filter(category, resource string) ([]generated.ToolMetadata, error) {
	categoryCanonical, err := NormalizeCategory(category)
	if err != nil {
		return nil, err
	}
	resourceQuery := strings.ToLower(strings.TrimSpace(resource))

	if categoryCanonical == "" && resourceQuery == "" {
		return c.tools, nil
	}

	results := make([]generated.ToolMetadata, 0, len(c.tools))
	for _, tool := range c.tools {
		if categoryCanonical != "" && strings.ToLower(tool.Category) != categoryCanonical {
			continue
		}
		if !resourceMatches(tool, resourceQuery) {
			continue
		}
		results = append(results, tool)
	}
	return results, nil
}
