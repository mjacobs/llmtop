package llm

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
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
