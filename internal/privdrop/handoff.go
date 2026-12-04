package privdrop

import (
	"encoding/base64"
	"github.com/bigbadbyte/runbox/internal/brand"
	"os"
	"strings"
)

// Root-only files (config, App key) stay unreadable for the dropped user.
// The root parent reads them and hands their contents to the child in
// environment variables that the child removes from its own environment as
// soon as it has read them (and that are never passed on to runners).
//
// One variable per file: RUNBOX_FILE_<n>=<path>|<base64 content>
// (env values can't hold NUL; paths with "|" are not supported).

const envFilePrefix = brand.EnvPrefix + "FILE_"

// HandoffEnv returns env entries carrying the given files' contents.
func HandoffEnv(paths []string) ([]string, error) {
	var out []string
	for i, p := range paths {
		if p == "" {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		out = append(out, envFilePrefix+itoa(i)+"="+p+"|"+base64.StdEncoding.EncodeToString(b))
	}
	return out, nil
}

// TakeHandoff reads and unsets the handed-over files: path -> content.
func TakeHandoff() map[string][]byte {
	out := map[string][]byte{}
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !strings.HasPrefix(k, envFilePrefix) {
			continue
		}
		_ = os.Unsetenv(k)
		i := strings.LastIndex(v, "|")
		if i < 0 {
			continue
		}
		p, enc := v[:i], v[i+1:]
		if b, err := base64.StdEncoding.DecodeString(enc); err == nil {
			out[p] = b
		}
	}
	return out
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for ; i > 0; i /= 10 {
		b = append([]byte{byte('0' + i%10)}, b...)
	}
	return string(b)
}
