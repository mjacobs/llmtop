package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mjacobs/llmtop/internal/model"
	"github.com/mjacobs/llmtop/internal/procs"
)

func metadataClient() *http.Client {
	return &http.Client{
		Timeout: 500 * time.Millisecond,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func getJSON(client *http.Client, ctx context.Context, url, apiKey string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, body, err
}

type modelList struct {
	kind        string
	executables []string
	client      *http.Client
}

func newModelList(kind string, executables []string) *modelList {
	return &modelList{kind: kind, executables: executables, client: metadataClient()}
}

func (a *modelList) Kind() string { return a.kind }

func (a *modelList) Detect(info procs.ProcInfo) (string, bool) {
	if len(info.Cmdline) == 0 {
		return "", false
	}
	name := filepath.Base(info.Cmdline[0])
	if !slices.Contains(a.executables, name) {
		return "", false
	}
	return procs.ListenerEndpoint(info.PID, name)
}

func (a *modelList) Fetch(ctx context.Context, endpoint string, hint FetchHint) model.LLMServer {
	s := model.LLMServer{Kind: a.kind, Endpoint: endpoint, Status: model.StatusUnreachable}
	code, body, err := getJSON(a.client, ctx, endpoint+"/v1/models", hint.APIKey)
	if code == http.StatusServiceUnavailable {
		s.Status = model.StatusLoading
		return s
	}
	var models struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err != nil || code != http.StatusOK || json.Unmarshal(body, &models) != nil || models.Data == nil {
		return s
	}
	var ids []string
	for _, m := range models.Data {
		if m.ID == "" {
			return s
		}
		ids = append(ids, m.ID)
	}
	s.Status = model.StatusOK
	s.Model = strings.Join(ids, ", ")
	return s
}
