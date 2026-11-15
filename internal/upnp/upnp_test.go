package upnp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const wanIP = "urn:schemas-upnp-org:service:WANIPConnection:1"

// fakeRouter serves a description (with the WAN service nested two levels
// deep, as real routers do) and a SOAP control endpoint.
type fakeRouter struct {
	mu        sync.Mutex
	mappings  map[string]string // "UDP 51900" -> internal client
	leases    []string
	permOnly  bool // reject non-zero leases with 725, like some routers
	conflicts map[string]bool
}

func (f *fakeRouter) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/desc.xml", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<?xml version="1.0"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
 <device><deviceType>urn:schemas-upnp-org:device:InternetGatewayDevice:1</deviceType>
  <serviceList><service><serviceType>urn:schemas-upnp-org:service:Layer3Forwarding:1</serviceType><controlURL>/l3f</controlURL></service></serviceList>
  <deviceList><device><deviceType>urn:schemas-upnp-org:device:WANDevice:1</deviceType>
   <deviceList><device><deviceType>urn:schemas-upnp-org:device:WANConnectionDevice:1</deviceType>
    <serviceList><service><serviceType>`+wanIP+`</serviceType><controlURL>/ctl/IPConn</controlURL></service></serviceList>
   </device></deviceList>
  </device></deviceList>
 </device>
</root>`)
	})
	mux.HandleFunc("/ctl/IPConn", func(w http.ResponseWriter, r *http.Request) {
		action := strings.Trim(r.Header.Get("SOAPAction"), `"`)
		body, _ := io.ReadAll(r.Body)
		v := leafValues(body)
		f.mu.Lock()
		defer f.mu.Unlock()
		fault := func(code, desc string) {
			w.WriteHeader(500)
			io.WriteString(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault><detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>`+code+`</errorCode><errorDescription>`+desc+`</errorDescription></UPnPError></detail></s:Fault></s:Body></s:Envelope>`)
		}
		ok := func(inner string) {
			io.WriteString(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>`+inner+`</s:Body></s:Envelope>`)
		}
		switch action {
		case wanIP + "#GetExternalIPAddress":
			ok(`<u:GetExternalIPAddressResponse xmlns:u="` + wanIP + `"><NewExternalIPAddress>14.200.10.88</NewExternalIPAddress></u:GetExternalIPAddressResponse>`)
		case wanIP + "#AddPortMapping":
			key := v["NewProtocol"] + " " + v["NewExternalPort"]
			if f.conflicts[key] {
				fault("718", "ConflictInMappingEntry")
				return
			}
			f.leases = append(f.leases, v["NewLeaseDuration"])
			if f.permOnly && v["NewLeaseDuration"] != "0" {
				fault("725", "OnlyPermanentLeasesSupported")
				return
			}
			f.mappings[key] = v["NewInternalClient"] + ":" + v["NewInternalPort"] + " " + v["NewPortMappingDescription"]
			ok(`<u:AddPortMappingResponse xmlns:u="` + wanIP + `"/>`)
		case wanIP + "#DeletePortMapping":
			key := v["NewProtocol"] + " " + v["NewExternalPort"]
			if _, found := f.mappings[key]; !found {
				fault("714", "NoSuchEntryInArray")
				return
			}
			delete(f.mappings, key)
			ok(`<u:DeletePortMappingResponse xmlns:u="` + wanIP + `"/>`)
		default:
			fault("401", "Invalid Action")
		}
	})
	return mux
}

func newGateway(t *testing.T, f *fakeRouter) *Gateway {
	t.Helper()
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	loc, _ := url.Parse(srv.URL + "/desc.xml")
	ctrl, svc, err := describe(context.Background(), srv.Client(), loc)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	if svc != wanIP || ctrl != srv.URL+"/ctl/IPConn" {
		t.Fatalf("describe picked %q %q", ctrl, svc)
	}
	return &Gateway{ControlURL: ctrl, Service: svc, LocalIP: netip.MustParseAddr("192.168.0.199"), client: srv.Client()}
}

func TestMapAndUnmap(t *testing.T) {
	f := &fakeRouter{mappings: map[string]string{}}
	g := newGateway(t, f)
	ctx := context.Background()

	ip, err := g.ExternalIP(ctx)
	if err != nil || ip.String() != "14.200.10.88" {
		t.Fatalf("ExternalIP = %v, %v", ip, err)
	}
	for _, p := range []uint16{51900, 51901} {
		if err := g.AddPortMapping(ctx, "UDP", p, "LanLink", time.Hour); err != nil {
			t.Fatalf("map %d: %v", p, err)
		}
	}
	if got := f.mappings["UDP 51900"]; got != "192.168.0.199:51900 LanLink" {
		t.Fatalf("mapping = %q", got)
	}
	if f.leases[0] != "3600" {
		t.Fatalf("lease = %q", f.leases[0])
	}
	for _, p := range []uint16{51900, 51901} {
		if err := g.DeletePortMapping(ctx, "UDP", p); err != nil {
			t.Fatalf("unmap %d: %v", p, err)
		}
	}
	if len(f.mappings) != 0 {
		t.Fatalf("mappings left: %v", f.mappings)
	}
}

func TestPermanentLeaseFallback(t *testing.T) {
	f := &fakeRouter{mappings: map[string]string{}, permOnly: true}
	g := newGateway(t, f)
	if err := g.AddPortMapping(context.Background(), "UDP", 51900, "LanLink", time.Hour); err != nil {
		t.Fatalf("map: %v", err)
	}
	if strings.Join(f.leases, ",") != "3600,0" {
		t.Fatalf("leases tried = %v", f.leases)
	}
}

func TestRouterErrors(t *testing.T) {
	f := &fakeRouter{mappings: map[string]string{}, conflicts: map[string]bool{"UDP 51900": true}}
	g := newGateway(t, f)
	err := g.AddPortMapping(context.Background(), "UDP", 51900, "LanLink", time.Hour)
	var se *SOAPError
	if !errors.As(err, &se) || se.Code != 718 {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(Explain(err), "another device") {
		t.Fatalf("Explain = %q", Explain(err))
	}
}

func TestDescribeRejectsForeignControlURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<root xmlns="urn:schemas-upnp-org:device-1-0"><device><serviceList><service><serviceType>`+wanIP+`</serviceType><controlURL>http://203.0.113.9/ctl</controlURL></service></serviceList></device></root>`)
	}))
	defer srv.Close()
	loc, _ := url.Parse(srv.URL + "/desc.xml")
	if _, _, err := describe(context.Background(), srv.Client(), loc); err == nil {
		t.Fatal("accepted a control URL on another host")
	}
}

func TestParseHeaders(t *testing.T) {
	h := parseHeaders([]byte("HTTP/1.1 200 OK\r\nCACHE-CONTROL: max-age=120\r\nLocation: http://192.168.0.1:1900/gwans/rootDesc.xml\r\nSERVER: TP-LINK UPnP/1.1 MiniUPnPd/2.2.2\r\n\r\n"))
	if h["location"] != "http://192.168.0.1:1900/gwans/rootDesc.xml" || !strings.Contains(h["server"], "MiniUPnPd") {
		t.Fatalf("headers = %v", h)
	}
	if len(parseHeaders([]byte("M-SEARCH * HTTP/1.1\r\nLOCATION: x\r\n\r\n"))) != 0 {
		t.Fatal("accepted a search request as a reply")
	}
}
