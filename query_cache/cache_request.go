package query_cache

import (
	"context"
	"fmt"
	"strings"

	sdkproto "github.com/turbot/steampipe-plugin-sdk/v6/grpc/proto"
)

type CacheRequest struct {
	CallId         string
	Table          string
	QualMap        map[string]*sdkproto.Quals
	Columns        []string
	Limit          int64
	ConnectionName string
	TtlSeconds     int64
	SortOrder      []*sdkproto.SortColumn

	resultKeyRoot string
	pageCount     int64
	rowCount      int
	StreamContext context.Context
	// ScanCancel cancels the context that drives the scan's fetch and row building
	// for the set request started by this query (the query that missed the cache).
	// The cache invokes it as soon as the scan's last subscriber leaves, so a
	// cancelled sole caller tears the shared pull down immediately instead of
	// waiting for the next row write to discover there are no readers. It is also
	// invoked when the set is aborted. It may be nil for callers that do not drive
	// a scan pipeline through a cancellable context.
	ScanCancel context.CancelFunc
}

func (req *CacheRequest) sortOrderString() string {
	var strs []string
	for _, sortColumn := range req.SortOrder {
		strs = append(strs, fmt.Sprintf("%s(%s)", sortColumn.Column, sortColumn.Order))
	}
	return strings.Join(strs, "_")
}
