package launcher

import (
	"encoding/json"
	"os"

	"imece/internal/localapi"
)

func writeLocal(path string) error {
	raw, _ := json.Marshal(localapi.Info{Addr: "127.0.0.1:1", Token: "t"})
	return os.WriteFile(path, raw, 0o600)
}

func removeLocal(path string) error { return os.Remove(path) }
