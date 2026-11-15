package client

import (
	"fmt"
	"net"
	"net/netip"

	"github.com/vishvananda/netlink"
	"golang.zx2c4.com/wireguard/tun"
)

// InterfaceName is the name of the tunnel adapter.
const InterfaceName = "lanlink0"

// makeSystemTUN creates /dev/net/tun interface lanlink0 and assigns the
// virtual IP over netlink. Needs root or CAP_NET_ADMIN (see
// scripts/install-linux.sh, which grants the capability to the binary).
func makeSystemTUN(addr netip.Prefix, mtu int) (tun.Device, error) {
	dev, err := tun.CreateTUN(InterfaceName, mtu)
	if err != nil {
		return nil, fmt.Errorf("%w (run with sudo, or grant cap_net_admin with scripts/install-linux.sh)", err)
	}
	name, err := dev.Name()
	if err != nil {
		dev.Close()
		return nil, err
	}
	link, err := netlink.LinkByName(name)
	if err != nil {
		dev.Close()
		return nil, err
	}
	nl := &netlink.Addr{IPNet: &net.IPNet{
		IP:   addr.Addr().AsSlice(),
		Mask: net.CIDRMask(addr.Bits(), addr.Addr().BitLen()),
	}}
	if err := netlink.AddrReplace(link, nl); err != nil {
		dev.Close()
		return nil, fmt.Errorf("assign %s: %w", addr, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		dev.Close()
		return nil, err
	}
	return dev, nil
}
