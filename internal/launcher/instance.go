package launcher

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// FileName is the file in the node directory that tells a second `imece app`
// where the first one listens, so opening the app again shows the same page
// instead of starting another launcher. It holds the token, so like
// local.json it is readable by this user only.
const FileName = "launcher.json"

// Info is the content of launcher.json.
type Info struct {
	Addr  string `json:"addr"`
	Token string `json:"token"`
}

// URL is the page address, with the token.
func (i Info) URL() string { return "http://" + i.Addr + "/?token=" + i.Token }

func (s *Server) info() Info { return Info{Addr: s.ln.Addr().String(), Token: s.token} }

func (s *Server) writeInfo() error {
	if err := os.MkdirAll(s.opt.Dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(s.info())
	if err != nil {
		return err
	}
	path := filepath.Join(s.opt.Dir, FileName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// removeInfo removes launcher.json if it is still this launcher's.
func (s *Server) removeInfo() {
	path := filepath.Join(s.opt.Dir, FileName)
	if cur, err := readInfo(path); err == nil && cur.Token == s.token {
		_ = os.Remove(path)
	}
}

func readInfo(path string) (Info, error) {
	var info Info
	raw, err := os.ReadFile(path)
	if err != nil {
		return info, err
	}
	return info, json.Unmarshal(raw, &info)
}

// Running returns the page address of a launcher that already serves dir and
// answers with the token it wrote. A launcher.json left by one that died does
// not answer, so it is ignored.
func Running(dir string) (string, bool) {
	info, err := readInfo(filepath.Join(dir, FileName))
	if err != nil || info.Addr == "" || info.Token == "" {
		return "", false
	}
	req, err := http.NewRequest(http.MethodGet, "http://"+info.Addr+Prefix+"/state", nil)
	if err != nil {
		return "", false
	}
	req.Header.Set("Authorization", "Bearer "+info.Token)
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
	if err != nil {
		return "", false
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	return info.URL(), true
}
