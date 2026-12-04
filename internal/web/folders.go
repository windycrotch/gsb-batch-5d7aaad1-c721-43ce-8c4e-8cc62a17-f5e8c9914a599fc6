package web

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// handleFolderSuggestions lists subdirectories under one configured mount. It
// is used by the custom-directory picker; it never exposes a path outside the
// root the operator mounted.
func (s *Server) handleFolderSuggestions(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.sessionFromRequest(r); !ok {
		http.Error(w, "not logged in", http.StatusUnauthorized)
		return
	}

	root, ok := findRoot(s.cfg.Roots, r.URL.Query().Get("root"))
	if !ok {
		http.Error(w, "unknown storage root", http.StatusBadRequest)
		return
	}

	folders, err := listSubfolders(root.Path, 3, 200)
	if err != nil {
		s.logger.Warn("list folders", "root", root.Path, "error", err)
		http.Error(w, "could not list folders", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(struct {
		Folders []string `json:"folders"`
	}{Folders: folders})
}

func listSubfolders(root string, maxDepth, limit int) ([]string, error) {
	root = filepath.Clean(root)
	var folders []string

	var walk func(directory, relative string, depth int) error
	walk = func(directory, relative string, depth int) error {
		entries, err := os.ReadDir(directory)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if len(folders) >= limit {
				return nil
			}
			if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			name := entry.Name()
			if strings.HasPrefix(name, ".") {
				continue
			}

			nextRelative := name
			if relative != "" {
				nextRelative = relative + "/" + name
			}
			folders = append(folders, nextRelative)

			if depth < maxDepth {
				if err := walk(filepath.Join(directory, name), nextRelative, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}

	if err := walk(root, "", 1); err != nil {
		return nil, err
	}
	sort.Strings(folders)
	return folders, nil
}
