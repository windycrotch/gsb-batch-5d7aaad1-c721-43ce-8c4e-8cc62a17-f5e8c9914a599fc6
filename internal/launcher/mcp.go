package launcher

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// MCPTokenFile is the file in the node directory that holds the token of the
// MCP endpoint (/mcp). Unlike the launcher's token it lasts: an agent is set
// up once with it. It opens /mcp and nothing else, so it cannot show the
// network secret; a client that holds it can do what the MCP tools do.
const MCPTokenFile = "mcp.token"

// MCPToken reads the MCP token of the node in dir, making one if there is
// none. The file is for this user only.
func MCPToken(dir string) (string, error) {
	path := filepath.Join(dir, MCPTokenFile)
	if raw, err := os.ReadFile(path); err == nil {
		if tok := strings.TrimSpace(string(raw)); tok != "" {
			return tok, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(raw[:])
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(tok+"\n"), 0o600); err != nil {
		return "", err
	}
	return tok, os.Rename(tmp, path)
}

// MCPURL is the address of the MCP endpoint of the launcher of dir: where it
// listens now, or where it will try to listen.
func MCPURL(dir string) string {
	addr := "127.0.0.1:" + strconv.Itoa(DefaultPort)
	if info, err := readInfo(filepath.Join(dir, FileName)); err == nil && info.Addr != "" {
		addr = info.Addr
	}
	return "http://" + addr + "/mcp"
}

// mcpGuard lets a request through to the MCP handler when it carries the MCP
// token and, if it names an Origin, one of this server's own (a page in the
// browser must not be able to call it).
func (s *Server) mcpGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" {
			host, ok := strings.CutPrefix(strings.ToLower(origin), "http://")
			if !ok || !s.hosts[host] {
				writeError(w, http.StatusForbidden, "unexpected Origin header")
				return
			}
		}
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(s.mcpToken)) != 1 {
			writeError(w, http.StatusUnauthorized, "missing or wrong token")
			return
		}
		next.ServeHTTP(w, r)
	})
}
