package platformclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ang-ee/angee-operator/api"
	"github.com/ang-ee/angee-operator/internal/logctx"
	"github.com/ang-ee/angee-operator/internal/service"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type synchronizedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

type notifyReadCloser struct {
	io.Reader
	closed chan struct{}
	once   sync.Once
}

type pipeListener struct {
	connections chan net.Conn
	closed      chan struct{}
	once        sync.Once
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

func newPipeListener() *pipeListener {
	return &pipeListener{connections: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case connection := <-l.connections:
		return connection, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

func (l *pipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.connections <- server:
		return client, nil
	case <-ctx.Done():
		_ = client.Close()
		_ = server.Close()
		return nil, ctx.Err()
	case <-l.closed:
		_ = client.Close()
		_ = server.Close()
		return nil, net.ErrClosed
	}
}

func (r *notifyReadCloser) Close() error {
	r.once.Do(func() { close(r.closed) })
	return nil
}

func (b *synchronizedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *synchronizedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestDoJSONTracesRedactedURL(t *testing.T) {
	var logs bytes.Buffer
	ctx := logctx.With(t.Context(), slog.New(logctx.NewCLIHandler(&logs, slog.LevelDebug)))
	client := &RemoteClient{
		baseURL: "https://user:password@example.invalid",
		client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusNoContent,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})},
	}
	if err := client.doJSON(ctx, http.MethodGet, "/trace", nil, nil, nil); err != nil {
		t.Fatalf("doJSON() error = %v", err)
	}
	got := logs.String()
	if !strings.Contains(got, "http GET https://***@example.invalid/trace") ||
		!strings.Contains(got, "http finished status=204 duration=") {
		t.Fatalf("trace output = %q", got)
	}
	if strings.Contains(got, "user") || strings.Contains(got, "password") {
		t.Fatalf("trace output leaked URL userinfo: %q", got)
	}
}

func TestNonStreamingRequestTimeout(t *testing.T) {
	t.Setenv("ANGEE_OPERATOR_TIMEOUT", "20ms")
	listener := newPipeListener()
	server := &httptest.Server{
		Listener: listener,
		Config: &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		})},
	}
	server.Start()
	defer server.Close()

	client := New(server.URL)
	client.client.Transport = &http.Transport{DialContext: listener.DialContext}
	if client.client.Timeout != 20*time.Millisecond {
		t.Fatalf("request client timeout = %s, want 20ms", client.client.Timeout)
	}
	if client.streamClient.Timeout != 0 {
		t.Fatalf("stream client timeout = %s, want disabled", client.streamClient.Timeout)
	}
	started := time.Now()
	err := client.doJSON(t.Context(), http.MethodGet, "/stall", nil, nil, nil)
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("doJSON() took %s, want bounded failure", elapsed)
	}
	want := "operator request GET /stall timed out after 20ms (ANGEE_OPERATOR_TIMEOUT)"
	if err == nil || err.Error() != want {
		t.Fatalf("doJSON() error = %v, want %q", err, want)
	}
}

func TestStreamTraceCompletesWhenConsumerCancels(t *testing.T) {
	var logs synchronizedBuffer
	baseCtx := logctx.With(t.Context(), slog.New(logctx.NewCLIHandler(&logs, slog.LevelDebug)))
	ctx, cancel := context.WithCancel(baseCtx)
	bodyClosed := make(chan struct{})
	client := &RemoteClient{
		baseURL: "https://example.invalid",
		client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body: &notifyReadCloser{
					Reader: strings.NewReader("unconsumed line\n"),
					closed: bodyClosed,
				},
			}, nil
		})},
	}
	ch, err := client.stream(ctx, "/stream", nil)
	if err != nil {
		t.Fatalf("stream() error = %v", err)
	}
	cancel()
	select {
	case <-bodyClosed:
	case <-time.After(time.Second):
		t.Fatal("stream body was not closed after consumer cancellation")
	}
	if _, ok := <-ch; ok {
		t.Fatal("stream returned an unexpected line after cancellation")
	}
	got := logs.String()
	if !strings.Contains(got, "http finished status=200 duration=") || !strings.Contains(got, "context canceled") {
		t.Fatalf("trace output = %q, want canceled completion", got)
	}
}

// StackLogsLimited keeps the operator's /stack/logs read, which takes no byte
// limit, within maxBytes as the local platform does: the newest whole lines
// behind one marker (#118).
func TestStackLogsLimitedKeepsTheNewestWholeLines(t *testing.T) {
	const read = "api    | api-1\napi    | api-2\nworker | worker-1\n"
	client := &RemoteClient{
		baseURL: "https://example.invalid",
		client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/stack/logs" || req.URL.Query().Get("tail") != "50" {
				t.Errorf("request = %s, want /stack/logs?tail=50", req.URL)
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(read))}, nil
		})},
	}
	for maxBytes, want := range map[int]string{
		0:  read,
		45: "[truncated]\napi    | api-2\nworker | worker-1\n",
		40: "[truncated]\nworker | worker-1\n",
	} {
		logs, err := client.StackLogsLimited(t.Context(), []string{"api", "worker"}, false, 50, maxBytes)
		if err != nil {
			t.Fatalf("StackLogsLimited(%d bytes) error = %v", maxBytes, err)
		}
		var got strings.Builder
		for chunk := range logs {
			got.WriteString(chunk)
		}
		if got.String() != want {
			t.Errorf("StackLogsLimited(%d bytes) = %q, want %q", maxBytes, got.String(), want)
		}
	}
}

func TestOperatorHTTPErrorPreservesStatusAndFields(t *testing.T) {
	body, err := json.Marshal(api.ErrorResponse{
		Error:     `workspace "missing" is not declared`,
		Code:      "NOT_FOUND",
		Workspace: "missing",
	})
	if err != nil {
		t.Fatalf("Marshal(ErrorResponse) error = %v", err)
	}

	err = operatorHTTPError(http.StatusNotFound, body)
	var notFound *RemoteNotFound
	if !errors.As(err, &notFound) {
		t.Fatalf("operatorHTTPError() = %T, want RemoteNotFound", err)
	}
	if notFound.Status != http.StatusNotFound || notFound.Body.Code != "NOT_FOUND" || notFound.Body.Workspace != "missing" {
		t.Fatalf("RemoteNotFound = %#v", notFound)
	}
	if got := err.Error(); !strings.Contains(got, "HTTP 404") || !strings.Contains(got, `workspace "missing" is not declared`) {
		t.Fatalf("error string = %q, want status and message", got)
	}
}

func TestServiceStartBatchCompatibility(t *testing.T) {
	for _, scenario := range []string{"old operator", "batch not found"} {
		t.Run(scenario, func(t *testing.T) {
			mux := http.NewServeMux()
			// The legacy mux matches /services/start only for PATCH.
			mux.HandleFunc("PATCH /services/{name}", http.NotFound)
			var started []string
			mux.HandleFunc("POST /services/{name}/start", func(w http.ResponseWriter, r *http.Request) {
				started = append(started, r.PathValue("name"))
				w.WriteHeader(http.StatusNoContent)
			})
			if scenario == "batch not found" {
				mux.HandleFunc("POST /services/start", func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, `{"error":"unknown service"}`, http.StatusNotFound)
				})
			}
			server := httptest.NewServer(mux)
			names := []string{"db", "worker"}
			err := New(server.URL).ServiceStart(t.Context(), names)
			server.Close()
			if scenario == "old operator" {
				if err != nil || !reflect.DeepEqual(started, names) {
					t.Fatalf("legacy starts %v, error %v", started, err)
				}
			} else {
				var missing *RemoteNotFound
				if !errors.As(err, &missing) || len(started) != 0 {
					t.Fatalf("batch failure started %v, error %v", started, err)
				}
			}
		})
	}
}

func TestServiceUpdateFromTemplateUsesDedicatedRoute(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.EscapedPath() != "/services/agent%2Fone/template/update" {
			t.Fatalf("request = %s %s", r.Method, r.URL.EscapedPath())
		}
		var req api.ServiceUpdateTemplateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("Decode(request): %v", err)
		}
		if !req.DryRun || !req.Overwrite || req.Inputs["mode"] != "oauth" {
			t.Fatalf("request body = %#v", req)
		}
		_ = json.NewEncoder(w).Encode(api.ServiceTemplateUpdateResult{Name: "agent/one", Changed: true})
	}))
	defer server.Close()

	client := New(server.URL)
	result, err := client.ServiceUpdateFromTemplate(context.Background(), "agent/one", api.ServiceUpdateTemplateRequest{
		Inputs: map[string]string{"mode": "oauth"}, DryRun: true, Overwrite: true,
	})
	if err != nil {
		t.Fatalf("ServiceUpdateFromTemplate: %v", err)
	}
	if result.Name != "agent/one" || !result.Changed {
		t.Fatalf("result = %#v", result)
	}
}

// The operator answers 200 for a repair that ran, failed slots included; the
// client rebuilds the error from the result so a remote repair fails like a
// local one, and passes a repair that could not run through as an error.
func TestWorkspaceRepairRebuildsFailureFromResult(t *testing.T) {
	result := api.WorkspaceRepairResult{Workspace: "feature/one", OK: true, Slots: []api.WorkspaceRepairSlot{
		{Slot: "app", Action: api.WorkspaceRepairOK, Reason: "clean"},
	}}
	status := http.StatusOK
	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.EscapedPath() != "/workspaces/feature%2Fone/repair" {
			t.Fatalf("request = %s %s, want POST /workspaces/feature%%2Fone/repair", req.Method, req.URL.EscapedPath())
		}
		w.WriteHeader(status)
		if status != http.StatusOK {
			_ = json.NewEncoder(w).Encode(api.ErrorResponse{Code: "NOT_FOUND", Workspace: "feature/one", Error: `workspace "feature/one" is not declared`})
			return
		}
		_ = json.NewEncoder(w).Encode(result)
	})
	client := New("http://operator.test")
	client.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		return recorder.Result(), nil
	})

	got, err := client.WorkspaceRepair(t.Context(), "feature/one")
	if err != nil || !reflect.DeepEqual(got, result) {
		t.Fatalf("WorkspaceRepair() = %+v, %v; want %+v", got, err, result)
	}

	result.OK = false
	result.Slots = append(result.Slots, api.WorkspaceRepairSlot{Slot: "lib", Action: api.WorkspaceRepairFailed, Reason: "clone failed"})
	got, err = client.WorkspaceRepair(t.Context(), "feature/one")
	var repairErr *service.WorkspaceRepairError
	if !errors.As(err, &repairErr) || len(repairErr.Failed) != 1 || repairErr.Failed[0].Slot != "lib" || !reflect.DeepEqual(got, result) {
		t.Fatalf("WorkspaceRepair() with a failed slot = %+v, %v; want the result and a *WorkspaceRepairError for lib", got, err)
	}

	status = http.StatusNotFound
	var notFound *RemoteNotFound
	if got, err := client.WorkspaceRepair(t.Context(), "feature/one"); !errors.As(err, &notFound) || len(got.Slots) != 0 {
		t.Fatalf("WorkspaceRepair() of an undeclared workspace = %+v, %v; want RemoteNotFound and no result", got, err)
	}
}

func TestTemplateInputsMethods(t *testing.T) {
	cases := []struct {
		name string
		path string
		call func(*RemoteClient) (api.TemplateInputsResponse, error)
	}{
		{"stack", "/stack/template-inputs", func(client *RemoteClient) (api.TemplateInputsResponse, error) {
			return client.StackTemplateInputs(t.Context())
		}},
		{"workspace", "/workspaces/feature%2Fone/template-inputs", func(client *RemoteClient) (api.TemplateInputsResponse, error) {
			return client.WorkspaceTemplateInputs(t.Context(), "feature/one")
		}},
		{"service", "/services/agent%2Fone/template-inputs", func(client *RemoteClient) (api.TemplateInputsResponse, error) {
			return client.ServiceTemplateInputs(t.Context(), "agent/one")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := api.TemplateInputsResponse{
				Target: tc.name,
				Template: api.TemplateDescriptor{Ref: "templates/example", Inputs: []api.TemplateInputDescriptor{
					{Name: "topic", Question: true}, {Name: "token", Question: true, Secret: true},
				}},
				Recorded: map[string]string{"topic": "recorded"}, Unrecorded: []string{"token"},
			}
			status := http.StatusOK
			handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodGet || req.URL.EscapedPath() != tc.path || req.URL.RawQuery != "" {
					t.Fatalf("request = %s %s, want GET %s", req.Method, req.URL, tc.path)
				}
				w.WriteHeader(status)
				if status != http.StatusOK {
					_ = json.NewEncoder(w).Encode(api.ErrorResponse{Error: "template origin is missing"})
					return
				}
				_ = json.NewEncoder(w).Encode(want)
			})
			client := New("http://operator.test")
			client.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, req)
				return recorder.Result(), nil
			})
			got, err := tc.call(client)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("TemplateInputs() = %+v, %v; want %+v", got, err, want)
			}
			status = http.StatusBadRequest
			if _, err := tc.call(client); err == nil || !strings.Contains(err.Error(), "template origin is missing") {
				t.Fatalf("TemplateInputs() error = %v, want template origin error", err)
			}
		})
	}
}
