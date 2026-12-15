package llm

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/mjacobs/llmtop/internal/model"
	"github.com/mjacobs/llmtop/internal/procs"
)

const (
	proxyKey    = "sk-synthetic"
	ownAddr     = "192.0.2.5:8081"
	foreignAddr = "192.0.2.9:8081"
)

// recordingProxy refuses every request, like a proxy that blocks LAN
// destinations, and keeps the host and key each one carried.
type recordingProxy struct {
	mu   sync.Mutex
	seen []string
}

func (p *recordingProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.seen = append(p.seen, r.Host+" "+r.Header.Get("Authorization"))
	p.mu.Unlock()
	w.WriteHeader(http.StatusForbidden)
}

func (p *recordingProxy) take() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := p.seen
	p.seen = nil
	return seen
}

// TestLocalServerBypassesProxy runs in a child process because net/http reads
// the proxy variables once. Documentation addresses stand in for LAN ones: the
// child claims 192.0.2.5 as its own and dials the loopback fixture for it.
func TestLocalServerBypassesProxy(t *testing.T) {
	if os.Getenv("LLMTOP_PROXY_TEST_CHILD") == "1" {
		testLocalServerBypassesProxy(t)
		return
	}
	proxy := &recordingProxy{}
	psrv := httptest.NewServer(proxy)
	defer psrv.Close()
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, strings.Join(proxy.take(), "\n"))
	}))
	defer control.Close()

	cmd := exec.Command(os.Args[0], "-test.run=^TestLocalServerBypassesProxy$", "-test.v")
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(strings.ToUpper(kv), "=")
		if !slices.Contains([]string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "REQUEST_METHOD"}, name) {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "LLMTOP_PROXY_TEST_CHILD=1", "HTTP_PROXY="+psrv.URL, "LLMTOP_PROXY_TEST_CONTROL="+control.URL)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
}

func testLocalServerBypassesProxy(t *testing.T) {
	proxied := func() string {
		resp, err := http.Get(os.Getenv("LLMTOP_PROXY_TEST_CONTROL")) // loopback, so never proxied
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			_, _ = fmt.Fprint(w, `{"service":"strata","status":"ok","loaded":true}`)
		case "/v1/models":
			_, _ = fmt.Fprint(w, `{"data":[{"id":"voice"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	proxyURL, err := url.Parse(os.Getenv("HTTP_PROXY"))
	if err != nil {
		t.Fatal(err)
	}
	http.DefaultTransport.(*http.Transport).DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != proxyURL.Host && !strings.HasPrefix(addr, "127.0.0.1:") {
			addr = srv.Listener.Addr().String()
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}

	prev, prevZone := isLocalIP, isZoneIP
	defer func() { isLocalIP, isZoneIP = prev, prevZone }()
	owned := func(ip net.IP) bool { return ip.Equal(net.ParseIP("192.0.2.5")) || ip.Equal(net.ParseIP("fe80::5")) }
	isLocalIP = owned
	isZoneIP = func(ip net.IP, zone string) bool { return zone == "alpha" && owned(ip) }

	for _, kind := range Kinds() {
		t.Run("own address "+kind, func(t *testing.T) {
			got := Discover(nil, Adapters(), []StaticEndpoint{{URL: "http://" + ownAddr, Kind: kind, APIKey: proxyKey}})
			if len(got) != 1 {
				t.Fatalf("discovered %+v", got)
			}
			s := got[0].Fetch(t.Context(), false)
			if seen := proxied(); seen != "" {
				t.Errorf("proxy received %q", seen)
			}
			if s.Status != model.StatusOK {
				t.Errorf("status = %s, want ok", s.Status)
			}
		})
		// The proxy stays in use for an address this machine does not have.
		t.Run("other address "+kind, func(t *testing.T) {
			got := Discover(nil, Adapters(), []StaticEndpoint{{URL: "http://" + foreignAddr, Kind: kind}})
			s := got[0].Fetch(t.Context(), false)
			if seen := proxied(); !strings.HasPrefix(seen, foreignAddr) {
				t.Errorf("proxy received %q, want a request for %s", seen, foreignAddr)
			}
			if s.Status != model.StatusUnreachable {
				t.Errorf("status = %s, want unreachable from the proxy's 403", s.Status)
			}
		})
	}

	for _, tc := range []struct {
		host   string
		direct bool
	}{
		{"LOCALHOST", true},
		{"0.0.0.0", true},
		{"[::]", true},
		{"[::ffff:192.0.2.5]", true},
		{"[fe80::5%25alpha]", true},
		// 192.0.2.5 and fe80::5 are on alpha. The same link-local address on
		// another link, or with no link named, is a different machine's.
		{"[fe80::5%25bravo]", false},
		{"[fe80::5]", false},
		{"[fe80::9%25alpha]", false},
		{"alpha.example.com", false},
		{"192.0.2.5.example.com", false},
	} {
		t.Run(tc.host, func(t *testing.T) {
			got := Discover(nil, Adapters(), []StaticEndpoint{{URL: "http://" + tc.host + ":8081", Kind: "openai", APIKey: proxyKey}})
			s := got[0].Fetch(t.Context(), false)
			if seen := proxied(); (seen == "") != tc.direct {
				t.Errorf("proxy received %q, want direct = %v", seen, tc.direct)
			}
			if (s.Status == model.StatusOK) != tc.direct {
				t.Errorf("status = %s, want direct = %v", s.Status, tc.direct)
			}
		})
	}

	// A listener outlives the removal of the address it was bound to, and the
	// address may then belong to another machine. Finding the process says
	// nothing about where a request to that address goes.
	t.Run("scanned listener", func(t *testing.T) {
		adapters := []Adapter{boundListener{newModelList("openai", nil)}}
		table := map[int32]procs.ProcInfo{7: {PID: 7}}
		static := []StaticEndpoint{{URL: "http://" + ownAddr, Kind: "openai", APIKey: proxyKey}}
		for _, tc := range []struct {
			name  string
			local func(net.IP) bool
			want  string
		}{
			{"address present", owned, ""},
			{"address moved away", func(net.IP) bool { return false }, ownAddr + " Bearer " + proxyKey},
		} {
			t.Run(tc.name, func(t *testing.T) {
				isLocalIP = tc.local
				defer func() { isLocalIP = owned }()
				got := Discover(table, adapters, static)
				if len(got) != 1 || got[0].PID != 7 || got[0].APIKey != proxyKey {
					t.Fatalf("discovered %+v", got)
				}
				got[0].Fetch(t.Context(), false)
				if seen := proxied(); seen != tc.want {
					t.Errorf("proxy received %q, want %q", seen, tc.want)
				}
			})
		}
	})
}

// boundListener reports a listener on ownAddr whether or not the machine still
// has that address, as the socket table does.
type boundListener struct{ *modelList }

func (boundListener) Detect(procs.ProcInfo) (string, bool) { return "http://" + ownAddr, true }

// Loopback is the one interface every test host has, so it stands in for the
// link: the lookup does not depend on the kind of address.
func TestIsZoneIP(t *testing.T) {
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(ifaces, func(i net.Interface) bool { return i.Flags&net.FlagLoopback != 0 })
	if i < 0 {
		t.Fatal("no loopback interface")
	}
	lo := ifaces[i]
	own, other := net.ParseIP("127.0.0.1"), net.ParseIP("192.0.2.9")
	for _, tc := range []struct {
		ip   net.IP
		zone string
		want bool
	}{
		{own, lo.Name, true},
		{own, strconv.Itoa(lo.Index), true},
		{other, lo.Name, false},
		{own, "", false},
		{own, "no-such-link", false},
		{own, "0", false},
		{own, "+" + strconv.Itoa(lo.Index), false},
	} {
		if got := isZoneIP(tc.ip, tc.zone); got != tc.want {
			t.Errorf("isZoneIP(%s, %q) = %v, want %v", tc.ip, tc.zone, got, tc.want)
		}
	}
}
