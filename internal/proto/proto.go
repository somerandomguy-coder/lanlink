// Package proto defines LanLink's wire format: keys, packet framing and the
// control/probe messages exchanged between clients and the server.
package proto

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/nacl/box"
)

// Magic prefixes every LanLink packet. Its first byte (0x4C) can never be a
// WireGuard message type (1-4), so both can share one UDP socket.
const Magic = "LLK1"

// Packet types, the byte that follows Magic.
const (
	TypeCtrl  byte = 1 // client <-> server control message (boxed JSON)
	TypeProbe byte = 2 // peer <-> peer hole-punch / RTT probe (boxed JSON)
	TypeRelay byte = 3 // WireGuard (or probe) packet forwarded by the server
)

const (
	headerLen = len(Magic) + 1
	// RelayOverhead is the number of bytes a relay header adds to a payload.
	RelayOverhead = headerLen + KeyLen
	sealedHdr     = headerLen + KeyLen + 24
)

// KeyLen is the size of a Curve25519 key.
const KeyLen = 32

// Key is a Curve25519 key, used both by WireGuard and for NaCl box.
type Key [KeyLen]byte

// String returns the standard base64 form used in configs and the UI.
func (k Key) String() string { return base64.StdEncoding.EncodeToString(k[:]) }

// Hex returns the hex form WireGuard's UAPI expects.
func (k Key) Hex() string { return hex.EncodeToString(k[:]) }

// URLString returns the URL-safe base64 form used in invite strings.
func (k Key) URLString() string { return base64.RawURLEncoding.EncodeToString(k[:]) }

// IsZero reports whether k is all zeros.
func (k Key) IsZero() bool { return k == Key{} }

// MarshalText implements encoding.TextMarshaler.
func (k Key) MarshalText() ([]byte, error) { return []byte(k.String()), nil }

// UnmarshalText implements encoding.TextUnmarshaler.
func (k *Key) UnmarshalText(b []byte) error {
	p, err := ParseKey(string(b))
	if err != nil {
		return err
	}
	*k = p
	return nil
}

// ParseKey accepts standard base64, URL-safe base64 or hex.
func ParseKey(s string) (Key, error) {
	var k Key
	for _, dec := range []func(string) ([]byte, error){
		base64.StdEncoding.DecodeString,
		base64.RawURLEncoding.DecodeString,
		base64.URLEncoding.DecodeString,
		hex.DecodeString,
	} {
		if b, err := dec(s); err == nil && len(b) == KeyLen {
			copy(k[:], b)
			return k, nil
		}
	}
	return k, fmt.Errorf("invalid key %q", s)
}

// GeneratePrivateKey returns a new clamped Curve25519 private key.
func GeneratePrivateKey() (Key, error) {
	var k Key
	if _, err := rand.Read(k[:]); err != nil {
		return k, err
	}
	k[0] &= 248
	k[31] = (k[31] & 127) | 64
	return k, nil
}

// PublicKey derives the public key for a private key.
func PublicKey(priv Key) Key {
	var pub Key
	out, err := curve25519.X25519(priv[:], curve25519.Basepoint)
	if err != nil {
		panic(err) // only fails for low-order points, impossible for the basepoint
	}
	copy(pub[:], out)
	return pub
}

// IsLanLink reports whether pkt is a LanLink packet (as opposed to WireGuard).
func IsLanLink(pkt []byte) bool {
	return len(pkt) >= headerLen && string(pkt[:len(Magic)]) == Magic
}

// PacketType returns the LanLink packet type, or 0 if pkt is not LanLink.
func PacketType(pkt []byte) byte {
	if !IsLanLink(pkt) {
		return 0
	}
	return pkt[len(Magic)]
}

// Seal encodes msg as JSON and boxes it from sender to recipient.
// Layout: Magic | typ | senderPub(32) | nonce(24) | box.
func Seal(typ byte, senderPriv, senderPub, recipientPub Key, msg any) ([]byte, error) {
	data, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	out := make([]byte, 0, sealedHdr+len(data)+box.Overhead)
	out = append(out, Magic...)
	out = append(out, typ)
	out = append(out, senderPub[:]...)
	out = append(out, nonce[:]...)
	rp, sp := [32]byte(recipientPub), [32]byte(senderPriv)
	return box.Seal(out, data, &nonce, &rp, &sp), nil
}

// ErrBadPacket is returned for malformed or unauthenticated packets.
var ErrBadPacket = errors.New("bad packet")

// Open authenticates and decrypts a sealed packet addressed to recipientPriv.
// It returns the sender's public key; the caller decides whether to trust it.
func Open(pkt []byte, recipientPriv Key, out any) (typ byte, sender Key, err error) {
	if len(pkt) < sealedHdr+box.Overhead || !IsLanLink(pkt) {
		return 0, sender, ErrBadPacket
	}
	typ = pkt[len(Magic)]
	copy(sender[:], pkt[headerLen:headerLen+KeyLen])
	var nonce [24]byte
	copy(nonce[:], pkt[headerLen+KeyLen:sealedHdr])
	sp, rp := [32]byte(sender), [32]byte(recipientPriv)
	data, ok := box.Open(nil, pkt[sealedHdr:], &nonce, &sp, &rp)
	if !ok {
		return 0, sender, ErrBadPacket
	}
	if err := json.Unmarshal(data, out); err != nil {
		return 0, sender, ErrBadPacket
	}
	return typ, sender, nil
}

// Relay wraps payload for forwarding. From a client, peer is the destination;
// from the server, peer is the original sender.
func Relay(peer Key, payload []byte) []byte {
	out := make([]byte, 0, RelayOverhead+len(payload))
	out = append(out, Magic...)
	out = append(out, TypeRelay)
	out = append(out, peer[:]...)
	return append(out, payload...)
}

// ParseRelay splits a relay packet into its peer key and payload.
func ParseRelay(pkt []byte) (peer Key, payload []byte, err error) {
	if PacketType(pkt) != TypeRelay || len(pkt) < RelayOverhead {
		return peer, nil, ErrBadPacket
	}
	copy(peer[:], pkt[headerLen:RelayOverhead])
	return peer, pkt[RelayOverhead:], nil
}

// Control message types (Msg.T).
const (
	MsgJoin    = "join"
	MsgWelcome = "welcome"
	MsgPing    = "ping"
	MsgPeers   = "peers"
	MsgLeave   = "leave"
	MsgError   = "error"
)

// Msg is the JSON body of a control packet. Fields are used per type.
type Msg struct {
	T   string `json:"t"`
	Seq uint64 `json:"seq,omitempty"` // strictly increasing per client; rejects replays

	// join
	Network  string   `json:"network,omitempty"`
	Password string   `json:"password,omitempty"`
	Name     string   `json:"name,omitempty"`
	Local    []string `json:"local,omitempty"` // client's LAN endpoints (ip:port)

	// welcome / peers
	VIP     string     `json:"vip,omitempty"`
	Prefix  int        `json:"prefix,omitempty"`
	Public  string     `json:"public,omitempty"` // client's address as seen by the server
	Version uint64     `json:"version,omitempty"`
	Peers   []PeerInfo `json:"peers,omitempty"`

	// error
	Error string `json:"error,omitempty"`
}

// PeerInfo describes one network member.
type PeerInfo struct {
	Key       Key      `json:"key"`
	Name      string   `json:"name"`
	VIP       string   `json:"vip"`
	Online    bool     `json:"online"`
	Endpoints []string `json:"endpoints,omitempty"` // public first, then LAN
}

// Probe is the JSON body of a probe packet.
type Probe struct {
	ID    uint64 `json:"id"`
	Reply bool   `json:"reply,omitempty"`
}
