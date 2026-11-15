# LanLink design

LanLink is a small, self-hosted peer-to-peer VPN for playing games with friends.
It looks and feels like the classic "virtual LAN" tools (a list of networks,
members with an online dot, their virtual IP and ping) but everything
underneath is our own, built on WireGuard.

## Goals

- **Lowest possible latency.** Players talk directly to each other. A relay is
  used only when two routers refuse a direct connection.
- **Free.** One PC (the "host", in Sydney) runs the matchmaker and the relay.
  No VPS, no third-party accounts.
- **Join by IP.** Every member gets a fixed virtual IP (`10.66.x.y`) that the
  app shows prominently, so friends can type it into the game.
- **Windows and Ubuntu.**

Non-goals for now: LAN broadcast discovery (Layer 2), mobile clients, more
than a handful of members per network.

## Pieces

```
 Sydney PC (host)                         Melbourne / Vietnam
 ┌──────────────────────┐                 ┌───────────────────┐
 │ lanlink-server       │◄── control ────►│ lanlink (client)  │
 │  - matchmaker        │                 │  - WireGuard      │
 │  - relay fallback    │◄── relay (rare)►│  - path picker    │
 │ lanlink (client)     │                 └───────────────────┘
 └──────────────────────┘                          ▲
            ▲                                      │
            └────────── direct WireGuard ──────────┘
```

- `cmd/lanlink-server`: matchmaker + relay. Listens on one UDP port
  (default 51900, which must be reachable from the internet). When hosting
  from the app, `internal/upnp` asks the router to forward it (and the host's
  own client port 51901) with 1-hour UPnP leases renewed every 20 minutes and
  deleted on stop. Discovery is sent from each private IPv4 address, so a VPN
  holding the default route doesn't hide the router, and only description and
  control URLs on the private address that answered are trusted. With no
  configured public address, the router's external IP is used (CGNAT and
  double-NAT addresses are rejected with an explanation).
- `cmd/lanlink`: the client. Runs userspace WireGuard (`wireguard-go`) on a
  TUN adapter (Wintun on Windows, `/dev/net/tun` on Linux).

## One UDP socket per client

The client sends WireGuard traffic, matchmaker messages, hole-punch probes and
relayed packets from the **same UDP socket**. That is what makes hole punching
work: the public address the matchmaker sees is exactly the one peers must
reach. Packets are told apart by their first bytes:

- WireGuard messages start with type 1–4 followed by three zero bytes.
- LanLink packets start with the magic `LLK1` (`0x4C 0x4C 0x4B 0x31`) and a
  one-byte packet type.

## Packet types

| Type | Name | Body |
|---|---|---|
| 1 | `ctrl` | sender public key (32) · nonce (24) · NaCl box of a JSON message |
| 2 | `probe` | sender public key (32) · nonce (24) · box of {id, timestamp, reply} |
| 3 | `relay` | peer public key (32) · raw WireGuard packet |

Keys are the WireGuard Curve25519 keys, reused for NaCl `box` (Curve25519 +
XSalsa20-Poly1305). The server has its own key pair; clients learn the
server's public key from the invite string, so control traffic is encrypted
and both sides are authenticated. The network password is only ever sent
inside a box; the server stores an Argon2id hash of it.

Invite string: `lanlink://<host>:<port>/<server-public-key-base64url>`.

### Control messages (inside `ctrl`)

- `join` (client → server): network name, password, display name, LAN
  endpoints. The server records the packet's source address as the client's
  public endpoint and answers `welcome` (virtual IP, peers) or `error`.
- `ping` (client → server, every 10 s): keeps the NAT mapping alive and
  refreshes the endpoint. The server answers `peers` with the current list.
- `peers` (server → client): version number and members, each with public key,
  name, virtual IP, candidate endpoints and online flag. Pushed to everyone
  whenever the list changes.
- `leave` (client → server).

## Hole punching and path choice

For every peer the client probes all candidate endpoints (public and LAN) once
a second. Both sides do it at the same time, which opens the mapping on both
NATs. Each probe reply gives a round-trip time. The client:

1. uses the direct endpoint with the lowest RTT when any answers;
2. otherwise, after 4 s without a reply, sends WireGuard packets to the server
   wrapped in `relay`, which forwards them to the peer;
3. keeps probing while relayed, and switches back to direct as soon as it
   works.

The probe RTT is what the UI shows as each member's ping.

WireGuard never sees real addresses: each peer's endpoint is a synthetic
`peer:<key>` endpoint, and our `conn.Bind` decides on every send whether the
packet goes direct or via the relay.

## Addresses

The server gives each member a virtual IP in `10.66.<network>.<host>/16`,
stored in its state file by public key, so a member keeps the same IP across
restarts. The TUN MTU is 1380 to leave room for the relay header.

## Why Sydney is a good host

Melbourne ↔ Sydney is ~12 ms and Vietnam ↔ Sydney ~110 ms, so even when the
Melbourne ↔ Vietnam pair must be relayed, going through Sydney adds only about
10–20 ms over the direct path. The member in the middle (Sydney) should also
host the game itself.
