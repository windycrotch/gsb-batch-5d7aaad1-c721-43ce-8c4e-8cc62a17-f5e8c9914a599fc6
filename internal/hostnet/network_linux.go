//go:build linux

package hostnet

import (
	"os"
	"strings"
)

// Routes returns IPv4 destination prefixes from /proc/net/route.
func Routes() []string {
	b, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return nil
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n")[1:] {
		f := strings.Fields(l)
		if len(f) < 8 {
			continue
		}
		dst, mask := hexIP(f[1]), hexIP(f[7])
		if dst == nil || mask == nil {
			continue
		}
		ones := 0
		for _, x := range mask {
			for ; x != 0; x <<= 1 {
				if x&0x80 != 0 {
					ones++
				}
			}
		}
		out = append(out, dst.String()+"/"+itoa(ones))
	}
	return out
}
