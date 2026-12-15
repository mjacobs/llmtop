package llm

import (
	"context"
	"maps"
	"sort"
	"strings"

	"github.com/mjacobs/llmtop/internal/model"
	"github.com/mjacobs/llmtop/internal/procs"
)

type Discovered struct {
	Endpoint string
	PID      int32 // 0 when declared via static config only
	Adapter  Adapter
	// APIKey, when non-empty, is sent as "Authorization: Bearer <APIKey>"
	// on requests to Endpoint (see StaticEndpoint).
	APIKey string
	// SleepIdle mirrors StaticEndpoint.SleepIdle for PID-less entries: the
	// adapter has no cmdline to detect --sleep-idle-seconds from, so this is
	// how the sleep-idle gate gets armed for them. Always false for
	// process-discovered entries (the adapter arms itself from the cmdline).
	SleepIdle bool
}

// Fetch polls the server through its adapter. gpuActive is FetchHint.GPUActive.
func (d Discovered) Fetch(ctx context.Context, gpuActive bool) model.LLMServer {
	if d.PID != 0 {
		ctx = withScannedServer(ctx)
	}
	return d.Adapter.Fetch(ctx, d.Endpoint, FetchHint{GPUActive: gpuActive, APIKey: d.APIKey, SleepIdle: d.SleepIdle})
}

// StaticEndpoint is an LLM server declared in config because the process
// scan cannot see it (a container, say), or a scanned server's URL listed
// again to carry its api_key. Kind names the engine behind the URL so the
// right adapter queries it — a vLLM server polled with the llama.cpp adapter
// reports nothing useful. Empty Kind means llama.cpp, which is what the key
// defaulted to before engines other than llama.cpp were supported. APIKey is
// the optional api_key for a server started with llama-server's own
// --api-key. SleepIdle says the server runs with --sleep-idle-seconds, which
// a URL with no backing process has no cmdline to reveal.
type StaticEndpoint struct {
	URL       string
	Kind      string
	APIKey    string
	SleepIdle bool
}

// Discover merges process-scan detections with static config endpoints. A
// static entry whose URL matches a process-scan hit does not add a second
// server. It supplies credentials and selects the adapter when discovery
// identified only a generic model-list listener.
func Discover(table map[int32]procs.ProcInfo, adapters []Adapter, static []StaticEndpoint) []Discovered {
	configured := configuredEndpoints(static, adapters)
	byEP := maps.Clone(configured)
	for _, info := range table {
		for _, a := range adapters {
			if ep, ok := a.Detect(info); ok {
				ep = normalizeEndpoint(ep)
				// Keep the entry with a real PID; on a scan-vs-scan
				// collision, deterministically keep the smaller PID.
				if prev, dup := byEP[ep]; !dup || prev.PID == 0 || (info.PID != 0 && info.PID < prev.PID) {
					d := configured[ep]
					if _, generic := a.(*modelList); !generic || d.Adapter == nil {
						d.Adapter = a
					} else if llama, ok := d.Adapter.(*LlamaCpp); ok {
						// The renamed process bypassed LlamaCpp.Detect.
						llama.setSleepIdle(ep, d.SleepIdle || sleepIdleFromCmdline(info.Cmdline))
					}
					d.Endpoint = ep
					d.PID = info.PID
					d.SleepIdle = false // already handled by process discovery
					byEP[ep] = d
				}
				break
			}
		}
	}
	out := make([]Discovered, 0, len(byEP))
	for _, d := range byEP {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Endpoint < out[j].Endpoint })
	return out
}

// Keep the first configured adapter and the first nonempty key for each URL.
func configuredEndpoints(static []StaticEndpoint, adapters []Adapter) map[string]Discovered {
	out := make(map[string]Discovered, len(static))
	for _, se := range static {
		ep := normalizeEndpoint(se.URL)
		if d, ok := out[ep]; ok {
			if d.APIKey == "" && se.APIKey != "" {
				d.APIKey = se.APIKey
				out[ep] = d
			}
		} else if a := adapterForKind(adapters, se.Kind); a != nil {
			out[ep] = Discovered{Endpoint: ep, Adapter: a, APIKey: se.APIKey, SleepIdle: se.SleepIdle}
		}
	}
	return out
}

// adapterForKind picks the adapter that speaks kind's API. An empty kind
// means llama.cpp, falling back to the first adapter when llama.cpp is not
// among them (a single-adapter setup has nothing to disambiguate). A kind
// no adapter serves yields nil, and the endpoint is dropped rather than
// queried with the wrong API.
func adapterForKind(adapters []Adapter, kind string) Adapter {
	for _, a := range adapters {
		if a.Kind() == kind || (kind == "" && a.Kind() == KindLlamaCpp) {
			return a
		}
	}
	if kind == "" && len(adapters) > 0 {
		return adapters[0]
	}
	return nil
}

func normalizeEndpoint(ep string) string { return strings.TrimRight(ep, "/") }
