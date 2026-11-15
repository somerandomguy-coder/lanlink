#!/bin/sh
# Installs LanLink on Ubuntu:
#  - copies the binary to /usr/local/bin/lanlink
#  - grants it CAP_NET_ADMIN, so it can create its network adapter without
#    running the whole app (and your browser) as root
#  - adds a "LanLink" entry to your application menu
# Usage: sudo ./install.sh
set -eu

if [ "$(id -u)" -ne 0 ]; then
    echo "Please run with sudo: sudo $0" >&2
    exit 1
fi

here=$(cd "$(dirname "$0")" && pwd)
install -m 0755 "$here/lanlink" /usr/local/bin/lanlink
setcap cap_net_admin+ep /usr/local/bin/lanlink

user=${SUDO_USER:-}
if [ -n "$user" ]; then
    home=$(getent passwd "$user" | cut -d: -f6)
    apps="$home/.local/share/applications"
    install -d -o "$user" "$apps"
    cat > "$apps/lanlink.desktop" <<'EOF'
[Desktop Entry]
Type=Application
Name=LanLink
Comment=Peer-to-peer virtual LAN for gaming
Exec=/usr/local/bin/lanlink
Terminal=false
Categories=Network;Game;
EOF
    chown "$user" "$apps/lanlink.desktop"
fi

echo "Installed. Start LanLink from your app menu, or run: lanlink"
