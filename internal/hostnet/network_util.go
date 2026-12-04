package hostnet

import (
	"encoding/hex"
	"net"
	"strconv"
)

// hexIP decodes a little-endian hex IPv4 from /proc/net/route.
func hexIP(s string) net.IP {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 4 {
		return nil
	}
	return net.IPv4(b[3], b[2], b[1], b[0]).To4()
}

func itoa(n int) string { return strconv.Itoa(n) }
