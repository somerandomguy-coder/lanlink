package client

import (
	"crypto/rand"
	"encoding/binary"
	"net/netip"
	"time"

	"lanlink/internal/proto"
)

// Hole punching and path selection.
//
// Every second each side sends a probe to every candidate address of every
// online peer. Because both sides do this at once, each NAT sees outgoing
// traffic to the other and lets the replies in. Replies carry the probe ID,
// which gives us a round-trip time per address. The fastest address that
// answered recently becomes the direct path; with none, traffic is relayed.

type probeTarget struct {
	peer  proto.Key
	addr  netip.AddrPort
	relay bool
}

func (c *Client) probeAll() {
	now := time.Now()
	var targets []probeTarget
	c.mu.Lock()
	for k, p := range c.peers {
		if !p.info.Online {
			continue
		}
		for id, pp := range p.pending {
			if now.Sub(pp.sent) > 5*time.Second {
				delete(p.pending, id)
			}
		}
		for ap, cd := range p.cands {
			if cd.reflexive && now.Sub(cd.seen) > reflexiveStale {
				c.forgetCandidate(k, p, ap)
			}
		}
		c.choosePathLocked(p, now)
		if !c.cfg.DisableDirect {
			for ap := range p.cands {
				targets = append(targets, probeTarget{peer: k, addr: ap})
			}
		}
		// Measure the relay too: every tick while relayed, every 5 s otherwise.
		if !p.direct.IsValid() || now.Sub(p.relayLast) > 5*time.Second {
			targets = append(targets, probeTarget{peer: k, relay: true})
		}
	}
	c.mu.Unlock()
	for _, t := range targets {
		c.sendProbe(t, proto.Probe{ID: c.newProbeID(t, now)})
	}
}

func (c *Client) newProbeID(t probeTarget, now time.Time) uint64 {
	var b [8]byte
	rand.Read(b[:])
	id := binary.LittleEndian.Uint64(b[:])
	c.mu.Lock()
	if p := c.peers[t.peer]; p != nil {
		p.pending[id] = pendingProbe{addr: t.addr, relay: t.relay, sent: now}
	}
	c.mu.Unlock()
	return id
}

func (c *Client) sendProbe(t probeTarget, pr proto.Probe) {
	pkt, err := proto.Seal(proto.TypeProbe, c.priv, c.pub, t.peer, pr)
	if err != nil {
		return
	}
	if t.relay {
		c.writeTo(proto.Relay(t.peer, pkt), c.server)
	} else {
		c.writeTo(pkt, t.addr)
	}
}

func (c *Client) handleProbe(sender proto.Key, from netip.AddrPort, viaRelay bool, pr proto.Probe) {
	if !viaRelay && c.cfg.DisableDirect {
		return
	}
	now := time.Now()
	c.mu.Lock()
	p := c.peers[sender]
	if p == nil {
		c.mu.Unlock()
		return // not (yet) a known member of our network
	}
	if !viaRelay {
		cd := p.cands[from]
		if cd == nil {
			// The peer reached us from an address the server didn't know
			// (its NAT picked a different port for us). Try it too.
			cd = &candidate{reflexive: true}
			p.cands[from] = cd
			c.byAddr[from] = sender
		}
		cd.seen = now
	}
	if pr.Reply {
		pp, ok := p.pending[pr.ID]
		if ok && pp.relay == viaRelay && (viaRelay || pp.addr == from) {
			delete(p.pending, pr.ID)
			rtt := now.Sub(pp.sent)
			if viaRelay {
				p.relayRTT = smooth(p.relayRTT, rtt)
				p.relayLast = now
			} else if cd := p.cands[from]; cd != nil {
				cd.rtt = smooth(cd.rtt, rtt)
				cd.last = now
			}
			c.choosePathLocked(p, now)
		}
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	c.sendProbe(probeTarget{peer: sender, addr: from, relay: viaRelay}, proto.Probe{ID: pr.ID, Reply: true})
}

// choosePathLocked picks the fastest fresh direct address, with a little
// hysteresis so the path does not flap between two similar ones.
func (c *Client) choosePathLocked(p *peer, now time.Time) {
	var best netip.AddrPort
	var bestRTT time.Duration
	for ap, cd := range p.cands {
		if cd.last.IsZero() || now.Sub(cd.last) > pathStale {
			continue
		}
		if !best.IsValid() || cd.rtt < bestRTT {
			best, bestRTT = ap, cd.rtt
		}
	}
	cur := p.direct
	if cur.IsValid() && best.IsValid() && cur != best {
		if cd := p.cands[cur]; cd != nil && now.Sub(cd.last) <= pathStale && cd.rtt <= bestRTT+switchMargin {
			return // current path is still fine
		}
	}
	if best != cur {
		if best.IsValid() {
			c.log.Info("direct path", "peer", p.info.Name, "addr", best, "rtt", bestRTT.Round(time.Millisecond))
		} else {
			c.log.Info("using relay", "peer", p.info.Name)
		}
	}
	p.direct = best
}

func smooth(old, sample time.Duration) time.Duration {
	if old == 0 {
		return sample
	}
	return (old*7 + sample*3) / 10
}
