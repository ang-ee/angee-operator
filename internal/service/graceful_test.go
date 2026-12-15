package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ang-ee/angee-operator/internal/manifest"
	"github.com/ang-ee/angee-operator/internal/runtime"
	"github.com/ang-ee/angee-operator/internal/runtime/compose"
	"github.com/ang-ee/angee-operator/internal/runtime/proccompose"
)

type lifecycleRunner func(name string, args []string, input []byte) ([]byte, error)

func (run lifecycleRunner) Run(_ context.Context, _ string, _ []string, name string, args ...string) ([]byte, error) {
	return run(name, args, nil)
}

func (run lifecycleRunner) RunInput(_ context.Context, _ string, _ []string, input []byte, name string, args ...string) ([]byte, error) {
	return run(name, args, input)
}

func TestStackDownConfirmsLocalsBeforeCompose(t *testing.T) {
	for _, outcome := range []string{"drained", "down error after drain", "still running", "removed worker still running", "unreadable", "missing file", "other listener", "other project"} {
		t.Run(outcome, func(t *testing.T) {
			var down, confirmed, composeDown atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/live":
					if outcome == "other listener" {
						http.NotFound(w, r)
						return
					}
					io.WriteString(w, `{"status":"alive"}`)
				case "/project/state":
					if outcome == "other project" {
						io.WriteString(w, `{"fileNames":["/elsewhere/process-compose.yaml"]}`)
						return
					}
					io.WriteString(w, "{}")
				case "/processes":
					switch {
					case !down.Load() || outcome == "still running" || outcome == "missing file":
						io.WriteString(w, `{"data":[{"name":"worker","status":"Running","is_running":true}]}`)
					case outcome == "removed worker still running":
						io.WriteString(w, `{"data":[{"name":"worker","status":"Completed"},{"name":"old","status":"Terminating"}]}`)
					case outcome == "unreadable":
						w.WriteHeader(http.StatusInternalServerError)
					default:
						confirmed.Store(true)
						io.WriteString(w, `{"data":[{"name":"worker","status":"Completed"}]}`)
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			root := logsStack(t, server.Listener.Addr().(*net.TCPAddr).Port, map[string]manifest.Service{
				"db":     {Runtime: manifest.RuntimeContainer, Image: "database"},
				"worker": {Runtime: manifest.RuntimeLocal, Command: []string{"worker"}},
			})
			if outcome == "missing file" {
				if err := os.Remove(filepath.Join(root, "process-compose.yaml")); err != nil {
					t.Fatal(err)
				}
			}
			if outcome == "other project" {
				if err := os.WriteFile(filepath.Join(root, ".env"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			runner := lifecycleRunner(func(name string, args []string, _ []byte) ([]byte, error) {
				if !slices.Contains(args, "down") {
					t.Fatalf("unexpected %s %v", name, args)
				}
				if name == "process-compose" {
					down.Store(true)
					if outcome == "down error after drain" {
						return nil, io.EOF
					}
				} else {
					composeDown.Store(true)
					if !confirmed.Load() {
						t.Error("compose down ran before confirmation")
					}
				}
				return nil, nil
			})
			p, err := NewWithBackends(root, compose.Backend{Runner: runner}, proccompose.Backend{Runner: runner})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			err = p.StackDown(ctx)
			wantSuccess := outcome == "drained" || outcome == "down error after drain"
			wantDown := outcome != "other listener" && outcome != "other project"
			if down.Load() != wantDown || composeDown.Load() != wantSuccess || (err == nil) != wantSuccess {
				t.Fatalf("local down %v, compose down %v, error %v", down.Load(), composeDown.Load(), err)
			}
			if !wantSuccess {
				port := server.Listener.Addr().(*net.TCPAddr).Port
				for _, hint := range []string{"127.0.0.1:" + strconv.Itoa(port), "Compose services running", "docker compose", "docker-compose.yaml", " down"} {
					if !strings.Contains(err.Error(), hint) {
						t.Errorf("missing %q in %v", hint, err)
					}
				}
				if strings.Contains(err.Error(), "--env-file") != (outcome == "other project") {
					t.Errorf("manual command should use only an existing env file: %v", err)
				}
			}
		})
	}
}

func TestServiceStartUsesResolvedDefinitionAndPreflightsBothRuntimes(t *testing.T) {
	for _, state := range []string{"missing", "stopping", "vanished", "loaded"} {
		t.Run(state, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /project/state":
					io.WriteString(w, "{}")
				case "GET /process/worker":
					if state == "missing" {
						http.NotFound(w, r)
						return
					}
					if state == "stopping" {
						io.WriteString(w, `{"status":"Terminating"}`)
						return
					}
					io.WriteString(w, `{"status":"Disabled"}`)
				case "GET /process/info/worker":
					if state == "vanished" {
						http.NotFound(w, r)
						return
					}
					io.WriteString(w, `{"name":"worker","disabled":true,"shutDownParams":{"shutDownTimeout":10,"signal":15}}`)
				case "POST /process":
					posts.Add(1)
					data, err := io.ReadAll(r.Body)
					if err != nil || !bytes.Contains(data, []byte("VALUE=resolved-value")) || bytes.Contains(data, []byte("${")) {
						t.Error("native update did not have the resolved environment")
					}
					io.WriteString(w, "{}")
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			root := t.TempDir()
			t.Setenv("START_VALUE", "resolved-value")
			stack := &manifest.Stack{
				Version: manifest.VersionCurrent, Kind: manifest.KindStack, Name: "start",
				Ports:          map[string]manifest.Port{"process_compose": {Value: server.Listener.Addr().(*net.TCPAddr).Port}},
				SecretsBackend: manifest.SecretsBackend{Type: "env-file", Path: ".env"},
				Secrets:        map[string]manifest.Secret{"start": {Required: true, Import: "env:START_VALUE"}},
				Services: map[string]manifest.Service{
					"db":     {Runtime: manifest.RuntimeContainer, Image: "database"},
					"worker": {Runtime: manifest.RuntimeLocal, Command: []string{"worker"}, Env: map[string]string{"VALUE": "${secret.start}"}},
				},
			}
			if err := manifest.SaveFile(manifest.Path(root), stack); err != nil {
				t.Fatal(err)
			}
			var mutations []string
			runner := lifecycleRunner(func(name string, args []string, input []byte) ([]byte, error) {
				if name == "docker" {
					if !bytes.Contains(input, []byte("image: database")) {
						t.Error("Docker did not receive the compiled configuration")
					}
					if slices.Contains(args, "ps") {
						return []byte(`{"Service":"db","State":"exited"}`), nil
					}
				}
				mutations = append(mutations, name)
				return nil, nil
			})
			p, err := NewWithBackends(root, compose.Backend{Runner: runner}, proccompose.Backend{Runner: runner})
			if err != nil {
				t.Fatal(err)
			}
			err = p.ServiceStart(t.Context(), []string{"db", "worker"})
			if state == "vanished" {
				var op *OperationError
				if !errors.As(err, &op) || op.Code != CodeConflict || !strings.Contains(err.Error(), "retry") || posts.Load() != 0 {
					t.Fatalf("expected retryable conflict during update, got %v, posts %d", err, posts.Load())
				}
				return
			}
			if state == "stopping" {
				var op *OperationError
				if !errors.As(err, &op) || op.Code != CodeConflict || len(mutations) != 0 || posts.Load() != 0 {
					t.Fatalf("stopping: mutations %v posts %d err %v", mutations, posts.Load(), err)
				}
				return
			}
			if state == "missing" {
				var absent *runtime.ProcessNotLoadedError
				if !errors.As(err, &absent) || len(mutations) != 0 || posts.Load() != 0 {
					t.Fatalf("missing name: mutations %v posts %d err %v", mutations, posts.Load(), err)
				}
				return
			}
			if err != nil || !slices.Equal(mutations, []string{"docker", "process-compose"}) || posts.Load() != 1 {
				t.Fatalf("mutations %v posts %d err %v", mutations, posts.Load(), err)
			}
			disk, err := os.ReadFile(filepath.Join(root, "process-compose.yaml"))
			if err != nil || !bytes.Contains(disk, []byte("${ANGEE_SECRET_START}")) || bytes.Contains(disk, []byte("resolved-value")) {
				t.Errorf("disk configuration did not keep the placeholder: %v", err)
			}
		})
	}
}
