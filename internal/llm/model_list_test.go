package llm

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mjacobs/llmtop/internal/model"
	"github.com/mjacobs/llmtop/internal/procs"
)

func TestConfiguredExecutableListener(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux procfs")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Base(exe)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer test" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, `{"data":[{"id":"voice"},{"id":"audio"}]}`)
	}))
	defer srv.Close()
	pid := int32(os.Getpid())
	table := map[int32]procs.ProcInfo{pid: {PID: pid, Cmdline: []string{exe}}}
	if got := Discover(table, Adapters(), nil); len(got) != 0 {
		t.Fatalf("unconfigured process discovered: %+v", got)
	}
	adapters := Adapters(name)
	got := Discover(table, adapters, []StaticEndpoint{{URL: srv.URL, Kind: "openai", APIKey: "test"}})
	if len(got) != 1 || got[0].PID != pid || got[0].Endpoint != srv.URL || got[0].Adapter.Kind() != "openai" {
		t.Fatalf("listener discovery: %+v", got)
	}
	s := got[0].Adapter.Fetch(t.Context(), got[0].Endpoint, FetchHint{APIKey: got[0].APIKey})
	if s.Status != model.StatusOK || s.Model != "voice, audio" || s.Metrics != nil {
		t.Fatalf("model list: %+v", s)
	}

	second := httptest.NewServer(http.NotFoundHandler())
	defer second.Close()
	if got := Discover(table, adapters, nil); len(got) != 0 {
		t.Fatalf("ambiguous listener: %+v", got)
	}
}

func TestModelListResponse(t *testing.T) {
	for _, tc := range []struct{ body, status string }{
		{`{"data":[]}`, model.StatusOK},
		{`{"other":[]}`, model.StatusUnreachable},
		{`{"data":[{}]}`, model.StatusUnreachable},
		{"<html>", model.StatusUnreachable},
	} {
		t.Run(tc.body, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = fmt.Fprint(w, tc.body) }))
			defer srv.Close()
			s := newModelList("audio.cpp", nil).Fetch(t.Context(), srv.URL, FetchHint{})
			if s.Status != tc.status {
				t.Errorf("status = %s, want %s", s.Status, tc.status)
			}
		})
	}
}

func TestModelListenerKeepsConfiguredMetrics(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux procfs")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var scrapes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/models":
			_, _ = fmt.Fprint(w, `{"data":[{"id":"voice"}]}`)
		case "/health":
			w.WriteHeader(http.StatusOK)
		case "/props":
			_, _ = fmt.Fprint(w, workerProps)
		case "/metrics":
			scrapes.Add(1)
			_, _ = fmt.Fprint(w, "llamacpp:predicted_tokens_seconds 12.5\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	pid := int32(os.Getpid())
	for _, tc := range []struct {
		name        string
		kind        string
		cmdline     []string
		sleepIdle   bool
		wantScrapes int32
	}{
		{"metrics enabled", KindLlamaCpp, []string{exe, "--metrics"}, false, metricsIdleGraceTicks + 2},
		{"process sleep flag", KindLlamaCpp, []string{exe, "--sleep-idle-seconds=30"}, false, metricsIdleGraceTicks},
		{"configured sleep guard and default kind", "", []string{exe}, true, metricsIdleGraceTicks},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scrapes.Store(0)
			table := map[int32]procs.ProcInfo{pid: {PID: pid, Cmdline: tc.cmdline}}
			config := []StaticEndpoint{{URL: srv.URL + "/", Kind: tc.kind, APIKey: "test", SleepIdle: tc.sleepIdle}}
			adapters := Adapters(filepath.Base(exe))
			for i := 0; i < metricsIdleGraceTicks+2; i++ {
				got := Discover(table, adapters, config)
				if len(got) != 1 || got[0].PID != pid || got[0].APIKey != "test" {
					t.Fatalf("merged endpoint = %+v", got)
				}
				d := got[0]
				s := d.Adapter.Fetch(t.Context(), d.Endpoint, FetchHint{APIKey: d.APIKey, SleepIdle: d.SleepIdle})
				if s.Kind != KindLlamaCpp || s.Status != model.StatusOK || s.SlotsTotal != 1 || s.Metrics == nil || (i == 0 && s.Metrics.PredictedTPS != 12.5) {
					t.Fatalf("configured metrics and slots missing on poll %d: %+v", i, s)
				}
			}
			if n := scrapes.Load(); n != tc.wantScrapes {
				t.Fatalf("scraped /metrics %d times, want %d", n, tc.wantScrapes)
			}
		})
	}
}

func TestModelListenerLaunchedViaSymlink(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux procfs")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "voice-server")
	if err := os.Symlink(exe, alias); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), alias, "-test.run=^TestSymlinkFixtureProcess$")
	cmd.Env = append(os.Environ(), "LLMTOP_SYMLINK_FIXTURE=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	}()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	pid := int32(cmd.Process.Pid)
	table := map[int32]procs.ProcInfo{pid: {PID: pid, Cmdline: cmd.Args}}
	for _, names := range [][]string{{filepath.Base(alias)}, {filepath.Base(exe)}, {filepath.Base(alias), filepath.Base(exe)}} {
		t.Run(strings.Join(names, "+"), func(t *testing.T) {
			got := Discover(table, Adapters(names...), nil)
			if len(got) != 1 || got[0].PID != pid || got[0].Endpoint != strings.TrimSpace(line) {
				t.Fatalf("symlink-launched server missing: %+v", got)
			}
			s := got[0].Adapter.Fetch(t.Context(), got[0].Endpoint, FetchHint{})
			if s.Status != model.StatusOK || s.Model != "voice" {
				t.Fatalf("model list: %+v", s)
			}
		})
	}
	// The same launch name through PATH also needs a verified file, and a
	// replaced alias must never match its old process just by argv[0].
	t.Setenv("PATH", filepath.Dir(alias))
	table[pid] = procs.ProcInfo{PID: pid, Cmdline: []string{filepath.Base(alias)}}
	if got := Discover(table, Adapters(filepath.Base(alias)), nil); len(got) != 1 || got[0].PID != pid {
		t.Fatalf("PATH alias missing: %+v", got)
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(alias, []byte("replacement"), 0700); err != nil {
		t.Fatal(err)
	}
	if got := Discover(table, Adapters(filepath.Base(alias)), nil); len(got) != 0 {
		t.Fatalf("replaced alias matched the running executable: %+v", got)
	}
}

func TestSymlinkFixtureProcess(t *testing.T) {
	if os.Getenv("LLMTOP_SYMLINK_FIXTURE") != "1" {
		t.Skip("subprocess fixture")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, `{"data":[{"id":"voice"}]}`)
	}))
	defer srv.Close()
	fmt.Println(srv.URL)
	_, _ = io.Copy(io.Discard, os.Stdin)
}
