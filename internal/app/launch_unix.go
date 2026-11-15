//go:build !windows

package app

import (
	"os"
	"os/exec"
)

// OpenWindow opens the UI as an app-style window if a Chromium-based
// browser is installed, otherwise in the default browser.
func OpenWindow(url string) error {
	for _, b := range []string{"google-chrome", "chromium", "chromium-browser", "microsoft-edge", "brave-browser"} {
		if p, err := exec.LookPath(b); err == nil {
			return exec.Command(p, "--app="+url, "--window-size=460,680").Start()
		}
	}
	return exec.Command("xdg-open", url).Start()
}

// IsElevated reports whether the process may create network adapters. On
// Linux that is root or CAP_NET_ADMIN; we can only cheaply check for root,
// so callers treat false as "maybe".
func IsElevated() bool { return os.Geteuid() == 0 }

// RelaunchElevated is not used outside Windows.
func RelaunchElevated(string) error { return nil }
