package proto

import (
	"fmt"
	"net"
	"strings"
)

// InviteScheme prefixes invite strings.
const InviteScheme = "lanlink://"

// Invite tells a client where the server is and which key it must present.
type Invite struct {
	Addr string // host:port
	Key  Key
}

// String formats the invite as lanlink://host:port/<key>.
func (i Invite) String() string {
	return InviteScheme + i.Addr + "/" + i.Key.URLString()
}

// ParseInvite parses lanlink://host:port/<key> (the scheme is optional).
func ParseInvite(s string) (Invite, error) {
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), InviteScheme))
	s = strings.TrimSuffix(s, "/")
	slash := strings.LastIndex(s, "/")
	if slash < 0 {
		return Invite{}, fmt.Errorf("invite must look like %shost:port/key", InviteScheme)
	}
	addr, keyStr := s[:slash], s[slash+1:]
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return Invite{}, fmt.Errorf("invite address %q: %w", addr, err)
	}
	k, err := ParseKey(keyStr)
	if err != nil {
		return Invite{}, fmt.Errorf("invite key: %w", err)
	}
	return Invite{Addr: addr, Key: k}, nil
}
