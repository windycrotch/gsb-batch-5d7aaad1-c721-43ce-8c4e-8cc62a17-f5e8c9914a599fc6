package hostnet

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/bigbadbyte/runbox/internal/netfw"
)

func hostDNSFixtures(t *testing.T, resolved, resolv, daemon string) {
	t.Helper()
	d := t.TempDir()
	var paths [3]string
	for i, content := range []string{resolved, resolv, daemon} {
		paths[i] = filepath.Join(d, "f"+strconv.Itoa(i))
		if content != "" {
			if err := os.WriteFile(paths[i], []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Cleanup(SetDNSFilesForTest(paths[0], paths[1], paths[2]))
}

func TestGatherHostDNS(t *testing.T) {
	hostDNSFixtures(t, "nameserver 10.0.0.53\n", "nameserver 127.0.0.53\n", `{"dns":["1.1.1.1","9.9.9.9"]}`)
	var in netfw.Inputs
	GatherDNS(&in)
	if in.ResolvedConf != "nameserver 10.0.0.53\n" || in.ResolvConf != "nameserver 127.0.0.53\n" ||
		!reflect.DeepEqual(in.DockerDaemonDNS, []string{"1.1.1.1", "9.9.9.9"}) {
		t.Fatalf("%+v", in)
	}
}

func TestGatherHostDNSMissingAndBadFiles(t *testing.T) {
	hostDNSFixtures(t, "", "", "{not json")
	in := netfw.Inputs{DockerDaemonDNS: []string{"keep"}}
	GatherDNS(&in)
	if in.ResolvedConf != "" || in.ResolvConf != "" || !reflect.DeepEqual(in.DockerDaemonDNS, []string{"keep"}) {
		t.Fatalf("%+v", in)
	}
}

// rfc GHA-018: same rule as the firewall (resolved uplinks, no stub, IPv4).
func TestHostDNS(t *testing.T) {
	hostDNSFixtures(t, "nameserver 192.0.2.10\nnameserver 2001:db8::1:53\n", "nameserver 127.0.0.53\n", "")
	if got := HostDNS(); len(got) != 1 || got[0].String() != "192.0.2.10" {
		t.Fatalf("host dns %v", got)
	}
}

func TestRoutesFormat(t *testing.T) {
	for _, p := range Routes() {
		if !strings.Contains(p, "/") || strings.Count(p, ".") != 3 {
			t.Errorf("route %q", p)
		}
	}
}

func TestIPv4AddrsHasLoopback(t *testing.T) {
	got := IPv4Addrs()
	for _, a := range got {
		if strings.Contains(a, ":") {
			t.Fatalf("IPv6 address listed: %v", got)
		}
	}
	if !slices.Contains(got, "127.0.0.1") {
		t.Skipf("no IPv4 loopback in this environment: %v", got)
	}
}
