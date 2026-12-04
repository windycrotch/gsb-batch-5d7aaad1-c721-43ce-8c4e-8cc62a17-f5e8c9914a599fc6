package web

import (
	"strconv"
	"testing"
	"time"

	"github.com/desynkro/repoherder/internal/store"
)

func TestRecentReposLimitsToRequestedCount(t *testing.T) {
	base := time.Now().UTC()
	repos := make([]store.Repo, 0, 6)
	for index := 0; index < 6; index++ {
		repos = append(repos, store.Repo{
			Name:          "repo-" + strconv.Itoa(index),
			LastUpdatedAt: base.Add(time.Duration(index) * time.Minute),
		})
	}

	got := recentRepos(repos, 5)
	if len(got) != 5 {
		t.Fatalf("recentRepos returned %d repos, want 5", len(got))
	}
	if got[0].Name != "repo-5" || got[4].Name != "repo-1" {
		t.Fatalf("recentRepos order = %q ... %q", got[0].Name, got[4].Name)
	}
}

func TestSummarizeRepos(t *testing.T) {
	repos := []store.Repo{
		{Status: "ok", Host: "github.com"},
		{Status: "updated", Host: "gitlab.com"},
		{Status: "dirty", Host: "github.com"},
		{Status: "queued", Host: "github.com"},
		{Status: "paused", Paused: true, Host: "codeberg.org"},
	}

	stats := summarizeRepos(repos)
	if stats.Total != 5 || stats.Healthy != 2 || stats.Attention != 1 || stats.Working != 1 || stats.Paused != 1 {
		t.Fatalf("stats = %+v", stats)
	}
	if stats.Hosts != 3 {
		t.Fatalf("Hosts = %d, want 3", stats.Hosts)
	}
}
