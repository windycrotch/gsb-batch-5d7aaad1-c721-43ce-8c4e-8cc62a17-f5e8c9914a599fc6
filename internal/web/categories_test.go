package web

import (
	"testing"
	"time"

	"github.com/desynkro/repoherder/internal/store"
)

func TestSortReposByCategoryThenOwnerThenName(t *testing.T) {
	repos := []store.Repo{
		{Category: "Tools", Owner: "zeta", Name: "b"},
		{Category: "", Owner: "alpha", Name: "a"},
		{Category: "Media", Owner: "beta", Name: "z"},
		{Category: "tools", Owner: "alpha", Name: "a"},
		{Category: "Tools", Owner: "alpha", Name: "b"},
	}

	sortRepos(repos, sortCategory)

	want := []string{
		"Media/beta/z",
		"Tools/alpha/b",
		"Tools/zeta/b",
		"tools/alpha/a",
		"/alpha/a",
	}
	for index, repo := range repos {
		got := repo.Category + "/" + repo.Owner + "/" + repo.Name
		if got != want[index] {
			t.Fatalf("repo %d = %q, want %q", index, got, want[index])
		}
	}
}

func TestSortReposByOwner(t *testing.T) {
	repos := []store.Repo{
		{Category: "Tools", Owner: "zeta", Name: "b"},
		{Category: "Media", Owner: "alpha", Name: "z"},
		{Category: "Tools", Owner: "alpha", Name: "a"},
	}
	sortRepos(repos, sortOwner)

	want := []string{"alpha/a", "alpha/z", "zeta/b"}
	for index, repo := range repos {
		got := repo.Owner + "/" + repo.Name
		if got != want[index] {
			t.Fatalf("repo %d = %q, want %q", index, got, want[index])
		}
	}
}

func TestSortReposByUpdated(t *testing.T) {
	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	middle := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	recent := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	repos := []store.Repo{
		{Owner: "old", Name: "repo", LastUpdatedAt: old},
		{Owner: "never", Name: "repo"},
		{Owner: "recent", Name: "repo", LastUpdatedAt: recent},
		{Owner: "middle", Name: "repo", LastUpdatedAt: middle},
	}
	sortRepos(repos, sortUpdated)

	want := []string{"recent", "middle", "old", "never"}
	for index, repo := range repos {
		if repo.Owner != want[index] {
			t.Fatalf("repo %d = %q, want %q", index, repo.Owner, want[index])
		}
	}
}

func TestSortReposByCommit(t *testing.T) {
	old := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	middle := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	recent := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	repos := []store.Repo{
		{Owner: "old", Name: "repo", LastCommitAt: old},
		{Owner: "never", Name: "repo"},
		{Owner: "recent", Name: "repo", LastCommitAt: recent},
		{Owner: "middle", Name: "repo", LastCommitAt: middle},
	}
	sortRepos(repos, sortCommit)

	want := []string{"recent", "middle", "old", "never"}
	for index, repo := range repos {
		if repo.Owner != want[index] {
			t.Fatalf("repo %d = %q, want %q", index, repo.Owner, want[index])
		}
	}
}

func TestSortReposByStatusPutsProblemsFirst(t *testing.T) {
	repos := []store.Repo{
		{Owner: "ok", Name: "repo", Status: "ok"},
		{Owner: "error", Name: "repo", Status: "error"},
		{Owner: "dirty", Name: "repo", Status: "dirty"},
		{Paused: true, Owner: "paused", Name: "repo", Status: "queued"},
	}
	sortRepos(repos, sortStatus)

	want := []string{"error", "dirty", "ok", "paused"}
	for index, repo := range repos {
		if repo.Owner != want[index] {
			t.Fatalf("repo %d = %q, want %q", index, repo.Owner, want[index])
		}
	}
}

func TestCategoryNames(t *testing.T) {
	repos := []store.Repo{
		{Category: "Tools"},
		{Category: "Media"},
		{Category: "Tools"},
		{Category: ""},
	}

	got := categoryNames(repos)
	if len(got) != 2 || got[0] != "Media" || got[1] != "Tools" {
		t.Fatalf("categoryNames = %v, want [Media Tools]", got)
	}
}

func TestCanonicalCategory(t *testing.T) {
	categories := []string{"Tools", "Home Lab"}

	if got := canonicalCategory("tools", categories); got != "Tools" {
		t.Fatalf("canonicalCategory(tools) = %q, want Tools", got)
	}
	if got := canonicalCategory("home lab", categories); got != "Home Lab" {
		t.Fatalf("canonicalCategory(home lab) = %q, want Home Lab", got)
	}
	if got := canonicalCategory("New", categories); got != "New" {
		t.Fatalf("canonicalCategory(New) = %q, want New", got)
	}
}
