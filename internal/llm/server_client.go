package llm

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// newServerClient builds the HTTP client every adapter uses to poll a model
// server. A request to a server on this machine connects directly, so an
// environment proxy never sees it or its API key. Every other destination
// keeps Go's HTTP_PROXY/NO_PROXY handling.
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
	if scanned, _ := req.Context().Value(scannedServerKey{}).(bool); scanned || isLocalHost(req.URL.Hostname()) {
		return nil, nil
	}
	return http.ProxyFromEnvironment(req)
}

// scannedServerKey marks a request to a server found in this machine's process
// table. That server is local whatever the interface list says: a listener
// outlives the removal of the address it was bound to.
type scannedServerKey struct{}

func withScannedServer(ctx context.Context) context.Context {
	return context.WithValue(ctx, scannedServerKey{}, true)
}

// isLocalHost reports whether a URL host is this machine under the rule
// httpBindEndpoint applies to a --host flag: localhost, a wildcard, loopback,
// or an address assigned to a local interface. Any other name, and any other
// address (private ranges included), is not known to be local.
func isLocalHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	host, _, _ = strings.Cut(host, "%") // IPv6 zone
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsUnspecified() || ip.IsLoopback() || isLocalIP(ip))
}
