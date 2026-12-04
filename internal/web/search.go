package web

import (
	"strings"

	"github.com/desynkro/repoherder/internal/store"
)

// filterRepos matches a simple case-insensitive substring against the fields a
// person is likely to type: category, owner, repository name, URL and path.
func filterRepos(repos []store.Repo, query string) []store.Repo {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return repos
	}

	matches := make([]store.Repo, 0, len(repos))
	for _, repo := range repos {
		fields := []string{
			repo.Category,
			repo.Host,
			repo.Owner,
			repo.Name,
			repo.URL,
			repo.Path,
			repo.Branch,
			repo.Status,
		}
		for _, field := range fields {
			if strings.Contains(strings.ToLower(field), query) {
				matches = append(matches, repo)
				break
			}
		}
	}
	return matches
}
