package web

import (
	"testing"

	"github.com/desynkro/repoherder/internal/store"
)

func TestFilterRepos(t *testing.T) {
	repos := []store.Repo{
		{Category: "Tools", Owner: "alpha", Name: "one", URL: "https://github.com/alpha/one", Path: "/repos/Tools/alpha/one", Status: "ok"},
		{Category: "Media", Owner: "beta", Name: "two", URL: "https://github.com/beta/two", Path: "/repos/Media/beta/two", Status: "dirty"},
		{Category: "", Owner: "gamma", Name: "three", URL: "https://github.com/gamma/three", Path: "/repos/gamma/three", Status: "error"},
	}

	cases := map[string][]string{
		"":       {"alpha", "beta", "gamma"},
		"tools":  {"alpha"},
		"beta":   {"beta"},
		"one":    {"alpha"},
		"dirty":  {"beta"},
		"/repos": {"alpha", "beta", "gamma"},
		"nope":   {},
	}

	for query, wantOwners := range cases {
		got := filterRepos(repos, query)
		if len(got) != len(wantOwners) {
			t.Fatalf("filterRepos(%q) returned %d repos, want %d", query, len(got), len(wantOwners))
		}
		for index, owner := range wantOwners {
			if got[index].Owner != owner {
				t.Fatalf("filterRepos(%q)[%d] = %q, want %q", query, index, got[index].Owner, owner)
			}
		}
	}
}
