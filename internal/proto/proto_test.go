package proto

import (
	"bytes"
	"testing"
)

func TestSealOpenRoundTrip(t *testing.T) {
	aPriv, _ := GeneratePrivateKey()
	bPriv, _ := GeneratePrivateKey()
	aPub, bPub := PublicKey(aPriv), PublicKey(bPriv)

	pkt, err := Seal(TypeCtrl, aPriv, aPub, bPub, Msg{T: MsgJoin, Network: "game", Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(pkt, []byte("pw")) {
		t.Fatal("password visible in packet")
	}
	var m Msg
	typ, sender, err := Open(pkt, bPriv, &m)
	if err != nil {
		t.Fatal(err)
	}
	if typ != TypeCtrl || sender != aPub || m.Network != "game" || m.Password != "pw" {
		t.Fatalf("got typ=%d sender=%v msg=%+v", typ, sender, m)
	}

	// Tampering must be detected.
	pkt[len(pkt)-1] ^= 1
	if _, _, err := Open(pkt, bPriv, &m); err == nil {
		t.Fatal("tampered packet accepted")
	}
	// Wrong recipient must fail.
	cPriv, _ := GeneratePrivateKey()
	pkt[len(pkt)-1] ^= 1
	if _, _, err := Open(pkt, cPriv, &m); err == nil {
		t.Fatal("packet opened by wrong recipient")
	}
}

func TestRelayRoundTrip(t *testing.T) {
	priv, _ := GeneratePrivateKey()
	k := PublicKey(priv)
	payload := []byte{4, 0, 0, 0, 9, 9}
	peer, got, err := ParseRelay(Relay(k, payload))
	if err != nil || peer != k || !bytes.Equal(got, payload) {
		t.Fatalf("peer=%v payload=%v err=%v", peer, got, err)
	}
	if IsLanLink(payload) {
		t.Fatal("WireGuard packet mistaken for LanLink")
	}
}

func TestInvite(t *testing.T) {
	priv, _ := GeneratePrivateKey()
	in := Invite{Addr: "203.0.113.5:51900", Key: PublicKey(priv)}
	out, err := ParseInvite(in.String())
	if err != nil || out != in {
		t.Fatalf("got %+v err=%v", out, err)
	}
	if _, err := ParseInvite("lanlink://nokey"); err == nil {
		t.Fatal("expected error")
	}
}
