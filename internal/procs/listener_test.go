package procs

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScopedIPv6Listener(t *testing.T) {
	dir := t.TempDir()
	const address = "fe80::1234"
	raw := net.ParseIP(address).To16()
	ifaces := hex.EncodeToString(raw) + " 02 40 20 80 alpha\n"
	for i := 0; i < len(raw); i += 4 {
		binary.NativeEndian.PutUint32(raw[i:], binary.BigEndian.Uint32(raw[i:]))
	}
	field := strings.ToUpper(hex.EncodeToString(raw)) + ":1F91"
	if err := os.WriteFile(filepath.Join(dir, "if_inet6"), []byte(ifaces), 0600); err != nil {
		t.Fatal(err)
	}
	// Match the owned inode against the synthetic TCP tables.
	if err := os.WriteFile(filepath.Join(dir, "tcp6"), []byte("0: "+field+" remote 0A queue timer retrans uid timeout 1234\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sockets := map[string]bool{"1234": true}
	ep, ok := listenerForSockets(dir, sockets)
	if !ok {
		t.Fatal("single link-local listener missing")
	}
	req, err := http.NewRequest(http.MethodGet, ep+"/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := req.URL.Hostname(); got != address+"%alpha" || req.URL.Port() != "8081" {
		t.Fatalf("poll URL %q has host %q, want %s%%alpha on port 8081", ep, got, address)
	}
	// Run a real HTTP request while routing only the expected scoped dial
	// to the loopback fixture. No link-local interface is needed on the host.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	transport := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "[fe80::1234%alpha]:8081" {
			t.Errorf("dial target = %q", addr)
		}
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, srv.Listener.Addr().String())
	}}
	defer transport.CloseIdleConnections()
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("model-list request returned %d", resp.StatusCode)
	}
	for _, table := range []string{"", ifaces + strings.ReplaceAll(ifaces, "alpha", "bravo")} {
		if err := os.WriteFile(filepath.Join(dir, "if_inet6"), []byte(table), 0600); err != nil {
			t.Fatal(err)
		}
		if ep, ok := listenerForSockets(dir, sockets); ok {
			t.Errorf("missing or ambiguous scope emitted %q", ep)
		}
	}
}
