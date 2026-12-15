package proccompose

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ang-ee/angee-operator/internal/logctx"
	"github.com/ang-ee/angee-operator/internal/runtime"
)

func TestDownRefusesUnconfirmedDial(t *testing.T) {
	client := controlPlaneClient
	defer func() { controlPlaneClient = client }()
	controlPlaneClient = &http.Client{Transport: supervisorTransport(func(*http.Request) (*http.Response, error) {
		return nil, &net.OpError{Op: "dial", Err: context.DeadlineExceeded}
	})}
	runner := &recordingRunner{}
	target := runtime.Target{ControlPort: 12345, Services: []string{"worker"}}
	if err := (Backend{Runner: runner}).Down(t.Context(), target); !errors.Is(err, context.DeadlineExceeded) || runner.name != "" {
		t.Fatalf("Down on a dial timeout = %v, commands %v", err, runner.args)
	}
}

func TestDownSupervisorExitsDuringConfirmation(t *testing.T) {
	for _, path := range []string{"/project/state", "/processes"} {
		t.Run(path, func(t *testing.T) {
			client := controlPlaneClient
			defer func() { controlPlaneClient = client }()
			runner := &recordingRunner{}
			gone := false
			controlPlaneClient = &http.Client{Transport: supervisorTransport(func(r *http.Request) (*http.Response, error) {
				body := "{}"
				switch r.URL.Path {
				case "/live":
					if gone {
						return nil, syscall.ECONNREFUSED
					}
					body = `{"status":"alive"}`
				case "/project/state":
					if path != "/project/state" {
						break
					}
					fallthrough
				case "/processes":
					gone = true
					return nil, io.EOF
				default:
					t.Fatalf("unexpected %s", r.URL.Path)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			err := (Backend{Runner: runner}).Down(t.Context(), runtime.Target{ControlPort: 12345})
			if err != nil || !gone || hasArg(runner.args, "down") != (path == "/processes") {
				t.Fatalf("Down = %v, gone %v, args %v", err, gone, runner.args)
			}
		})
	}
}

func TestDownConfirmsProcessesMissingFromManifest(t *testing.T) {
	project := newFakeProject("/stack", map[string]processListEntry{"old-worker": {Status: "Running", IsRunning: true}})
	target := runtime.Target{Root: "/stack", ControlPort: project.serve(t)}
	runner := &recordingRunner{}
	if err := (Backend{Runner: runner}).Down(t.Context(), target); err == nil || !hasArg(runner.args, "down") {
		t.Fatalf("Down with a live process and empty selection = %v, command %v", err, runner.args)
	}
}

func TestShutdownOwnership(t *testing.T) {
	for _, tc := range []struct {
		name          string
		live, desired bool
		override      string
		value         any
	}{
		{"enable", false, true, "", nil},
		{"revert", true, false, "", nil},
		{"unchanged", false, false, "", nil},
		{"command", true, true, "shutDownCommand", "private-command"},
		{"keys", false, true, "sendKeys", "private-keys"},
		{"signal", false, true, "signal", float64(2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := newFakeProject("/stack", map[string]processListEntry{"worker": {Status: "Completed"}})
			live := map[string]any{"shutDownTimeout": float64(60), "signal": float64(15)}
			if tc.live {
				live["parentOnly"] = true
			}
			if tc.override != "" {
				live[tc.override] = tc.value
			}
			project.processes["worker"].config["shutDownParams"] = live
			desired := map[string]any{"shutDownTimeout": 60, "signal": 15}
			want := maps.Clone(live)
			if tc.desired {
				desired["parentOnly"] = true
				want["parentOnly"] = true
			} else {
				delete(want, "parentOnly")
			}
			var log bytes.Buffer
			ctx := logctx.With(t.Context(), slog.New(logctx.NewCLIHandler(&log, slog.LevelWarn)))
			target := runtime.Target{ControlPort: project.serve(t)}
			posted, err := (Backend{}).updateProcess(ctx, target, "worker", nil, map[string]any{"shutDownParams": desired})
			if err != nil || (posted == updatePosted) != (tc.live != tc.desired) {
				t.Fatalf("posted %v, error %v", posted, err)
			}
			project.mu.Lock()
			got := project.processes["worker"].config["shutDownParams"]
			project.mu.Unlock()
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("shutdown %v, want %v", got, want)
			}
			warning := log.String()
			if tc.override == "" && warning != "" || tc.override != "" &&
				(!strings.Contains(warning, tc.override) || !strings.Contains(warning, "TERM") ||
					!strings.Contains(warning, "worker") || strings.Contains(warning, "private-")) {
				t.Fatalf("unexpected diagnostic %q", warning)
			}
		})
	}
}

type supervisorTransport func(*http.Request) (*http.Response, error)

func (f supervisorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// No network or wall clock sleeps. Exercise http.Client's timeout as well
// as the request context, with a 60s old grace and a 10s replacement.
func TestNativeMutationDeadline(t *testing.T) {
	for _, outcome := range []string{"40s response", "transport timeout then relaunch", "POST deadline then relaunch", "lost reply then terminal", "deadline"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := controlPlaneClient
				defer func() { controlPlaneClient = client }()
				posts, reads := 0, 0
				start := time.Now()
				controlPlaneClient = &http.Client{Timeout: controlPlaneTimeout, Transport: supervisorTransport(func(r *http.Request) (*http.Response, error) {
					body := "{}"
					switch r.Method + " " + r.URL.Path {
					case "GET /process/info/worker":
						body = `{"command":"old","shutDownParams":{"shutDownTimeout":60,"signal":15}}`
					case "GET /process/worker":
						body = `{"status":"Running","pid":42}`
						if posts > 0 {
							reads++
							if outcome == "POST deadline then relaunch" {
								end, ok := r.Context().Deadline()
								if !ok || end.Sub(start) != 85*time.Second || r.Context().Err() != nil {
									t.Errorf("state read deadline %v, want 10s after POST expiry", end.Sub(start))
									return nil, context.DeadlineExceeded
								}
							}
							switch {
							case outcome == "transport timeout then relaunch" && reads > 2:
								t.Error("confirmation repeated after observing a replacement")
								return &http.Response{StatusCode: 404, Body: http.NoBody}, nil
							case outcome == "lost reply then terminal":
								body = `{"status":"Completed","pid":42}`
							case reads == 1 && outcome != "40s response":
								body = `{"status":"Terminating","pid":42}`
							case outcome != "deadline":
								body = `{"status":"Running","pid":43}`
							}
						}
					case "POST /process":
						posts++
						if end, ok := r.Context().Deadline(); !ok || end.Sub(start) != 75*time.Second {
							t.Errorf("POST budget %s, want 75s", end.Sub(start))
						}
						if outcome == "POST deadline then relaunch" {
							<-r.Context().Done()
							return nil, r.Context().Err()
						}
						select {
						case <-r.Context().Done():
							return nil, r.Context().Err()
						case <-time.After(40 * time.Second):
						}
						if outcome == "transport timeout then relaunch" {
							return nil, context.DeadlineExceeded
						}
						if outcome != "40s response" {
							return nil, io.ErrUnexpectedEOF
						}
					default:
						t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
				})}
				runner := &recordingRunner{}
				target := runtime.Target{ControlPort: 12345, Services: []string{"worker"}, Configuration: []byte(`processes:
  worker: {command: new, shutdown: {timeout_seconds: 10, signal: 15}}
`)}
				err := (Backend{Runner: runner}).Apply(t.Context(), target)
				wantErr := outcome == "lost reply then terminal" || outcome == "deadline"
				if (err != nil) != wantErr || posts != 1 || reads == 0 || runner.name != "" {
					t.Fatalf("err %v, posts %d, state reads %d, commands %v", err, posts, reads, runner.args)
				}
				if outcome == "deadline" && (!errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 75*time.Second) {
					t.Fatalf("reconciliation ended at %s: %v", time.Since(start), err)
				}
				if outcome == "lost reply then terminal" && time.Since(start) != 40*time.Second {
					t.Fatal("kept polling after terminal state")
				}
			})
		})
	}
}

func TestProjectMutationSumsOldGracesAndReconciles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := controlPlaneClient
		defer func() { controlPlaneClient = client }()
		projects, activations := 0, 0
		controlPlaneClient = &http.Client{Timeout: controlPlaneTimeout, Transport: supervisorTransport(func(r *http.Request) (*http.Response, error) {
			var body string
			switch r.Method + " " + r.URL.Path {
			case "GET /processes":
				body = `{"data":[{"name":"worker"},{"name":"web"}]}`
			case "GET /process/info/worker":
				body = `{"shutDownParams":{"shutDownTimeout":70}}`
			case "GET /process/info/web":
				body = `{"shutDownParams":{"shutDownTimeout":10}}`
			case "POST /project":
				projects++
				if end, ok := r.Context().Deadline(); !ok || time.Until(end) != 95*time.Second {
					t.Errorf("project budget %s, want 95s", time.Until(end))
				}
				return nil, io.ErrUnexpectedEOF
			case "GET /process/job":
				body = `{"status":"Disabled"}`
			case "GET /process/info/job":
				body = `{"disabled":true,"command":"run","shutDownParams":{"shutDownTimeout":10}}`
			case "POST /process":
				activations++
				body = `{}`
			default:
				t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		ok, err := (Backend{}).addMissingProcess(t.Context(), runtime.Target{ControlPort: 12345}, "job", map[string]any{"command": "run"})
		if ok != updatePosted || err != nil || projects != 1 || activations != 1 {
			t.Fatalf("posted %v, err %v, projects %d, activations %d", ok, err, projects, activations)
		}
	})
}

func TestMutationResponse(t *testing.T) {
	client := controlPlaneClient
	defer func() { controlPlaneClient = client }()
	for _, tc := range []struct {
		path   string
		status int
		detail string
		retry  bool
	}{
		{"/project", http.StatusBadRequest, "send_keys requires is_interactive", false},
		{"/project", http.StatusMultiStatus, `{"worker":"error"}`, false},
		{"/process", http.StatusBadRequest, `{"error":"no such process: job"}`, true},
		{"/process", http.StatusNoContent, "", false},
	} {
		t.Run(tc.path+" "+http.StatusText(tc.status), func(t *testing.T) {
			controlPlaneClient = &http.Client{Transport: supervisorTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost {
					t.Fatalf("unexpected %s", r.Method)
				}
				body := tc.detail + strings.Repeat(" ", 4096) + "truncated"
				return &http.Response{StatusCode: tc.status, Status: http.StatusText(tc.status), Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			got, err := (Backend{}).postMutation(t.Context(), runtime.Target{ControlPort: 12345}, tc.path, "job", &processListEntry{Name: "job"}, 0, nil)
			if tc.detail != "" {
				if err == nil || !strings.Contains(err.Error(), tc.detail) || strings.Contains(err.Error(), "truncated") {
					t.Fatalf("expected bounded supervisor error, got %v", err)
				}
				var missing *runtime.ProcessNotLoadedError
				if retry := errors.As(err, &missing) && missing.Replacing; retry != tc.retry {
					t.Fatalf("retry = %v for %v", retry, err)
				}
			} else if err != nil || got != updatePosted {
				t.Fatalf("successful response: result %v, error %v", got, err)
			}
		})
	}
}
