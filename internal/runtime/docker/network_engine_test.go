package docker

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/network"

	"github.com/bigbadbyte/runbox/internal/hostnet"
	"github.com/bigbadbyte/runbox/internal/netfw"
)

// hostDNSFixtures points hostnet.GatherDNS at temp files (missing unless written).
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
	t.Cleanup(hostnet.SetDNSFilesForTest(paths[0], paths[1], paths[2]))
}

func TestGatherNetworkExisting(t *testing.T) {
	hostDNSFixtures(t, "", "nameserver 1.2.3.4\n", "")
	e, d := newFakeEngine(t)
	e.onJSON("GET /networks/gha", network.Inspect{ID: "0123456789abcdef", Driver: "bridge",
		IPAM: network.IPAM{Config: []network.IPAMConfig{{Subnet: "10.213.5.0/24", Gateway: "10.213.5.1"}}}})
	e.onJSON("GET /networks", []network.Summary{
		{Name: "bridge", IPAM: network.IPAM{Config: []network.IPAMConfig{{Subnet: "172.17.0.0/16"}}}},
		{Name: "gha", IPAM: network.IPAM{Config: []network.IPAMConfig{{Subnet: "10.213.5.0/24"}, {Subnet: "fd00::/64"}}}},
		{Name: "none"},
	})
	in, err := d.GatherNetwork(context.Background(), "gha")
	if err != nil {
		t.Fatal(err)
	}
	if in.Network != "gha" || !in.NetworkExists || in.NetworkSubnet != "10.213.5.0/24" || in.NetworkGateway != "10.213.5.1" ||
		in.NetworkBridge != "br-0123456789ab" || in.ResolvConf != "nameserver 1.2.3.4\n" {
		t.Fatalf("%+v", in)
	}
	if len(in.UsedPrefixes) < 3 || !reflect.DeepEqual(in.UsedPrefixes[:3], []string{"172.17.0.0/16", "10.213.5.0/24", "fd00::/64"}) {
		t.Fatalf("docker subnets must come first: %v", in.UsedPrefixes)
	}
	for _, p := range in.UsedPrefixes[3:] { // host routes
		if _, err := netip.ParsePrefix(p); err != nil {
			t.Errorf("bad route prefix %q", p)
		}
	}
	for _, a := range in.HostAddrs {
		if ip := net.ParseIP(a); ip == nil || ip.To4() == nil {
			t.Errorf("non-IPv4 host addr %q", a)
		}
	}
}

func TestGatherNetworkMissingNetwork(t *testing.T) {
	hostDNSFixtures(t, "", "", "")
	e, d := newFakeEngine(t)
	e.onErr("GET /networks/gha", http.StatusNotFound)
	e.onJSON("GET /networks", []network.Summary{})
	in, err := d.GatherNetwork(context.Background(), "gha")
	if err != nil {
		t.Fatal(err)
	}
	if in.NetworkExists || in.NetworkSubnet != "" || in.Network != "gha" {
		t.Fatalf("%+v", in)
	}
}

func TestGatherNetworkErrors(t *testing.T) {
	hostDNSFixtures(t, "", "", "")
	e, d := newFakeEngine(t)
	e.onErr("GET /networks/gha", http.StatusInternalServerError)
	if _, err := d.GatherNetwork(context.Background(), "gha"); err == nil || !strings.Contains(err.Error(), "inspect network gha") {
		t.Fatalf("err = %v", err)
	}
	if e.called("GET /networks") {
		t.Fatal("listed networks after inspect failure")
	}
	e.onErr("GET /networks/gha", http.StatusNotFound)
	e.onErr("GET /networks", http.StatusInternalServerError)
	if _, err := d.GatherNetwork(context.Background(), "gha"); err == nil || !strings.Contains(err.Error(), "list docker networks") {
		t.Fatalf("err = %v", err)
	}
}

func TestApplyNetworkInspect(t *testing.T) {
	cases := []struct {
		name string
		n    network.Inspect
		want netfw.Inputs
	}{
		{"bridge with explicit name, v6 first", network.Inspect{ID: "0123456789abcdef", Driver: "bridge", EnableIPv6: true,
			Options: map[string]string{"com.docker.network.bridge.name": "br-gha"},
			IPAM:    network.IPAM{Config: []network.IPAMConfig{{Subnet: "fd00::/64", Gateway: "fd00::1"}, {Subnet: "10.1.0.0/24", Gateway: "10.1.0.1"}, {Subnet: "10.2.0.0/24"}}}},
			netfw.Inputs{NetworkExists: true, NetworkSubnet: "10.1.0.0/24", NetworkGateway: "10.1.0.1", NetworkBridge: "br-gha", NetworkIPv6: true}},
		{"bridge default name", network.Inspect{ID: "abcdefabcdef99", Driver: "bridge"},
			netfw.Inputs{NetworkExists: true, NetworkBridge: "br-abcdefabcdef"}},
		{"bridge short id", network.Inspect{ID: "abc", Driver: "bridge"}, netfw.Inputs{NetworkExists: true}},
		{"non-bridge has no bridge", network.Inspect{ID: "0123456789abcdef", Driver: "macvlan",
			Options: map[string]string{"com.docker.network.bridge.name": "x"},
			IPAM:    network.IPAM{Config: []network.IPAMConfig{{Subnet: "garbage"}}}},
			netfw.Inputs{NetworkExists: true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var in netfw.Inputs
			applyNetworkInspect(&in, c.n)
			if !reflect.DeepEqual(in, c.want) {
				t.Fatalf("got %+v\nwant %+v", in, c.want)
			}
		})
	}
}

func TestFirstIP(t *testing.T) {
	for in, want := range map[string]string{"10.0.0.0/8": "10.0.0.0", "10.1.2.3/24": "10.1.2.3", "fd00::/64": "fd00::", "10.0.0.1": "", "": ""} {
		if got := firstIP(in); got != want {
			t.Errorf("firstIP(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHostIPv4AddrsOnlyIPv4(t *testing.T) {
	addrs := hostnet.IPv4Addrs()
	for _, a := range addrs {
		if ip := net.ParseIP(a); ip == nil || ip.To4() == nil {
			t.Errorf("non-IPv4 %q", a)
		}
	}
	ifs, err := net.InterfaceAddrs()
	if err == nil && slices.ContainsFunc(ifs, func(a net.Addr) bool { return strings.HasPrefix(a.String(), "127.0.0.1/") }) &&
		!slices.Contains(addrs, "127.0.0.1") {
		t.Errorf("loopback missing from %v", addrs)
	}
}

func TestCreateNetwork(t *testing.T) {
	e, d := newFakeEngine(t)
	var req network.CreateRequest
	e.on("POST /networks/create", func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		writeJSON(w, http.StatusCreated, network.CreateResponse{ID: "n1"})
	})
	h := netfw.Host{Network: "gha", Subnet: netip.MustParsePrefix("10.213.7.0/24"), Gateway: netip.MustParseAddr("10.213.7.1"), Bridge: "br-gha"}
	if err := d.CreateNetwork(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if req.Name != "gha" || req.Driver != "bridge" || req.EnableIPv6 == nil || *req.EnableIPv6 ||
		req.IPAM == nil || len(req.IPAM.Config) != 1 || req.IPAM.Config[0].Subnet != "10.213.7.0/24" || req.IPAM.Config[0].Gateway != "10.213.7.1" {
		t.Fatalf("%+v", req)
	}
	wantOpts := map[string]string{"com.docker.network.bridge.name": "br-gha", "com.docker.network.bridge.enable_icc": "false", "com.docker.network.driver.mtu": "1500"}
	if !reflect.DeepEqual(req.Options, wantOpts) || req.Labels[LabelManaged] != "true" {
		t.Fatalf("options %v labels %v", req.Options, req.Labels)
	}
	e.onErr("POST /networks/create", http.StatusConflict)
	if err := d.CreateNetwork(context.Background(), h); err == nil {
		t.Fatal("create error swallowed")
	}
}
