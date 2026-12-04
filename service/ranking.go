package service

import (
	"fmt"
	"strings"
	"sync"

	"github.com/guohuiyuan/music-lib/model"
)

// Ranking source result statuses. The status field is intentionally explicit
// so callers can tell "this source has no charts" (success with an empty list)
// apart from "this source could not be reached" (failed with an error).
const (
	RankingStatusSuccess = "success"
	RankingStatusFailed  = "failed"
)

// RankingSourceResult is the per-source outcome of a ranking catalog request.
// Failed sources are reported inline while the overall request still succeeds.
type RankingSourceResult struct {
	Source   string          `json:"source"`
	Name     string          `json:"name"`
	Status   string          `json:"status"`
	Failed   bool            `json:"failed"`
	TopLists []model.TopList `json:"toplists,omitempty"`
	Error    string          `json:"error,omitempty"`
}

// CollectTopLists gathers chart catalogs for every requested source. All provider
// instances are built from the supplied credential snapshot, so an in-flight
// cookie hot update cannot mix credentials across sources in one response.
// Each source is resolved independently: a failure in one source never
// suppresses or contaminates another source's result.
func CollectTopLists(snapshot *CredentialSnapshot, sources []string) []RankingSourceResult {
	sources = append([]string(nil), sources...)
	results := make([]RankingSourceResult, len(sources))
	var wg sync.WaitGroup

	for index, source := range sources {
		results[index] = RankingSourceResult{
			Source:   source,
			Name:     GetSourceDescription(source),
			Status:   RankingStatusSuccess,
			Failed:   false,
			TopLists: []model.TopList{},
		}

		fn := GetTopListsFuncWithSnapshot(snapshot, source)
		if fn == nil {
			results[index].Status = RankingStatusFailed
			results[index].Failed = true
			results[index].Error = "unsupported source"
			continue
		}

		wg.Add(1)
		go func(index int, source string, fn TopListsFunc) {
			defer wg.Done()
			topLists, err := runTopLists(fn)
			if err != nil {
				results[index].Status = RankingStatusFailed
				results[index].Failed = true
				results[index].Error = err.Error()
				return
			}
			if topLists == nil {
				topLists = []model.TopList{}
			}
			for i := range topLists {
				if strings.TrimSpace(topLists[i].Source) == "" {
					topLists[i].Source = source
				}
			}
			results[index].TopLists = topLists
		}(index, source, fn)
	}
	wg.Wait()

	return results
}

// runTopLists isolates a provider panic into a per-source failure instead of
// tearing down the whole aggregation request.
func runTopLists(fn TopListsFunc) (topLists []model.TopList, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("panic while fetching top lists: %v", recovered)
		}
	}()
	return fn()
}

// FilterTopLists flattens the successful sources' charts in request order.
func FilterTopLists(results []RankingSourceResult) []model.TopList {
	allTopLists := make([]model.TopList, 0)
	for _, result := range results {
		if result.Failed {
			continue
		}
		allTopLists = append(allTopLists, result.TopLists...)
	}
	return allTopLists
}
