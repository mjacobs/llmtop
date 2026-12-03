package procs

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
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

func TestProcessSearchPath(t *testing.T) {
	dir := t.TempDir()
	if _, ok := processSearchPath(dir); ok {
		t.Fatal("missing environment supplied a search path")
	}
	for _, tc := range []struct {
		name, env, want string
		ok              bool
	}{
		{"absent", "NOT_PATH=/alpha\x00", "", false},
		{"empty", "PATH=\x00", "", true},
		{"after long entry", "NOTE=" + strings.Repeat("x", 9000) + "PATH=ignored\x00PATH=/alpha::../bravo\x00MORE=ignored\x00", "/alpha::../bravo", true},
		{"unterminated", "PATH=/alpha", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(dir, "environ"), []byte(tc.env), 0600); err != nil {
				t.Fatal(err)
			}
			got, ok := processSearchPath(dir)
			if ok != tc.ok || (ok && got != tc.want) {
				t.Fatalf("PATH = %q, %v; want %q, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestExcludedByExecuteBits(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	owner := strconv.Itoa(os.Getuid())
	other := strconv.Itoa(os.Getuid() + 1)
	for _, tc := range []struct {
		name, uid, effective, caps string
		mode                       os.FileMode
		excluded                   bool
	}{
		{"owner denied despite other execute", owner, owner, "0", 0601, true},
		{"owner allowed", owner, owner, "0", 0700, false},
		{"nonowner denied by group and other", other, other, "0", 0700, true},
		{"possible group or ACL grant", other, other, "0", 0610, false},
		{"possible other grant", other, other, "0", 0601, false},
		{"changed credentials", owner, other, "0", 0601, false},
		{"effective capability", owner, owner, "2", 0601, false},
		{"missing capability evidence", owner, owner, "", 0601, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.Chmod(path, tc.mode); err != nil {
				t.Fatal(err)
			}
			file, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			status := fmt.Sprintf("Uid:\t%s\t%s\t%s\t%s\nCapEff:\t%s\n", tc.uid, tc.effective, tc.effective, tc.effective, tc.caps)
			if err := os.WriteFile(filepath.Join(dir, "status"), []byte(status), 0600); err != nil {
				t.Fatal(err)
			}
			if got := excludedByExecuteBits(dir, file); got != tc.excluded {
				t.Errorf("excluded = %t, want %t", got, tc.excluded)
			}
		})
	}
}
