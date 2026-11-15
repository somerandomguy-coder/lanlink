# LanLink

A self-hosted, peer-to-peer virtual LAN for playing games with friends, on
Windows and Ubuntu. One friend's PC hosts a tiny matchmaker; everyone else
connects **directly** to each other over WireGuard for the lowest possible
ping. When two routers refuse a direct connection, traffic goes through the
host instead.

- Free: no accounts, no VPS, no third-party service.
- Every member gets a fixed IP like `10.66.1.3`, shown in big letters in the
  app (click to copy), so you can type it into the game.
- Encrypted end to end with WireGuard; the host's relay only ever sees
  encrypted packets.

See [docs/DESIGN.md](docs/DESIGN.md) for how it works.

## Install (one step, nothing needed first)

Download this project (green **Code** button → **Download ZIP**, or
`git clone`), then:

- **Windows:** double-click **`setup.cmd`**.
- **Ubuntu:** open a terminal in the folder and run `bash setup.sh`
  (as yourself, not with sudo; it asks for your password when needed).

The setup script:

1. checks for Go (the only tool needed to build LanLink; no Node, Rust or C
   compiler) and, if it's missing or too old, downloads a private copy from
   go.dev, verifies its checksum and keeps it out of your PATH
   (`%LOCALAPPDATA%\LanLink\tools` or `~/.local/share/lanlink`);
2. builds LanLink for your computer;
3. installs it:
   - Windows: `%LOCALAPPDATA%\Programs\LanLink`, with the wintun.dll adapter
     driver and Start Menu / Desktop shortcuts.
   - Ubuntu: `/usr/local/bin/lanlink`, with an app-menu entry. It installs
     curl/setcap with apt if missing, and opens `ufw` for LanLink's adapter
     if that firewall is on.
4. starts LanLink.

Run it again any time to update after pulling new code.

## Build manually

Needs Go 1.26.5 or newer.

```powershell
./scripts/build.ps1          # builds dist/windows and dist/linux
./scripts/fetch-wintun.ps1   # adds wintun.dll (the adapter driver) for Windows
```

You can send `dist/windows` to Windows friends and `dist/linux` to Ubuntu
friends instead of having them build.

## Set up the host (once)

The host should be the player in the middle (Sydney, for Sydney / Melbourne /
Vietnam).

1. Open LanLink → **Host on this PC** → leave the public IP empty → **Start
   hosting**.
   LanLink asks your router (UPnP, no router password needed) for your public
   IP and to forward these ports to this PC:
   - **UDP 51900**: matchmaker and relay (required)
   - **UDP 51901**: your own game traffic (recommended; guarantees friends can
     reach you directly)

   Each port shows **open** when the router accepted it. The forwards are
   renewed while you host and removed when you stop hosting or quit.
2. Copy the invite (`lanlink://…`) and send it to your friends.
3. **Join or create network**: pick your name, a network name and a
   password. Leave the invite empty: you are the host. The network is created
   the first time someone joins it.

If a port shows **forward manually** or **not opened**, your router has UPnP
turned off or refused. Forward those ports on the router's settings page
instead. If detection of your public IP fails, enter it yourself (search
"what is my IP"). If it changes often, a free DDNS name (e.g. duckdns.org)
works too.

If LanLink reports CGNAT, or your router's WAN IP differs from "what is my
IP" (often `100.64.x.x`), friends can't reach you whatever you forward. Ask
your ISP for a public IP, or let a friend without CGNAT host.

## Join as a friend

**Windows:** unzip, double-click `lanlink.exe`, accept the admin prompt (it
needs admin to create the virtual adapter).

**Ubuntu:**

```bash
cd lanlink-linux && sudo ./install.sh
```

then start LanLink from the app menu (or run `lanlink`).

Then **Join or create network** → your name, the network name and password,
and the invite from the host → **Save and connect**.

## Using it

- The big button turns LanLink on and off.
- Green dot: direct connection. Amber: going through the host's relay.
  The number is the real round-trip ping between you and that friend.
- To play: the game host shares their LanLink IP; others enter it in the
  game's "join by IP" box (plus the room name and password as usual).
- Closing the window keeps LanLink running in the background; open it again
  to bring the window back. **Quit** stops it.

### Terminal mode (no window)

```bash
lanlink connect -invite lanlink://HOST:51900/KEY -network squad -name me   # password via -password or LANLINK_PASSWORD
lanlink server -public-host 203.0.113.5                                    # matchmaker only
```

On Windows use `lanlink-cli.exe` for these.

## Troubleshooting

- **"no answer from the server"**: the invite is wrong, the host isn't
  running, or UDP 51900 isn't open (check its status in **Host on this PC**).
- **Friend stuck on amber (relay)**: their ISP or router blocks direct
  connections. It still works; ping is a bit higher. Forwarding UDP 51901 on
  the host helps for connections to the host.
- **Game can't see the other player**: allow the game through the firewall.
  On Windows, LanLink marks its own adapter as a Private network and allows
  inbound traffic on it. On Ubuntu, if you use `ufw`: `sudo ufw allow in on lanlink0`.
- Logs: `%AppData%\LanLink\lanlink.log` (Windows), `~/.config/LanLink/lanlink.log` (Ubuntu).

## Development

```bash
go test ./...
```

The end-to-end tests run a server and several clients in one process using a
userspace network stack, so they need no admin rights. They cover direct
connections, relay fallback, wrong passwords and stable IPs.

For UI work you can run an unelevated copy with its own settings folder:
`LANLINK_DIR=/tmp/ll LANLINK_NO_ELEVATE=1 lanlink -no-window`, then open the
printed URL. Creating the adapter will fail without admin, but everything
else works.
