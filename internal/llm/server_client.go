package llm

import (
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// newServerClient builds the HTTP client every adapter uses to poll a model
// server. A request whose URL host is this machine (see isLocalHost) connects
// directly, so an environment proxy never sees it or its API key. Every other
// destination keeps Go's HTTP_PROXY/NO_PROXY handling.
//
// The address decides on each request, even for a server found in the process
// table: its listener can stay open after the address it was bound to has moved
// to another machine, and the request would go there.
//
// It follows no redirects: the endpoints come from process discovery, and a
// redirect would let a server we probe send us somewhere else.
func newServerClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = serverProxy
	return &http.Client{
		Timeout:   500 * time.Millisecond,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func serverProxy(req *http.Request) (*url.URL, error) {
	if isLocalHost(req.URL.Hostname()) {
		return nil, nil
	}
	return http.ProxyFromEnvironment(req)
}

// isLocalHost reports whether a URL host is this machine under the rule
// httpBindEndpoint applies to a --host flag: localhost, a wildcard, loopback,
// or an address assigned to a local interface. Any other name, and any other
// address (private ranges included), is not known to be local.
//
// Two links can each have a machine at the same IPv6 link-local address, so
// that kind counts only with a zone naming the local interface that has it.
func isLocalHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	host, zone, _ := strings.Cut(host, "%")
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.To4() == nil && ip.IsLinkLocalUnicast() {
		return isZoneIP(ip, zone)
	}
	return ip.IsUnspecified() || ip.IsLoopback() || isLocalIP(ip)
}

// isZoneIP reports whether ip is assigned to the interface an IPv6 zone names,
// by name or by index as net.Dial reads it. An empty or unknown zone matches
// nothing. A variable so tests can substitute a fixed answer.
var isZoneIP = func(ip net.IP, zone string) bool {
	ifi, err := net.InterfaceByName(zone)
	if err != nil {
		index, perr := strconv.ParseUint(zone, 10, 31)
		if perr != nil {
			return false
		}
		if ifi, err = net.InterfaceByIndex(int(index)); err != nil {
			return false
		}
	}
	addrs, err := ifi.Addrs()
	return err == nil && containsIP(addrs, ip)
}
