package web

import (
	"sort"
	"time"

	"github.com/desynkro/repoherder/internal/store"
)

type statusSegment struct {
	Label string
	Count int
	Tone  string
}

type repoStats struct {
	Total       int
	Healthy     int
	Attention   int
	Working     int
	Paused      int
	Hosts       int
	LastChecked time.Time
	Segments    []statusSegment
}

func summarizeRepos(repos []store.Repo) repoStats {
	stats := repoStats{Total: len(repos)}
	hosts := make(map[string]bool)

	for _, repo := range repos {
		host := repo.Host
		if host == "" {
			host = "github.com"
		}
		hosts[host] = true
		if repo.LastCheckedAt.After(stats.LastChecked) {
			stats.LastChecked = repo.LastCheckedAt
		}

		if repo.Paused || repo.Status == "paused" {
			stats.Paused++
			continue
		}
		switch repo.Status {
		case "ok", "updated":
			stats.Healthy++
		case "dirty", "diverged", "unreachable", "error":
			stats.Attention++
		case "queued", "cloning", "checking":
			stats.Working++
		}
	}
	stats.Hosts = len(hosts)
	stats.Segments = []statusSegment{
		{Label: "Up to date", Count: stats.Healthy, Tone: "tone-ok"},
		{Label: "Needs a look", Count: stats.Attention, Tone: "tone-attention"},
		{Label: "Syncing", Count: stats.Working, Tone: "tone-working"},
		{Label: "Paused", Count: stats.Paused, Tone: "tone-paused"},
	}
	return stats
}

func recentRepos(repos []store.Repo, limit int) []store.Repo {
	recent := make([]store.Repo, 0, len(repos))
	for _, repo := range repos {
		if repo.LastUpdatedAt.IsZero() {
			continue
		}
		recent = append(recent, repo)
	}
	sort.SliceStable(recent, func(i, j int) bool {
		return recent[i].LastUpdatedAt.After(recent[j].LastUpdatedAt)
	})
	if limit > 0 && len(recent) > limit {
		recent = recent[:limit]
	}
	return recent
}
