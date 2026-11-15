package client

import (
	"fmt"
	"log/slog"
	"net/netip"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
)

// InterfaceName is the name of the tunnel adapter.
const InterfaceName = "LanLink"

// makeSystemTUN creates a Wintun adapter (wintun.dll must sit next to the
// executable) and assigns the virtual IP. Needs Administrator rights.
func makeSystemTUN(addr netip.Prefix, mtu int) (tun.Device, error) {
	dev, err := tun.CreateTUN(InterfaceName, mtu)
	if err != nil {
		return nil, fmt.Errorf("%w (is wintun.dll next to lanlink.exe, and is it running as Administrator?)", err)
	}
	nt, ok := dev.(*tun.NativeTun)
	if !ok {
		dev.Close()
		return nil, fmt.Errorf("unexpected TUN type %T", dev)
	}
	luid := winipcfg.LUID(nt.LUID())
	if err := luid.SetIPAddressesForFamily(windows.AF_INET, []netip.Prefix{addr}); err != nil {
		dev.Close()
		return nil, fmt.Errorf("assign %s: %w", addr, err)
	}
	go allowInbound()
	return dev, nil
}

// allowInbound marks the LanLink adapter as a Private network and allows
// inbound traffic on it, so friends can reach games hosted on this PC. It
// only affects the LanLink adapter, never the real network connection.
func allowInbound() {
	script := `$a='` + InterfaceName + `';` +
		`Start-Sleep -Seconds 3;` +
		`Set-NetConnectionProfile -InterfaceAlias $a -NetworkCategory Private -ErrorAction SilentlyContinue;` +
		`if (-not (Get-NetFirewallRule -DisplayName 'LanLink virtual network' -ErrorAction SilentlyContinue)) {` +
		`New-NetFirewallRule -DisplayName 'LanLink virtual network' -Direction Inbound -InterfaceAlias $a -Action Allow -Profile Any | Out-Null }`
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if out, err := cmd.CombinedOutput(); err != nil {
		slog.Warn("could not configure Windows Firewall for the LanLink adapter", "err", err, "output", string(out))
	}
}
