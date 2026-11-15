// Package upnp asks the home router to forward ports (UPnP Internet Gateway
// Device protocol), so hosting works without logging in to the router.
//
// Only routers on a directly attached private network are used: discovery is
// sent from each private IPv4 address of this machine (so VPN adapters that
// own the default route, like Radmin VPN, are bypassed), and a router's
// description URL must point at the same private address that answered.
package upnp

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Gateway is a router that accepted discovery and offers port mapping.
type Gateway struct {
	ControlURL string     // SOAP endpoint of the WAN connection service
	Service    string     // e.g. urn:schemas-upnp-org:service:WANIPConnection:1
	LocalIP    netip.Addr // this machine's address on the router's network
	RouterIP   netip.Addr
	Server     string // router's SERVER header, for logs

	client *http.Client
}

var searchTargets = []string{
	"urn:schemas-upnp-org:device:InternetGatewayDevice:1",
	"urn:schemas-upnp-org:device:InternetGatewayDevice:2",
	"urn:schemas-upnp-org:service:WANIPConnection:1",
	"urn:schemas-upnp-org:service:WANPPPConnection:1",
}

var ssdpAddr = &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 1900}

// ErrNoGateway means no router answered with a usable UPnP service.
var ErrNoGateway = errors.New("no UPnP router found (it may have UPnP turned off)")

// Discover finds a UPnP router. It waits up to about 3 seconds.
func Discover(ctx context.Context) (*Gateway, error) {
	locals := localAddrs()
	if len(locals) == 0 {
		return nil, errors.New("no local network connection found")
	}
	ctx, cancel := context.WithTimeout(ctx, 3500*time.Millisecond)
	defer cancel()

	type reply struct {
		local, from netip.Addr
		location    string
		server      string
	}
	replies := make(chan reply, 32)
	var wg sync.WaitGroup
	for _, l := range locals {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: l.AsSlice()})
		if err != nil {
			continue
		}
		wg.Add(1)
		go func(l netip.Addr, conn *net.UDPConn) {
			defer wg.Done()
			defer conn.Close()
			for _, st := range searchTargets {
				msg := "M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 2\r\nST: " + st + "\r\n\r\n"
				conn.WriteToUDP([]byte(msg), ssdpAddr)
			}
			deadline, _ := ctx.Deadline()
			conn.SetReadDeadline(deadline.Add(-1200 * time.Millisecond))
			buf := make([]byte, 2048)
			for {
				n, from, err := conn.ReadFromUDPAddrPort(buf)
				if err != nil {
					return
				}
				h := parseHeaders(buf[:n])
				if h["location"] == "" {
					continue
				}
				replies <- reply{local: l, from: from.Addr().Unmap(), location: h["location"], server: h["server"]}
			}
		}(l, conn)
	}
	go func() { wg.Wait(); close(replies) }()

	hc := &http.Client{
		Timeout: 3 * time.Second,
		// Never follow redirects: the router must answer itself.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	tried := map[string]bool{}
	var lastErr error = ErrNoGateway
	for r := range replies {
		if tried[r.location] {
			continue
		}
		tried[r.location] = true
		u, err := url.Parse(r.location)
		if err != nil || u.Scheme != "http" {
			continue
		}
		hostIP, err := netip.ParseAddr(u.Hostname())
		if err != nil || hostIP.Unmap() != r.from || !r.from.IsPrivate() {
			continue // description must live on the router that answered
		}
		ctrl, svc, err := describe(ctx, hc, u)
		if err != nil {
			lastErr = err
			continue
		}
		return &Gateway{ControlURL: ctrl, Service: svc, LocalIP: r.local, RouterIP: r.from, Server: r.server, client: hc}, nil
	}
	return nil, lastErr
}

// localAddrs returns this machine's private IPv4 addresses on interfaces
// that are up, skipping LanLink's own network.
func localAddrs() []netip.Addr {
	lanlink := netip.MustParsePrefix("10.66.0.0/16")
	var out []netip.Addr
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || ifc.Flags&net.FlagMulticast == 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip, ok := netip.AddrFromSlice(ipn.IP)
			if !ok {
				continue
			}
			ip = ip.Unmap()
			if ip.Is4() && ip.IsPrivate() && !lanlink.Contains(ip) {
				out = append(out, ip)
			}
		}
	}
	return out
}

func parseHeaders(b []byte) map[string]string {
	h := map[string]string{}
	for i, line := range strings.Split(string(b), "\r\n") {
		if i == 0 {
			if !strings.HasPrefix(line, "HTTP/1.1 200") && !strings.HasPrefix(line, "NOTIFY") {
				return map[string]string{}
			}
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if ok {
			h[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	return h
}

type device struct {
	Services []struct {
		Type       string `xml:"serviceType"`
		ControlURL string `xml:"controlURL"`
	} `xml:"serviceList>service"`
	Devices []device `xml:"deviceList>device"`
}

type rootDesc struct {
	URLBase string `xml:"URLBase"`
	Device  device `xml:"device"`
}

// describe fetches the router's description and picks the WAN connection
// service that does port mapping.
func describe(ctx context.Context, hc *http.Client, loc *url.URL) (controlURL, service string, err error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", loc.String(), nil)
	resp, err := hc.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", "", fmt.Errorf("router description: HTTP %d", resp.StatusCode)
	}
	var d rootDesc
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&d); err != nil {
		return "", "", fmt.Errorf("router description: %w", err)
	}
	base := loc
	if d.URLBase != "" {
		if b, err := url.Parse(d.URLBase); err == nil && b.Hostname() == loc.Hostname() {
			base = b
		}
	}
	var found func(device) (string, string)
	found = func(dv device) (string, string) {
		for _, s := range dv.Services {
			if strings.Contains(s.Type, ":WANIPConnection:") || strings.Contains(s.Type, ":WANPPPConnection:") {
				return s.ControlURL, s.Type
			}
		}
		for _, sub := range dv.Devices {
			if c, t := found(sub); c != "" {
				return c, t
			}
		}
		return "", ""
	}
	ctrl, svc := found(d.Device)
	if ctrl == "" {
		return "", "", errors.New("router does not offer port mapping")
	}
	cu, err := base.Parse(ctrl)
	if err != nil || cu.Hostname() != loc.Hostname() {
		return "", "", errors.New("router gave an unexpected control address")
	}
	return cu.String(), svc, nil
}

// SOAPError is an error reported by the router.
type SOAPError struct {
	Code        int
	Description string
}

func (e *SOAPError) Error() string {
	if e.Description != "" {
		return fmt.Sprintf("router refused (%d %s)", e.Code, e.Description)
	}
	return fmt.Sprintf("router refused (error %d)", e.Code)
}

func (g *Gateway) call(ctx context.Context, action string, args [][2]string) (map[string]string, error) {
	var body bytes.Buffer
	body.WriteString(`<?xml version="1.0"?>` +
		`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>`)
	fmt.Fprintf(&body, `<u:%s xmlns:u="%s">`, action, g.Service)
	for _, a := range args {
		body.WriteString("<" + a[0] + ">")
		xml.EscapeText(&body, []byte(a[1]))
		body.WriteString("</" + a[0] + ">")
	}
	fmt.Fprintf(&body, `</u:%s></s:Body></s:Envelope>`, action)

	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", g.ControlURL, &body)
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", `"`+g.Service+"#"+action+`"`)
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	out := leafValues(raw)
	if resp.StatusCode != 200 {
		var code int
		fmt.Sscan(out["errorCode"], &code)
		if code == 0 {
			return nil, fmt.Errorf("router: HTTP %d", resp.StatusCode)
		}
		return nil, &SOAPError{Code: code, Description: out["errorDescription"]}
	}
	return out, nil
}

// leafValues collects the text of every leaf element by local name.
func leafValues(raw []byte) map[string]string {
	out := map[string]string{}
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var name string
	var text strings.Builder
	for {
		tok, err := dec.Token()
		if err != nil {
			return out
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name = t.Name.Local
			text.Reset()
		case xml.CharData:
			text.Write(t)
		case xml.EndElement:
			if name == t.Name.Local {
				out[name] = strings.TrimSpace(text.String())
			}
			name = ""
		}
	}
}

// ExternalIP asks the router for its internet-facing address.
func (g *Gateway) ExternalIP(ctx context.Context) (netip.Addr, error) {
	out, err := g.call(ctx, "GetExternalIPAddress", nil)
	if err != nil {
		return netip.Addr{}, err
	}
	ip, err := netip.ParseAddr(out["NewExternalIPAddress"])
	if err != nil {
		return netip.Addr{}, errors.New("router did not report its public IP")
	}
	return ip.Unmap(), nil
}

// AddPortMapping forwards proto ("UDP" or "TCP") port on the router to the
// same port on this machine for the given lease (0 = until removed).
func (g *Gateway) AddPortMapping(ctx context.Context, proto string, port uint16, desc string, lease time.Duration) error {
	add := func(lease time.Duration) error {
		_, err := g.call(ctx, "AddPortMapping", [][2]string{
			{"NewRemoteHost", ""},
			{"NewExternalPort", fmt.Sprint(port)},
			{"NewProtocol", proto},
			{"NewInternalPort", fmt.Sprint(port)},
			{"NewInternalClient", g.LocalIP.String()},
			{"NewEnabled", "1"},
			{"NewPortMappingDescription", desc},
			{"NewLeaseDuration", fmt.Sprint(int(lease.Seconds()))},
		})
		return err
	}
	err := add(lease)
	var se *SOAPError
	if errors.As(err, &se) && se.Code == 725 && lease != 0 { // OnlyPermanentLeasesSupported
		err = add(0)
	}
	return err
}

// DeletePortMapping removes a forward created by AddPortMapping.
func (g *Gateway) DeletePortMapping(ctx context.Context, proto string, port uint16) error {
	_, err := g.call(ctx, "DeletePortMapping", [][2]string{
		{"NewRemoteHost", ""},
		{"NewExternalPort", fmt.Sprint(port)},
		{"NewProtocol", proto},
	})
	return err
}

// Mapping reports where the router forwards proto port, or "" if nowhere.
func (g *Gateway) Mapping(ctx context.Context, proto string, port uint16) (client string, err error) {
	out, err := g.call(ctx, "GetSpecificPortMappingEntry", [][2]string{
		{"NewRemoteHost", ""},
		{"NewExternalPort", fmt.Sprint(port)},
		{"NewProtocol", proto},
	})
	var se *SOAPError
	if errors.As(err, &se) && se.Code == 714 { // NoSuchEntryInArray
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return out["NewInternalClient"] + ":" + out["NewInternalPort"], nil
}

// Explain turns a mapping error into advice for the Host dialog.
func Explain(err error) string {
	var se *SOAPError
	if errors.As(err, &se) {
		switch se.Code {
		case 718:
			return "the router says another device already uses this port"
		case 606, 401:
			return "the router does not allow apps to open ports"
		}
	}
	return err.Error()
}
