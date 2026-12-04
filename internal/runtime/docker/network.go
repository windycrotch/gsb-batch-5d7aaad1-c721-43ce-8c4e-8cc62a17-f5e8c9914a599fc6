package docker

import (
	"context"
	"fmt"
	"net"
	"net/netip"

	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/errdefs"

	"github.com/bigbadbyte/runbox/internal/hostnet"
	"github.com/bigbadbyte/runbox/internal/netfw"
)

// GatherNetwork collects the host facts netfw.Detect needs (rfc GHA-009).
func (d *Docker) GatherNetwork(ctx context.Context, name string) (netfw.Inputs, error) {
	in := netfw.Inputs{Network: name}
	n, err := d.c.NetworkInspect(ctx, name, networkInspectOptions())
	switch {
	case err == nil:
		applyNetworkInspect(&in, n)
	case errdefs.IsNotFound(err):
	default:
		return in, fmt.Errorf("inspect network %s: %w", name, err)
	}
	nets, err := d.c.NetworkList(ctx, network.ListOptions{})
	if err != nil {
		return in, fmt.Errorf("list docker networks: %w", err)
	}
	for _, nw := range nets {
		for _, c := range nw.IPAM.Config {
			in.UsedPrefixes = append(in.UsedPrefixes, c.Subnet)
		}
	}
	in.UsedPrefixes = append(in.UsedPrefixes, hostnet.Routes()...)
	hostnet.GatherDNS(&in)
	in.HostAddrs = append(in.HostAddrs, hostnet.IPv4Addrs()...)
	return in, nil
}

// applyNetworkInspect records an existing runner network: its first IPv4
// subnet/gateway, bridge name (bridge driver only) and IPv6 setting.
func applyNetworkInspect(in *netfw.Inputs, n network.Inspect) {
	in.NetworkExists = true
	for _, c := range n.IPAM.Config {
		if ip := net.ParseIP(firstIP(c.Subnet)); ip != nil && ip.To4() != nil {
			in.NetworkSubnet, in.NetworkGateway = c.Subnet, c.Gateway
			break
		}
	}
	if n.Driver == "bridge" {
		in.NetworkBridge = n.Options["com.docker.network.bridge.name"]
		if in.NetworkBridge == "" && len(n.ID) >= 12 {
			in.NetworkBridge = "br-" + n.ID[:12] // docker's default bridge name
		}
	}
	in.NetworkIPv6 = n.EnableIPv6
}

// NetworkConfig returns the runner network's gateway and prefix length
// (rfc GHA-026 §5: a userns host runner configures its own interface).
func (d *Docker) NetworkConfig(ctx context.Context, name string) (gateway netip.Addr, prefixLen int, err error) {
	n, err := d.c.NetworkInspect(ctx, name, networkInspectOptions())
	if err != nil {
		return gateway, 0, fmt.Errorf("inspect network %s: %w", name, err)
	}
	for _, c := range n.IPAM.Config {
		ip, ipnet, err := net.ParseCIDR(c.Subnet)
		if err == nil && ip.To4() != nil {
			gw, err := netip.ParseAddr(c.Gateway)
			if err != nil {
				return gateway, 0, fmt.Errorf("network %s gateway %q: %w", name, c.Gateway, err)
			}
			ones, _ := ipnet.Mask.Size()
			return gw, ones, nil
		}
	}
	return gateway, 0, fmt.Errorf("network %s has no IPv4 subnet", name)
}

func firstIP(cidr string) string {
	ip, _, err := net.ParseCIDR(cidr)
	if err != nil {
		return ""
	}
	return ip.String()
}

// CreateNetwork creates the runner bridge network (no inter-container
// traffic, labelled managed).
func (d *Docker) CreateNetwork(ctx context.Context, h netfw.Host) error {
	f := false
	_, err := d.c.NetworkCreate(ctx, h.Network, network.CreateOptions{
		Driver:     "bridge",
		EnableIPv6: &f,
		IPAM:       &network.IPAM{Config: []network.IPAMConfig{{Subnet: h.Subnet.String(), Gateway: h.Gateway.String()}}},
		Options: map[string]string{
			"com.docker.network.bridge.name":       h.Bridge,
			"com.docker.network.bridge.enable_icc": "false",
			"com.docker.network.driver.mtu":        "1500",
		},
		Labels: map[string]string{LabelManaged: "true"},
	})
	return err
}
