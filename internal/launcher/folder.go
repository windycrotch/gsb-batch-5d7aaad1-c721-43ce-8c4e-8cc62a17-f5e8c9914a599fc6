package launcher

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// maxRecent is how many node folders the page offers again.
const maxRecent = 8

type dirBody struct {
	Dir string `json:"dir"`
}

// handleDir points the page at another node folder. The folder need not
// exist yet: Create or Join makes it. It cannot change while this launcher
// runs a node; a node that another process runs in the new folder shows as
// running elsewhere.
func (s *Server) handleDir(w http.ResponseWriter, r *http.Request) {
	var b dirBody
	if err := decode(r, &b); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	dir, err := cleanDir(b.Dir)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if st, err := os.Stat(dir); err == nil && !st.IsDir() {
		writeError(w, http.StatusBadRequest, dir+" is a file, not a folder")
		return
	}
	if s.agent.Running() {
		writeError(w, http.StatusConflict, "stop the agent before you choose another folder")
		return
	}
	s.mu.Lock()
	if s.cancel != nil || s.wCancel != nil {
		s.mu.Unlock()
		writeError(w, http.StatusConflict, "stop the node and its worker before you choose another folder")
		return
	}
	prev := s.dir
	s.dir, s.lastErr = dir, ""
	s.mu.Unlock()
	s.remember(prev, dir)
	writeJSON(w, http.StatusOK, s.state())
}

// cleanDir checks a folder typed on the page: an absolute path, or one that
// starts with ~/ for the home directory.
func cleanDir(raw string) (string, error) {
	dir := strings.TrimSpace(raw)
	if dir == "" {
		return "", errors.New("give a folder")
	}
	if dir == "~" || strings.HasPrefix(dir, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, strings.TrimPrefix(dir, "~"))
	}
	if !filepath.IsAbs(dir) {
		return "", errors.New("give the full path of the folder, for example ~/imece/work")
	}
	return filepath.Clean(dir), nil
}

type recentFile struct {
	Dirs []string `json:"dirs"`
}

// recent returns the folders chosen before, newest first. The folder the
// launcher started with is always among them.
func (s *Server) recent() []string {
	var rf recentFile
	if s.opt.RecentFile != "" {
		if raw, err := os.ReadFile(s.opt.RecentFile); err == nil {
			_ = json.Unmarshal(raw, &rf)
		}
	}
	return mergeDirs(append(rf.Dirs, filepath.Clean(s.opt.Dir))...)
}

// remember puts dir, then prev, at the front of the recent folders.
func (s *Server) remember(prev, dir string) {
	if s.opt.RecentFile == "" {
		return
	}
	dirs := mergeDirs(append([]string{dir, prev}, s.recent()...)...)
	raw, err := json.Marshal(recentFile{Dirs: dirs})
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(s.opt.RecentFile), 0o700); err != nil {
		return
	}
	tmp := s.opt.RecentFile + ".tmp"
	if os.WriteFile(tmp, raw, 0o600) == nil {
		_ = os.Rename(tmp, s.opt.RecentFile)
	}
}

// mergeDirs keeps the first of each folder, drops empty ones and keeps at
// most maxRecent.
func mergeDirs(dirs ...string) []string {
	var out []string
	seen := map[string]bool{}
	for _, d := range dirs {
		if d == "" || seen[d] || len(out) >= maxRecent {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	return out
}
