package client

import (
	"net"
	"net/netip"
)

// vipNet is the virtual network; its addresses are never LAN candidates.
var vipNet = netip.MustParsePrefix("10.66.0.0/16")

// discoverLocalEndpoints lists this machine's private IPv4 addresses, so two
// members behind the same router can talk over the LAN.
func discoverLocalEndpoints(port int) []string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []string
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(ipn.IP)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		if !ip.Is4() || !ip.IsPrivate() || vipNet.Contains(ip) {
			continue
		}
		out = append(out, netip.AddrPortFrom(ip, uint16(port)).String())
		if len(out) == 4 {
			break
		}
	}
	return out
}
