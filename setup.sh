#!/usr/bin/env bash
# One-step LanLink setup for Ubuntu (and other Debian-based distros).
# Run as your normal user:   ./setup.sh
# It asks for your password (sudo) only to install system packages and the app.
#  1. Installs missing system tools (curl, tar, setcap) with apt.
#  2. Makes sure Go is available; if not, downloads a private copy from go.dev
#     into ~/.local/share/lanlink/go (checksum-verified, PATH untouched).
#  3. Builds LanLink and installs it to /usr/local/bin with the
#     cap_net_admin capability, plus an app-menu entry.
set -euo pipefail
cd "$(dirname "$0")"
root=$(pwd)
tools="$HOME/.local/share/lanlink"

step() { printf '\n\033[1;36m==> %s\033[0m\n' "$*"; }
fail() { printf '\n\033[1;31mSetup failed: %s\033[0m\n' "$*" >&2; exit 1; }
have() { command -v "$1" >/dev/null 2>&1; }

# --- 1. This machine ----------------------------------------------------------
step "Checking this computer"
[ "$(uname -s)" = Linux ] || fail "this script is for Linux; on Windows double-click setup.cmd"
[ "$(id -u)" -ne 0 ] || fail "run it as your normal user (./setup.sh), not with sudo; it asks for your password when needed"
case "$(uname -m)" in
    x86_64)        arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) fail "unsupported CPU $(uname -m)" ;;
esac
echo "$(. /etc/os-release 2>/dev/null && echo "$PRETTY_NAME" || uname -sr), $arch"

missing=()
have curl || missing+=(curl)
have tar || missing+=(tar)
have sha256sum || missing+=(coreutils)
have setcap || [ -x /usr/sbin/setcap ] || [ -x /sbin/setcap ] || missing+=(libcap2-bin)
if [ ${#missing[@]} -gt 0 ]; then
    step "Installing system tools: ${missing[*]}"
    have apt-get || fail "please install these with your package manager, then run setup again: ${missing[*]}"
    sudo apt-get update
    sudo apt-get install -y "${missing[@]}"
fi

# --- 2. Go --------------------------------------------------------------------
need=$(awk '/^go /{print $2; exit}' go.mod)
version_of() { "$1" version 2>/dev/null | sed -nE 's/.*go([0-9]+\.[0-9]+(\.[0-9]+)?).*/\1/p'; }
new_enough() { [ "$(printf '%s\n%s\n' "$need" "$1" | sort -V | head -n1)" = "$need" ]; }

step "Looking for Go $need or newer"
go=""
for c in "$(command -v go || true)" /usr/local/go/bin/go "$tools/go/bin/go"; do
    [ -n "$c" ] && [ -x "$c" ] || continue
    v=$(version_of "$c")
    [ -n "$v" ] || continue
    if new_enough "$v"; then go=$c; echo "Using Go $v at $c"; break; fi
    echo "Found Go $v at $c (too old)"
done

if [ -z "$go" ]; then
    echo "Go not found; downloading a private copy (about 70 MB)..."
    latest=$(curl -fsSL 'https://go.dev/VERSION?m=text' | head -n1)
    case "$latest" in go1.*) ;; *) fail "could not find the latest Go version" ;; esac
    file="$latest.linux-$arch.tar.gz"
    tmp=$(mktemp -d)
    trap 'rm -rf "$tmp"' EXIT
    curl -fL --progress-bar -o "$tmp/$file" "https://dl.google.com/go/$file"
    sum=$(curl -fsSL "https://dl.google.com/go/$file.sha256")
    echo "$sum  $tmp/$file" | sha256sum -c --quiet - || fail "checksum mismatch for $file"
    echo "Checksum OK, unpacking..."
    mkdir -p "$tools"
    rm -rf "$tools/go"
    tar -C "$tools" -xzf "$tmp/$file"
    go="$tools/go/bin/go"
    echo "Installed $latest in $tools/go"
fi

# --- 3. Build -----------------------------------------------------------------
step "Building LanLink (the first build downloads a few libraries)"
version=dev
if have git && v=$(git describe --tags --always --dirty 2>/dev/null); then version=$v; fi
mkdir -p dist/linux
CGO_ENABLED=0 GOOS=linux GOARCH=$arch GOTOOLCHAIN=local \
    "$go" build -trimpath -ldflags "-s -w -X main.version=$version" -o dist/linux/lanlink ./cmd/lanlink \
    || fail "build failed (see the messages above)"
cp scripts/install-linux.sh dist/linux/install.sh
chmod +x dist/linux/install.sh
echo "Built LanLink $version"

# --- 4. Install ---------------------------------------------------------------
step "Installing (asks for your password)"
if pgrep -x lanlink >/dev/null 2>&1; then
    echo "LanLink is running; stopping it so it can be replaced."
    pkill -x lanlink || true
    sleep 1
fi
sudo "$root/dist/linux/install.sh"

if have ufw && sudo ufw status 2>/dev/null | grep -q '^Status: active'; then
    echo "Your firewall (ufw) is on; allowing traffic from LanLink's network."
    sudo ufw allow in on lanlink0 comment 'LanLink virtual network' >/dev/null
fi

step "Done"
echo "Start LanLink from your app menu, or run: lanlink"
if [ -n "${DISPLAY:-}${WAYLAND_DISPLAY:-}" ]; then
    nohup /usr/local/bin/lanlink >/dev/null 2>&1 &
    echo "Starting LanLink..."
fi
