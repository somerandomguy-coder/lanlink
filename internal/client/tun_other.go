//go:build !linux && !windows

package client

import (
	"errors"
	"net/netip"

	"golang.zx2c4.com/wireguard/tun"
)

// InterfaceName is the name of the tunnel adapter.
const InterfaceName = "lanlink"

func makeSystemTUN(netip.Prefix, int) (tun.Device, error) {
	return nil, errors.New("this operating system is not supported yet")
}
