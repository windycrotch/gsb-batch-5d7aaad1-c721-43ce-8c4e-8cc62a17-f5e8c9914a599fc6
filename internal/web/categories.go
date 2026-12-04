package web

import (
	"sort"
	"strings"
	"time"

	"github.com/desynkro/repoherder/internal/store"
)

const (
	sortCategory = "category"
	sortOwner    = "owner"
	sortName     = "name"
	sortChecked  = "checked"
	sortUpdated  = "updated"
	sortCommit   = "commit"
	sortStatus   = "status"
)

func validSortMode(value string) bool {
	switch value {
	case sortCategory, sortOwner, sortName, sortChecked, sortUpdated, sortCommit, sortStatus:
		return true
	default:
		return false
	}
}

// sortRepos keeps the dashboard in a useful order. The default is the folder
// order: category, owner, repository. Uncategorised repositories come last.
func sortRepos(repos []store.Repo, mode string) {
	switch mode {
	case sortOwner:
		sort.SliceStable(repos, func(i, j int) bool {
			return compareOwner(repos[i], repos[j]) < 0
		})
	case sortName:
		sort.SliceStable(repos, func(i, j int) bool {
			return compareName(repos[i], repos[j]) < 0
		})
	case sortChecked:
		sort.SliceStable(repos, func(i, j int) bool {
			if comparison := compareTimeDesc(repos[i].LastCheckedAt, repos[j].LastCheckedAt); comparison != 0 {
				return comparison < 0
			}
			return compareCategory(repos[i], repos[j]) < 0
		})
	case sortUpdated:
		sort.SliceStable(repos, func(i, j int) bool {
			if comparison := compareTimeDesc(repos[i].LastUpdatedAt, repos[j].LastUpdatedAt); comparison != 0 {
				return comparison < 0
			}
			return compareCategory(repos[i], repos[j]) < 0
		})
	case sortCommit:
		sort.SliceStable(repos, func(i, j int) bool {
			if comparison := compareTimeDesc(repos[i].LastCommitAt, repos[j].LastCommitAt); comparison != 0 {
				return comparison < 0
			}
			return compareCategory(repos[i], repos[j]) < 0
		})
	case sortStatus:
		sort.SliceStable(repos, func(i, j int) bool {
			left := statusOrder(repos[i])
			right := statusOrder(repos[j])
			if left != right {
				return left < right
			}
			return compareCategory(repos[i], repos[j]) < 0
		})
	default:
		sort.SliceStable(repos, func(i, j int) bool {
			return compareCategory(repos[i], repos[j]) < 0
		})
	}
}

func compareCategory(left, right store.Repo) int {
	leftCategory := strings.ToLower(left.Category)
	rightCategory := strings.ToLower(right.Category)
	if leftCategory == "" && rightCategory != "" {
		return 1
	}
	if leftCategory != "" && rightCategory == "" {
		return -1
	}
	if comparison := compareText(left.Category, right.Category); comparison != 0 {
		return comparison
	}
	return compareOwner(left, right)
}

func compareOwner(left, right store.Repo) int {
	if comparison := compareText(left.Owner, right.Owner); comparison != 0 {
		return comparison
	}
	if comparison := compareText(left.Name, right.Name); comparison != 0 {
		return comparison
	}
	return compareText(left.Category, right.Category)
}

func compareName(left, right store.Repo) int {
	if comparison := compareText(left.Name, right.Name); comparison != 0 {
		return comparison
	}
	if comparison := compareText(left.Owner, right.Owner); comparison != 0 {
		return comparison
	}
	return compareText(left.Category, right.Category)
}

func compareText(left, right string) int {
	leftLower := strings.ToLower(left)
	rightLower := strings.ToLower(right)
	if leftLower < rightLower {
		return -1
	}
	if leftLower > rightLower {
		return 1
	}
	if left < right {
		return -1
	}
	if left > right {
		return 1
	}
	return 0
}

func compareTimeDesc(left, right time.Time) int {
	switch {
	case left.IsZero() && right.IsZero():
		return 0
	case left.IsZero():
		return 1
	case right.IsZero():
		return -1
	case left.After(right):
		return -1
	case left.Before(right):
		return 1
	default:
		return 0
	}
}

func statusOrder(repo store.Repo) int {
	if repo.Paused {
		return 9
	}
	switch repo.Status {
	case "diverged":
		return 0
	case "error":
		return 1
	case "unreachable":
		return 2
	case "dirty":
		return 3
	case "queued":
		return 4
	case "cloning":
		return 5
	case "checking":
		return 6
	case "updated":
		return 7
	case "ok":
		return 8
	default:
		return 10
	}
}

// categoryNames returns the unique, sorted categories currently in use.
func categoryNames(repos []store.Repo) []string {
	seen := make(map[string]string)
	for _, repo := range repos {
		category := strings.TrimSpace(repo.Category)
		if category == "" {
			continue
		}
		key := strings.ToLower(category)
		if _, ok := seen[key]; !ok {
			seen[key] = category
		}
	}

	names := make([]string, 0, len(seen))
	for _, category := range seen {
		names = append(names, category)
	}
	sort.Slice(names, func(i, j int) bool {
		return compareText(names[i], names[j]) < 0
	})
	return names
}

// canonicalCategory reuses the existing spelling when the user types a
// category that only differs by case.
func canonicalCategory(input string, categories []string) string {
	input = strings.TrimSpace(input)
	if input == "" {
		return ""
	}
	for _, category := range categories {
		if strings.EqualFold(category, input) {
			return category
		}
	}
	return input
}
