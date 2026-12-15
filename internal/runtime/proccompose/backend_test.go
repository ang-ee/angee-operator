package proccompose

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ang-ee/angee-operator/internal/logctx"
	"github.com/ang-ee/angee-operator/internal/runtime"
)

func TestExecRunnerTracesCommandAndEnvironmentKeys(t *testing.T) {
	var logs bytes.Buffer
	ctx := logctx.With(t.Context(), slog.New(logctx.NewCLIHandler(&logs, slog.LevelDebug)))
	_, err := (ExecRunner{}).Run(ctx, "", []string{"API_TOKEN=env-secret"}, "sh", "-c", "exit 0", "--token", "secret")
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	got := logs.String()
	if !strings.Contains(got, "exec sh -c exit 0 --token ***") ||
		!strings.Contains(got, "env=[API_TOKEN]") ||
		!strings.Contains(got, "exec finished duration=") {
		t.Fatalf("trace output = %q", got)
	}
	if strings.Contains(got, "secret") {
		t.Fatalf("trace output leaked secret data: %q", got)
	}
}

type recordingRunner struct {
	name string
	args []string
}

func TestProcessComposeBinaryPromptsAndInstalls(t *testing.T) {
	installed := false
	backend := Backend{
		Stdin: strings.NewReader("yes\n"),
		LookupPath: func(name string) (string, error) {
			if installed {
				return "/tmp/process-compose", nil
			}
			return "", errors.New("not found")
		},
		GoBinPath: func(context.Context) (string, error) {
			return "", errors.New("no gopath")
		},
		InstallProcessCompose: func(context.Context, io.Writer, io.Writer) error {
			installed = true
			return nil
		},
	}
	var stderr bytes.Buffer
	path, err := backend.processComposeBinary(context.Background(), backend.input(), io.Discard, &stderr, true)
	if err != nil {
		t.Fatalf("processComposeBinary() error = %v", err)
	}
	if path != "/tmp/process-compose" {
		t.Fatalf("path = %q, want /tmp/process-compose", path)
	}
	if !installed {
		t.Fatal("installer was not called")
	}
	if !strings.Contains(stderr.String(), "Install it now") {
		t.Fatalf("prompt = %q, want install prompt", stderr.String())
	}
}

func TestProcessComposeBinaryDeclineInstall(t *testing.T) {
	backend := Backend{
		Stdin: strings.NewReader("n\n"),
		LookupPath: func(name string) (string, error) {
			return "", errors.New("not found")
		},
		GoBinPath: func(context.Context) (string, error) {
			return "", errors.New("no gopath")
		},
	}
	_, err := backend.processComposeBinary(context.Background(), backend.input(), io.Discard, io.Discard, true)
	if err == nil || !strings.Contains(err.Error(), "process-compose is required") {
		t.Fatalf("error = %v, want process-compose required", err)
	}
}

func (r *recordingRunner) Run(_ context.Context, _ string, _ []string, name string, args ...string) ([]byte, error) {
	r.name = name
	r.args = append([]string(nil), args...)
	return nil, nil
}

// A command that leaves a background child holding its output pipe, as a
// daemonising `up -D` could, must not block Run for the child's lifetime.
func TestExecRunnerDoesNotWaitForDaemonPipes(t *testing.T) {
	started := time.Now()
	_, err := (ExecRunner{}).Run(t.Context(), "", nil, "sh", "-c", "sleep 8 & echo started")
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("Run() returned after %s, want it bounded by WaitDelay", elapsed)
	}
	if !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("Run() error = %v, want exec.ErrWaitDelay", err)
	}
}

// With no supervisor on the control port, Up launches one. process-compose
// detaches with `-D`; `-d` is `--hide-disabled` and leaves the supervisor in the
// foreground, so Up would block. The daemon reports nothing back, so Up then
// waits until it answers, and a start slower than the first probes still
// succeeds.
func TestBackendUpCommand(t *testing.T) {
	t.Setenv("PC_LOG_FILE", "")
	port := freePort(t)
	project := newFakeProject("/stack", nil)
	project.onUp = func() { project.serveLater(t, port, 300*time.Millisecond) }
	backend := Backend{Runner: project, SupervisorReadyTimeout: 5 * time.Second}
	err := backend.Up(t.Context(), runtime.Target{Root: "/stack", Services: []string{"web"}, ControlPort: port})
	if err != nil {
		t.Fatalf("Up() error = %v", err)
	}
	want := [][]string{{"-f", "/stack/process-compose.yaml", "--address", "127.0.0.1", "--port", strconv.Itoa(port), "--log-file", "/stack/run/process-compose.log", "--log-no-color", "up", "-D", "--keep-project", "--tui=false", "web"}}
	if got := project.upCommands(); !reflect.DeepEqual(got, want) {
		t.Fatalf("up commands = %v, want %v", got, want)
	}
	if project.liveAnswers() == 0 {
		t.Fatal("Up() returned before the launched supervisor answered")
	}
}

// A detached daemon that dies, on a taken port for one, leaves `up -D` exiting
// 0 all the same. Up must report that the supervisor never answered and where
// its log is, instead of succeeding with nothing running.
func TestUpFailsWhenLaunchedSupervisorNeverAnswers(t *testing.T) {
	port := freePort(t)
	project := newFakeProject("/stack", nil)
	envFile := filepath.Join(t.TempDir(), "runtime.env")
	if err := os.WriteFile(envFile, []byte("PC_LOG_FILE=/srv/stack/run/process-compose.log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	backend := Backend{Runner: project, SupervisorReadyTimeout: 300 * time.Millisecond}
	err := backend.Up(t.Context(), runtime.Target{Root: "/stack", EnvFile: envFile, ControlPort: port})
	if err == nil {
		t.Fatal("Up() succeeded although no supervisor ever answered")
	}
	for _, want := range []string{"did not answer on 127.0.0.1:" + strconv.Itoa(port), "/srv/stack/run/process-compose.log"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("Up() error = %v, want it to mention %q", err, want)
		}
	}
	if got := len(project.upCommands()); got != 1 {
		t.Fatalf("ran %d up commands; want the one launch", got)
	}
}

// A control port held by something other than a process-compose supervisor can
// be neither driven nor bound, so Up refuses it instead of launching a daemon
// that cannot listen.
func TestUpRefusesControlPortHeldByAnotherListener(t *testing.T) {
	tests := []struct {
		name   string
		listen func(t *testing.T) int
	}{
		{
			name: "http server",
			listen: func(t *testing.T) int {
				server := httptest.NewServer(http.NotFoundHandler())
				t.Cleanup(server.Close)
				return serverPort(t, server)
			},
		},
		{
			name: "listener that hangs up",
			listen: func(t *testing.T) int {
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = listener.Close() })
				go func() {
					for {
						conn, err := listener.Accept()
						if err != nil {
							return
						}
						_ = conn.Close()
					}
				}()
				return listener.Addr().(*net.TCPAddr).Port
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			project := newFakeProject("/stack", nil)
			backend := Backend{Runner: project, SupervisorReadyTimeout: 300 * time.Millisecond}
			err := backend.Up(t.Context(), runtime.Target{Root: "/stack", ControlPort: tt.listen(t)})
			if err == nil || !strings.Contains(err.Error(), "is in use, but no process-compose supervisor answers on it") {
				t.Fatalf("Up() error = %v, want the control port reported as held by another listener", err)
			}
			if got := project.upCommands(); len(got) != 0 {
				t.Fatalf("up commands = %v, want none", got)
			}
		})
	}
}

// Regression test for the v0.17.0 `up -D` change. A second `up -D` against a
// running supervisor forks a daemon that dies on the taken port while the parent
// exits 0, so the named services were reported up and stayed Disabled. Up must
// start them through the running supervisor instead: a Disabled one after the
// Disabled dependency it waits for, a stopped one again, and a running one not
// at all. A dependency that has already run keeps its result and processes
// nobody asked for stay as they are.
func TestUpStartsNamedProcessesThroughRunningSupervisor(t *testing.T) {
	started := time.Date(2026, 10, 6, 9, 0, 0, 0, time.UTC)
	root := writeCompiledConfig(t, namedConfiguration)
	project := newFakeProject(root, map[string]processListEntry{
		"web":     {Status: "Running", IsRunning: true, PID: 100, ProcessStartTime: &started},
		"api":     {Status: "Completed", ExitCode: 1, PID: 101, ProcessStartTime: &started},
		"worker":  {Status: "Disabled"},
		"db":      {Status: "Disabled"},
		"migrate": {Status: "Completed", PID: 102, ProcessStartTime: &started},
		"other":   {Status: "Disabled"},
	})
	port := project.serve(t)
	backend := Backend{Runner: project}

	err := backend.Up(t.Context(), runtime.Target{Root: root, Services: []string{"web", "api", "worker"}, ControlPort: port})
	if err != nil {
		t.Fatalf("Up() error = %v", err)
	}
	if got := project.upCommands(); len(got) != 0 {
		t.Fatalf("up commands = %v, want none against a running supervisor", got)
	}
	// db and worker are updated and stay Disabled, so both are started, db
	// first; api's update relaunches it on its own.
	if got, want := project.startedProcesses(), []string{"db", "worker"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("started processes = %v, want %v", got, want)
	}
	if got, want := project.postedProcesses(), []string{"api", "db", "worker"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("updated processes = %v, want %v", got, want)
	}
	for name, want := range map[string]string{"web": "Running", "api": "Running", "worker": "Running", "db": "Running", "migrate": "Completed", "other": "Disabled"} {
		if got := project.state(name); got.Status != want {
			t.Fatalf("%s status = %q, want %q", name, got.Status, want)
		}
	}
	if pid := project.state("web").PID; pid != 100 {
		t.Fatalf("web pid = %d, want 100: a running process must not be restarted", pid)
	}
	if pid := project.state("migrate").PID; pid != 102 {
		t.Fatalf("migrate pid = %d, want 102: a dependency that already ran must not run again", pid)
	}
	if restarts := project.restartCount(); restarts != 0 {
		t.Fatalf("restarted %d processes; want none", restarts)
	}
}

// A service the stack defined after the supervisor started is unknown to it, and
// `process start` answers "no such process". Registering it would post the whole
// project, which process-compose takes as an update of every process its loader
// created, restarting the running ones. Up refuses instead, before it starts or
// updates anything, whether the process was named or is part of the project.
func TestUpRefusesProcessUnknownToRunningSupervisor(t *testing.T) {
	const configuration = "version: \"0.5\"\nprocesses:\n  web:\n    command: run-web\n  worker:\n    command: run-worker\n  api:\n    command: run-api\n"
	for _, services := range [][]string{{"worker", "api"}, nil} {
		t.Run(fmt.Sprintf("services %v", services), func(t *testing.T) {
			started := time.Date(2026, 10, 6, 9, 0, 0, 0, time.UTC)
			project := newFakeProject("/stack", map[string]processListEntry{
				"web":    {Status: "Running", IsRunning: true, PID: 100, ProcessStartTime: &started},
				"worker": {Status: "Disabled"},
			})
			port := project.serve(t)
			backend := Backend{Runner: project}

			err := backend.Up(t.Context(), runtime.Target{Root: "/stack", Services: services, ControlPort: port, Configuration: []byte(configuration)})
			if err == nil || !strings.Contains(err.Error(), "has not loaded api, which the stack defined after it started") {
				t.Fatalf("Up() error = %v, want api reported as unknown to the running supervisor", err)
			}
			if got := project.writes(); len(got) != 0 {
				t.Fatalf("control-plane writes = %v, want none", got)
			}
			if got := project.startedProcesses(); len(got) != 0 {
				t.Fatalf("started processes = %v, want none", got)
			}
			if got := project.upCommands(); len(got) != 0 {
				t.Fatalf("up commands = %v, want none against a running supervisor", got)
			}
		})
	}
}

// Up with no process named against a running supervisor brings up what a fresh
// `up` would have run and the supervisor never has: the processes an earlier
// `up <process>...` left Disabled. A process that already ran keeps its result,
// and a running one is not restarted.
func TestUpWithoutServicesStartsProcessesTheSupervisorNeverRan(t *testing.T) {
	started := time.Date(2026, 10, 6, 9, 0, 0, 0, time.UTC)
	project := newFakeProject("/stack", map[string]processListEntry{
		"web":     {Status: "Running", IsRunning: true, PID: 100, ProcessStartTime: &started},
		"migrate": {Status: "Completed", PID: 102, ProcessStartTime: &started},
		"worker":  {Status: "Disabled"},
	})
	port := project.serve(t)
	backend := Backend{Runner: project}

	err := backend.Up(t.Context(), runtime.Target{
		Root: "/stack", ControlPort: port,
		Configuration: []byte("version: \"0.5\"\nprocesses:\n  web:\n    command: run-web\n  migrate:\n    command: run-migrate\n  worker:\n    command: run-worker\n"),
	})
	if err != nil {
		t.Fatalf("Up() error = %v", err)
	}
	if got := project.upCommands(); len(got) != 0 {
		t.Fatalf("up commands = %v, want none against a running supervisor", got)
	}
	if got, want := project.startedProcesses(), []string{"worker"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("started processes = %v, want %v", got, want)
	}
	for name, want := range map[string]string{"web": "Running", "migrate": "Completed", "worker": "Running"} {
		if got := project.state(name); got.Status != want {
			t.Fatalf("%s status = %q, want %q", name, got.Status, want)
		}
	}
	if web, migrate := project.state("web").PID, project.state("migrate").PID; web != 100 || migrate != 102 {
		t.Fatalf("web pid = %d and migrate pid = %d, want 100 and 102 untouched", web, migrate)
	}
}

// namedConfiguration is the compiled configuration of
// TestUpStartsNamedProcessesThroughRunningSupervisor.
const namedConfiguration = `version: "0.5"
processes:
  web:
    command: run-web
  api:
    command: run-api
  worker:
    command: run-worker
    depends_on:
      db:
        condition: process_started
      migrate:
        condition: process_completed_successfully
  db:
    command: run-db
  migrate:
    command: run-migrate
  other:
    command: run-other
`

// An update the supervisor does not act on leaves the process to be started
// explicitly: one whose definition already matches is not posted at all, and
// one the supervisor judges unchanged is posted and discarded. An update that
// leaves the process on its way to running without relaunching it as such
// needs no start, which `process start` would refuse.
func TestUpStartsProcessTheUpdateDidNotRun(t *testing.T) {
	tests := []struct {
		name      string
		state     processListEntry
		unchanged bool
		afterPost func(processListEntry) processListEntry
		posted    []string
		started   []string
	}{
		{
			name:      "definition unchanged",
			state:     processListEntry{Status: "Disabled"},
			unchanged: true,
			started:   []string{"api"},
		},
		{
			name:      "update discarded",
			state:     processListEntry{Status: "Completed", ExitCode: 1, PID: 101},
			afterPost: func(state processListEntry) processListEntry { return state },
			posted:    []string{"api"},
			started:   []string{"api"},
		},
		{
			name:      "update left it pending",
			state:     processListEntry{Status: "Disabled"},
			afterPost: func(processListEntry) processListEntry { return processListEntry{Name: "api", Status: "Pending"} },
			posted:    []string{"api"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			project := newFakeProject("/stack", map[string]processListEntry{"api": tt.state})
			if tt.unchanged {
				project.processes["api"].config = map[string]any{"name": "api", "command": "run-api", "environment": nil, "workingDir": "", "dependsOn": nil, "readinessProbe": nil, "restartPolicy": map[string]any{}}
			}
			project.processes["api"].afterPost = tt.afterPost
			port := project.serve(t)
			backend := Backend{Runner: project}

			err := backend.Up(t.Context(), runtime.Target{
				Root: "/stack", Services: []string{"api"}, ControlPort: port,
				Configuration: []byte("version: \"0.5\"\nprocesses:\n  api:\n    command: run-api\n"),
			})
			if err != nil {
				t.Fatalf("Up() error = %v", err)
			}
			if got := project.postedProcesses(); !slices.Equal(got, tt.posted) {
				t.Fatalf("updated processes = %v, want %v", got, tt.posted)
			}
			if got := project.startedProcesses(); !slices.Equal(got, tt.started) {
				t.Fatalf("started processes = %v, want %v", got, tt.started)
			}
		})
	}
}

// A named process in its restart backoff gets its compiled definition, so `up`
// applies a manifest fix to a crash loop: process-compose replaces a process
// whose definition changed and runs it. An unchanged one is left to the restart
// under way, and neither is started, which `process start` would refuse. One
// up brings up as a dependency only is left alone.
func TestUpReappliesTheDefinitionOfARestartingProcess(t *testing.T) {
	const configuration = "version: \"0.5\"\nprocesses:\n  api:\n    command: run-api\n    depends_on:\n      db:\n        condition: process_started\n  db:\n    command: run-db\n"
	for _, tt := range []struct {
		name      string
		unchanged bool
		posted    []string
	}{
		{name: "changed definition", posted: []string{"api"}},
		{name: "unchanged definition", unchanged: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			project := newFakeProject("/stack", map[string]processListEntry{
				"api": {Status: "Restarting", ExitCode: 1, Restarts: 4},
				"db":  {Status: "Restarting", ExitCode: 1, Restarts: 2},
			})
			if tt.unchanged {
				project.processes["api"].config = map[string]any{
					"name": "api", "command": "run-api", "environment": nil, "workingDir": "",
					"dependsOn": map[string]any{"db": map[string]any{"condition": float64(3)}}, "readinessProbe": nil,
					"restartPolicy": map[string]any{},
				}
			}
			port := project.serve(t)
			backend := Backend{Runner: project}

			err := backend.Up(t.Context(), runtime.Target{Root: "/stack", Services: []string{"api"}, ControlPort: port, Configuration: []byte(configuration)})
			if err != nil {
				t.Fatalf("Up() error = %v", err)
			}
			if got := project.postedProcesses(); !slices.Equal(got, tt.posted) {
				t.Fatalf("updated processes = %v, want %v", got, tt.posted)
			}
			if got := project.startedProcesses(); len(got) != 0 {
				t.Fatalf("started processes = %v, want none", got)
			}
			if got := project.state("db"); got.Status != "Restarting" {
				t.Fatalf("db = %+v, want left to its restart", got)
			}
		})
	}
}

// A supervisor on the control port that runs another stack's configuration, as
// when two stacks share the port, is neither driven nor taken for the one Up
// launched: Up would post this stack's definitions into it and report its
// processes as this stack's.
func TestUpRefusesSupervisorOfAnotherStack(t *testing.T) {
	const configuration = "version: \"0.5\"\nprocesses:\n  web:\n    command: run-web\n"
	t.Run("already running", func(t *testing.T) {
		project := newFakeProject("/other", map[string]processListEntry{"web": {Status: "Disabled"}})
		port := project.serve(t)
		backend := Backend{Runner: project}
		err := backend.Up(t.Context(), runtime.Target{Root: "/stack", Services: []string{"web"}, ControlPort: port, Configuration: []byte(configuration)})
		if err == nil || !strings.Contains(err.Error(), "runs /other/process-compose.yaml, not this stack's /stack/process-compose.yaml") {
			t.Fatalf("Up() error = %v, want the supervisor reported as another stack's", err)
		}
		if writes, starts := project.writes(), project.startedProcesses(); len(writes) != 0 || len(starts) != 0 {
			t.Fatalf("control-plane writes = %v and started processes = %v, want none", writes, starts)
		}
	})
	t.Run("answering the launch", func(t *testing.T) {
		port := freePort(t)
		project := newFakeProject("/other", nil)
		project.onUp = func() { project.serveLater(t, port, 0) }
		backend := Backend{Runner: project, SupervisorReadyTimeout: 5 * time.Second}
		err := backend.Up(t.Context(), runtime.Target{Root: "/stack", ControlPort: port})
		if err == nil || !strings.Contains(err.Error(), "runs /other/process-compose.yaml") {
			t.Fatalf("Up() error = %v, want the supervisor reported as another stack's", err)
		}
	})
}

// The supervisor reports its config file exactly as it was passed to -f, so a
// stack reached through a symlink must still recognise its own supervisor.
func TestUpRecognisesItsSupervisorThroughAnotherPath(t *testing.T) {
	root := writeCompiledConfig(t, "version: \"0.5\"\nprocesses:\n  web:\n    command: run-web\n")
	link := filepath.Join(t.TempDir(), "stack")
	if err := os.Symlink(root, link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	project := newFakeProject(root, map[string]processListEntry{"web": {Status: "Disabled"}})
	port := project.serve(t)
	backend := Backend{Runner: project}
	if err := backend.Up(t.Context(), runtime.Target{Root: link, Services: []string{"web"}, ControlPort: port}); err != nil {
		t.Fatalf("Up() error = %v", err)
	}
	if got := project.state("web").Status; got != "Running" {
		t.Fatalf("web status = %q, want Running", got)
	}
}

func TestUpOrderPutsDependenciesFirst(t *testing.T) {
	document := File{Processes: map[string]Process{
		"web":     {DependsOn: map[string]ProcessDependency{"api": {}, "postgres": {}}},
		"api":     {DependsOn: map[string]ProcessDependency{"migrate": {}}},
		"migrate": {DependsOn: map[string]ProcessDependency{"api": {}}},
		"other":   {},
	}}
	got, err := upOrder(document, []string{"web"})
	if err != nil {
		t.Fatalf("upOrder() error = %v", err)
	}
	// postgres is a container service; the cycle between api and migrate is
	// visited once.
	if want := []string{"migrate", "api", "web"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("upOrder() = %v, want %v", got, want)
	}
	got, err = upOrder(document, nil)
	if err != nil {
		t.Fatalf("upOrder() error = %v", err)
	}
	if want := []string{"migrate", "api", "other", "web"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("upOrder() without names = %v, want %v", got, want)
	}
	if _, err := upOrder(document, []string{"missing"}); err == nil || !strings.Contains(err.Error(), "absent from the generated process-compose config") {
		t.Fatalf("upOrder() error = %v, want a missing-process error", err)
	}
}

// fakeProject stands in for a process-compose supervisor running several
// processes, as fakeSupervisor does for one: its control plane over HTTP and its
// CLI as a Runner. It answers process-compose's liveness reply on GET /live and
// reports the config file it was started with on GET /project/state. GET
// /process/info/<name> serves a process's native config, which carries
// `disabled` for a Disabled process, and GET /process/<name> its live state;
// both answer the real supervisor's 400 bodies for a process it does not know.
// POST /process applies every update the way process-compose applies a changed
// one: it replaces the process with one that stays Disabled when the posted
// config is disabled and runs under a new pid otherwise, unless the process's
// afterPost decides its state instead. Every other request is not found, and
// every write is recorded. `process start` runs a process that is Disabled or
// has ended and refuses one that is active or unknown, as process-compose does.
// An `up` is recorded and handed to onUp.
type fakeProject struct {
	mu        sync.Mutex
	fileNames []string
	processes map[string]*fakeProcess
	nextPID   int
	writeLog  []string
	posted    []string
	ups       [][]string
	starts    []string
	restarts  int
	live      int
	onUp      func()
}

type fakeProcess struct {
	config map[string]any
	state  processListEntry
	// afterPost, when set, returns the process's state after a posted update
	// from its state before it.
	afterPost func(processListEntry) processListEntry
}

// newFakeProject returns a fake supervisor started on root's
// process-compose.yaml, holding the given process states. Each process's native
// config differs from any compiled definition, so Up posts an update for a
// process it starts.
func newFakeProject(root string, states map[string]processListEntry) *fakeProject {
	project := &fakeProject{
		fileNames: []string{filepath.Join(root, "process-compose.yaml")},
		processes: map[string]*fakeProcess{},
		nextPID:   1000,
	}
	for name, state := range states {
		state.Name = name
		config := map[string]any{"name": name, "command": "old", "restartPolicy": map[string]any{}}
		if state.Status == "Disabled" {
			config["disabled"] = true
		}
		project.processes[name] = &fakeProcess{config: config, state: state}
	}
	return project
}

// serve starts answering the control plane on a loopback port until the test
// ends, and returns the port.
func (p *fakeProject) serve(t *testing.T) int {
	t.Helper()
	server := httptest.NewServer(p)
	t.Cleanup(server.Close)
	return serverPort(t, server)
}

// serveLater starts answering the control plane on 127.0.0.1:port after delay,
// as a supervisor that is slow to start does. The server is closed when the
// test ends, and a port taken meanwhile fails the test there rather than as a
// supervisor that never answered.
func (p *fakeProject) serveLater(t *testing.T, port int, delay time.Duration) {
	t.Helper()
	var (
		mu        sync.Mutex
		server    *httptest.Server
		listenErr error
		stopped   bool
	)
	timer := time.AfterFunc(delay, func() {
		listener, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			listenErr = err
			return
		}
		if stopped {
			_ = listener.Close()
			return
		}
		server = httptest.NewUnstartedServer(p)
		_ = server.Listener.Close()
		server.Listener = listener
		server.Start()
	})
	t.Cleanup(func() {
		timer.Stop()
		mu.Lock()
		defer mu.Unlock()
		stopped = true
		if listenErr != nil {
			t.Errorf("fake supervisor could not listen on control port %d: %v", port, listenErr)
		}
		if server != nil {
			server.Close()
		}
	})
}

func (p *fakeProject) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	route := r.Method + " " + r.URL.Path
	if r.Method != http.MethodGet {
		p.writeLog = append(p.writeLog, route)
	}
	switch {
	case route == "GET /live":
		p.live++
		_, _ = io.WriteString(w, `{"status":"alive"}`)
	case route == "GET /project/state":
		_ = json.NewEncoder(w).Encode(map[string]any{"fileNames": p.fileNames})
	case route == "GET /processes":
		states := make([]processListEntry, 0, len(p.processes))
		for _, process := range p.processes {
			states = append(states, process.state)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": states})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/process/info/"):
		process, ok := p.processes[strings.TrimPrefix(r.URL.Path, "/process/info/")]
		if !ok {
			http.Error(w, `{"error":"no such process"}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(process.config)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/process/"):
		process, ok := p.processes[strings.TrimPrefix(r.URL.Path, "/process/")]
		if !ok {
			http.Error(w, `{"error":"can't get state of process: no such process"}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(process.state)
	case route == "POST /process":
		var config map[string]any
		if err := json.NewDecoder(r.Body).Decode(&config); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		name, _ := config["name"].(string)
		process, ok := p.processes[name]
		if !ok {
			http.Error(w, `{"error":"no such process: `+name+`"}`, http.StatusBadRequest)
			return
		}
		p.posted = append(p.posted, name)
		process.config = config
		switch disabled, _ := config["disabled"].(bool); {
		case process.afterPost != nil:
			process.state = process.afterPost(process.state)
		case disabled:
			process.state = processListEntry{Name: name, Status: "Disabled"}
		default:
			process.state = p.launched(name)
		}
		_, _ = io.WriteString(w, `{}`)
	default:
		http.NotFound(w, r)
	}
}

// launched returns the state of a new incarnation of the named process. The
// caller holds p.mu.
func (p *fakeProject) launched(name string) processListEntry {
	p.nextPID++
	now := time.Now()
	return processListEntry{Name: name, Status: "Running", IsRunning: true, PID: p.nextPID, ProcessStartTime: &now}
}

func (p *fakeProject) Run(_ context.Context, _ string, _ []string, _ string, args ...string) ([]byte, error) {
	if hasArg(args, "up") {
		p.mu.Lock()
		p.ups = append(p.ups, append([]string(nil), args...))
		onUp := p.onUp
		p.mu.Unlock()
		if onUp != nil {
			onUp()
		}
		return nil, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case hasArg(args, "start"):
		name := args[len(args)-1]
		process, ok := p.processes[name]
		if !ok {
			return nil, errors.New("no such process: " + name)
		}
		// process-compose refuses every process it still holds as running:
		// all but those Disabled or ended.
		switch process.state.Status {
		case "Disabled", "Completed", "Error", "Skipped":
		default:
			return nil, errors.New("process " + name + " is already running")
		}
		p.starts = append(p.starts, name)
		process.state = p.launched(name)
	case hasArg(args, "restart"):
		p.restarts++
	}
	return nil, nil
}

func (p *fakeProject) state(name string) processListEntry {
	p.mu.Lock()
	defer p.mu.Unlock()
	if process, ok := p.processes[name]; ok {
		return process.state
	}
	return processListEntry{}
}

func (p *fakeProject) upCommands() [][]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.ups)
}

func (p *fakeProject) startedProcesses() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.starts)
}

func (p *fakeProject) postedProcesses() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.posted)
}

func (p *fakeProject) writes() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.writeLog)
}

func (p *fakeProject) restartCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.restarts
}

func (p *fakeProject) liveAnswers() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.live
}

// freePort returns a loopback port nothing listens on, so a connection to it is
// refused until a test starts serving there.
func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

// writeCompiledConfig writes a generated process-compose.yaml into a new stack
// root and returns the root.
func writeCompiledConfig(t *testing.T, config string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "process-compose.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

// The foreground supervisor of `angee dev` also outlives its processes, so a
// stack whose processes all completed or were skipped keeps the states `angee
// dev` reports.
func TestBackendUpForegroundKeepsProject(t *testing.T) {
	t.Setenv("PC_LOG_FILE", "")
	got := Backend{}.upArgs(runtime.Target{Root: "/stack", ControlPort: 10002}, false)
	want := []string{"-f", "/stack/process-compose.yaml", "--address", "127.0.0.1", "--port", "10002", "--log-file", "/stack/run/process-compose.log", "--log-no-color", "up", "--keep-project", "--tui=false"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("foreground up args = %v, want %v", got, want)
	}
}

// Each stack's supervisor logs to the stack's own run/process-compose.log
// rather than the $TMPDIR file every stack of the user shares (#113), unless the
// stack names a log with PC_LOG_FILE, which process-compose then reads itself.
func TestBackendUpLogsToTheStackOrToPCLogFile(t *testing.T) {
	t.Setenv("PC_LOG_FILE", "")
	envFile := filepath.Join(t.TempDir(), "runtime.env")
	if err := os.WriteFile(envFile, []byte("PC_LOG_FILE=/srv/stack/run/process-compose.log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		envFile string
		want    []string
	}{
		{name: "stack log", want: []string{"-f", "/stack/process-compose.yaml", "--address", "127.0.0.1", "--port", "10002", "--log-file", "/stack/run/process-compose.log", "--log-no-color", "up", "-D", "--keep-project", "--tui=false"}},
		{name: "PC_LOG_FILE", envFile: envFile, want: []string{"-f", "/stack/process-compose.yaml", "--address", "127.0.0.1", "--port", "10002", "up", "-D", "--keep-project", "--tui=false"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Backend{}.upArgs(runtime.Target{Root: "/stack", EnvFile: tt.envFile, ControlPort: 10002}, true)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("up args = %v, want %v", got, tt.want)
			}
		})
	}
}

// logSupervisor serves the parts of process-compose's API a log read uses, as
// v1.120.0 answers them: a process's state, and the last lines of its buffer
// (GET /process/logs/{name}/0/{limit}, newest last, limit 0 for all). An unknown
// process is a 400, as the supervisor answers one. Each request waits delay.
type logSupervisor struct {
	lines map[string][]string
	delay time.Duration
	token string
	// replacing names processes the supervisor is swapping for an updated
	// definition: its log endpoint reports them missing while its process
	// endpoint still serves them, as process-compose v1.120.0 does.
	replacing map[string]bool

	mu       sync.Mutex
	requests []string
}

func (s *logSupervisor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests = append(s.requests, r.URL.Path)
	s.mu.Unlock()
	time.Sleep(s.delay)
	if s.token != "" && r.Header.Get("X-PC-Token-Key") != s.token {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	if rest, ok := strings.CutPrefix(r.URL.Path, "/process/logs/"); ok {
		parts := strings.Split(rest, "/")
		lines, known := s.lines[parts[0]]
		if !known || s.replacing[parts[0]] {
			http.Error(w, `{"error":"process `+parts[0]+` doesn't exist"}`, http.StatusBadRequest)
			return
		}
		if limit, _ := strconv.Atoi(parts[2]); limit > 0 && limit < len(lines) {
			lines = lines[len(lines)-limit:]
		}
		_ = json.NewEncoder(w).Encode(map[string][]string{"logs": lines})
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/process/")
	if _, known := s.lines[name]; !known {
		http.Error(w, `{"error":"can't get state of process `+name+`: no such process"}`, http.StatusBadRequest)
		return
	}
	_ = json.NewEncoder(w).Encode(processListEntry{Name: name, Status: "Running", IsRunning: true})
}

// writeLogPage answers a log range request with output's lines.
func writeLogPage(w http.ResponseWriter, output []byte) {
	lines := strings.Split(strings.TrimSuffix(string(output), "\n"), "\n")
	if len(output) == 0 {
		lines = []string{}
	}
	_ = json.NewEncoder(w).Encode(map[string][]string{"logs": lines})
}

func (s *logSupervisor) paths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

func startLogSupervisor(t *testing.T, s *logSupervisor) int {
	t.Helper()
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	return serverPort(t, server)
}

// A follow runs `process logs --follow --tail N` once the supervisor confirms
// it has loaded the process.
func TestBackendStreamLogsTail(t *testing.T) {
	supervisor := &logSupervisor{lines: map[string][]string{"web": nil}}
	port := startLogSupervisor(t, supervisor)
	runner := &recordingRunner{}
	backend := Backend{Runner: runner}
	if _, err := backend.StreamLogs(context.Background(), runtime.LogsRequest{
		Root: "/stack", Services: []string{"web"}, Follow: true, Tail: 50, NoPrefix: true, ControlPort: port,
	}); err != nil {
		t.Fatalf("StreamLogs() error = %v", err)
	}
	want := []string{"--address", "127.0.0.1", "--port", strconv.Itoa(port), "process", "logs", "--follow", "--tail", "50", "web"}
	if runner.name != "process-compose" || !reflect.DeepEqual(runner.args, want) {
		t.Fatalf("command = %s %v, want process-compose %v", runner.name, runner.args, want)
	}
	if got := supervisor.paths(); !slices.Equal(got, []string{"/process/web"}) {
		t.Fatalf("supervisor requests = %v, want the state of web", got)
	}
}

// perProcessLogs answers `process logs <name>` with that process's output and
// records each command, as process-compose reads one process per command.
type perProcessLogs struct {
	mu       sync.Mutex
	output   map[string]string
	commands [][]string
}

func (r *perProcessLogs) Run(_ context.Context, _ string, _ []string, _ string, args ...string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commands = append(r.commands, append([]string(nil), args...))
	return []byte(r.output[args[len(args)-1]]), nil
}

// A buffered read of several local services reads each from the supervisor's
// log range endpoint, all at once, and returns them in request order with
// every line labelled and padded as docker compose labels services (#114). A
// follow runs one `process logs` per process and labels them the same way.
func TestBackendLogsReadsEachProcess(t *testing.T) {
	const delay = 300 * time.Millisecond
	supervisor := &logSupervisor{
		lines: map[string][]string{"api": {"listening", "ready"}, "worker": {"started"}, "db": {"up"}, "cache": {"warm"}},
		delay: delay,
	}
	port := startLogSupervisor(t, supervisor)
	backend := Backend{}
	req := runtime.LogsRequest{Root: "/stack", Services: []string{"api", "worker", "db", "cache"}, Tail: 200, ControlPort: port}

	started := time.Now()
	logs, err := backend.Logs(t.Context(), req)
	if err != nil {
		t.Fatalf("Logs() error = %v", err)
	}
	if elapsed := time.Since(started); elapsed >= 2*delay {
		t.Fatalf("Logs() of four processes took %s, want them read at once (each read takes %s)", elapsed, delay)
	}
	var got strings.Builder
	for chunk := range logs {
		got.WriteString(chunk)
	}
	if want := "api    | listening\napi    | ready\nworker | started\ndb     | up\ncache  | warm\n"; got.String() != want {
		t.Fatalf("Logs() = %q, want %q", got.String(), want)
	}
	paths := supervisor.paths()
	slices.Sort(paths)
	if want := []string{"/process/logs/api/0/200", "/process/logs/cache/0/200", "/process/logs/db/0/200", "/process/logs/worker/0/200"}; !slices.Equal(paths, want) {
		t.Fatalf("supervisor requests = %v, want %v", paths, want)
	}

	runner := &perProcessLogs{output: map[string]string{"api": "listening\nready\n", "worker": "started\n"}}
	supervisor.delay = 0
	stream, err := Backend{Runner: runner}.StreamLogs(t.Context(), runtime.LogsRequest{Root: "/stack", Services: []string{"api", "worker"}, Follow: true, Tail: 200, ControlPort: port})
	if err != nil {
		t.Fatalf("StreamLogs() error = %v", err)
	}
	var lines []string
	for line := range stream {
		lines = append(lines, line)
	}
	slices.Sort(lines)
	if want := []string{"api    | listening\n", "api    | ready\n", "worker | started\n"}; !slices.Equal(lines, want) {
		t.Fatalf("StreamLogs() lines = %q, want %q", lines, want)
	}

	logs, err = backend.Logs(t.Context(), runtime.LogsRequest{Services: []string{"api", "worker"}, NoPrefix: true, ControlPort: port})
	if err != nil {
		t.Fatalf("Logs(NoPrefix) error = %v", err)
	}
	got.Reset()
	for chunk := range logs {
		got.WriteString(chunk)
	}
	if want := "listening\nready\nstarted\n"; got.String() != want {
		t.Fatalf("Logs(NoPrefix) = %q, want %q", got.String(), want)
	}
}

// A buffered read asks the range endpoint for the tail, which returns the
// newest lines whole, and sends the supervisor's token.
func TestBackendLogsTail(t *testing.T) {
	lines := make([]string, 1500)
	for i := range lines {
		lines[i] = "line-" + strconv.Itoa(i)
	}
	supervisor := &logSupervisor{lines: map[string][]string{"web": lines}, token: "secret"}
	port := startLogSupervisor(t, supervisor)
	envFile := filepath.Join(t.TempDir(), "runtime.env")
	if err := os.WriteFile(envFile, []byte("PC_API_TOKEN=secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	read := func(req runtime.LogsRequest) string {
		t.Helper()
		req.Services, req.NoPrefix, req.ControlPort, req.EnvFile = []string{"web"}, true, port, envFile
		logs, err := Backend{}.Logs(t.Context(), req)
		if err != nil {
			t.Fatalf("Logs(%+v) error = %v", req, err)
		}
		var got strings.Builder
		for chunk := range logs {
			got.WriteString(chunk)
		}
		return got.String()
	}
	if got := read(runtime.LogsRequest{Tail: 500}); strings.Count(got, "\n") != 500 || !strings.HasPrefix(got, "line-1000\n") || !strings.HasSuffix(got, "line-1499\n") {
		t.Fatalf("Logs(tail 500) = %d lines from %q, want lines 1000 to 1499", strings.Count(got, "\n"), got[:min(len(got), 12)])
	}
	if got := supervisor.paths()[0]; got != "/process/logs/web/0/500" {
		t.Fatalf("first request = %q, want /process/logs/web/0/500", got)
	}
}

// The supervisor's API token is read as process-compose v1.120.0 reads it
// (GetApiToken in src/config/config.go): PC_API_TOKEN when set and not empty,
// as it is; else the contents of the file PC_API_TOKEN_PATH names, trimmed;
// else none. A file that can't be read gives none, as in process-compose
// (#118).
func TestProcessComposeTokenReadsAsProcessComposeDoes(t *testing.T) {
	const fromVariable = "dummy-variable-token-0123456789"
	const fromFile = "dummy-file-token-0123456789"
	root := t.TempDir()
	tokenFile := filepath.Join(root, "pc-token")
	if err := os.WriteFile(tokenFile, []byte(" \t"+fromFile+"\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name      string
		envFile   string
		inherited map[string]string
		want      string
	}{
		{name: "variable", envFile: "PC_API_TOKEN=" + fromVariable, want: fromVariable},
		{name: "file", envFile: "PC_API_TOKEN_PATH=" + tokenFile, want: fromFile},
		{name: "variable before file", envFile: "PC_API_TOKEN=" + fromVariable + "\nPC_API_TOKEN_PATH=" + tokenFile, want: fromVariable},
		{name: "empty variable falls back to the file", envFile: "PC_API_TOKEN=\nPC_API_TOKEN_PATH=" + tokenFile, want: fromFile},
		{name: "relative file from the stack root", envFile: "PC_API_TOKEN_PATH=pc-token", want: fromFile},
		{name: "file from the inherited environment", inherited: map[string]string{"PC_API_TOKEN_PATH": tokenFile}, want: fromFile},
		{name: "inherited variable kept as it is", inherited: map[string]string{"PC_API_TOKEN": " " + fromVariable + " ", "PC_API_TOKEN_PATH": tokenFile}, want: " " + fromVariable + " "},
		{name: "missing file", envFile: "PC_API_TOKEN_PATH=" + filepath.Join(root, "missing"), want: ""},
		{name: "neither", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PC_API_TOKEN", "")
			t.Setenv("PC_API_TOKEN_PATH", "")
			for key, value := range tt.inherited {
				t.Setenv(key, value)
			}
			envFile := filepath.Join(t.TempDir(), "runtime.env")
			if err := os.WriteFile(envFile, []byte(tt.envFile+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := processComposeToken(t.Context(), root, envFile); got != tt.want {
				t.Fatalf("processComposeToken() = %q, want %q", got, tt.want)
			}
		})
	}
}

// When the env file sets a key twice, the setting is the last one, as os/exec
// passes the last of duplicate entries to the supervisor.
func TestProcessComposeSettingTakesTheLastOfADuplicatedKey(t *testing.T) {
	t.Setenv("PC_API_TOKEN", "")
	envFile := filepath.Join(t.TempDir(), "runtime.env")
	if err := os.WriteFile(envFile, []byte("PC_API_TOKEN=dummy-first-token-0123456789\nPC_API_TOKEN=dummy-last-token-0123456789\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, want := processComposeSetting(envFile, "PC_API_TOKEN"), "dummy-last-token-0123456789"; got != want {
		t.Fatalf("processComposeSetting() = %q, want %q", got, want)
	}
}

// envRunner records the env file entries every process-compose command runs
// with, by the command's first argument after the client flags. It hands each
// command to next, or answers `list` with no processes when next is nil.
type envRunner struct {
	next Runner
	mu   sync.Mutex
	envs map[string][][]string
}

func (r *envRunner) Run(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	command := args[len(Backend{}.clientArgs(0))]
	r.envs[command] = append(r.envs[command], slices.Clone(env))
	r.mu.Unlock()
	if r.next != nil {
		return r.next.Run(ctx, dir, env, name, args...)
	}
	if command == "list" {
		return []byte("[]"), nil
	}
	return nil, nil
}

// `down` and `list -o json` (status, RunJob's baseline and its polling) run
// with the stack's env file over the inherited environment, as `up` and the
// other client commands do, so a token set only there reaches process-compose's
// client instead of a 401. A missing env file runs them with the inherited
// environment alone, as before.
func TestClientCommandsRunWithTheStackEnvFile(t *testing.T) {
	dir := t.TempDir()
	written := filepath.Join(dir, "runtime.env")
	if err := os.WriteFile(written, []byte("PC_API_TOKEN_PATH=/stack/pc-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for envFile, want := range map[string][]string{
		written:                       {"PC_API_TOKEN_PATH=/stack/pc-token"},
		filepath.Join(dir, "missing"): nil,
	} {
		runner := &envRunner{envs: map[string][][]string{}}
		backend := Backend{Runner: runner}
		controlPort := newFakeProject(dir, nil).serve(t)
		if err := backend.Down(t.Context(), runtime.Target{Root: dir, EnvFile: envFile, ControlPort: controlPort}); err != nil {
			t.Fatalf("Down() error = %v", err)
		}
		if _, err := backend.Status(t.Context(), runtime.StatusRequest{Root: dir, EnvFile: envFile, ControlPort: 28100}); err != nil {
			t.Fatalf("Status() error = %v", err)
		}

		// RunJob lists the processes for its baseline, then polls the list
		// until the re-run completes.
		ended := time.Date(2026, 9, 13, 9, 0, 0, 0, time.UTC)
		supervisor := &fakeSupervisor{
			name:   "job",
			config: `{"name":"job","command":"run"}`,
			state:  processListEntry{Name: "job", Status: "Completed", PID: 100, ProcessEndTime: &ended},
		}
		server := httptest.NewServer(supervisor)
		jobRunner := &envRunner{next: supervisor, envs: runner.envs}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		_, err := Backend{Runner: jobRunner}.RunJob(ctx, runtime.Target{Root: dir, EnvFile: envFile, ControlPort: serverPort(t, server)}, runtime.JobSpec{Name: "job", Configuration: jobConfiguration})
		cancel()
		server.Close()
		if err != nil {
			t.Fatalf("RunJob() error = %v", err)
		}

		if got := len(runner.envs["list"]); got < 3 {
			t.Fatalf("env file %s: %d `list` commands, want status, the baseline and a poll", filepath.Base(envFile), got)
		}
		for _, command := range []string{"down", "list"} {
			for i, got := range runner.envs[command] {
				if !slices.Equal(got, want) {
					t.Errorf("env file %s: `%s` #%d ran with %q, want %q", filepath.Base(envFile), command, i+1, got, want)
				}
			}
		}
	}
}

// A supervisor whose token comes from PC_API_TOKEN_PATH alone serves a log
// read, rather than answering 401; with the file missing, angee sends no token
// and the supervisor's 401 stands.
func TestBackendLogsSendsTheTokenFromPCAPITokenPath(t *testing.T) {
	const token = "dummy-file-token-0123456789"
	t.Setenv("PC_API_TOKEN", "")
	t.Setenv("PC_API_TOKEN_PATH", "")
	port := startLogSupervisor(t, &logSupervisor{lines: map[string][]string{"web": {"up"}}, token: token})
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "pc-token")
	if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	read := func(path string) (string, error) {
		t.Helper()
		envFile := filepath.Join(dir, "runtime.env")
		if err := os.WriteFile(envFile, []byte("PC_API_TOKEN_PATH="+path+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		logs, err := Backend{}.Logs(t.Context(), runtime.LogsRequest{Root: dir, Services: []string{"web"}, Tail: 200, NoPrefix: true, EnvFile: envFile, ControlPort: port})
		if err != nil {
			return "", err
		}
		var got strings.Builder
		for chunk := range logs {
			got.WriteString(chunk)
		}
		return got.String(), nil
	}
	if got, err := read(tokenFile); err != nil || got != "up\n" {
		t.Fatalf("Logs() with the token file = %q, %v; want up", got, err)
	}
	if _, err := read(filepath.Join(dir, "missing")); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("Logs() with a missing token file error = %v, want the supervisor's 401", err)
	}
}

// A process the supervisor has not loaded fails at once, in both modes, as a
// *runtime.ProcessNotLoadedError: `process logs` would wait on it forever
// (#114), and a follow never starts its command.
func TestBackendLogsUnknownProcessFailsFast(t *testing.T) {
	supervisor := &logSupervisor{lines: map[string][]string{"web": {"up"}}}
	port := startLogSupervisor(t, supervisor)
	runner := &perProcessLogs{}
	backend := Backend{Runner: runner}
	for _, follow := range []bool{false, true} {
		req := runtime.LogsRequest{Root: "/stack", Services: []string{"web", "late"}, Follow: follow, Tail: 200, ControlPort: port}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		var err error
		if follow {
			_, err = backend.StreamLogs(ctx, req)
		} else {
			_, err = backend.Logs(ctx, req)
		}
		cancel()
		var notLoaded *runtime.ProcessNotLoadedError
		if !errors.As(err, &notLoaded) || notLoaded.Name != "late" || !strings.Contains(err.Error(), "has not loaded late") {
			t.Fatalf("follow=%v: error = %v, want late not loaded", follow, err)
		}
	}
	if len(runner.commands) != 0 {
		t.Fatalf("ran %v, want no `process logs` for a follow with an unknown process", runner.commands)
	}
}

// A read while the supervisor replaces a process with an updated definition
// says so and asks for a retry, rather than reporting it unloaded and
// suggesting a supervisor restart (which would restart every local service).
func TestBackendLogsDuringReplacementAsksForRetry(t *testing.T) {
	supervisor := &logSupervisor{lines: map[string][]string{"web": {"up"}}, replacing: map[string]bool{"web": true}}
	port := startLogSupervisor(t, supervisor)
	backend := Backend{Runner: &perProcessLogs{}}
	_, err := backend.Logs(t.Context(), runtime.LogsRequest{Root: "/stack", Services: []string{"web"}, Tail: 200, ControlPort: port})
	var notLoaded *runtime.ProcessNotLoadedError
	if !errors.As(err, &notLoaded) || !notLoaded.Replacing || !strings.Contains(err.Error(), "is replacing web") || strings.Contains(err.Error(), "restart the supervisor") {
		t.Fatalf("error = %v, want web being replaced, with a retry", err)
	}
}

func TestBackendDownUsesControlPort(t *testing.T) {
	runner := &recordingRunner{}
	backend := Backend{Runner: runner}
	port := newFakeProject("/stack", nil).serve(t)
	err := backend.Down(context.Background(), runtime.Target{Root: "/stack", ControlPort: port})
	if err != nil {
		t.Fatalf("Down() error = %v", err)
	}
	want := []string{"--address", "127.0.0.1", "--port", strconv.Itoa(port), "down"}
	if runner.name != "process-compose" || !reflect.DeepEqual(runner.args, want) {
		t.Fatalf("command = %s %v, want process-compose %v", runner.name, runner.args, want)
	}
}

type stubListRunner struct {
	args   []string
	output []byte
	err    error
}

func (r *stubListRunner) Run(_ context.Context, _ string, _ []string, _ string, args ...string) ([]byte, error) {
	r.args = append([]string(nil), args...)
	return r.output, r.err
}

func TestBackendStatusParsesProcessList(t *testing.T) {
	const payload = `[
	{"name":"build-watch","status":"Running","is_running":true,"exit_code":0,"is_ready":"-"},
	{"name":"web","status":"Running","is_running":true,"exit_code":0,"is_ready":"Ready"},
	{"name":"migrate","status":"Completed","is_running":false,"exit_code":0,"is_ready":"-"},
	{"name":"worker","status":"Restarting","is_running":false,"exit_code":1,"is_ready":"-","restarts":3}
]`
	runner := &stubListRunner{output: []byte(payload)}
	backend := Backend{Runner: runner}
	got, err := backend.Status(context.Background(), runtime.StatusRequest{Root: "/stack", ControlPort: 10004})
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	wantArgs := []string{"--address", "127.0.0.1", "--port", "10004", "list", "-o", "json"}
	if !reflect.DeepEqual(runner.args, wantArgs) {
		t.Fatalf("args = %v, want %v", runner.args, wantArgs)
	}
	want := []runtime.ServiceStatus{
		{Name: "build-watch", Runtime: "local", State: "running", ExitCode: intPointer(0), Generation: "0:0:<nil>:<nil>"},
		{Name: "web", Runtime: "local", State: "running", Health: "healthy", ExitCode: intPointer(0), Generation: "0:0:<nil>:<nil>"},
		{Name: "migrate", Runtime: "local", State: "completed", ExitCode: intPointer(0), Generation: "0:0:<nil>:<nil>"},
		{Name: "worker", Runtime: "local", State: "restarting", ExitCode: intPointer(1), Restarts: 3, Generation: "0:3:<nil>:<nil>"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("statuses = %#v, want %#v", got, want)
	}
}

// A process started through a running supervisor gets its log file as a fresh
// `up` would, in process-compose's native field names (logLocation,
// loggerConfig, maxSize). A process compiled without one leaves the
// supervisor's setting alone.
func TestProcessUpdatesIncludesLogFile(t *testing.T) {
	updates, err := processUpdates(Process{
		LogLocation: "/stack/run/logs/web.log",
		LogConfig: &LogConfig{
			FlushEachLine: true, DisableJSON: true, NoColor: true, NoMetadata: true, AddTimestamp: true,
			TimestampFormat: "2006-01-02T15:04:05.000Z07:00",
			Rotation:        &LogRotation{MaxSizeMB: 10, MaxBackups: 3},
		},
	}, false)
	if err != nil {
		t.Fatalf("processUpdates() error = %v", err)
	}
	wantLogger := map[string]any{
		"flushEachLine": true, "disableJSON": true, "noColor": true, "noMetadata": true, "addTimestamp": true,
		"timestampFormat": "2006-01-02T15:04:05.000Z07:00",
		"rotation":        map[string]any{"maxSize": 10, "maxBackups": 3},
	}
	if updates["logLocation"] != "/stack/run/logs/web.log" || !reflect.DeepEqual(updates["loggerConfig"], wantLogger) {
		t.Fatalf("log updates = %v, %#v; want the log file and %#v", updates["logLocation"], updates["loggerConfig"], wantLogger)
	}
	updates, err = processUpdates(Process{}, false)
	if err != nil {
		t.Fatalf("processUpdates() error = %v", err)
	}
	if _, ok := updates["logLocation"]; ok {
		t.Fatalf("updates = %v, want no logLocation for a process without a log file", updates)
	}
	if _, ok := updates["loggerConfig"]; ok {
		t.Fatalf("updates = %v, want no loggerConfig for a process without a log file", updates)
	}
}

// PC_LOG_FILE in the operator's own environment counts as the stack's choice
// too: process-compose reads it there, so no --log-file overrides it, and the
// error names it.
func TestBackendUpLeavesPCLogFileFromTheEnvironment(t *testing.T) {
	t.Setenv("PC_LOG_FILE", "/env/process-compose.log")
	got := Backend{}.upArgs(runtime.Target{Root: "/stack", ControlPort: 10002}, true)
	want := []string{"-f", "/stack/process-compose.yaml", "--address", "127.0.0.1", "--port", "10002", "up", "-D", "--keep-project", "--tui=false"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("up args = %v, want %v", got, want)
	}
	port := freePort(t)
	project := newFakeProject("/stack", nil)
	backend := Backend{Runner: project, SupervisorReadyTimeout: 300 * time.Millisecond}
	err := backend.Up(t.Context(), runtime.Target{Root: "/stack", ControlPort: port})
	if err == nil || !strings.Contains(err.Error(), "the process-compose log /env/process-compose.log") {
		t.Fatalf("Up() error = %v, want it to name /env/process-compose.log", err)
	}
}

// Without PC_LOG_FILE, the error for a supervisor that never answered points at
// the stack's own log, which upArgs passed to it.
func TestUpFailureNamesTheStackLog(t *testing.T) {
	t.Setenv("PC_LOG_FILE", "")
	port := freePort(t)
	project := newFakeProject("/stack", nil)
	backend := Backend{Runner: project, SupervisorReadyTimeout: 300 * time.Millisecond}
	err := backend.Up(t.Context(), runtime.Target{Root: "/stack", ControlPort: port})
	if err == nil || !strings.Contains(err.Error(), "the process-compose log /stack/run/process-compose.log") {
		t.Fatalf("Up() error = %v, want it to name /stack/run/process-compose.log", err)
	}
}

func TestProcessUpdatesIncludesShutdownTimeout(t *testing.T) {
	updates, err := processUpdates(Process{Shutdown: &Shutdown{TimeoutSeconds: 30, Signal: 15}}, false)
	if err != nil {
		t.Fatalf("processUpdates() error = %v", err)
	}
	shutdown, ok := updates["shutDownParams"].(*Shutdown)
	if !ok || shutdown.TimeoutSeconds != 30 || shutdown.Signal != 15 {
		t.Fatalf("shutDownParams = %#v, want timeout 30 and SIGTERM", updates["shutDownParams"])
	}
}

func TestProcessUpdatesPreservesShutdownWhenGraceIsOmitted(t *testing.T) {
	updates, err := processUpdates(Process{}, false)
	if err != nil {
		t.Fatalf("processUpdates() error = %v", err)
	}
	if _, ok := updates["shutDownParams"]; ok {
		t.Fatalf("processUpdates() included shutDownParams: %#v", updates["shutDownParams"])
	}
}

func TestAddMissingProcessSuppliesNativeIdentityDefaults(t *testing.T) {
	var added map[string]any
	var activated map[string]any
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		switch {
		case r.URL.Path == "/processes":
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.URL.Path == "/project":
			var project struct {
				Processes map[string]map[string]any `json:"processes"`
			}
			if err := json.NewDecoder(r.Body).Decode(&project); err != nil {
				t.Errorf("decode project: %v", err)
			}
			added = project.Processes["job"]
			_, _ = io.WriteString(w, `{}`)
		case r.Method == http.MethodGet && r.URL.Path == "/process/info/job":
			_ = json.NewEncoder(w).Encode(added)
		case r.Method == http.MethodPost && r.URL.Path == "/process":
			if err := json.NewDecoder(r.Body).Decode(&activated); err != nil {
				t.Errorf("decode activation: %v", err)
			}
			_, _ = io.WriteString(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	_, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portText)
	_, err = (Backend{}).addMissingProcess(t.Context(), runtime.Target{ControlPort: port}, "job", map[string]any{"command": "run"})
	if err != nil {
		t.Fatalf("addMissingProcess() error = %v", err)
	}
	if added["name"] != "job" || added["replicaName"] != "job" || added["namespace"] != "default" || added["replicas"] != float64(1) || added["launchTimeout"] != float64(5) {
		t.Fatalf("added native identity/defaults = %#v", added)
	}
	if shutdown := added["shutDownParams"].(map[string]any); shutdown["signal"] != float64(15) {
		t.Fatalf("added shutdown defaults = %#v", shutdown)
	}
	if added["disabled"] != true || activated["disabled"] != false || activated["command"] != "run" {
		t.Fatalf("bootstrap payloads = added %#v activated %#v", added, activated)
	}
	wantRequests := []string{"GET /processes", "POST /project", "GET /process/info/job", "POST /process"}
	if !reflect.DeepEqual(requests, wantRequests) {
		t.Fatalf("requests = %v, want %v", requests, wantRequests)
	}
}

func TestUpdateProcessPreservesNativeShutdownFields(t *testing.T) {
	var posted map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/process/info/worker":
			_, _ = io.WriteString(w, `{"name":"worker","replicaName":"worker","command":"old","shutDownParams":{"shutDownCommand":"cleanup","signal":2,"parentOnly":true}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/process/worker":
			_, _ = io.WriteString(w, `{"status":"Completed","is_running":false}`)
		case r.Method == http.MethodPost && r.URL.Path == "/process":
			if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
				t.Errorf("decode process: %v", err)
			}
			_, _ = io.WriteString(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	_, portText, _ := net.SplitHostPort(server.Listener.Addr().String())
	port, _ := strconv.Atoi(portText)
	result, err := (Backend{}).updateProcess(t.Context(), runtime.Target{ControlPort: port}, "worker", nil, map[string]any{
		"command": "new", "shutDownParams": &Shutdown{TimeoutSeconds: 30, Signal: 15},
	})
	if err != nil || result != updatePosted {
		t.Fatalf("updateProcess() = %v, %v", result, err)
	}
	shutdown := posted["shutDownParams"].(map[string]any)
	if _, present := shutdown["parentOnly"]; present || shutdown["shutDownCommand"] != "cleanup" || shutdown["signal"] != float64(2) || shutdown["shutDownTimeout"] != float64(30) {
		t.Fatalf("posted shutdown = %#v", shutdown)
	}
}

func TestUpdateProcessRefusesUnboundedRunningLegacyProcess(t *testing.T) {
	posted := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/process/info/worker":
			_, _ = io.WriteString(w, `{"name":"worker","replicaName":"worker","command":"old","shutDownParams":{"signal":15}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/process/worker":
			_, _ = io.WriteString(w, `{"status":"Terminating","is_running":false}`)
		case r.Method == http.MethodPost && r.URL.Path == "/process":
			posted = true
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	_, portText, _ := net.SplitHostPort(server.Listener.Addr().String())
	port, _ := strconv.Atoi(portText)
	_, err := (Backend{}).updateProcess(t.Context(), runtime.Target{ControlPort: port}, "worker", nil, map[string]any{
		"command": "new", "shutDownParams": &Shutdown{TimeoutSeconds: 30, Signal: 15},
	})
	if err == nil || !strings.Contains(err.Error(), "active without a shutdown timeout") {
		t.Fatalf("updateProcess() error = %v", err)
	}
	if posted {
		t.Fatal("updateProcess posted unsafe legacy update")
	}
}

func TestProcessUpdatesIncludesRestartPolicy(t *testing.T) {
	for _, tc := range []struct {
		availability *Availability
		want         map[string]any
	}{
		{&Availability{Restart: "on_failure"}, map[string]any{"restart": 2, "backoffSeconds": 0, "maxRestarts": 0}},
		{&Availability{Restart: "always"}, map[string]any{"restart": 1, "backoffSeconds": 0, "maxRestarts": 0}},
		{&Availability{Restart: "no"}, map[string]any{"restart": 0, "backoffSeconds": 0, "maxRestarts": 0}},
		// A job compiles no availability: process-compose's default, no restart.
		{nil, map[string]any{"restart": 0, "backoffSeconds": 0, "maxRestarts": 0}},
	} {
		updates, err := processUpdates(Process{Availability: tc.availability}, false)
		if err != nil {
			t.Fatalf("processUpdates(%+v) error = %v", tc.availability, err)
		}
		if got := updates["restartPolicy"]; !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("processUpdates(%+v) restartPolicy = %#v, want %#v", tc.availability, got, tc.want)
		}
	}
	if _, err := processUpdates(Process{Availability: &Availability{Restart: "exit_on_failure"}}, false); err == nil {
		t.Fatal("processUpdates() accepted a restart policy Angee does not compile")
	}
}

// restartPolicyServer serves one process whose native configuration is info and
// records what is posted for it.
func restartPolicyServer(t *testing.T, info string, posted *map[string]any) int {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/process/info/worker":
			_, _ = io.WriteString(w, info)
		case r.Method == http.MethodPost && r.URL.Path == "/process":
			if err := json.NewDecoder(r.Body).Decode(posted); err != nil {
				t.Errorf("decode process: %v", err)
			}
			_, _ = io.WriteString(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	_, portText, _ := net.SplitHostPort(server.Listener.Addr().String())
	port, _ := strconv.Atoi(portText)
	return port
}

// postRestartPolicy updates the served worker to availability and returns
// whether it posted, and what.
func postRestartPolicy(t *testing.T, info string, availability *Availability) (bool, map[string]any) {
	t.Helper()
	var posted map[string]any
	port := restartPolicyServer(t, info, &posted)
	policy, err := nativeAvailability(availability)
	if err != nil {
		t.Fatal(err)
	}
	result, err := (Backend{}).updateProcess(t.Context(), runtime.Target{ControlPort: port}, "worker", nil, map[string]any{"command": "run", "restartPolicy": policy})
	if err != nil {
		t.Fatalf("updateProcess(%s, %+v) error = %v", info, availability, err)
	}
	changed := result == updatePosted
	if changed != (posted != nil) {
		t.Fatalf("updateProcess(%s, %+v) = %v, but posted %#v", info, availability, changed, posted)
	}
	return changed, posted
}

// The policy is merged into what the supervisor holds: exit_on_end and
// exit_on_skipped are not Angee's to set, and a zero field is process-compose's
// omitted default, so it is removed rather than posted.
func TestUpdateProcessMergesRestartPolicy(t *testing.T) {
	for _, tc := range []struct {
		name         string
		info         string
		availability *Availability
		want         map[string]any
	}{
		{
			name:         "a supervisor without a policy",
			info:         `{"name":"worker","command":"run","restartPolicy":{"exitOnEnd":true}}`,
			availability: &Availability{Restart: "on_failure"},
			want:         map[string]any{"restart": float64(2), "exitOnEnd": true},
		},
		{
			// A deleted field, not a skipped one: skipping the zero would post
			// the old on_failure back.
			name:         "a running process switched to restart: no",
			info:         `{"name":"worker","command":"run","restartPolicy":{"restart":2,"exitOnEnd":true}}`,
			availability: &Availability{Restart: "no"},
			want:         map[string]any{"exitOnEnd": true},
		},
		{
			name:         "a backoff and a limit Angee does not set",
			info:         `{"name":"worker","command":"run","restartPolicy":{"restart":2,"backoffSeconds":5,"maxRestarts":3}}`,
			availability: &Availability{Restart: "on_failure"},
			want:         map[string]any{"restart": float64(2)},
		},
	} {
		changed, posted := postRestartPolicy(t, tc.info, tc.availability)
		if !changed {
			t.Fatalf("%s: updateProcess() posted nothing", tc.name)
		}
		if got := posted["restartPolicy"]; !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s: posted restartPolicy = %#v, want %#v", tc.name, got, tc.want)
		}
	}
}

// An unchanged definition is not posted: the post replaces the process, and a
// zero-valued policy field is one process-compose leaves out of what it reports.
func TestUpdateProcessSeesUnchangedRestartPolicy(t *testing.T) {
	for _, tc := range []struct {
		info         string
		availability *Availability
	}{
		{`{"name":"worker","command":"run","restartPolicy":{}}`, &Availability{Restart: "no"}},
		{`{"name":"worker","command":"run","restartPolicy":{}}`, nil},
		{`{"name":"worker","command":"run","restartPolicy":{"restart":2}}`, &Availability{Restart: "on_failure"}},
	} {
		if changed, posted := postRestartPolicy(t, tc.info, tc.availability); changed {
			t.Fatalf("updateProcess(%s, %+v) posted %#v", tc.info, tc.availability, posted)
		}
	}
}

// process-compose prints an ANSI-coloured "new version available" notice to
// stderr, which CombinedOutput folds in ahead of the JSON array. Its escape
// codes (e.g. "\x1b[33m") contain a '[', so a naive "trim to the first '['"
// would slice into the banner and fail to parse — leaving every local service
// reported as "declared". Status must still read the real array.
func TestBackendStatusParsesProcessListWithANSIBanner(t *testing.T) {
	const jsonPart = `[
	{"name":"storybook","status":"Running","is_running":true,"exit_code":0,"is_ready":"-"}
]`
	payload := "\n\x1b[33mInfo:\x1b[0m New version available: v1.120.0 -> v1.122.0. Run 'process-compose version update'\n" + jsonPart
	runner := &stubListRunner{output: []byte(payload)}
	backend := Backend{Runner: runner}
	got, err := backend.Status(context.Background(), runtime.StatusRequest{Root: "/stack", ControlPort: 8080})
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	want := []runtime.ServiceStatus{
		{Name: "storybook", Runtime: "local", State: "running", ExitCode: intPointer(0), Generation: "0:0:<nil>:<nil>"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("statuses = %#v, want %#v", got, want)
	}
}

func TestBackendStatusIncludesNativeGeneration(t *testing.T) {
	const payload = `[
	{"name":"migrate","status":"Completed","exit_code":0,"restarts":2,"process_start_time":"2026-09-13T10:00:00Z","process_end_time":"2026-09-13T10:00:01Z"}
]`
	backend := Backend{Runner: &stubListRunner{output: []byte(payload)}}
	got, err := backend.Status(context.Background(), runtime.StatusRequest{Root: "/stack", ControlPort: 8080})
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if len(got) != 1 || got[0].ExitCode == nil || *got[0].ExitCode != 0 {
		t.Fatalf("statuses = %#v, want completed zero-exit process", got)
	}
	wantGeneration := "0:2:2026-09-13 10:00:00 +0000 UTC:2026-09-13 10:00:01 +0000 UTC"
	if got[0].Generation != wantGeneration {
		t.Fatalf("generation = %q, want %q", got[0].Generation, wantGeneration)
	}
}

func intPointer(value int) *int { return &value }

func TestBackendStatusPropagatesErrors(t *testing.T) {
	wantErr := errors.New("supervisor offline")
	runner := &stubListRunner{err: wantErr}
	backend := Backend{Runner: runner}
	got, err := backend.Status(context.Background(), runtime.StatusRequest{Root: "/stack", ControlPort: 10005})
	if !errors.Is(err, wantErr) {
		t.Fatalf("Status() error = %v, want %v", err, wantErr)
	}
	if got != nil {
		t.Fatalf("statuses = %v, want nil", got)
	}
}

// scriptedJobRunner replays a fixed sequence of `list -o json` payloads (one per
// poll) and a canned log body, so a RunJob test can walk a process through its
// launch lifecycle without a live supervisor. It counts `process restart`
// invocations so a test can tell which trigger spawned the re-run.
type scriptedJobRunner struct {
	lists    [][]byte
	listIdx  int
	restarts int
}

func (r *scriptedJobRunner) Run(_ context.Context, _ string, _ []string, _ string, args ...string) ([]byte, error) {
	if hasArg(args, "list") {
		out := r.lists[r.listIdx]
		if r.listIdx < len(r.lists)-1 {
			r.listIdx++
		}
		return out, nil
	}
	if hasArg(args, "restart") {
		r.restarts++
	}
	return nil, nil
}

func hasArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

func TestRunJobUsesVerifiedPrerequisitesOnlyWhenRequested(t *testing.T) {
	for _, verified := range []bool{false, true} {
		t.Run(fmt.Sprintf("verified=%t", verified), func(t *testing.T) {
			supervisor := &fakeSupervisor{
				name: "job", config: `{"name":"job","command":"old"}`,
				state: processListEntry{Name: "job", Status: "Completed", PID: 100},
			}
			server := httptest.NewServer(supervisor)
			defer server.Close()
			configuration, err := Marshal(File{Version: "0.5", Processes: map[string]Process{
				"job": {Command: "run", DependsOn: map[string]ProcessDependency{
					"prerequisite": {Condition: "process_completed_successfully"},
				}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, err = (Backend{Runner: supervisor}).RunJob(ctx, runtime.Target{
				ControlPort: serverPort(t, server), DependenciesSatisfied: verified,
			}, runtime.JobSpec{Name: "job", Configuration: configuration})
			if err != nil {
				t.Fatal(err)
			}
			supervisor.mu.Lock()
			defer supervisor.mu.Unlock()
			if len(supervisor.posted) != 1 {
				t.Fatalf("posted %d updates, want 1", len(supervisor.posted))
			}
			dependencies := supervisor.posted[0]["dependsOn"]
			var want any
			if !verified {
				want = map[string]any{"prerequisite": map[string]any{"condition": float64(1)}}
			}
			if !reflect.DeepEqual(dependencies, want) {
				t.Fatalf("native dependencies = %#v, want %#v", dependencies, want)
			}
		})
	}
}

// A re-run driven through UpdateProcess goes Pending -> Launching -> Launched ->
// Running -> Completed, and ProcessStartTime (part of the generation string)
// advances at launch, long before the process actually runs. The old gate treated
// every non-running/non-pending state as terminal, so a poll landing in the launch
// window returned exit 0 with stale logs. RunJob must instead wait for a genuine
// terminal state (Completed/Error/Skipped) whose end time is fresh.
func TestRunJobReportsCompletionNotLaunchWindow(t *testing.T) {
	server := replacingJobServer(t)
	defer server.Close()
	port := serverPort(t, server)

	runner := &scriptedJobRunner{
		lists: [][]byte{
			// baseline: the previous run's completion, captured before the re-run.
			[]byte(`[{"name":"job","status":"Completed","exit_code":0,"process_start_time":"2026-09-13T08:55:00Z","process_end_time":"2026-09-13T09:00:00Z"}]`),
			// pending: the re-run is queued; no end time yet.
			[]byte(`[{"name":"job","status":"Pending","exit_code":0}]`),
			// launching: ProcessStartTime (and the generation) has already advanced
			// with a stale exit_code 0 — the sample the old gate reported as success.
			[]byte(`[{"name":"job","status":"Launching","exit_code":0,"process_start_time":"2026-09-13T09:04:00Z"}]`),
			// running: still transitional, still not terminal.
			[]byte(`[{"name":"job","status":"Running","is_running":true,"exit_code":0,"process_start_time":"2026-09-13T09:04:00Z"}]`),
			// completed: a genuinely new terminal sample with a fresh end time.
			[]byte(`[{"name":"job","status":"Completed","exit_code":1,"process_start_time":"2026-09-13T09:04:00Z","process_end_time":"2026-09-13T09:05:00Z"}]`),
		},
	}
	backend := Backend{Runner: runner}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	out, err := backend.RunJob(ctx, runtime.Target{ControlPort: port}, runtime.JobSpec{
		Name:          "job",
		Configuration: []byte("version: \"0.5\"\nprocesses:\n  job:\n    command: run\n"),
	})
	if err == nil {
		t.Fatalf("RunJob() reported success from a launch-window sample; want exit-1 completion, out=%q", out)
	}
	if !strings.Contains(err.Error(), "exited with status 1") {
		t.Fatalf("RunJob() error = %v, want exit status 1", err)
	}
	if got := string(out); !strings.Contains(got, "job log line") {
		t.Fatalf("RunJob() logs = %q, want captured job logs", got)
	}
	if runner.listIdx < len(runner.lists)-1 {
		t.Fatalf("RunJob() consumed %d list samples; want it to poll past the launch window", runner.listIdx)
	}
	if runner.restarts != 0 {
		t.Fatalf("RunJob() restarted the job %d times; want the applied update to be its only trigger", runner.restarts)
	}
}

// replacingJobServer stands in for a supervisor whose stored config differs from
// the compiled updates for `command: run` and which applies the posted update
// the way process-compose does, by replacing the process: its state shows the
// previous run until the POST and a blank, not yet launched incarnation after
// it. RunJob therefore re-runs the job through the update path, and a Restart on
// top of it would run the job twice.
func replacingJobServer(t *testing.T) *httptest.Server {
	t.Helper()
	var replaced atomic.Bool
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/process/logs/job/"):
			writeLogPage(w, []byte("job log line\n"))
		case r.Method == http.MethodGet && r.URL.Path == "/process/info/job":
			_, _ = io.WriteString(w, `{"name":"job","command":"old"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/process/job":
			if replaced.Load() {
				_, _ = io.WriteString(w, `{"name":"job","status":"Pending","pid":0}`)
				return
			}
			_, _ = io.WriteString(w, `{"name":"job","status":"Completed","pid":100,"process_start_time":"2026-09-13T08:55:00Z","process_end_time":"2026-09-13T09:00:00Z"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/process":
			replaced.Store(true)
			_, _ = io.WriteString(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
}

// restartFallbackServer stands in for a supervisor whose stored config already
// equals the compiled updates for `command: run`, so updateProcess reports
// changed=false and RunJob falls back to Restart. A POST to /process would mean
// updateProcess wrongly detected a change and skipped the restart path.
func restartFallbackServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/process/logs/job/"):
			writeLogPage(w, []byte("job log line\n"))
		case r.Method == http.MethodGet && r.URL.Path == "/process/info/job":
			_, _ = io.WriteString(w, `{"name":"job","command":"run","workingDir":"","restartPolicy":{}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/process":
			t.Errorf("updateProcess posted an update; want changed=false restart fallback")
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
}

func serverPort(t *testing.T, server *httptest.Server) int {
	t.Helper()
	_, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

var jobConfiguration = []byte("version: \"0.5\"\nprocesses:\n  job:\n    command: run\n")

// On the Restart fallback (compiled config unchanged) process-compose reuses the
// existing ProcessState and never resets ProcessEndTime (src/app/process.go:570-572),
// so the re-run's completion carries the PREVIOUS run's end time. The end-time gate
// alone would then poll until the caller's deadline. RunJob must instead recognise the
// fresh completion from the new pid (process.go:153 assigns pid on every launch) or
// from having observed a transitional state.
func TestRunJobDetectsRestartPathCompletionWithUnchangedEndTime(t *testing.T) {
	server := restartFallbackServer(t)
	defer server.Close()
	port := serverPort(t, server)

	runner := &scriptedJobRunner{
		lists: [][]byte{
			// baseline: the previous run's completion, captured before the re-run.
			[]byte(`[{"name":"job","status":"Completed","exit_code":0,"pid":100,"process_start_time":"2026-09-13T08:55:00Z","process_end_time":"2026-09-13T09:00:00Z"}]`),
			// running: the reused state still carries the old end time; only the pid
			// has advanced. Transitional, so it is not read as a completion.
			[]byte(`[{"name":"job","status":"Running","is_running":true,"pid":200,"process_start_time":"2026-09-13T08:55:00Z","process_end_time":"2026-09-13T09:00:00Z"}]`),
			// completed: same end time as the baseline, but a new pid (and a
			// transitional state already seen) prove this is the re-run's completion.
			[]byte(`[{"name":"job","status":"Completed","exit_code":0,"pid":200,"process_start_time":"2026-09-13T08:55:00Z","process_end_time":"2026-09-13T09:00:00Z"}]`),
		},
	}
	backend := Backend{Runner: runner}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	out, err := backend.RunJob(ctx, runtime.Target{ControlPort: port}, runtime.JobSpec{
		Name:          "job",
		Configuration: jobConfiguration,
	})
	if err != nil {
		t.Fatalf("RunJob() error = %v, want success; out=%q", err, out)
	}
	if got := string(out); !strings.Contains(got, "job log line") {
		t.Fatalf("RunJob() logs = %q, want captured job logs", got)
	}
	if runner.listIdx < len(runner.lists)-1 {
		t.Fatalf("RunJob() consumed %d list samples; want it to poll to the fresh completion", runner.listIdx)
	}
}

// A re-run on the Restart path can finish before the first poll, so no transitional
// state is ever observed and the end time still equals the baseline. The changed pid
// is then the only proof that this terminal sample belongs to the re-run.
func TestRunJobDetectsFastRestartCompletionByPid(t *testing.T) {
	server := restartFallbackServer(t)
	defer server.Close()
	port := serverPort(t, server)

	runner := &scriptedJobRunner{
		lists: [][]byte{
			// baseline: the previous run's completion.
			[]byte(`[{"name":"job","status":"Completed","exit_code":0,"pid":100,"process_start_time":"2026-09-13T08:55:00Z","process_end_time":"2026-09-13T09:00:00Z"}]`),
			// completed before the first poll: unchanged end time, no transitional
			// state seen — only the new pid marks it as the re-run's completion.
			[]byte(`[{"name":"job","status":"Completed","exit_code":3,"pid":200,"process_start_time":"2026-09-13T08:55:00Z","process_end_time":"2026-09-13T09:00:00Z"}]`),
		},
	}
	backend := Backend{Runner: runner}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	out, err := backend.RunJob(ctx, runtime.Target{ControlPort: port}, runtime.JobSpec{
		Name:          "job",
		Configuration: jobConfiguration,
	})
	if err == nil {
		t.Fatalf("RunJob() reported success; want exit-3 completion, out=%q", out)
	}
	if !strings.Contains(err.Error(), "exited with status 3") {
		t.Fatalf("RunJob() error = %v, want exit status 3", err)
	}
	if runner.listIdx < len(runner.lists)-1 {
		t.Fatalf("RunJob() consumed %d list samples; want it to reach the fresh completion", runner.listIdx)
	}
}

// A terminal sample carrying the baseline's end time and pid, seen without any
// transitional state, is a stale leftover of the previous run and must be skipped.
// Only a sample bearing a genuinely new end time (the update path, here) counts.
func TestRunJobIgnoresStaleTerminalSample(t *testing.T) {
	// The stored command differs from the compiled "run", so updateProcess posts
	// an update and the re-run goes through the update path (a fresh end time).
	server := replacingJobServer(t)
	defer server.Close()
	port := serverPort(t, server)

	runner := &scriptedJobRunner{
		lists: [][]byte{
			// baseline: the previous run's completion.
			[]byte(`[{"name":"job","status":"Completed","exit_code":0,"pid":100,"process_start_time":"2026-09-13T08:55:00Z","process_end_time":"2026-09-13T09:00:00Z"}]`),
			// stale: identical end time and pid, no transitional seen — must be skipped.
			[]byte(`[{"name":"job","status":"Completed","exit_code":0,"pid":100,"process_start_time":"2026-09-13T08:55:00Z","process_end_time":"2026-09-13T09:00:00Z"}]`),
			// fresh: a new end time proves this is the re-run's completion.
			[]byte(`[{"name":"job","status":"Completed","exit_code":0,"pid":100,"process_start_time":"2026-09-13T08:55:00Z","process_end_time":"2026-09-13T09:05:00Z"}]`),
		},
	}
	backend := Backend{Runner: runner}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	out, err := backend.RunJob(ctx, runtime.Target{ControlPort: port}, runtime.JobSpec{
		Name:          "job",
		Configuration: jobConfiguration,
	})
	if err != nil {
		t.Fatalf("RunJob() error = %v, want success; out=%q", err, out)
	}
	if got := string(out); !strings.Contains(got, "job log line") {
		t.Fatalf("RunJob() logs = %q, want captured job logs", got)
	}
	if runner.listIdx < len(runner.lists)-1 {
		t.Fatalf("RunJob() consumed %d list samples; want the stale sample skipped", runner.listIdx)
	}
	if runner.restarts != 0 {
		t.Fatalf("RunJob() restarted the job %d times; want the applied update to be its only trigger", runner.restarts)
	}
}

// A job's output is read from the supervisor's log range endpoint, every line
// its buffer holds, newest last, so a long job shows its last lines rather than
// the oldest; a failure points at the job's log file for the whole output
// (#114).
func TestRunJobReadsTheLastLinesAndNamesTheLogFile(t *testing.T) {
	ended := time.Date(2026, 9, 13, 9, 0, 0, 0, time.UTC)
	supervisor := &fakeSupervisor{
		name:   "job",
		config: `{"name":"job","command":"run","logLocation":"/stack/run/logs/job.log","loggerConfig":{}}`,
		state:  processListEntry{Name: "job", Status: "Completed", PID: 100, ExitCode: 1, ProcessEndTime: &ended},
		logs:   []byte("last line\n"),
	}
	server := httptest.NewServer(supervisor)
	defer server.Close()
	backend := Backend{Runner: supervisor}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out, err := backend.RunJob(ctx, runtime.Target{ControlPort: serverPort(t, server)}, runtime.JobSpec{
		Name:          "job",
		Configuration: []byte("version: \"0.5\"\nprocesses:\n  job:\n    command: run\n    log_location: /stack/run/logs/job.log\n"),
	})
	if err == nil || !strings.Contains(err.Error(), "exited with status 1; full output in /stack/run/logs/job.log") {
		t.Fatalf("RunJob() error = %v, want the exit status and the log file", err)
	}
	if string(out) != "last line\n" {
		t.Fatalf("RunJob() output = %q, want the job's logs", out)
	}
	supervisor.mu.Lock()
	logsPath := supervisor.logsPath
	supervisor.mu.Unlock()
	if logsPath != "/process/logs/job/0/0" {
		t.Fatalf("logs request = %q, want every buffered line of job", logsPath)
	}
}

// RunJob keeps a run's output within maxJobOutputBytes (1 MiB): the newest
// whole lines behind the marker. The supervisor here holds 1100 lines of 1 KiB.
func TestRunJobKeepsTheNewestMiBOfOutput(t *testing.T) {
	var logs strings.Builder
	for i := range 1100 {
		line := fmt.Sprintf("line-%04d ", i)
		logs.WriteString(line + strings.Repeat("x", 1023-len(line)) + "\n")
	}
	ended := time.Date(2026, 9, 13, 9, 0, 0, 0, time.UTC)
	supervisor := &fakeSupervisor{
		name:   "job",
		config: `{"name":"job","command":"run"}`,
		state:  processListEntry{Name: "job", Status: "Completed", PID: 100, ExitCode: 1, ProcessEndTime: &ended},
		logs:   []byte(logs.String()),
	}
	server := httptest.NewServer(supervisor)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out, err := Backend{Runner: supervisor}.RunJob(ctx, runtime.Target{ControlPort: serverPort(t, server)}, runtime.JobSpec{Name: "job", Configuration: jobConfiguration})
	if err == nil || !strings.Contains(err.Error(), "exited with status 1") {
		t.Fatalf("RunJob() error = %v, want the exit status", err)
	}
	// 1 MiB less the 12-byte marker holds 1023 whole 1 KiB lines: 77 to 1099.
	got := string(out)
	if len(got) > maxJobOutputBytes || !strings.HasPrefix(got, runtime.LogTruncatedMarker+"line-0077 ") || !strings.Contains(got, "\nline-1099 ") || strings.Count(got, "\n") != 1024 {
		t.Fatalf("RunJob() output = %d bytes, %d lines, from %q; want at most %d: the marker, then lines 77 to 1099",
			len(got), strings.Count(got, "\n"), got[:min(len(got), 30)], maxJobOutputBytes)
	}
}

// A supervisor that judges a posted update equal to the config it already holds
// answers 200 and runs nothing. RunJob used to take the accepted POST for the
// re-run and then wait out its deadline for a completion that never came; it
// must notice that the job was not relaunched and restart it instead.
func TestRunJobRestartsJobWhenSupervisorDiscardsUpdate(t *testing.T) {
	ended := time.Date(2026, 9, 13, 9, 0, 0, 0, time.UTC)
	supervisor := &fakeSupervisor{
		name: "job",
		// The command is the compiled one. The update is posted all the same,
		// because the supervisor omits the job's empty workingDir.
		config: `{"name":"job","command":"run"}`,
		state:  processListEntry{Name: "job", Status: "Completed", PID: 100, ProcessEndTime: &ended},
		logs:   []byte("job log line\n"),
	}
	server := httptest.NewServer(supervisor)
	defer server.Close()
	backend := Backend{Runner: supervisor}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out, err := backend.RunJob(ctx, runtime.Target{ControlPort: serverPort(t, server)}, runtime.JobSpec{
		Name:          "job",
		Configuration: jobConfiguration,
	})
	if err != nil {
		t.Fatalf("RunJob() error = %v, want the re-run's completion; out=%q", err, out)
	}
	if got := string(out); !strings.Contains(got, "job log line") {
		t.Fatalf("RunJob() logs = %q, want captured job logs", got)
	}
	posts, restarts, pid := supervisor.observed()
	if posts != 1 {
		t.Fatalf("posted %d updates; want 1, or the fixture no longer exercises a discarded update", posts)
	}
	if restarts != 1 || pid == 100 {
		t.Fatalf("job restarted %d times and has pid %d; want exactly one re-run with a new pid", restarts, pid)
	}
}

// fakeSupervisor stands in for the process-compose control plane and CLI of one
// process. GET /process/info/<name> serves its native config and GET
// /process/<name> its live state. POST /process always answers 200, as the real
// supervisor does whether or not it acts on the update: it then either replaces
// the process, leaving afterUpdate as its state, or, when afterUpdate is nil,
// leaves it untouched — what process-compose does when its own comparison finds
// the posted config equal to the one it holds. While missing is set the process
// is unknown, answered with the real supervisor's 400 bodies, until POST
// /project registers it. As a Runner it relaunches the process on `process
// restart`, reusing the native state under a new pid, and serves that state to
// `list -o json`.
type fakeSupervisor struct {
	mu          sync.Mutex
	name        string
	missing     bool
	config      string
	state       processListEntry
	afterUpdate *processListEntry
	logs        []byte
	logsPath    string
	posted      []map[string]any
	restarts    int
}

func (s *fakeSupervisor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/process/logs/"+s.name+"/"):
		s.logsPath = r.URL.Path
		writeLogPage(w, s.logs)
	case s.missing && r.Method == http.MethodGet && r.URL.Path == "/process/info/"+s.name:
		http.Error(w, `{"error":"no such process: `+s.name+`"}`, http.StatusBadRequest)
	case s.missing && r.Method == http.MethodGet && r.URL.Path == "/process/"+s.name:
		http.Error(w, `{"error":"can't get state of process `+s.name+`: no such process"}`, http.StatusBadRequest)
	case r.Method == http.MethodGet && r.URL.Path == "/processes":
		_, _ = io.WriteString(w, `{"data":[]}`)
	case r.Method == http.MethodPost && r.URL.Path == "/project":
		var project struct {
			Processes map[string]json.RawMessage `json:"processes"`
		}
		if err := json.NewDecoder(r.Body).Decode(&project); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.missing = false
		s.config = string(project.Processes[s.name])
		s.state = processListEntry{Name: s.name, Status: "Disabled"}
		_, _ = io.WriteString(w, `{}`)
	case r.Method == http.MethodGet && r.URL.Path == "/process/info/"+s.name:
		_, _ = io.WriteString(w, s.config)
	case r.Method == http.MethodGet && r.URL.Path == "/process/"+s.name:
		_ = json.NewEncoder(w).Encode(s.state)
	case r.Method == http.MethodPost && r.URL.Path == "/process":
		var config map[string]any
		if err := json.NewDecoder(r.Body).Decode(&config); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.posted = append(s.posted, config)
		if s.afterUpdate != nil {
			s.state = *s.afterUpdate
		}
		_, _ = io.WriteString(w, `{}`)
	default:
		http.NotFound(w, r)
	}
}

func (s *fakeSupervisor) Run(_ context.Context, _ string, _ []string, _ string, args ...string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case hasArg(args, "list"):
		return json.Marshal([]processListEntry{s.state})
	case hasArg(args, "restart"):
		s.restarts++
		s.state.PID += 1000
	}
	return nil, nil
}

// observed returns how many updates were posted, how many restarts were issued
// and the pid the process ended up with.
func (s *fakeSupervisor) observed() (posts, restarts, pid int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.posted), s.restarts, s.state.PID
}

// postedCommands returns the command of every posted update, in order.
func (s *fakeSupervisor) postedCommands() []any {
	s.mu.Lock()
	defer s.mu.Unlock()
	commands := make([]any, 0, len(s.posted))
	for _, config := range s.posted {
		commands = append(commands, config["command"])
	}
	return commands
}

// webConfiguration is the compiled definition of a probed service.
const webConfiguration = `version: "0.5"
processes:
  web:
    command: serve
    readiness_probe:
      http_get:
        host: 127.0.0.1
        port: "8000"
        path: /
        scheme: http
      initial_delay_seconds: 0
      period_seconds: 5
      timeout_seconds: 3
      failure_threshold: 12
    shutdown:
      timeout_seconds: 10
      signal: 15
`

// nativeWebConfig is the config process-compose v1.122.0 serves for
// webConfiguration running the given command. Zero values are gone
// (initialDelay, workingDir) and the probe carries the supervisor's own defaults
// (numPort, statusCode), so even with the compiled command it never compares
// equal to the compiled definition field by field.
func nativeWebConfig(command string) string {
	return `{"name":"web","command":"` + command + `","restartPolicy":{},"readinessProbe":{"httpGet":{"host":"127.0.0.1","path":"/","scheme":"http","port":"8000","numPort":8000,"statusCode":200},"periodSeconds":5,"timeoutSeconds":3,"successThreshold":1,"failureThreshold":12},"shutDownParams":{"shutDownTimeout":10,"signal":15},"namespace":"default","replicas":1,"vars":{"PC_REPLICA_NUM":0},"launchTimeout":5,"replicaName":"web","executable":"bash","args":["-c","` + command + `"]}`
}

// Regression test for #91. An unchanged probed service is posted on every
// restart because its native config never equals the compiled one field by
// field; process-compose then finds the posted config equal to its own and
// answers 200 without restarting anything. Apply used to take the accepted POST
// for the restart and report success with the old process still running.
func TestApplyRestartsProcessWhenSupervisorDiscardsUpdate(t *testing.T) {
	started := time.Date(2026, 10, 5, 12, 0, 22, 0, time.UTC)
	supervisor := &fakeSupervisor{
		name:   "web",
		config: nativeWebConfig("serve"),
		state:  processListEntry{Name: "web", Status: "Running", IsRunning: true, PID: 100, ProcessStartTime: &started},
	}
	server := httptest.NewServer(supervisor)
	defer server.Close()
	backend := Backend{Runner: supervisor}

	err := backend.Apply(t.Context(), runtime.Target{
		ControlPort: serverPort(t, server), Services: []string{"web"}, Configuration: []byte(webConfiguration),
	})
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	posts, restarts, pid := supervisor.observed()
	if posts != 1 {
		t.Fatalf("posted %d updates; want 1, or the fixture no longer exercises a discarded update", posts)
	}
	if restarts != 1 || pid == 100 {
		t.Fatalf("process restarted %d times and has pid %d; want exactly one restart with a new pid", restarts, pid)
	}
}

// When the supervisor applies a posted update it replaces the process itself, so
// a Restart on top of it would bounce the service twice. The replacement is
// recognised whether or not it has launched by the time its state is read.
func TestApplyDoesNotRestartProcessRelaunchedByUpdate(t *testing.T) {
	started := time.Date(2026, 10, 5, 12, 0, 22, 0, time.UTC)
	relaunched := started.Add(time.Minute)
	running := processListEntry{Name: "web", Status: "Running", IsRunning: true, PID: 100, ProcessStartTime: &started}
	tests := []struct {
		name        string
		state       processListEntry
		afterUpdate processListEntry
	}{
		{
			name:        "replacement not launched yet",
			state:       running,
			afterUpdate: processListEntry{Name: "web", Status: "Pending"},
		},
		{
			name:        "replacement already running",
			state:       running,
			afterUpdate: processListEntry{Name: "web", Status: "Running", IsRunning: true, PID: 200, ProcessStartTime: &relaunched},
		},
		{
			// Skipped at boot: no pid or start time to compare, so only leaving
			// the terminal state shows that the update relaunched it.
			name:        "skipped process relaunched",
			state:       processListEntry{Name: "web", Status: "Skipped", ExitCode: 1, ProcessEndTime: &started},
			afterUpdate: processListEntry{Name: "web", Status: "Pending"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			supervisor := &fakeSupervisor{name: "web", config: nativeWebConfig("old"), state: tt.state, afterUpdate: &tt.afterUpdate}
			server := httptest.NewServer(supervisor)
			defer server.Close()
			backend := Backend{Runner: supervisor}

			err := backend.Apply(t.Context(), runtime.Target{
				ControlPort: serverPort(t, server), Services: []string{"web"}, Configuration: []byte(webConfiguration),
			})
			if err != nil {
				t.Fatalf("Apply() error = %v", err)
			}
			if got, want := supervisor.postedCommands(), []any{"serve"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("posted commands = %v, want the compiled command once: %v", got, want)
			}
			if _, restarts, _ := supervisor.observed(); restarts != 0 {
				t.Fatalf("process restarted %d times after the supervisor relaunched it; want 0", restarts)
			}
		})
	}
}

// process-compose marks every process left out of an `up <process>...` selection
// disabled, and an applied update keeps that flag: it stops a running process
// and installs a replacement the supervisor never launches. Taking that
// replacement for the restart would report success with the service down.
func TestApplyRestartsProcessTheUpdateLeftDisabled(t *testing.T) {
	started := time.Date(2026, 10, 5, 12, 0, 22, 0, time.UTC)
	supervisor := &fakeSupervisor{
		name:        "web",
		config:      strings.Replace(nativeWebConfig("old"), `{"name":"web",`, `{"name":"web","disabled":true,`, 1),
		state:       processListEntry{Name: "web", Status: "Running", IsRunning: true, PID: 100, ProcessStartTime: &started},
		afterUpdate: &processListEntry{Name: "web", Status: "Disabled"},
	}
	server := httptest.NewServer(supervisor)
	defer server.Close()
	backend := Backend{Runner: supervisor}

	err := backend.Apply(t.Context(), runtime.Target{
		ControlPort: serverPort(t, server), Services: []string{"web"}, Configuration: []byte(webConfiguration),
	})
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if got, want := supervisor.postedCommands(), []any{"serve"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("posted commands = %v, want the compiled command once: %v", got, want)
	}
	if _, restarts, _ := supervisor.observed(); restarts != 1 {
		t.Fatalf("process restarted %d times after the update left it disabled; want 1", restarts)
	}
}

// A process the supervisor does not know yet is registered and activated by the
// update itself, which launches it: there is nothing to restart on top.
func TestApplyRegistersMissingProcessWithoutRestartingIt(t *testing.T) {
	supervisor := &fakeSupervisor{
		name:        "web",
		missing:     true,
		afterUpdate: &processListEntry{Name: "web", Status: "Pending"},
	}
	server := httptest.NewServer(supervisor)
	defer server.Close()
	backend := Backend{Runner: supervisor}

	err := backend.Apply(t.Context(), runtime.Target{
		ControlPort: serverPort(t, server), Services: []string{"web"}, Configuration: []byte(webConfiguration),
	})
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if got, want := supervisor.postedCommands(), []any{"serve"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("posted commands = %v, want one activation of the compiled command: %v", got, want)
	}
	if _, restarts, _ := supervisor.observed(); restarts != 0 {
		t.Fatalf("process restarted %d times after being registered and activated; want 0", restarts)
	}
}

// A definition that already equals the supervisor's config is not posted at all,
// so the restart has to be issued explicitly.
func TestApplyRestartsProcessWithUnchangedDefinition(t *testing.T) {
	supervisor := &fakeSupervisor{
		name:   "web",
		config: `{"name":"web","command":"serve","workingDir":"/srv","restartPolicy":{}}`,
		state:  processListEntry{Name: "web", Status: "Running", IsRunning: true, PID: 100},
	}
	server := httptest.NewServer(supervisor)
	defer server.Close()
	backend := Backend{Runner: supervisor}

	err := backend.Apply(t.Context(), runtime.Target{
		ControlPort: serverPort(t, server), Services: []string{"web"},
		Configuration: []byte("version: \"0.5\"\nprocesses:\n  web:\n    command: serve\n    working_dir: /srv\n"),
	})
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	posts, restarts, _ := supervisor.observed()
	if posts != 0 || restarts != 1 {
		t.Fatalf("posted %d updates and restarted %d times; want no update and exactly one restart", posts, restarts)
	}
}

func TestProcessRelaunched(t *testing.T) {
	started := time.Date(2026, 10, 5, 12, 0, 22, 0, time.UTC)
	relaunched := started.Add(time.Minute)
	running := &processListEntry{Status: "Running", IsRunning: true, PID: 100, ProcessStartTime: &started}
	tests := []struct {
		name   string
		before *processListEntry
		after  *processListEntry
		want   bool
	}{
		{"left alone", running, &processListEntry{Status: "Running", IsRunning: true, PID: 100, ProcessStartTime: &started}, false},
		// A crash between the samples keeps the pid and start time: the process
		// still needs its restart.
		{"exited on its own", running, &processListEntry{Status: "Completed", PID: 100, ProcessStartTime: &started}, false},
		{"blank replacement", running, &processListEntry{Status: "Pending"}, true},
		{"relaunched replacement", running, &processListEntry{Status: "Running", IsRunning: true, PID: 200, ProcessStartTime: &relaunched}, true},
		// process-compose v1.120.0 keeps the start time across a restart.
		{"new pid under the old start time", running, &processListEntry{Status: "Running", IsRunning: true, PID: 200, ProcessStartTime: &started}, true},
		{"old pid under a new start time", running, &processListEntry{Status: "Running", IsRunning: true, PID: 100, ProcessStartTime: &relaunched}, true},
		// The replacement of a process whose config is disabled never launches.
		{"stopped and left disabled", running, &processListEntry{Status: "Disabled"}, false},
		{"skipped then pending", &processListEntry{Status: "Skipped"}, &processListEntry{Status: "Pending"}, true},
		{"skipped and still skipped", &processListEntry{Status: "Skipped"}, &processListEntry{Status: "Skipped"}, false},
		{"pending and still pending", &processListEntry{Status: "Pending"}, &processListEntry{Status: "Pending"}, false},
		{"newly registered", nil, &processListEntry{Status: "Pending"}, true},
		{"registered but left disabled", nil, &processListEntry{Status: "Disabled"}, false},
		{"unknown after the update", running, nil, false},
		{"never known", nil, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := processRelaunched(tt.before, tt.after); got != tt.want {
				t.Fatalf("processRelaunched() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBackendStatusReturnsParseError(t *testing.T) {
	backend := Backend{Runner: &stubListRunner{output: []byte("not json")}}
	got, err := backend.Status(t.Context(), runtime.StatusRequest{Root: "/stack", ControlPort: 10005})
	if err == nil || !strings.Contains(err.Error(), "parse process-compose status") {
		t.Fatalf("Status() error = %v, want parse error", err)
	}
	if got != nil {
		t.Fatalf("statuses = %v, want nil", got)
	}
}

func TestTransientNativeLogTailDoesNotExposeTruncatedSecrets(t *testing.T) {
	if err := transientJobSupport(); err != nil {
		t.Skip(err)
	}
	for _, secret := range []string{"boundary-secret-abcdefghijklmnopqrstuvwxyz", "private-first-line\nprivate-sensitive-last-line"} {
		t.Run(strings.ReplaceAll(secret, "\n", "-"), func(t *testing.T) {
			root := t.TempDir()
			logctx.RegisterSecrets(secret)
			payload := secret + "\n" + strings.Repeat("x", maxJobOutputBytes+8-len(secret)-1)
			fixture := filepath.Join(root, "fixture.log")
			if err := os.WriteFile(fixture, []byte(payload), 0600); err != nil {
				t.Fatal(err)
			}
			binary := filepath.Join(root, "fake-process-compose")
			script := fmt.Sprintf("#!/bin/sh\ncp %q \"$3\"\nexit 1\n", fixture)
			if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			backend := Backend{LookupPath: func(string) (string, error) { return binary, nil }}
			output, err := backend.runTransientJob(t.Context(), runtime.Target{Root: root}, "capture", Process{Command: "unused"})
			if err == nil {
				t.Fatal("expected failure")
			}
			if !strings.HasPrefix(string(output), runtime.LogTruncatedMarker) {
				t.Fatalf("native fallback was not exercised: %q", output)
			}
			if strings.Contains(string(output), secret[8:]) || strings.Contains(string(output), "private-sensitive-last-line") {
				t.Fatal("truncated native log exposed secret fragment")
			}
		})
	}
}

func TestTransientNativeStdoutTailRedactsMultilineSecrets(t *testing.T) {
	if err := transientJobSupport(); err != nil {
		t.Skip(err)
	}
	root := t.TempDir()
	material := "local-secret-material-long-line"
	secret := "BEGIN-PRIVATE-KEY-LINE\n" + material + "\nEND-PRIVATE-KEY-LINE"
	logctx.RegisterSecrets(secret)
	payload := secret + "\n" + strings.Repeat("x\n", (maxJobOutputBytes+6-len(secret)-1)/2)
	fixture := filepath.Join(root, "fixture.log")
	if err := os.WriteFile(fixture, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(root, "fake-process-compose")
	script := fmt.Sprintf("#!/bin/sh\ncat %q\nexit 1\n", fixture)
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	backend := Backend{LookupPath: func(string) (string, error) { return binary, nil }}
	output, err := backend.runTransientJob(t.Context(), runtime.Target{Root: root}, "capture", Process{Command: "unused"})
	if err == nil {
		t.Fatal("expected failure")
	}
	if strings.Contains(string(output), material) {
		t.Fatal("native stdout tail exposed complete private-key line after dropping registered multiline key prefix")
	}
}

// process-compose's foreground run sets the terminal's title to
// "process-compose: <host>/<directory>". Neither that nor a job's colours
// reach the output or the error a receipt keeps.
func TestTransientNativeDiagnosticsDropTerminalControls(t *testing.T) {
	if err := transientJobSupport(); err != nil {
		t.Skip(err)
	}
	root := t.TempDir()
	binary := filepath.Join(root, "fake-process-compose")
	script := "#!/bin/sh\nprintf '\\033]0;process-compose: razor.local/001\\007pg_dump: \\033[31merror\\033[0m: connection refused\\n'\nexit 1\n"
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	backend := Backend{LookupPath: func(string) (string, error) { return binary, nil }}
	output, err := backend.runTransientJob(t.Context(), runtime.Target{Root: root}, "capture", Process{Command: "unused"})
	if err == nil {
		t.Fatal("expected failure")
	}
	if string(output) != "pg_dump: error: connection refused\n" {
		t.Fatalf("output = %q, want the job's text alone", output)
	}
	if message := err.Error(); strings.Contains(message, "\x1b") || strings.Contains(message, "razor.local") || !strings.Contains(message, "native output: pg_dump: error: connection refused") {
		t.Fatalf("error = %q, want the job's text without terminal controls", message)
	}
}

func TestRunJobStreamsUsesFD3ForSaveAndKeepsNativeOutputAsDiagnostics(t *testing.T) {
	if err := transientJobSupport(); err != nil {
		t.Skip(err)
	}
	root := t.TempDir()
	capturedConfig := filepath.Join(root, "captured.yaml")
	binary := filepath.Join(root, "fake-process-compose")
	script := fmt.Sprintf("#!/bin/sh\ncp \"$8\" %q\nprintf 'artifact\\000bytes' >&3\nprintf 'native diagnostic\\n' >&2\n", capturedConfig)
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	configuration, err := Marshal(File{Version: "0.5", Processes: map[string]Process{"capture": {Command: "printf original"}}})
	if err != nil {
		t.Fatal(err)
	}
	backend := Backend{LookupPath: func(string) (string, error) { return binary, nil }}
	var artifact bytes.Buffer
	diagnostics, err := backend.RunJobStreams(t.Context(), runtime.Target{Root: root}, runtime.JobSpec{
		Name: "capture", Configuration: configuration, Transient: true,
	}, runtime.JobStreams{Role: runtime.StreamRoleSave, Stdout: &artifact})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(artifact.Bytes(), []byte("artifact\x00bytes")) {
		t.Fatalf("artifact = %q", artifact.Bytes())
	}
	if string(diagnostics) != "native diagnostic\n" {
		t.Fatalf("diagnostics = %q", diagnostics)
	}
	compiled, err := os.ReadFile(capturedConfig)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(compiled), "command: exec 1>&3 3>&-; printf original") {
		t.Fatalf("compiled configuration does not route stdout to fd 3:\n%s", compiled)
	}
}

func TestRunJobStreamsRoutesNonSaveStdoutThroughFD3(t *testing.T) {
	if err := transientJobSupport(); err != nil {
		t.Skip(err)
	}
	root := t.TempDir()
	capturedConfig := filepath.Join(root, "captured.yaml")
	binary := filepath.Join(root, "fake-process-compose")
	script := fmt.Sprintf("#!/bin/sh\ncp \"$8\" %q\nprintf checked >&3\n", capturedConfig)
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	configuration, err := Marshal(File{Version: "0.5", Processes: map[string]Process{"check": {Command: "printf original"}}})
	if err != nil {
		t.Fatal(err)
	}
	backend := Backend{LookupPath: func(string) (string, error) { return binary, nil }}
	var stdout bytes.Buffer
	_, err = backend.RunJobStreams(t.Context(), runtime.Target{Root: root}, runtime.JobSpec{
		Name: "check", Configuration: configuration, Transient: true,
	}, runtime.JobStreams{Role: runtime.StreamRoleCheck, Stdout: &stdout})
	if err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "checked" {
		t.Fatalf("stdout = %q, want checked", stdout.String())
	}
	compiled, err := os.ReadFile(capturedConfig)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(compiled), "command: exec 1>&3 3>&-; printf original") {
		t.Fatalf("compiled configuration does not route stdout to fd 3:\n%s", compiled)
	}
}

func TestRunJobStreamsLeavesNonSaveCommandUntouchedWithoutStdout(t *testing.T) {
	if err := transientJobSupport(); err != nil {
		t.Skip(err)
	}
	root := t.TempDir()
	capturedConfig := filepath.Join(root, "captured.yaml")
	binary := filepath.Join(root, "fake-process-compose")
	script := fmt.Sprintf("#!/bin/sh\ncp \"$8\" %q\n", capturedConfig)
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	configuration, err := Marshal(File{Version: "0.5", Processes: map[string]Process{"check": {Command: "printf original"}}})
	if err != nil {
		t.Fatal(err)
	}
	backend := Backend{LookupPath: func(string) (string, error) { return binary, nil }}
	_, err = backend.RunJobStreams(t.Context(), runtime.Target{Root: root}, runtime.JobSpec{
		Name: "check", Configuration: configuration, Transient: true,
	}, runtime.JobStreams{Role: runtime.StreamRoleCheck})
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := os.ReadFile(capturedConfig)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(compiled), "1>&3") || !strings.Contains(string(compiled), "command: printf original") {
		t.Fatalf("non-save command was changed:\n%s", compiled)
	}
}

type localReadError struct{ err error }

func (r localReadError) Read([]byte) (int, error) { return 0, r.err }

func TestRunJobStreamsReturnsStdinCopyError(t *testing.T) {
	if err := transientJobSupport(); err != nil {
		t.Skip(err)
	}
	root := t.TempDir()
	binary := filepath.Join(root, "fake-process-compose")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\ncat >/dev/null\n"), 0700); err != nil {
		t.Fatal(err)
	}
	configuration, err := Marshal(File{Version: "0.5", Processes: map[string]Process{"restore": {Command: "unused"}}})
	if err != nil {
		t.Fatal(err)
	}
	readErr := errors.New("stdin failed")
	backend := Backend{LookupPath: func(string) (string, error) { return binary, nil }}
	_, err = backend.RunJobStreams(t.Context(), runtime.Target{Root: root}, runtime.JobSpec{
		Name: "restore", Configuration: configuration, Transient: true,
	}, runtime.JobStreams{Role: runtime.StreamRoleRestore, Stdin: localReadError{err: readErr}})
	if !errors.Is(err, readErr) {
		t.Fatalf("RunJobStreams() error = %v, want %v", err, readErr)
	}
}

func TestRunJobStreamsBoundsAnInheritedFDHeldByABackgroundChild(t *testing.T) {
	if err := transientJobSupport(); err != nil {
		t.Skip(err)
	}
	root := t.TempDir()
	binary := filepath.Join(root, "fake-process-compose")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nsleep 30 >/dev/null 2>&1 &\nprintf done >&3\n"), 0700); err != nil {
		t.Fatal(err)
	}
	configuration, err := Marshal(File{Version: "0.5", Processes: map[string]Process{"save": {
		Command: "sleep 30 & printf done", Shutdown: &Shutdown{TimeoutSeconds: 1},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	started := time.Now()
	var stdout bytes.Buffer
	_, err = (Backend{LookupPath: func(string) (string, error) { return binary, nil }}).RunJobStreams(ctx, runtime.Target{Root: root}, runtime.JobSpec{
		Name: "save", Configuration: configuration, Transient: true,
	}, runtime.JobStreams{Role: runtime.StreamRoleSave, Stdout: &stdout})
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunJobStreams() error = %v, want success or the context deadline", err)
	}
	if stdout.String() != "done" {
		t.Fatalf("stdout = %q, want done", stdout.String())
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("RunJobStreams() returned after %s, want within context deadline plus wait delay", elapsed)
	}
}

type firstWriteStall struct {
	delay time.Duration
	once  sync.Once
	bytes.Buffer
}

func (w *firstWriteStall) Write(data []byte) (int, error) {
	w.once.Do(func() { time.Sleep(w.delay) })
	return w.Buffer.Write(data)
}

func TestRunJobStreamsDoesNotCountASlowConsumerWriteAsIdleOutput(t *testing.T) {
	if err := transientJobSupport(); err != nil {
		t.Skip(err)
	}
	root := t.TempDir()
	binary := filepath.Join(root, "fake-process-compose")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nhead -c 20000 /dev/zero >&3\n"), 0700); err != nil {
		t.Fatal(err)
	}
	configuration, err := Marshal(File{Version: "0.5", Processes: map[string]Process{"save": {
		Command: "head -c 20000 /dev/zero", Shutdown: &Shutdown{TimeoutSeconds: 1},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	consumer := &firstWriteStall{delay: 4 * time.Second}
	_, err = (Backend{LookupPath: func(string) (string, error) { return binary, nil }}).RunJobStreams(t.Context(), runtime.Target{Root: root}, runtime.JobSpec{
		Name: "save", Configuration: configuration, Transient: true,
	}, runtime.JobStreams{Role: runtime.StreamRoleSave, Stdout: consumer})
	if err != nil {
		t.Fatalf("RunJobStreams() error = %v, want the slow consumer to receive a complete save", err)
	}
	if consumer.Len() != 20000 {
		t.Fatalf("consumer received %d bytes, want 20000", consumer.Len())
	}
}

func TestCopyForegroundOutputBoundsAnIdleReadAfterProcessExit(t *testing.T) {
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	defer write.Close()
	var processExited atomic.Bool
	processExited.Store(true)
	started := time.Now()
	err = copyForegroundOutput(io.Discard, read, &processExited, 10*time.Millisecond)
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("copyForegroundOutput() error = %v, want idle-read deadline", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("idle read returned after %s, want the bounded deadline", elapsed)
	}
}

func TestRunJobStreamsValidatesRole(t *testing.T) {
	configuration, err := Marshal(File{Version: "0.5", Processes: map[string]Process{"capture": {Command: "unused"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []runtime.StreamRole{"", "unknown"} {
		_, err := NewBackend().RunJobStreams(t.Context(), runtime.Target{}, runtime.JobSpec{Name: "capture", Configuration: configuration, Transient: true}, runtime.JobStreams{Role: role})
		if err == nil || !strings.Contains(err.Error(), "unknown streaming job role") {
			t.Fatalf("role %q error = %v, want validation error", role, err)
		}
	}
}

func TestRunJobStreamsPassesStdinWithoutATerminal(t *testing.T) {
	if err := transientJobSupport(); err != nil {
		t.Skip(err)
	}
	root := t.TempDir()
	received := filepath.Join(root, "received")
	binary := filepath.Join(root, "fake-process-compose")
	script := fmt.Sprintf("#!/bin/sh\ncat > %q\nprintf 'restore diagnostic\\n' >&2\n", received)
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	configuration, err := Marshal(File{Version: "0.5", Processes: map[string]Process{"restore": {Command: "unused"}}})
	if err != nil {
		t.Fatal(err)
	}
	backend := Backend{LookupPath: func(string) (string, error) { return binary, nil }}
	payload := []byte("binary\x00restore")
	diagnostics, err := backend.RunJobStreams(t.Context(), runtime.Target{Root: root}, runtime.JobSpec{
		Name: "restore", Configuration: configuration, Transient: true,
	}, runtime.JobStreams{Role: runtime.StreamRoleRestore, Stdin: bytes.NewReader(payload)})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(received)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) || string(diagnostics) != "restore diagnostic\n" {
		t.Fatalf("received = %q, diagnostics = %q", got, diagnostics)
	}
	diagnostics, err = backend.RunJobStreams(t.Context(), runtime.Target{Root: root}, runtime.JobSpec{
		Name: "restore", Configuration: configuration, Transient: true,
	}, runtime.JobStreams{Role: runtime.StreamRoleRestore})
	if err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(received)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 || string(diagnostics) != "restore diagnostic\n" {
		t.Fatalf("nil stdin delivered %q, diagnostics = %q; want /dev/null", got, diagnostics)
	}
}

func TestRunJobStreamsRefusesSharedLocalJob(t *testing.T) {
	configuration, err := Marshal(File{Version: "0.5", Processes: map[string]Process{"capture": {Command: "unused"}}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = NewBackend().RunJobStreams(t.Context(), runtime.Target{}, runtime.JobSpec{Name: "capture", Configuration: configuration}, runtime.JobStreams{Role: runtime.StreamRoleSave})
	var capability *runtime.JobCapabilityError
	if !errors.As(err, &capability) {
		t.Fatalf("RunJobStreams() error = %v, want JobCapabilityError", err)
	}
}

// A transient job stays out of the registration path that serves a process the
// supervisor has not loaded (addMissingProcess): it runs under its own
// foreground supervisor, so the shared one gets no request at all, let alone a
// project post that would relaunch the processes it runs.
func TestRunJobKeepsTransientJobOutOfTheSharedSupervisor(t *testing.T) {
	if err := transientJobSupport(); err != nil {
		t.Skip(err)
	}
	supervisor := &fakeSupervisor{name: "capture", missing: true}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		supervisor.ServeHTTP(w, r)
	}))
	defer server.Close()
	root := t.TempDir()
	binary := filepath.Join(root, "fake-process-compose")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\necho transient-ok\n"), 0700); err != nil {
		t.Fatal(err)
	}
	config, err := Marshal(File{Version: "0.5", Processes: map[string]Process{"capture": {Command: "unused"}}})
	if err != nil {
		t.Fatal(err)
	}
	backend := Backend{Runner: supervisor, LookupPath: func(string) (string, error) { return binary, nil }}
	// A job run through the shared supervisor would wait on it for good.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	output, err := backend.RunJob(ctx, runtime.Target{Root: root, ControlPort: serverPort(t, server)}, runtime.JobSpec{Name: "capture", Configuration: config, Transient: true})
	if err != nil || !strings.Contains(string(output), "transient-ok") {
		t.Fatalf("RunJob() = %q, %v; want the foreground run's output", output, err)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("shared supervisor got %d requests; want none", got)
	}
	if posts, restarts, _ := supervisor.observed(); posts != 0 || restarts != 0 {
		t.Fatalf("shared supervisor got %d updates and %d restarts; want none", posts, restarts)
	}
}

func TestStopAbsentSupervisorIsAlreadyStopped(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	port := serverPort(t, server)
	server.Close()
	runner := &recordingRunner{}
	if err := (Backend{Runner: runner}).Stop(t.Context(), runtime.Target{Root: t.TempDir(), ControlPort: port, Services: []string{"web"}}); err != nil {
		t.Fatal(err)
	}
	if len(runner.args) != 0 {
		t.Fatalf("unexpected command: %v", runner.args)
	}
}

func TestStopSkipsMissingProcessesButStopsEveryPresentTarget(t *testing.T) {
	root := t.TempDir()
	project := newFakeProject(root, map[string]processListEntry{"web": {Status: "Running", PID: 1}})
	port := project.serve(t)
	runner := &recordingRunner{}
	backend := Backend{Runner: runner}
	if err := backend.Stop(t.Context(), runtime.Target{Root: root, ControlPort: port, Services: []string{"missing"}}); err != nil {
		t.Fatal(err)
	}
	if len(runner.args) != 0 {
		t.Fatalf("command for absent process: %v", runner.args)
	}
	if err := backend.Stop(t.Context(), runtime.Target{Root: root, ControlPort: port, Services: []string{"missing", "web"}}); err != nil {
		t.Fatal(err)
	}
	want := []string{"--address", "127.0.0.1", "--port", strconv.Itoa(port), "process", "stop", "web"}
	if !reflect.DeepEqual(runner.args, want) {
		t.Fatalf("args = %v, want %v", runner.args, want)
	}
}

func TestStopTerminalAndDisabledProcessesAreAlreadyStopped(t *testing.T) {
	root := t.TempDir()
	project := newFakeProject(root, map[string]processListEntry{
		"completed": {Status: "Completed"},
		"error":     {Status: "Error"},
		"skipped":   {Status: "Skipped"},
		"disabled":  {Status: "Disabled"},
	})
	port := project.serve(t)
	runner := &recordingRunner{}
	if err := (Backend{Runner: runner}).Stop(t.Context(), runtime.Target{
		Root: root, ControlPort: port, Services: []string{"completed", "error", "skipped", "disabled"},
	}); err != nil {
		t.Fatal(err)
	}
	if len(runner.args) != 0 {
		t.Fatalf("command for stopped processes: %v", runner.args)
	}
}

func TestStopMixedTargetsKeepsRunningAndTransitionalProcesses(t *testing.T) {
	root := t.TempDir()
	project := newFakeProject(root, map[string]processListEntry{
		"completed":         {Status: "Completed"},
		"disabled":          {Status: "Disabled"},
		"running":           {Status: "Running", IsRunning: true},
		"pending":           {Status: "Pending"},
		"scheduled":         {Status: "Scheduled"},
		"restarting":        {Status: "Restarting"},
		"unknown":           {Status: "Unknown"},
		"running-completed": {Status: "Completed", IsRunning: true},
		"running-error":     {Status: "Error", IsRunning: true},
		"running-skipped":   {Status: "Skipped", IsRunning: true},
		"running-disabled":  {Status: "Disabled", IsRunning: true},
	})
	port := project.serve(t)
	runner := &recordingRunner{}
	services := []string{"completed", "running", "missing", "disabled", "pending", "scheduled", "restarting", "unknown", "running-completed", "running-error", "running-skipped", "running-disabled"}
	if err := (Backend{Runner: runner}).Stop(t.Context(), runtime.Target{Root: root, ControlPort: port, Services: services}); err != nil {
		t.Fatal(err)
	}
	want := []string{"--address", "127.0.0.1", "--port", strconv.Itoa(port), "process", "stop", "running", "pending", "scheduled", "restarting", "unknown", "running-completed", "running-error", "running-skipped", "running-disabled"}
	if !reflect.DeepEqual(runner.args, want) {
		t.Fatalf("args = %v, want %v", runner.args, want)
	}
}

func TestStopPreservesCommandFailure(t *testing.T) {
	root := t.TempDir()
	project := newFakeProject(root, map[string]processListEntry{
		"completed": {Status: "Completed"},
		"web":       {Status: "Running", IsRunning: true},
	})
	port := project.serve(t)
	failure := errors.New("stop failed")
	runner := &stubListRunner{err: failure}
	err := (Backend{Runner: runner}).Stop(t.Context(), runtime.Target{Root: root, ControlPort: port, Services: []string{"completed", "web"}})
	if !errors.Is(err, failure) {
		t.Fatalf("Stop error = %v, want %v", err, failure)
	}
	want := []string{"--address", "127.0.0.1", "--port", strconv.Itoa(port), "process", "stop", "web"}
	if !reflect.DeepEqual(runner.args, want) {
		t.Fatalf("args = %v, want %v", runner.args, want)
	}
}

// stopRunner answers a `process stop` by running onStop, as a supervisor
// whose processes change state while it handles the stop does, and then
// returning err.
type stopRunner struct {
	onStop func()
	err    error
	args   []string
}

func (r *stopRunner) Run(_ context.Context, _ string, _ []string, _ string, args ...string) ([]byte, error) {
	r.args = append([]string(nil), args...)
	if hasArg(args, "stop") && r.onStop != nil {
		r.onStop()
	}
	return nil, r.err
}

func (p *fakeProject) setState(name string, state processListEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	state.Name = name
	p.processes[name].state = state
}

func TestStopAcceptsProcessesThatEndedBeforeTheSupervisorStoppedThem(t *testing.T) {
	root := t.TempDir()
	project := newFakeProject(root, map[string]processListEntry{
		"web":    {Status: "Running", IsRunning: true},
		"worker": {Status: "Running", IsRunning: true},
	})
	port := project.serve(t)
	// process-compose v1.122.0 refuses to stop a process that has ended, and
	// exits 1 naming it (probed).
	runner := &stopRunner{err: errors.New("Successfully stopped 'worker' but encountered failures for: 'web'")}
	runner.onStop = func() {
		project.setState("web", processListEntry{Status: "Completed"})
		project.setState("worker", processListEntry{Status: "Disabled"})
	}
	if err := (Backend{Runner: runner}).Stop(t.Context(), runtime.Target{Root: root, ControlPort: port, Services: []string{"web", "worker"}}); err != nil {
		t.Fatalf("Stop() = %v, want nil once every named process reads as stopped", err)
	}
	want := []string{"--address", "127.0.0.1", "--port", strconv.Itoa(port), "process", "stop", "web", "worker"}
	if !reflect.DeepEqual(runner.args, want) {
		t.Fatalf("args = %v, want %v", runner.args, want)
	}
}

func TestStopKeepsTheFailureWhileANamedProcessStillRunsOrMayLaunch(t *testing.T) {
	for _, after := range []processListEntry{
		{Status: "Running", IsRunning: true},
		{Status: "Pending"},
		{Status: "Restarting"},
		{Status: "Completed", IsRunning: true},
	} {
		t.Run(after.Status, func(t *testing.T) {
			root := t.TempDir()
			project := newFakeProject(root, map[string]processListEntry{
				"web":    {Status: "Running", IsRunning: true},
				"worker": {Status: "Running", IsRunning: true},
			})
			port := project.serve(t)
			failure := errors.New("Failed to stop: 'worker'")
			runner := &stopRunner{err: failure}
			runner.onStop = func() {
				project.setState("web", processListEntry{Status: "Completed"})
				project.setState("worker", after)
			}
			err := (Backend{Runner: runner}).Stop(t.Context(), runtime.Target{Root: root, ControlPort: port, Services: []string{"web", "worker"}})
			if !errors.Is(err, failure) {
				t.Fatalf("Stop() = %v, want %v while worker is %+v", err, failure, after)
			}
		})
	}
}

func TestStopKeepsTheFailureWhenASkippedRequestedProcessStarted(t *testing.T) {
	root := t.TempDir()
	project := newFakeProject(root, map[string]processListEntry{
		"web":    {Status: "Running", IsRunning: true},
		"worker": {Status: "Completed"},
	})
	port := project.serve(t)
	failure := errors.New("Failed to stop: 'web'")
	runner := &stopRunner{err: failure}
	runner.onStop = func() {
		project.setState("web", processListEntry{Status: "Completed"})
		project.setState("worker", processListEntry{Status: "Running", IsRunning: true})
	}
	err := (Backend{Runner: runner}).Stop(t.Context(), runtime.Target{Root: root, ControlPort: port, Services: []string{"web", "worker"}})
	if !errors.Is(err, failure) {
		t.Fatalf("Stop() = %v, want %v: worker, skipped as completed, started during the stop", err, failure)
	}
	want := []string{"--address", "127.0.0.1", "--port", strconv.Itoa(port), "process", "stop", "web"}
	if !reflect.DeepEqual(runner.args, want) {
		t.Fatalf("args = %v, want %v", runner.args, want)
	}
}

func TestStopKeepsTheFailureWhenAnotherProjectNowServesThePort(t *testing.T) {
	root := t.TempDir()
	project := newFakeProject(root, map[string]processListEntry{"web": {Status: "Running", IsRunning: true}})
	port := project.serve(t)
	failure := errors.New("Failed to stop: 'web'")
	runner := &stopRunner{err: failure}
	runner.onStop = func() {
		project.setState("web", processListEntry{Status: "Completed"})
		project.mu.Lock()
		project.fileNames = []string{filepath.Join(t.TempDir(), "process-compose.yaml")}
		project.mu.Unlock()
	}
	err := (Backend{Runner: runner}).Stop(t.Context(), runtime.Target{Root: root, ControlPort: port, Services: []string{"web"}})
	if !errors.Is(err, failure) {
		t.Fatalf("Stop() = %v, want %v when another project's supervisor answers the re-read", err, failure)
	}
}

func TestStopAcceptsASupervisorThatExitedWithItsLastProcess(t *testing.T) {
	root := t.TempDir()
	project := newFakeProject(root, map[string]processListEntry{"web": {Status: "Running", IsRunning: true}})
	server := httptest.NewServer(project)
	defer server.Close()
	runner := &stopRunner{err: errors.New("Failed to stop: 'web'"), onStop: server.Close}
	if err := (Backend{Runner: runner}).Stop(t.Context(), runtime.Target{Root: root, ControlPort: serverPort(t, server), Services: []string{"web"}}); err != nil {
		t.Fatalf("Stop() = %v, want nil once the supervisor no longer serves", err)
	}
}

func TestStopKeepsTheFailureWhenStatesCannotBeRead(t *testing.T) {
	root := t.TempDir()
	project := newFakeProject(root, map[string]processListEntry{"web": {Status: "Running", IsRunning: true}})
	var forbid atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if forbid.Load() && strings.HasPrefix(r.URL.Path, "/process/") {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		project.ServeHTTP(w, r)
	}))
	defer server.Close()
	failure := errors.New("Failed to stop: 'web'")
	runner := &stopRunner{err: failure, onStop: func() { forbid.Store(true) }}
	err := (Backend{Runner: runner}).Stop(t.Context(), runtime.Target{Root: root, ControlPort: serverPort(t, server), Services: []string{"web"}})
	if !errors.Is(err, failure) {
		t.Fatalf("Stop() = %v, want %v when the states cannot be read again", err, failure)
	}
}

func TestStopDoesNotTreatControlPlaneFailureAsAbsence(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live":
			_, _ = w.Write([]byte(`{"status":"alive"}`))
		case "/project/state":
			http.NotFound(w, r)
		default:
			http.Error(w, "forbidden", http.StatusForbidden)
		}
	}))
	defer server.Close()
	runner := &recordingRunner{}
	err := (Backend{Runner: runner}).Stop(t.Context(), runtime.Target{Root: t.TempDir(), ControlPort: serverPort(t, server), Services: []string{"web"}})
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("Stop error = %v, want control-plane failure", err)
	}
	if len(runner.args) != 0 {
		t.Fatalf("command after failed state read: %v", runner.args)
	}
}

func TestProtectedApplyRefusesNewServiceWithoutProjectReplacement(t *testing.T) {
	root := t.TempDir()
	project := newFakeProject(root, map[string]processListEntry{"held": {Status: "Completed"}})
	port := project.serve(t)
	document, err := Marshal(File{Version: "0.5", Processes: map[string]Process{"new": {Command: "new"}}})
	if err != nil {
		t.Fatal(err)
	}
	err = (Backend{Runner: project}).Apply(t.Context(), runtime.Target{Root: root, ControlPort: port, Services: []string{"new"}, Configuration: document, ProtectStopped: true, DependenciesSatisfied: true})
	if err == nil || !strings.Contains(err.Error(), "cannot register service") {
		t.Fatalf("Apply = %v", err)
	}
	if writes := project.writes(); len(writes) != 0 {
		t.Fatalf("unsafe project write: %v", writes)
	}
}

func TestApplyOmitsPrerequisitesAlreadySatisfiedByOperation(t *testing.T) {
	root := t.TempDir()
	project := newFakeProject(root, map[string]processListEntry{"web": {Status: "Completed"}})
	port := project.serve(t)
	document, err := Marshal(File{Version: "0.5", Processes: map[string]Process{"web": {Command: "web", DependsOn: map[string]ProcessDependency{"isolated-job": {Condition: "process_completed_successfully"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := (Backend{Runner: project}).Apply(t.Context(), runtime.Target{Root: root, ControlPort: port, Services: []string{"web"}, Configuration: document, DependenciesSatisfied: true}); err != nil {
		t.Fatal(err)
	}
	project.mu.Lock()
	dependencies := project.processes["web"].config["dependsOn"]
	project.mu.Unlock()
	if dependencies != nil {
		t.Fatalf("native service still waits for isolated prerequisite: %#v", dependencies)
	}
}

func TestNativeGenerationChangesOnManualRestartPID(t *testing.T) {
	runner := &stubListRunner{output: []byte(`[{"name":"job","status":"Completed","pid":100,"exit_code":0}]`)}
	backend := Backend{Runner: runner}
	before, err := backend.Status(t.Context(), runtime.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	runner.output = []byte(`[{"name":"job","status":"Completed","pid":101,"exit_code":0}]`)
	after, err := backend.Status(t.Context(), runtime.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if before[0].Generation == after[0].Generation {
		t.Fatal("manual restart reused native generation despite changed PID")
	}
}

func TestChildEnvKeepsProcessComposeOffTheRootDotenvForOperatorEnvFiles(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("ANGEE_SECRET_DEPLOY_KEY=private\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(root, "run", "runtime.env")
	if err := os.WriteFile(copyPath, []byte("ANGEE_SECRET_DB_PASSWORD=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env, err := childEnv(root, copyPath)
	if err != nil || !slices.Equal(env, []string{"ANGEE_SECRET_DB_PASSWORD=x", "PC_DISABLE_DOTENV=1"}) {
		t.Fatalf("copy: env = %q, err = %v", env, err)
	}
	// A copy that could not be written still keeps process-compose off the root .env.
	env, err = childEnv(root, filepath.Join(root, "run", "missing.env"))
	if err != nil || !slices.Equal(env, []string{"PC_DISABLE_DOTENV=1"}) {
		t.Fatalf("missing copy: env = %q, err = %v", env, err)
	}
	// The root .env itself, or a file outside run/, keeps process-compose's own loading.
	env, err = childEnv(root, filepath.Join(root, ".env"))
	if err != nil || !slices.Equal(env, []string{"ANGEE_SECRET_DEPLOY_KEY=private"}) {
		t.Fatalf("root .env: env = %q, err = %v", env, err)
	}
	if env, err = childEnv(root, filepath.Join(root, "runner.env")); err != nil || slices.Contains(env, "PC_DISABLE_DOTENV=1") {
		t.Fatalf("outside run/: env = %q, err = %v", env, err)
	}
	if env, err = childEnv(root, ""); err != nil || env != nil {
		t.Fatalf("no env file: env = %q, err = %v", env, err)
	}
}
