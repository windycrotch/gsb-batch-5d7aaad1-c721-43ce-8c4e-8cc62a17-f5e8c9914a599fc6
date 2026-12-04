// Package hostnet reads the host's network setup (routes, interface addresses,
// resolver configs) for the firewall and the DNS forwarder. Runtime-neutral:
// every runtime backend's runners use the same host.
package hostnet

import (
	"encoding/json"
	"net"
	"net/netip"
	"os"

	"github.com/bigbadbyte/runbox/internal/netfw"
)

// Host files read by GatherDNS (variables so tests can point them at
// fixtures).
var (
	resolvedConfPath = "/run/systemd/resolve/resolv.conf"
	resolvConfPath   = "/etc/resolv.conf"
	daemonJSONPath   = "/etc/docker/daemon.json"
)

// GatherDNS reads the host's resolver configs and Docker daemon DNS
// servers; unreadable files are skipped.
func GatherDNS(in *netfw.Inputs) {
	if b, err := os.ReadFile(resolvedConfPath); err == nil {
		in.ResolvedConf = string(b)
	}
	if b, err := os.ReadFile(resolvConfPath); err == nil {
		in.ResolvConf = string(b)
	}
	if b, err := os.ReadFile(daemonJSONPath); err == nil {
		var dj struct {
			DNS []string `json:"dns"`
		}
		if json.Unmarshal(b, &dj) == nil {
			in.DockerDaemonDNS = dj.DNS
		}
	}
}

// HostDNS returns the host's upstream DNS servers by the firewall's rule
// (netfw.HostDNS): what runners may reach on port 53, the DNS forwarder's
// "host" upstream and the runners' fallback (rfc GHA-018).
func HostDNS() []netip.Addr {
	var in netfw.Inputs
	GatherDNS(&in)
	return netfw.HostDNS(in.ResolvedConf, in.ResolvConf, in.DockerDaemonDNS)
}

// IPv4Addrs lists the host's IPv4 interface addresses (nil on error).
func IPv4Addrs() []string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []string
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil {
			out = append(out, ipn.IP.String())
		}
	}
	return out
}

// SetDNSFilesForTest points GatherDNS at other files and returns a restore
// function (tests in other packages).
func SetDNSFilesForTest(resolved, resolv, daemonJSON string) (restore func()) {
	old := [3]string{resolvedConfPath, resolvConfPath, daemonJSONPath}
	resolvedConfPath, resolvConfPath, daemonJSONPath = resolved, resolv, daemonJSON
	return func() { resolvedConfPath, resolvConfPath, daemonJSONPath = old[0], old[1], old[2] }
}
