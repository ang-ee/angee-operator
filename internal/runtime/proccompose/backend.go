package proccompose

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ang-ee/angee-operator/internal/logctx"
	"github.com/ang-ee/angee-operator/internal/runtime"
	"gopkg.in/yaml.v3"
)

const processComposeInstallPackage = "github.com/f1bonacc1/process-compose@latest"

// controlPlaneTimeout bounds control-plane reads. Replacing a definition
// can block through the live process's grace, so writes use postMutation.
const controlPlaneTimeout = 30 * time.Second

// controlPlaneClient issues the process-compose REST calls. It replaces
// http.DefaultClient, which has no timeout and can hang a job or status call
// indefinitely against a stuck supervisor.
var controlPlaneClient = &http.Client{Timeout: controlPlaneTimeout}

// supervisorProbeTimeout bounds one liveness probe of the control port. The
// probe is a trivial loopback request, so a listener that takes longer is not a
// supervisor Up can work with.
const supervisorProbeTimeout = 2 * time.Second

// defaultSupervisorReadyTimeout bounds how long Up waits for a supervisor it
// launched to answer. process-compose v1.120.0 already waits up to 5s for its
// daemon before `up -D` returns; older releases return at once.
const defaultSupervisorReadyTimeout = 10 * time.Second

// supervisorPollInterval spaces the liveness probes while Up waits.
const supervisorPollInterval = 100 * time.Millisecond

// maxJobOutputBytes bounds the output RunJob returns of a run, its newest
// lines kept (runtime.LimitLogBytes).
const maxJobOutputBytes = 1 << 20

type Runner interface {
	Run(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error)
}

type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = runtime.ChildEnviron(env)
	// `up -D` forks the supervisor and exits. Should a daemon ever keep the
	// output pipe open, stop waiting for it shortly after the command exits
	// (Wait then reports exec.ErrWaitDelay) instead of blocking for its life.
	cmd.WaitDelay = time.Second
	trace := logctx.TraceExec(ctx, name, args, dir, slog.Any("env", logctx.EnvKeys(env)))
	out, err := cmd.CombinedOutput()
	trace(out, err)
	if err != nil {
		return out, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

type Backend struct {
	Runner                Runner
	Stdin                 io.Reader
	LookupPath            func(string) (string, error)
	GoBinPath             func(context.Context) (string, error)
	InstallProcessCompose func(context.Context, io.Writer, io.Writer) error
	// SupervisorReadyTimeout bounds how long Up waits for the supervisor it
	// launched to answer on the control port. Zero means
	// defaultSupervisorReadyTimeout.
	SupervisorReadyTimeout time.Duration
}

func NewBackend() Backend {
	return Backend{Runner: ExecRunner{}}
}

func (b Backend) Build(context.Context, runtime.Target) error {
	return nil
}

// Up brings the target's processes up under a detached supervisor. A supervisor
// already serving the control port owns the project, so Up starts the processes
// through it (see upThroughSupervisor); otherwise it launches one and waits until
// it answers.
func (b Backend) Up(ctx context.Context, target runtime.Target) error {
	target.ControlPort = effectiveControlPort(target.ControlPort)
	serving, err := b.supervisorServing(ctx, target)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("process-compose control port 127.0.0.1:%d is in use, but no process-compose supervisor answers on it: %w", target.ControlPort, err)
	}
	if serving {
		if err := b.checkSupervisorProject(ctx, target); err != nil {
			return err
		}
		return b.upThroughSupervisor(ctx, target)
	}
	if _, err := b.run(ctx, target.Root, target.EnvFile, b.upArgs(target, true)...); err != nil {
		return err
	}
	return b.awaitSupervisor(ctx, target)
}

func (b Backend) UpForeground(ctx context.Context, target runtime.Target, stdout io.Writer, stderr io.Writer) error {
	return b.runForeground(ctx, target.Root, target.EnvFile, stdout, stderr, foregroundOptions{prompt: true}, b.upArgs(target, false)...)
}

// upArgs returns the `process-compose up` arguments for a detached or a
// foreground supervisor.
func (b Backend) upArgs(target runtime.Target, detached bool) []string {
	args := b.baseArgs(target.Root, target.ControlPort)
	if path, explicit := supervisorLogFile(target); !explicit {
		// A file, so without the terminal's color codes.
		args = append(args, "--log-file", path, "--log-no-color")
	}
	args = append(args, "up")
	if detached {
		// `-D` (`--detached`) daemonises; lowercase `-d` is `--hide-disabled`
		// and would leave the supervisor in the foreground.
		args = append(args, "-D")
	}
	// `--keep-project` keeps the supervisor up after its last process ends.
	// Without it, a stack whose processes have all completed or been skipped
	// loses the supervisor, and with it every process state and log, such as
	// the failed job `angee dev` and `angee job list` report; `angee down`
	// and Ctrl-C still stop it. `--tui=false` prevents the supervisor from
	// trying to attach a TUI on a process that has no controlling terminal
	// (which is the normal case for `angee stack up --root ...` from a
	// non-interactive shell or under another supervisor).
	args = append(args, "--keep-project", "--tui=false")
	return append(args, target.Services...)
}

func (b Backend) Down(ctx context.Context, target runtime.Target) error {
	target.ControlPort = effectiveControlPort(target.ControlPort)
	serving, err := b.supervisorServing(ctx, target)
	if err != nil || !serving {
		return err
	}
	if err := b.checkSupervisorProject(ctx, target); err != nil {
		if b.supervisorGone(ctx, target) {
			return nil
		}
		return err
	}
	// `down` is a CLIENT command in process-compose v2 — it connects to
	// the running supervisor and asks it to terminate. Do NOT pass -f
	// (config-file flag is for `up`, the server command); doing so makes
	// process-compose print --help and exit 0. Like every client command it
	// runs with the stack's env file, which may hold the API token the
	// supervisor requires.
	args := b.clientArgs(target.ControlPort)
	args = append(args, "down")
	_, downErr := b.run(ctx, target.Root, target.EnvFile, args...)
	// The native down command waits through the old definitions' graces.
	// Its exit code alone is insufficient to let Compose tear down dependencies.
	// Check the entire live project, including services since removed from disk.
	target.Services = nil
	stopped, err := b.servicesStopped(ctx, target)
	if err != nil {
		if b.supervisorGone(ctx, target) {
			return nil
		}
		return errors.Join(downErr, fmt.Errorf("confirm local shutdown: %w", err))
	}
	if !stopped {
		return errors.Join(downErr, errors.New("process-compose still has active services after down"))
	}
	return nil
}

// The supervisor can close its listener between a successful probe and
// the next read. Only a refused connection confirms that it has gone.
func (b Backend) supervisorGone(ctx context.Context, target runtime.Target) bool {
	serving, err := b.supervisorServing(ctx, target)
	return err == nil && !serving
}

func (b Backend) Start(ctx context.Context, target runtime.Target) error {
	plan, err := b.PlanStart(ctx, target)
	if err != nil {
		return err
	}
	return plan.Run(ctx, target.Services)
}

// PlanStart checks the whole selection before changing any process. Unlike
// Up, start never expands dependencies or registers a missing process.
func (b Backend) PlanStart(ctx context.Context, target runtime.Target) (runtime.StartPlan, error) {
	target.ControlPort = effectiveControlPort(target.ControlPort)
	if err := b.checkSupervisorProject(ctx, target); err != nil {
		return nil, err
	}
	if len(target.Configuration) == 0 {
		return nil, fmt.Errorf("start requires the resolved process-compose configuration")
	}
	document, err := compiledFile(target)
	if err != nil {
		return nil, err
	}
	states := make(map[string]*processListEntry, len(target.Services))
	for _, name := range target.Services {
		state, err := b.processState(ctx, target, name)
		if err != nil {
			return nil, fmt.Errorf("get state of process %s: %w", name, err)
		}
		states[name] = state
	}
	plan := make(runtime.StartPlan)
	for _, name := range target.Services {
		needed, err := needsStart(states[name], name, target.ControlPort)
		if err != nil {
			return nil, err
		}
		if !needed {
			continue
		}
		process, ok := document.Processes[name]
		if !ok {
			return nil, fmt.Errorf("process %s is absent from the generated process-compose config", name)
		}
		updates, err := processUpdates(process, target.DependenciesSatisfied)
		if err != nil {
			return nil, err
		}
		plan[name] = func(ctx context.Context) error {
			// Earlier names may have taken a full grace to start. A crash
			// loop can have recovered or entered teardown in the meantime.
			before, err := b.knownProcessState(ctx, target, name)
			if err != nil {
				return err
			}
			if needed, err := needsStart(before, name, target.ControlPort); err != nil || !needed {
				return err
			}
			return b.upProcess(ctx, target, name, updates, before, true)
		}
	}
	return plan, nil
}

func needsStart(state *processListEntry, name string, port int) (bool, error) {
	if state == nil {
		return false, &runtime.ProcessNotLoadedError{Name: name, ControlPort: port}
	}
	switch strings.ToLower(strings.TrimSpace(state.Status)) {
	case "pending", "launching", "launched", "running":
		return false, nil
	case "terminating":
		return false, &runtime.ProcessStoppingError{Name: name}
	case "disabled", "completed", "error", "skipped", "restarting":
		return true, nil
	default:
		return false, fmt.Errorf("cannot start process %s in status %q", name, state.Status)
	}
}

// startProcess launches an already prepared definition without re-entering Start.
func (b Backend) startProcess(ctx context.Context, target runtime.Target, name string) error {
	args := b.clientArgs(target.ControlPort)
	args = append(args, "process", "start", name)
	_, err := b.run(ctx, target.Root, target.EnvFile, args...)
	return err
}

func (b Backend) Stop(ctx context.Context, target runtime.Target) error {
	// An absent supervisor or process is already stopped, including a stack's
	// first dependency operation before the supervisor has ever started.
	// Terminal and disabled processes need no stop either (alreadyStopped).
	serving, err := b.supervisorServing(ctx, target)
	if err != nil || !serving {
		return err
	}
	if err := b.checkSupervisorProject(ctx, target); err != nil {
		return err
	}
	requested := target.Services
	if len(target.Services) > 0 {
		present := make([]string, 0, len(target.Services))
		for _, name := range target.Services {
			state, err := b.processState(ctx, target, name)
			if err != nil {
				return err
			}
			if state == nil || alreadyStopped(state) {
				continue
			}
			present = append(present, name)
		}
		if len(present) == 0 {
			return nil
		}
		target.Services = present
	}
	args := b.clientArgs(target.ControlPort)
	args = append(args, "process", "stop")
	args = append(args, target.Services...)
	if _, err = b.run(ctx, target.Root, target.EnvFile, args...); err == nil || len(target.Services) == 0 {
		return err
	}
	// A process can end between the read above and the supervisor's handling
	// of the stop, which then refuses to stop it ("Failed to stop: 'web'"), and
	// the supervisor itself can exit once nothing runs. The stop's goal is that
	// none of the named processes runs, so its failure stands only while one
	// still does, or while their states cannot be read. Every requested
	// process is read again, not only those the stop named: one skipped above
	// as stopped may have started meanwhile.
	check := target
	check.Services = requested
	if stopped, checkErr := b.servicesStopped(ctx, check); checkErr == nil && stopped {
		return nil
	}
	return err
}

// servicesStopped reports whether none of target's named processes runs or
// may still launch: each is absent from the supervisor, or alreadyStopped, or
// the supervisor no longer serves at all. A supervisor that now serves another
// stack's project is an error, since its process table says nothing of this
// stack's processes. With no names, check the supervisor's entire process table.
func (b Backend) servicesStopped(ctx context.Context, target runtime.Target) (bool, error) {
	serving, err := b.supervisorServing(ctx, target)
	if err != nil {
		return false, err
	}
	if !serving {
		return true, nil
	}
	if err := b.checkSupervisorProject(ctx, target); err != nil {
		return false, err
	}
	if len(target.Services) == 0 {
		// A generated project may outlive its last manifest service.
		states, err := nativeProcesses(ctx, target)
		if err != nil {
			return false, err
		}
		for i := range states {
			if !alreadyStopped(&states[i]) {
				return false, nil
			}
		}
		return true, nil
	}
	for _, name := range target.Services {
		state, err := b.processState(ctx, target, name)
		if err != nil {
			return false, err
		}
		if state != nil && !alreadyStopped(state) {
			return false, nil
		}
	}
	return true, nil
}

// alreadyStopped reports whether a process the supervisor holds needs no
// stop: it has ended or is disabled, and is not running. A transitional
// process (pending, scheduled, restarting) may still launch even though
// is_running is false, so it is not stopped.
func alreadyStopped(state *processListEntry) bool {
	status := strings.ToLower(strings.TrimSpace(state.Status))
	return !state.IsRunning && (isTerminalState(status) || status == "disabled")
}

func (b Backend) Restart(ctx context.Context, target runtime.Target) error {
	args := b.clientArgs(target.ControlPort)
	args = append(args, "process", "restart")
	args = append(args, target.Services...)
	_, err := b.run(ctx, target.Root, target.EnvFile, args...)
	return err
}

// upThroughSupervisor brings processes up through the supervisor that already
// serves the control port, as a fresh `up` would have: the named processes and
// the compiled dependencies they wait for, or every compiled process when none
// is named, each after its dependencies, because a process started before a
// dependency does not wait for it.
//
// A second `up -D` cannot do this. It forks a daemon that dies on the taken port
// while the parent, finding the running supervisor alive, exits 0, so nothing
// starts. `process start` launches a process the supervisor has never run
// (Disabled: left out of an earlier `up <process>...`) or one that has stopped,
// and refuses one that is running.
//
// A process the stack defined after the supervisor started is unknown to it, and
// Up refuses it before starting anything. Registering it means posting the whole
// project (see addMissingProcess), and process-compose v1.120.0 replaces every
// process its file loader created on the first such post, restarting the ones
// that run: the loader stores PC_REPLICA_NUM as an int, which the JSON round
// trip turns into a float64, so its own comparison never finds them equal.
func (b Backend) upThroughSupervisor(ctx context.Context, target runtime.Target) error {
	logctx.From(ctx).DebugContext(ctx, "process-compose supervisor already serves the control port; starting processes through it", "port", target.ControlPort, "services", target.Services)
	document, err := compiledFile(target)
	if err != nil {
		return err
	}
	order, err := upOrder(document, target.Services)
	if err != nil {
		return err
	}
	states := make(map[string]*processListEntry, len(order))
	var unknown []string
	for _, name := range order {
		state, err := b.processState(ctx, target, name)
		if err != nil {
			return fmt.Errorf("get state of process %s: %w", name, err)
		}
		if state == nil {
			unknown = append(unknown, name)
		}
		states[name] = state
	}
	if len(unknown) > 0 {
		return fmt.Errorf("process-compose supervisor on 127.0.0.1:%d has not loaded %s, which the stack defined after it started; adding processes through its API restarts processes it runs, so restart the supervisor to load them", target.ControlPort, strings.Join(unknown, ", "))
	}
	for _, name := range order {
		updates, err := processUpdates(document.Processes[name], target.DependenciesSatisfied)
		if err != nil {
			return err
		}
		if err := b.upProcess(ctx, target, name, updates, states[name], slices.Contains(target.Services, name)); err != nil {
			return fmt.Errorf("bring up process %s: %w", name, err)
		}
	}
	return nil
}

// upOrder lists the processes Up brings up through a running supervisor, each
// after the compiled dependencies it waits for: the named processes and their
// dependencies, or every compiled process when none is named. Dependencies on
// container services are left to the compose backend.
func upOrder(document File, names []string) ([]string, error) {
	roots := names
	if len(roots) == 0 {
		roots = slices.Sorted(maps.Keys(document.Processes))
	}
	order := make([]string, 0, len(document.Processes))
	visited := make(map[string]bool, len(document.Processes))
	var visit func(string)
	visit = func(name string) {
		if visited[name] {
			return
		}
		visited[name] = true
		for _, dependency := range slices.Sorted(maps.Keys(document.Processes[name].DependsOn)) {
			if _, ok := document.Processes[dependency]; ok {
				visit(dependency)
			}
		}
		order = append(order, name)
	}
	for _, name := range roots {
		if _, ok := document.Processes[name]; !ok {
			return nil, fmt.Errorf("process %s is absent from the generated process-compose config", name)
		}
		visit(name)
	}
	return order, nil
}

// upProcess makes one process the supervisor knows run, given its state before,
// without restarting it when it already runs: `up` means "make it run", not
// "restart".
//
// A process the supervisor is running, launching or waiting to launch is left
// alone, except a named one its restart policy is relaunching (Restarting),
// which gets its compiled definition. One it has never run (Disabled) is
// started. One that has run and
// stopped (Completed, Error, Skipped) is started again only when it was named:
// as a dependency, or under an `up` that names no process, it has had the single
// run a fresh `up` gives it, and its result stands.
//
// A process that is started gets its compiled definition first, so it runs what
// a fresh `up` would. The update relaunches it when the supervisor applies it,
// except a Disabled process, whose replacement keeps the flag and stays down;
// otherwise the process is started explicitly, as applyProcess restarts it.
func (b Backend) upProcess(ctx context.Context, target runtime.Target, name string, updates map[string]any, before *processListEntry, named bool) error {
	if before == nil {
		return &runtime.ProcessNotLoadedError{Name: name, ControlPort: target.ControlPort}
	}
	// A named process its restart policy is relaunching gets the compiled
	// definition, so a manifest fix reaches a crash loop: process-compose
	// replaces a process whose definition changed and runs the new one at once.
	// An unchanged one is left to the restart already under way, which
	// `process start` would refuse anyway.
	if named && strings.EqualFold(strings.TrimSpace(before.Status), "restarting") {
		_, err := b.updateProcess(ctx, target, name, before, updates)
		return err
	}
	if !upStarts(before.Status, named) {
		return nil
	}
	result, err := b.updateProcess(ctx, target, name, before, updates)
	if err != nil {
		return err
	}
	if result == updateRelaunched {
		return nil
	}
	if result == updatePosted {
		after, err := b.knownProcessState(ctx, target, name)
		if err != nil {
			return fmt.Errorf("confirm update of process %s: %w", name, err)
		}
		if _, err := needsStart(after, name, target.ControlPort); err != nil {
			return err
		}
		// A replacement that is already on its way to running, relaunched or
		// not, is what `up` asked for; `process start` would refuse it.
		if processRelaunched(before, after) || !upStarts(after.Status, true) {
			return nil
		}
	}
	return b.startProcess(ctx, target, name)
}

// upStarts reports whether Up starts a process the supervisor knows, given its
// native status and whether it was named; see upProcess. Every status besides
// Disabled and the terminal ones is a process that is running, launching,
// waiting to launch or stopping, which `process start` would refuse.
func upStarts(status string, named bool) bool {
	switch state := strings.ToLower(strings.TrimSpace(status)); {
	case state == "disabled":
		return true
	case isTerminalState(state):
		return named
	default:
		return false
	}
}

// supervisorServing reports whether a process-compose supervisor answers on the
// target's control port. A connection that cannot be opened (refused, in
// practice) means nothing listens there. Any other failure, or an answer that is
// not process-compose's liveness reply, is returned as an error: something holds
// the port that Up can neither drive nor bind a new supervisor to.
func (b Backend) supervisorServing(ctx context.Context, target runtime.Target) (bool, error) {
	probeCtx, cancel := context.WithTimeout(ctx, supervisorProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(target.ControlPort)+"/live", nil)
	if err != nil {
		return false, err
	}
	setProcessToken(req, target.Root, target.EnvFile)
	resp, err := controlPlaneClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		// Only a refused connection proves absence. A dial timeout or
		// resource error must never release the stack's dependencies.
		const wsaConnRefused = syscall.Errno(10061) // Windows WSAECONNREFUSED
		if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, wsaConnRefused) {
			return false, nil
		}
		return false, err
	}
	defer resp.Body.Close()
	var live struct {
		Status string `json:"status"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&live) != nil || live.Status != "alive" {
		return false, fmt.Errorf("GET /live answered %s, not process-compose's liveness reply", resp.Status)
	}
	return true, nil
}

// checkSupervisorProject returns an error when the supervisor answering on the
// control port was started on another stack's configuration, as when two stacks
// share a control port: Up would otherwise post this stack's definitions into
// it and take its processes for this stack's. The supervisor reports the config
// files it was started with exactly as passed to -f, which baseArgs builds from
// the root; a path that names the same file another way also matches. A
// supervisor without the project state endpoint cannot be checked.
func (b Backend) checkSupervisorProject(ctx context.Context, target runtime.Target) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(target.ControlPort)+"/project/state", nil)
	if err != nil {
		return err
	}
	setProcessToken(req, target.Root, target.EnvFile)
	resp, err := controlPlaneClient.Do(req)
	if err != nil {
		return fmt.Errorf("get supervisor project state: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("get supervisor project state: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var state struct {
		FileNames []string `json:"fileNames"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		return fmt.Errorf("decode supervisor project state: %w", err)
	}
	want := filepath.Join(target.Root, "process-compose.yaml")
	if len(state.FileNames) == 0 || slices.Contains(state.FileNames, want) {
		return nil
	}
	if wantInfo, err := os.Stat(want); err == nil {
		for _, name := range state.FileNames {
			if info, err := os.Stat(name); err == nil && os.SameFile(info, wantInfo) {
				return nil
			}
		}
	}
	return fmt.Errorf("process-compose supervisor on 127.0.0.1:%d runs %s, not this stack's %s; each stack needs its own process-compose control port", target.ControlPort, strings.Join(state.FileNames, ", "), want)
}

// awaitSupervisor waits until the supervisor `up -D` launched answers on the
// control port. The daemon reports nothing back: it can die after the parent
// has exited 0, on a taken port for one, so its answer is the only evidence that
// it runs. The answering supervisor must be this stack's, since another one that
// took the port meanwhile would answer just the same.
func (b Backend) awaitSupervisor(ctx context.Context, target runtime.Target) error {
	timeout := b.SupervisorReadyTimeout
	if timeout <= 0 {
		timeout = defaultSupervisorReadyTimeout
	}
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(supervisorPollInterval)
	defer ticker.Stop()
	for {
		serving, err := b.supervisorServing(ctx, target)
		if serving {
			return b.checkSupervisorProject(ctx, target)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !time.Now().Before(deadline) {
			reason := "nothing is listening on it"
			if err != nil {
				reason = err.Error()
			}
			logFile, _ := supervisorLogFile(target)
			return fmt.Errorf("process-compose supervisor launched by `up -D` did not answer on 127.0.0.1:%d within %s (%s); see the process-compose log %s for why it did not start", target.ControlPort, timeout, reason, logFile)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// ValidateJob reports native platform constraints without starting a workload.
func (b Backend) ValidateJob(job runtime.JobSpec) error {
	if job.Transient {
		return transientJobSupport()
	}
	return nil
}

func (b Backend) RunJob(ctx context.Context, target runtime.Target, job runtime.JobSpec) ([]byte, error) {
	name := job.Name
	process, err := processForJob(job)
	if err != nil {
		return nil, err
	}
	if job.Transient {
		return b.runTransientJob(ctx, target, name, process)
	}
	target.Services = []string{name}
	// Snapshot the job's process entry before triggering the re-run. Both the
	// re-run's end time and its pid are compared against this baseline below so
	// a fresh completion can be told apart from a lingering terminal sample of
	// the previous run.
	baseline, err := b.processEntry(ctx, target, name)
	if err != nil {
		return nil, fmt.Errorf("read process baseline: %w", err)
	}
	var baselineEnd *time.Time
	var baselinePid int
	if baseline != nil {
		baselineEnd = baseline.ProcessEndTime
		baselinePid = baseline.PID
	}
	updates, err := processUpdates(process, target.DependenciesSatisfied)
	if err != nil {
		return nil, err
	}
	if err := b.applyProcess(ctx, target, name, updates); err != nil {
		return nil, err
	}
	// Two triggers spawn the re-run (applyProcess decides which), and
	// process-compose leaves each in a very different state:
	//   * an update the supervisor applies (compiled config changed) does
	//     removeProcess + addProcessAndRun, which builds a FRESH ProcessState via
	//     types.NewProcessState (end time nil, pid 0), so the completion carries
	//     a brand-new end time.
	//   * Restart (nothing changed, or the update did not relaunch the job) does
	//     doRestart -> runProcess, which as of v1.120.0 REUSES the existing
	//     ProcessState (GetProcessState/withProcState). process-compose
	//     sets ProcessEndTime/ProcessStartTime only while they are nil and never
	//     resets them (src/app/process.go:154-156, :570-572), and increments
	//     Restarts only under the restart policy, not on a manual restart — so the
	//     re-run's completion keeps the PREVIOUS run's end time. Pid, by contrast,
	//     is assigned unconditionally on every launch (process.go:153), so the
	//     re-run always gets a new pid. (v1.122.0 builds a fresh state for every
	//     incarnation, so there a restart reads like the update path.)
	// A terminal sample therefore counts as this run's completion only when one of
	// three signals confirms it is fresh (see below); otherwise it is a leftover
	// of the previous run and we keep polling.
	sawTransitional := false
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			entries, err := b.processList(ctx, runtime.StatusRequest{Root: target.Root, EnvFile: target.EnvFile, ControlPort: target.ControlPort})
			if err != nil {
				continue
			}
			for _, entry := range entries {
				if entry.Name != name {
					continue
				}
				state := strings.ToLower(strings.TrimSpace(entry.Status))
				// process-compose treats only Completed, Error and Skipped as
				// terminal (isTerminalStatus in its src/cmd/process_monitor.go).
				// Pending/Launching/Launched/Running/Restarting/Terminating are
				// transitional: ProcessStartTime — and therefore the generation
				// string — advances the instant a re-run is launched, well before
				// the process actually runs. A poll landing in that launch window
				// must not be read as a completed exit 0; it instead proves the
				// re-run is genuinely under way (signal (c) below).
				if !isTerminalState(state) {
					sawTransitional = true
					continue
				}
				// Accept a terminal sample as this run's completion when any one of:
				//   (a) end time is set and differs from the baseline — the update
				//       path (fresh ProcessState) and the first-ever run.
				//   (b) pid is set and differs from the baseline pid — the restart
				//       path, where the end time lingers but every launch gets a new
				//       pid; also catches a run that finishes before the first poll.
				//   (c) we already saw a transitional state — the restart path where
				//       the fresh pid could not be sampled.
				// A terminal sample carrying the baseline's end time and pid that we
				// never saw leave a terminal state is a stale leftover of the
				// previous run; skip it and keep polling.
				freshEnd := entry.ProcessEndTime != nil && !sameInstant(entry.ProcessEndTime, baselineEnd)
				newPid := entry.PID != 0 && entry.PID != baselinePid
				if !freshEnd && !newPid && !sawTransitional {
					continue
				}
				// Every line the supervisor's buffer holds of the run (1000 by
				// default), newest last, within maxJobOutputBytes; the whole
				// output is in the job's log file.
				logs, logErr := b.Logs(ctx, runtime.LogsRequest{Root: target.Root, Services: []string{name}, EnvFile: target.EnvFile, NoPrefix: true, ControlPort: target.ControlPort})
				var captured strings.Builder
				if logErr == nil {
					for chunk := range logs {
						captured.WriteString(chunk)
					}
				}
				out := []byte(runtime.LimitLogBytes(captured.String(), maxJobOutputBytes))
				seeLog := ""
				if process.LogLocation != "" {
					seeLog = "; full output in " + process.LogLocation
				}
				switch {
				case entry.ExitCode != 0:
					return out, fmt.Errorf("process-compose job %s exited with status %d%s", name, entry.ExitCode, seeLog)
				case state == "error":
					return out, fmt.Errorf("process-compose job %s failed to run%s", name, seeLog)
				case state == "skipped":
					return out, fmt.Errorf("process-compose job %s was skipped without running", name)
				case logErr != nil:
					return out, logErr
				default:
					return out, nil
				}
			}
		}
	}
}

// RunJobStreams runs a transient local job under its private foreground
// process-compose instance. When Stdout is set, job stdout bypasses
// process-compose's terminal title through inherited fd 3; all native stdout
// and stderr remain diagnostics. Save output is discarded through fd 3 when no
// consumer is provided.
func (b Backend) RunJobStreams(ctx context.Context, target runtime.Target, job runtime.JobSpec, streams runtime.JobStreams) ([]byte, error) {
	if !job.Transient {
		return nil, &runtime.JobCapabilityError{Reason: "streaming local jobs require a transient job; shared process-compose jobs cannot expose isolated byte streams"}
	}
	if err := streams.Role.Validate(); err != nil {
		return nil, err
	}
	process, err := processForJob(job)
	if err != nil {
		return nil, err
	}
	return b.runTransientJobStreams(ctx, target, job.Name, process, streams)
}

func processForJob(job runtime.JobSpec) (Process, error) {
	var document File
	if err := yaml.Unmarshal(job.Configuration, &document); err != nil {
		return Process{}, fmt.Errorf("decode process-compose job configuration: %w", err)
	}
	process, ok := document.Processes[job.Name]
	if !ok {
		return Process{}, fmt.Errorf("process-compose job %s is absent from compiled runtime configuration", job.Name)
	}
	return process, nil
}

// isTerminalState reports whether a process-compose status is one it treats as
// terminal. Its own isTerminalStatus (src/cmd/process_monitor.go) counts exactly
// Completed, Error and Skipped; every other status is a transitional launch,
// run, restart or shutdown phase.
func isTerminalState(state string) bool {
	switch state {
	case "completed", "error", "skipped":
		return true
	}
	return false
}

// sameInstant reports whether two optional timestamps denote the same instant,
// treating nil as "unset". It distinguishes a fresh completion from a stale
// terminal sample that still carries the previous run's end time.
func sameInstant(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// applyProcess brings one process to its compiled definition and leaves it
// running as a new incarnation, without bouncing a running process twice.
//
// A posted update is not proof of a restart. process-compose compares the
// posted document with its own typed copy (ProcessConfig.Compare) and answers
// 200 without touching the process when it finds them equal. updateProcess
// compares field by field against the config the supervisor serves, which omits
// every zero value (a probe's initialDelay 0) and carries
// defaults of its own (a probe's numPort and statusCode), so an unchanged
// definition can look changed here, be posted, and be discarded there. The
// response is the same either way, which leaves the supervisor's process state
// as the only evidence of what it did: an applied update replaces the process
// (removeProcess + addProcessAndRun), a discarded one leaves it as it was. The
// process is restarted explicitly unless that state shows the update relaunched
// it, as it is when nothing was posted.
func (b Backend) applyProcess(ctx context.Context, target runtime.Target, name string, updates map[string]any) error {
	before, err := b.processState(ctx, target, name)
	if err != nil {
		return err
	}
	result, err := b.updateProcess(ctx, target, name, before, updates)
	if err != nil {
		return err
	}
	if result == updateRelaunched {
		return nil
	}
	if result == updatePosted {
		after, err := b.knownProcessState(ctx, target, name)
		if err != nil {
			return fmt.Errorf("confirm update of process %s: %w", name, err)
		}
		if processRelaunched(before, after) {
			return nil
		}
		logctx.From(ctx).DebugContext(ctx, "process-compose accepted the update without relaunching the process; restarting it", "process", name)
	}
	target.Services = []string{name}
	return b.Restart(ctx, target)
}

// processRelaunched reports whether, between two state samples, the supervisor
// replaced the process with a new incarnation that is running or due to launch.
//
// A replacement starts from a blank native state (types.NewProcessState:
// Pending, pid 0, no start time) and gets a new pid and start time when it
// launches. It therefore differs from a process that had been launched before
// in pid, start time or both, and from one that sat in a terminal state without
// ever launching (Skipped) in having left that state. A process the supervisor
// left alone keeps its pid and start time even across its own exit. When they
// change without an update (a Pending process reaching its launch, a restart
// policy), the incarnation still postdates the first sample, which is all the
// caller needs. A process that was absent before counts once it is registered.
//
// Two replacements do not count, and the caller restarts both. A Disabled one
// is never launched by the supervisor: an applied update keeps the stored
// `disabled` flag, which `up <process>...` sets on every process it leaves out,
// so it stops such a process and leaves it down, whereas `process restart`
// launches it regardless. And a never-launched Pending process cannot be told
// apart from its equally blank replacement: relaunching a process that had not
// run yet is a cheaper error than reporting a restart that did not happen.
func processRelaunched(before, after *processListEntry) bool {
	if after == nil {
		return false
	}
	afterStatus := strings.ToLower(strings.TrimSpace(after.Status))
	if afterStatus == "disabled" {
		return false
	}
	if before == nil {
		return true
	}
	if after.PID != before.PID || !sameInstant(after.ProcessStartTime, before.ProcessStartTime) {
		return true
	}
	return isTerminalState(strings.ToLower(strings.TrimSpace(before.Status))) && !isTerminalState(afterStatus)
}

// A process seen at preflight or during an update may briefly disappear
// while the supervisor replaces it. Retrying is enough in that case.
func (b Backend) knownProcessState(ctx context.Context, target runtime.Target, name string) (*processListEntry, error) {
	state, err := b.processState(ctx, target, name)
	if err == nil && state == nil {
		return nil, &runtime.ProcessNotLoadedError{Name: name, ControlPort: target.ControlPort, Replacing: true}
	}
	return state, err
}

// processState returns the supervisor's live state of one process, or nil when
// it has no process of that name. The endpoint serves the same native document
// as one `process-compose list -o json` entry.
func (b Backend) processState(ctx context.Context, target runtime.Target, name string) (*processListEntry, error) {
	base := "http://127.0.0.1:" + strconv.Itoa(target.ControlPort)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/process/"+url.PathEscape(name), nil)
	if err != nil {
		return nil, err
	}
	setProcessToken(req, target.Root, target.EnvFile)
	resp, err := controlPlaneClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if processMissing(resp.StatusCode, body) {
			return nil, nil
		}
		return nil, fmt.Errorf("get process state: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var state processListEntry
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		return nil, fmt.Errorf("decode process state: %w", err)
	}
	return &state, nil
}

// processMissing reports whether a control-plane error response means the
// supervisor has no process of the requested name.
func processMissing(status int, body []byte) bool {
	message := strings.ToLower(string(body))
	return status == http.StatusNotFound || (status == http.StatusBadRequest && (strings.Contains(message, "no such process") || strings.Contains(message, "not found") || strings.Contains(message, "doesn't exist")))
}

// updateProcess posts the compiled definition of a process to the supervisor
// when it differs from the native config the supervisor serves, registering the
// process first when it is missing. Only a relaunch observed during
// reconciliation can skip the usual confirmation of a posted update.
func (b Backend) updateProcess(ctx context.Context, target runtime.Target, name string, before *processListEntry, updates map[string]any) (updateResult, error) {
	base := "http://127.0.0.1:" + strconv.Itoa(target.ControlPort)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/process/info/"+url.PathEscape(name), nil)
	if err != nil {
		return updateUnchanged, err
	}
	setProcessToken(req, target.Root, target.EnvFile)
	resp, err := controlPlaneClient.Do(req)
	if err != nil {
		return updateUnchanged, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if processMissing(resp.StatusCode, body) {
			// A process known at preflight disappeared. Never replace a
			// project during start, or repeat registration during activation.
			if before != nil {
				return updateUnchanged, &runtime.ProcessNotLoadedError{Name: name, ControlPort: target.ControlPort, Replacing: true}
			}
			return b.addMissingProcess(ctx, target, name, updates)
		}
		return updateUnchanged, fmt.Errorf("get process config: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var config map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&config); err != nil {
		return updateUnchanged, err
	}
	previousShutdownTimeout := nativeShutdownTimeout(config["shutDownParams"])
	config["name"] = name
	changed := false
	for key, value := range updates {
		normalized, err := jsonValue(value)
		if err != nil {
			return updateUnchanged, err
		}
		// The supervisor omits an empty workingDir. Posting it for every
		// unchanged process can itself cause a relaunch.
		if key == "workingDir" && normalized == "" && config[key] == nil {
			continue
		}
		if key == "shutDownParams" {
			current, _ := config[key].(map[string]any)
			desired, _ := normalized.(map[string]any)
			normalized = mergeShutdown(ctx, name, current, desired)
		}
		// The restart policy also carries exit_on_end and exit_on_skipped, which
		// Angee does not compile; keep them. process-compose omits zero-valued
		// fields from the policy it reports (it always reports the policy), so
		// a zero is a deletion, not a change.
		if key == "restartPolicy" {
			desired, _ := normalized.(map[string]any)
			current, _ := config[key].(map[string]any)
			merged := maps.Clone(current)
			if merged == nil {
				merged = map[string]any{}
			}
			for nestedKey, nestedValue := range desired {
				if nestedValue == float64(0) {
					delete(merged, nestedKey)
					continue
				}
				merged[nestedKey] = nestedValue
			}
			normalized = merged
		}
		if !reflect.DeepEqual(config[key], normalized) {
			changed = true
			config[key] = normalized
		}
	}
	if !changed {
		return updateUnchanged, nil
	}
	if previousShutdownTimeout == 0 && nativeShutdownTimeout(config["shutDownParams"]) > 0 {
		inactive, err := b.processSafelyInactive(ctx, target, name)
		if err != nil {
			return updateUnchanged, err
		}
		if !inactive {
			return updateUnchanged, fmt.Errorf("process %s is active without a shutdown timeout; stop it or restart the supervisor to load stop_grace_period before applying its configuration", name)
		}
	}
	return b.postMutation(ctx, target, "/process", name, before, previousShutdownTimeout, config)
}

// The native API replaces the whole object. Only these two keys belong to
// the manifest. Match the supervisor's omission of zero values on readback.
func mergeShutdown(ctx context.Context, name string, current, desired map[string]any) map[string]any {
	merged := maps.Clone(current)
	if merged == nil {
		merged = make(map[string]any)
	}
	for _, key := range []string{"shutDownTimeout", "parentOnly"} {
		delete(merged, key)
		if v := desired[key]; v != nil && v != false && v != float64(0) {
			merged[key] = v
		}
	}
	if merged["parentOnly"] == true {
		for _, key := range []string{"shutDownCommand", "sendKeys", "signal"} {
			value := current[key]
			if value != nil && value != "" && !(key == "signal" && value == float64(15)) {
				logctx.From(ctx).WarnContext(ctx, "process-compose shutdown override prevents a warm SIGTERM", "process", name, "setting", key)
			}
		}
	}
	return merged
}

func nativeShutdownTimeout(value any) int {
	params, ok := value.(map[string]any)
	if !ok {
		return 0
	}
	timeout, _ := params["shutDownTimeout"].(float64)
	return int(timeout)
}

func (b Backend) processSafelyInactive(ctx context.Context, target runtime.Target, name string) (bool, error) {
	state, err := b.knownProcessState(ctx, target, name)
	if err != nil {
		return false, err
	}
	if state.IsRunning {
		return false, nil
	}
	switch strings.ToLower(strings.TrimSpace(state.Status)) {
	case "completed", "disabled", "skipped", "error", "scheduled":
		return true, nil
	default:
		// Unknown and transitional states are unsafe: removeProcess can still
		// hold a Process object and wait indefinitely even when is_running is false.
		return false, nil
	}
}

func nativeProcesses(ctx context.Context, target runtime.Target) ([]processListEntry, error) {
	base := "http://127.0.0.1:" + strconv.Itoa(target.ControlPort)
	list, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/processes", nil)
	if err != nil {
		return nil, err
	}
	setProcessToken(list, target.Root, target.EnvFile)
	response, err := controlPlaneClient.Do(list)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		return nil, fmt.Errorf("list processes: %s", response.Status)
	}
	var states struct {
		Data []processListEntry `json:"data"`
	}
	if err := json.NewDecoder(response.Body).Decode(&states); err != nil {
		return nil, err
	}
	if states.Data == nil {
		return nil, fmt.Errorf("list processes: supervisor returned no process table")
	}
	return states.Data, nil
}

// addMissingProcess round-trips every current native process configuration
// before adding the compiled process. POST /project replaces the project set,
// so a partial payload would remove unrelated processes.
//
// Apply and RunJob reach it for a process the stack declared after the
// supervisor started, as a restart or a chained restart of a new service or
// job does. On process-compose v1.120.0 the first such post also relaunches the
// processes the supervisor loaded from its file (see upThroughSupervisor),
// which is why Up refuses an unknown process instead. A transient job never
// gets here: RunJob runs it under a private foreground supervisor
// (runTransientJob) and leaves the shared project untouched.
func (b Backend) addMissingProcess(ctx context.Context, target runtime.Target, name string, updates map[string]any) (updateResult, error) {
	if target.ProtectStopped {
		return updateUnchanged, fmt.Errorf("cannot register service %s while services are held: process-compose project replacement can relaunch stopped processes; restart the supervisor to load declared services before retrying", name)
	}
	base := "http://127.0.0.1:" + strconv.Itoa(target.ControlPort)
	states, err := nativeProcesses(ctx, target)
	if err != nil {
		return updateUnchanged, err
	}
	processes := make(map[string]any, len(states)+1)
	totalGrace := 0
	for _, state := range states {
		info, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/process/info/"+url.PathEscape(state.Name), nil)
		if err != nil {
			return updateUnchanged, err
		}
		setProcessToken(info, target.Root, target.EnvFile)
		current, err := controlPlaneClient.Do(info)
		if err != nil {
			return updateUnchanged, err
		}
		if current.StatusCode >= 300 {
			_ = current.Body.Close()
			return updateUnchanged, fmt.Errorf("get process config %s: %s", state.Name, current.Status)
		}
		var config map[string]any
		decodeErr := json.NewDecoder(current.Body).Decode(&config)
		closeErr := current.Body.Close()
		if decodeErr != nil {
			return updateUnchanged, decodeErr
		}
		if closeErr != nil {
			return updateUnchanged, closeErr
		}
		processes[state.Name] = config
		// UpdateProject waits for each old process to stop in sequence.
		totalGrace += nativeShutdownTimeout(config["shutDownParams"])
	}
	// POST /project accepts decoded native types directly, bypassing the file
	// loader that normally supplies these required identity/default fields.
	compiled := map[string]any{
		"name": name, "replicaName": name, "namespace": "default",
		"replicas": 1, "launchTimeout": 5,
		"shutDownParams": map[string]any{"signal": 15},
		// UpdateProject does not derive executable/args for a new process.
		// Register an inert placeholder, then activate it through UpdateProcess,
		// whose native owner performs that command setup before running it.
		"disabled": true,
	}
	for key, value := range updates {
		normalized, err := jsonValue(value)
		if err != nil {
			return updateUnchanged, err
		}
		compiled[key] = normalized
	}
	processes[name] = compiled
	if _, err := b.postMutation(ctx, target, "/project", name, nil, totalGrace, map[string]any{"processes": processes}); err != nil {
		return updateUnchanged, fmt.Errorf("add process config: %w", err)
	}
	activation := maps.Clone(updates)
	activation["disabled"] = false
	placeholder := &processListEntry{Name: name, Status: "Disabled"}
	result, err := b.updateProcess(ctx, target, name, placeholder, activation)
	if err != nil {
		return updateUnchanged, fmt.Errorf("activate added process: %w", err)
	}
	if result == updateUnchanged {
		return updateUnchanged, fmt.Errorf("activate added process: native placeholder was not updated")
	}
	return result, nil
}

// setProcessToken sends the supervisor's API token, when process-compose has
// one, in the header its API checks (config.TokenHeader).
func setProcessToken(req *http.Request, root, envFile string) {
	if token := processComposeToken(req.Context(), root, envFile); token != "" {
		req.Header.Set("X-PC-Token-Key", token)
	}
}

// processComposeToken returns the API token as process-compose reads it, for
// the supervisor angee starts and for its client commands alike: GetApiToken
// and getApiTokenPathDefault in src/config/config.go (v1.120.0, commit
// 0f3a8e6).
//   - PC_API_TOKEN, when set and not empty, as it is.
//   - Else the contents of the file PC_API_TOKEN_PATH names, with surrounding
//     whitespace trimmed (strings.TrimSpace).
//   - Else none.
//
// A file process-compose can't read gives no token: it logs the error and goes
// on without one, so its supervisor serves the API unauthenticated and its
// client sends nothing. Here too a file that can't be read sends no token, and
// the supervisor answers as it will. A relative path is read from the stack
// root, the directory angee runs the supervisor and its client commands in.
// process-compose's --token-file flag would take precedence over
// PC_API_TOKEN_PATH; angee never passes it.
func processComposeToken(ctx context.Context, root, envFile string) string {
	if token := processComposeSetting(envFile, "PC_API_TOKEN"); token != "" {
		return token
	}
	path := processComposeSetting(envFile, "PC_API_TOKEN_PATH")
	if path == "" {
		return ""
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		logctx.From(ctx).DebugContext(ctx, "process-compose API token file unreadable; sending no token, as process-compose does", "path", path, "error", err)
		return ""
	}
	return strings.TrimSpace(string(data))
}

// supervisorLogFile returns where target's supervisor logs: PC_LOG_FILE when the
// stack's env file or the environment sets it (explicit; process-compose reads
// it itself), else the stack's own run/process-compose.log. Without one,
// process-compose logs to a file in $TMPDIR that every stack of the user shares.
func supervisorLogFile(target runtime.Target) (path string, explicit bool) {
	if path := processComposeSetting(target.EnvFile, "PC_LOG_FILE"); path != "" {
		return path, true
	}
	return filepath.Join(target.Root, "run", "process-compose.log"), false
}

// processComposeSetting returns a process-compose environment setting as the
// supervisor sees it: from the stack's env file, which the backend layers over
// the inherited environment for every process-compose command, or else from
// that environment. When the env file sets a key twice the last one counts, as
// os/exec keeps the last of duplicate entries in the environment it passes.
func processComposeSetting(envFile string, key string) string {
	env, _ := runtime.ReadEnvFile(envFile)
	for _, entry := range slices.Backward(env) {
		if value, ok := strings.CutPrefix(entry, key+"="); ok {
			return value
		}
	}
	return os.Getenv(key)
}
func jsonValue(value any) (any, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var normalized any
	if err := json.Unmarshal(data, &normalized); err != nil {
		return nil, err
	}
	return normalized, nil
}

func (b Backend) Apply(ctx context.Context, target runtime.Target) error {
	document, err := compiledFile(target)
	if err != nil {
		return err
	}
	for _, name := range target.Services {
		process, ok := document.Processes[name]
		if !ok {
			return fmt.Errorf("process %s is absent from the generated process-compose config", name)
		}
		updates, err := processUpdates(process, target.DependenciesSatisfied)
		if err != nil {
			return err
		}
		if err := b.applyProcess(ctx, target, name, updates); err != nil {
			return err
		}
	}
	return nil
}

// compiledFile decodes the compiled process-compose configuration: the
// request-scoped document when the target carries one, else the generated
// process-compose.yaml.
func compiledFile(target runtime.Target) (File, error) {
	data := target.Configuration
	if len(data) == 0 {
		var err error
		data, err = os.ReadFile(filepath.Join(target.Root, "process-compose.yaml"))
		if err != nil {
			return File{}, err
		}
	}
	var document File
	if err := yaml.Unmarshal(data, &document); err != nil {
		return File{}, fmt.Errorf("read generated process-compose config: %w", err)
	}
	return document, nil
}

// nativeAvailability returns a process's restart policy as process-compose's
// HTTP API spells it. No availability is process-compose's default: no restart.
// The backoff and restart limit go as zero, process-compose's defaults, so a
// supervisor that holds other values is reset to the compiled policy.
func nativeAvailability(availability *Availability) (map[string]any, error) {
	if availability == nil {
		availability = &Availability{Restart: "no"}
	}
	restart, ok := nativeRestartPolicy[availability.Restart]
	if !ok {
		return nil, fmt.Errorf("unsupported process-compose restart policy %q", availability.Restart)
	}
	return map[string]any{"restart": restart, "backoffSeconds": 0, "maxRestarts": 0}, nil
}

func processUpdates(process Process, dependenciesSatisfied bool) (map[string]any, error) {
	// The operation's verified prerequisite results can include isolated job
	// receipts that supersede stale states in this shared supervisor.
	if dependenciesSatisfied {
		process.DependsOn = nil
	}
	var dependsOn map[string]any
	if len(process.DependsOn) > 0 {
		dependsOn = map[string]any{}
	}
	for name, dependency := range process.DependsOn {
		conditions := map[string]int{
			"process_completed":              0,
			"process_completed_successfully": 1,
			"process_healthy":                2,
			"process_started":                3,
			"process_log_ready":              4,
		}
		condition, ok := conditions[dependency.Condition]
		if !ok {
			return nil, fmt.Errorf("process %s has unsupported dependency condition %q", name, dependency.Condition)
		}
		dependsOn[name] = map[string]any{"condition": condition}
	}
	updates := map[string]any{
		"command":     process.Command,
		"environment": process.Environment,
		"workingDir":  process.WorkingDir,
		"dependsOn":   dependsOn,
	}
	if process.Shutdown != nil {
		updates["shutDownParams"] = process.Shutdown
	}
	if process.LogLocation != "" {
		updates["logLocation"] = process.LogLocation
		logger := map[string]any{}
		if config := process.LogConfig; config != nil {
			logger["flushEachLine"] = config.FlushEachLine
			logger["disableJSON"] = config.DisableJSON
			logger["noColor"] = config.NoColor
			logger["noMetadata"] = config.NoMetadata
			logger["addTimestamp"] = config.AddTimestamp
			if config.TimestampFormat != "" {
				logger["timestampFormat"] = config.TimestampFormat
			}
			if rotation := config.Rotation; rotation != nil {
				logger["rotation"] = map[string]any{"maxSize": rotation.MaxSizeMB, "maxBackups": rotation.MaxBackups}
			}
		}
		updates["loggerConfig"] = logger
	}
	restartPolicy, err := nativeAvailability(process.Availability)
	if err != nil {
		return nil, err
	}
	updates["restartPolicy"] = restartPolicy
	if process.ReadinessProbe == nil {
		updates["readinessProbe"] = nil
	} else {
		probe := process.ReadinessProbe
		readiness := map[string]any{
			"initialDelay":     probe.InitialDelaySeconds,
			"periodSeconds":    probe.PeriodSeconds,
			"timeoutSeconds":   probe.TimeoutSeconds,
			"successThreshold": 1,
			"failureThreshold": probe.FailureThreshold,
		}
		if probe.Exec != nil {
			readiness["exec"] = map[string]any{"command": probe.Exec.Command, "workingDir": probe.Exec.WorkingDir}
		}
		if probe.HTTPGet != nil {
			readiness["httpGet"] = map[string]any{
				"host": probe.HTTPGet.Host, "port": probe.HTTPGet.Port,
				"path": probe.HTTPGet.Path, "scheme": probe.HTTPGet.Scheme,
			}
		}
		updates["readinessProbe"] = readiness
	}
	return updates, nil
}

// processEntry returns the named process's native list entry, or nil when the
// process is not yet registered. RunJob snapshots this before a re-run so it can
// tell the re-run's completion (a fresh end time or a fresh pid) apart from a
// lingering terminal sample of the previous run.
func (b Backend) processEntry(ctx context.Context, target runtime.Target, name string) (*processListEntry, error) {
	entries, err := b.processList(ctx, runtime.StatusRequest{Root: target.Root, EnvFile: target.EnvFile, ControlPort: target.ControlPort})
	if err != nil {
		return nil, err
	}
	for i := range entries {
		if entries[i].Name == name {
			return &entries[i], nil
		}
	}
	return nil, nil
}

// logsArgs returns the `process-compose process logs` arguments for one process.
func (b Backend) logsArgs(req runtime.LogsRequest, process string) []string {
	args := b.clientArgs(req.ControlPort)
	args = append(args, "process", "logs")
	if req.Follow {
		args = append(args, "--follow")
	}
	if req.Tail > 0 {
		args = append(args, "--tail", strconv.Itoa(req.Tail))
	}
	return append(args, process)
}

// logLabelWidth returns the width a logs request's lines are labelled to, or 0
// when they go unlabelled. Like docker compose, the backend labels each line
// with its process unless the request asks for no prefix.
func logLabelWidth(req runtime.LogsRequest) int {
	if req.NoPrefix {
		return 0
	}
	width := 0
	for _, name := range req.Services {
		width = max(width, len(name))
	}
	return width
}

// Logs reads the last req.Tail lines of each requested process (0: every line
// the supervisor holds, 1000 by default) through the supervisor's log range
// endpoint, the processes concurrently, and returns them in request order.
// `process logs` costs about a second a call and never returns for a process
// the supervisor has not loaded; the endpoint answers in milliseconds, whole,
// and refuses an unknown process at once. The lines are labelled unless
// req.NoPrefix; a caller's byte limit applies to the whole read afterwards.
func (b Backend) Logs(ctx context.Context, req runtime.LogsRequest) (<-chan string, error) {
	width := logLabelWidth(req)
	chunks := make([]string, len(req.Services))
	errs := make([]error, len(req.Services))
	var wg sync.WaitGroup
	for i, name := range req.Services {
		wg.Go(func() {
			text, err := b.processLogTail(ctx, req, name)
			if width > 0 {
				text = runtime.PrefixLines(text, name, width)
			}
			chunks[i], errs[i] = text, err
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	ch := make(chan string, len(chunks))
	for _, chunk := range chunks {
		ch <- chunk
	}
	close(ch)
	return ch, nil
}

// processLogTail reads the last req.Tail lines of one process from the
// supervisor's buffer (GET /process/logs/{name}/0/{tail}), newest last. A
// caller's byte limit applies to the whole labelled read, not to each process
// (runtime.LimitLogBytes). A process the supervisor has not loaded is a
// *runtime.ProcessNotLoadedError. While the supervisor
// replaces a process with an updated definition, the log endpoint reports it
// missing for as long as the old one takes to stop, but the process endpoint
// still serves it; that error is marked Replacing.
func (b Backend) processLogTail(ctx context.Context, req runtime.LogsRequest, name string) (string, error) {
	port := effectiveControlPort(req.ControlPort)
	endpoint := "http://127.0.0.1:" + strconv.Itoa(port) + "/process/logs/" + url.PathEscape(name) + "/0/" + strconv.Itoa(max(req.Tail, 0))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	setProcessToken(httpReq, req.Root, req.EnvFile)
	resp, err := controlPlaneClient.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("read logs of process %s: %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if processMissing(resp.StatusCode, body) {
			state, err := b.processState(ctx, runtime.Target{Root: req.Root, EnvFile: req.EnvFile, ControlPort: port}, name)
			if err != nil {
				return "", fmt.Errorf("get state of process %s: %w", name, err)
			}
			return "", &runtime.ProcessNotLoadedError{Name: name, ControlPort: port, Replacing: state != nil}
		}
		return "", fmt.Errorf("read logs of process %s: %s: %s", name, resp.Status, strings.TrimSpace(string(body)))
	}
	var page struct {
		Logs []string `json:"logs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		return "", fmt.Errorf("decode logs of process %s: %w", name, err)
	}
	var text strings.Builder
	for _, line := range page.Logs {
		text.WriteString(line)
		text.WriteByte('\n')
	}
	return text.String(), nil
}

// requireLoaded refuses a follow of a process the supervisor has not loaded,
// which `process logs --follow` would wait on forever.
func (b Backend) requireLoaded(ctx context.Context, req runtime.LogsRequest) error {
	target := runtime.Target{Root: req.Root, EnvFile: req.EnvFile, ControlPort: effectiveControlPort(req.ControlPort)}
	for _, name := range req.Services {
		state, err := b.processState(ctx, target, name)
		if err != nil {
			return fmt.Errorf("get state of process %s: %w", name, err)
		}
		if state == nil {
			return &runtime.ProcessNotLoadedError{Name: name, ControlPort: target.ControlPort}
		}
	}
	return nil
}

// StreamLogs streams the logs of each requested process, one
// `process logs [--follow] --tail N` command per process, interleaved as their
// lines arrive, once the supervisor confirms it has loaded each of them.
func (b Backend) StreamLogs(ctx context.Context, req runtime.LogsRequest) (<-chan string, error) {
	if len(req.Services) == 0 {
		ch := make(chan string)
		close(ch)
		return ch, nil
	}
	if err := b.requireLoaded(ctx, req); err != nil {
		return nil, err
	}
	width := logLabelWidth(req)
	if len(req.Services) == 1 && width == 0 {
		return b.streamProcessLogs(ctx, req, req.Services[0])
	}
	processes := req.Services
	// The streams end with the merged channel, or with the first that fails
	// to start.
	streamCtx, cancel := context.WithCancel(ctx)
	streams := make([]<-chan string, 0, len(processes))
	for _, name := range processes {
		lines, err := b.streamProcessLogs(streamCtx, req, name)
		if err != nil {
			cancel()
			return nil, err
		}
		if width > 0 {
			lines = labelLines(streamCtx, lines, name, width)
		}
		streams = append(streams, lines)
	}
	merged := runtime.MergeStreams(streamCtx, streams...)
	out := make(chan string)
	go func() {
		defer cancel()
		defer close(out)
		for line := range merged {
			select {
			case out <- line:
			case <-streamCtx.Done():
				return
			}
		}
	}()
	return out, nil
}

// labelLines prefixes each line of a stream with its process's label.
func labelLines(ctx context.Context, lines <-chan string, name string, width int) <-chan string {
	out := make(chan string)
	go func() {
		defer close(out)
		for line := range lines {
			select {
			case out <- runtime.PrefixLines(line, name, width):
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

// streamProcessLogs runs `process-compose process logs [--follow]` for one
// process and streams its combined output one line per channel element, closing
// on process exit or ctx cancel. Unlike Logs it never buffers, so a `--follow`
// stream surfaces lines live.
func (b Backend) streamProcessLogs(ctx context.Context, req runtime.LogsRequest, process string) (<-chan string, error) {
	args := b.logsArgs(req, process)
	// A test Runner can't stream a live process, so capture through it and
	// replay by line. The real ExecRunner streams below.
	if b.Runner != nil && !isExecRunner(b.Runner) {
		out, err := b.run(ctx, req.Root, req.EnvFile, args...)
		if err != nil {
			return nil, err
		}
		return runtime.ReplayLines(ctx, out), nil
	}
	name, err := b.processComposeBinary(ctx, nil, nil, nil, false)
	if err != nil {
		return nil, err
	}
	env, err := childEnv(req.Root, req.EnvFile)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = req.Root
	cmd.Env = runtime.ChildEnviron(env)
	ch, err := runtime.StreamCommand(ctx, cmd, slog.Any("env", logctx.EnvKeys(env)))
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return ch, nil
}

func (b Backend) Status(ctx context.Context, req runtime.StatusRequest) ([]runtime.ServiceStatus, error) {
	entries, err := b.processList(ctx, req)
	if err != nil {
		return nil, err
	}
	statuses := make([]runtime.ServiceStatus, 0, len(entries))
	for _, entry := range entries {
		if entry.Name == "" {
			continue
		}
		statuses = append(statuses, runtime.ServiceStatus{
			Name:       entry.Name,
			Runtime:    "local",
			State:      strings.ToLower(strings.TrimSpace(entry.Status)),
			Health:     procHealth(entry),
			ExitCode:   &entry.ExitCode,
			Restarts:   entry.Restarts,
			PID:        entry.PID,
			Generation: fmt.Sprintf("%d:%d:%v:%v", entry.PID, entry.Restarts, entry.ProcessStartTime, entry.ProcessEndTime),
		})
	}
	return statuses, nil
}

type processListEntry struct {
	Name             string     `json:"name"`
	Status           string     `json:"status"`
	IsRunning        bool       `json:"is_running"`
	ExitCode         int        `json:"exit_code"`
	IsReady          string     `json:"is_ready"`
	PID              int        `json:"pid"`
	Restarts         int        `json:"restarts"`
	ProcessStartTime *time.Time `json:"process_start_time"`
	ProcessEndTime   *time.Time `json:"process_end_time"`
}

// processList runs `process-compose list -o json` and returns the decoded native
// process entries. Status maps these to runtime.ServiceStatus; RunJob consumes
// the raw entries directly so it can gate job completion on the native end time,
// which the generation string does not losslessly round-trip. It runs with the
// stack's env file, as the supervisor does, so a token set only there reaches
// the client.
func (b Backend) processList(ctx context.Context, req runtime.StatusRequest) ([]processListEntry, error) {
	args := b.clientArgs(req.ControlPort)
	args = append(args, "list", "-o", "json")
	out, err := b.run(ctx, req.Root, req.EnvFile, args...)
	if err != nil {
		return nil, err
	}
	return decodeProcessList(out)
}

// decodeProcessList extracts the JSON array that `process-compose list -o json`
// prints. process-compose merges human-readable banner lines ahead of the array
// (ExecRunner folds stderr in via CombinedOutput) — including ANSI-coloured
// notices such as "New version available" whose escape codes (e.g. "\x1b[33m")
// contain a '['. So the array does not necessarily begin at the first '[': try
// each '[' as a candidate start and decode the first JSON value from there,
// which also tolerates any trailing banner text after the array.
func decodeProcessList(data []byte) ([]processListEntry, error) {
	trimmed := bytes.TrimSpace(data)
	var lastErr error
	for {
		idx := bytes.IndexByte(trimmed, '[')
		if idx < 0 {
			if lastErr != nil {
				return nil, fmt.Errorf("parse process-compose status: %w", lastErr)
			}
			return nil, errors.New("parse process-compose status: JSON array not found")
		}
		var entries []processListEntry
		if err := json.NewDecoder(bytes.NewReader(trimmed[idx:])).Decode(&entries); err == nil {
			return entries, nil
		} else {
			lastErr = err
		}
		trimmed = trimmed[idx+1:]
	}
}

func procHealth(entry processListEntry) string {
	// process-compose surfaces readiness through `is_ready`. When a
	// service has no ready probe declared, the value is "-" and we
	// leave Health empty (matching docker's "no healthcheck" case).
	switch strings.ToLower(strings.TrimSpace(entry.IsReady)) {
	case "ready":
		return "healthy"
	case "not ready", "notready":
		return "unhealthy"
	}
	return ""
}

// childEnv is the env file's entries for a process-compose command run in
// root. process-compose also loads `.env` from its working directory on its
// own. An env file the operator writes under run/ (the copy of the env file
// without the stack's source keys, or OpenBao's secrets.env) is the whole
// environment, so for one of those that load is switched off: a copy that
// could not be written then leaves the processes without its entries instead
// of handing them the root `.env`, source keys included.
func childEnv(root, envFile string) ([]string, error) {
	env, err := runtime.ReadEnvFile(envFile)
	if err != nil {
		return nil, err
	}
	if envFile != "" {
		if rel, relErr := filepath.Rel(filepath.Join(root, "run"), envFile); relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			env = append(env, "PC_DISABLE_DOTENV=1")
		}
	}
	return env, nil
}

func (b Backend) run(ctx context.Context, root string, envFile string, args ...string) ([]byte, error) {
	if b.Runner == nil {
		b.Runner = ExecRunner{}
	}
	name := "process-compose"
	if isExecRunner(b.Runner) {
		var err error
		name, err = b.processComposeBinary(ctx, nil, nil, nil, false)
		if err != nil {
			return nil, err
		}
	}
	env, err := childEnv(root, envFile)
	if err != nil {
		return nil, err
	}
	return b.Runner.Run(ctx, root, env, name, args...)
}

type foregroundOptions struct {
	prompt      bool
	isolated    bool
	waitDelay   time.Duration
	stdin       io.Reader
	extraOutput io.Writer
}

func (b Backend) runForeground(ctx context.Context, root string, envFile string, stdout io.Writer, stderr io.Writer, options foregroundOptions, args ...string) error {
	name, err := b.processComposeBinary(ctx, b.input(), stdout, stderr, options.prompt)
	if err != nil {
		return err
	}
	env, err := childEnv(root, envFile)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = root
	cmd.Env = runtime.ChildEnviron(env)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Stdin = options.stdin
	stopGroup := func() {}
	if options.isolated {
		stopGroup, err = isolateForegroundCommand(cmd, options.waitDelay)
		if err != nil {
			return err
		}
	} else {
		cmd.WaitDelay = options.waitDelay
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			return cmd.Process.Signal(os.Interrupt)
		}
	}
	var (
		extraRead  *os.File
		extraWrite *os.File
	)
	if options.extraOutput != nil {
		extraRead, extraWrite, err = os.Pipe()
		if err != nil {
			return fmt.Errorf("open local artifact pipe: %w", err)
		}
		cmd.ExtraFiles = []*os.File{extraWrite}
	}
	trace := logctx.TraceExec(ctx, name, args, root, slog.Any("env", logctx.EnvKeys(env)))
	if err := cmd.Start(); err != nil {
		if extraRead != nil {
			_ = extraRead.Close()
			_ = extraWrite.Close()
		}
		stopGroup()
		trace(nil, err)
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	var copied chan error
	var processExited atomic.Bool
	if extraWrite != nil {
		_ = extraWrite.Close()
		copied = make(chan error, 1)
		go func() {
			copyErr := copyForegroundOutput(options.extraOutput, extraRead, &processExited, options.waitDelay)
			closeErr := extraRead.Close()
			if copyErr != nil && cmd.Cancel != nil {
				_ = cmd.Cancel()
			}
			copied <- errors.Join(copyErr, closeErr)
		}()
	}
	runErr := cmd.Wait()
	processExited.Store(true)
	if extraRead != nil {
		// Wake a Read that was already blocked when the process exited. The copy
		// loop re-arms this deadline immediately before every later Read, so time
		// spent blocked in the consumer's Write never counts as output idleness.
		_ = extraRead.SetReadDeadline(time.Now().Add(options.waitDelay))
	}
	stopGroup()
	if copied != nil {
		copyErr := <-copied
		if errors.Is(copyErr, os.ErrDeadlineExceeded) {
			copyErr = fmt.Errorf("local job stdout pipe remained open for %s after process-compose exited: %w", options.waitDelay, copyErr)
		}
		runErr = errors.Join(runErr, copyErr)
	}
	trace(nil, runErr)
	if runErr != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), runErr)
	}
	return nil
}

func copyForegroundOutput(dst io.Writer, src *os.File, processExited *atomic.Bool, idleTimeout time.Duration) error {
	buffer := make([]byte, 32<<10)
	for {
		if processExited.Load() {
			if err := src.SetReadDeadline(time.Now().Add(idleTimeout)); err != nil {
				return fmt.Errorf("bound local job stdout idle read: %w", err)
			}
		}
		n, readErr := src.Read(buffer)
		if n > 0 {
			written, writeErr := dst.Write(buffer[:n])
			if writeErr != nil {
				return writeErr
			}
			if written != n {
				return io.ErrShortWrite
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

func (b Backend) processComposeBinary(ctx context.Context, stdin io.Reader, stdout io.Writer, stderr io.Writer, prompt bool) (string, error) {
	if path, err := b.lookupPath()("process-compose"); err == nil {
		return path, nil
	}
	if path, err := b.goBinProcessCompose(ctx); err == nil {
		return path, nil
	}
	if !prompt || !canPrompt(stdin, b.Stdin != nil) {
		return "", missingProcessComposeError()
	}
	if !confirmInstall(stdin, stderr) {
		return "", missingProcessComposeError()
	}
	if err := b.installProcessCompose()(ctx, stdout, stderr); err != nil {
		return "", fmt.Errorf("install process-compose: %w", err)
	}
	if path, err := b.lookupPath()("process-compose"); err == nil {
		return path, nil
	}
	if path, err := b.goBinProcessCompose(ctx); err == nil {
		return path, nil
	}
	return "", fmt.Errorf("process-compose was installed but is not executable; add $(go env GOPATH)/bin to PATH")
}

func (b Backend) lookupPath() func(string) (string, error) {
	if b.LookupPath != nil {
		return b.LookupPath
	}
	return exec.LookPath
}

func (b Backend) input() io.Reader {
	if b.Stdin != nil {
		return b.Stdin
	}
	return os.Stdin
}

func (b Backend) goBinProcessCompose(ctx context.Context) (string, error) {
	goBin, err := b.goBinPath(ctx)
	if err != nil {
		return "", err
	}
	path := filepath.Join(goBin, "process-compose")
	if _, err := os.Stat(path); err != nil {
		return "", err
	}
	return path, nil
}

func (b Backend) goBinPath(ctx context.Context) (string, error) {
	if b.GoBinPath != nil {
		return b.GoBinPath(ctx)
	}
	args := []string{"env", "GOPATH"}
	trace := logctx.TraceExec(ctx, "go", args, "")
	out, err := exec.CommandContext(ctx, "go", args...).Output()
	trace(out, err)
	if err != nil {
		return "", err
	}
	path := strings.TrimSpace(string(out))
	if path == "" {
		return "", errors.New("GOPATH is empty")
	}
	return filepath.Join(path, "bin"), nil
}

func (b Backend) installProcessCompose() func(context.Context, io.Writer, io.Writer) error {
	if b.InstallProcessCompose != nil {
		return b.InstallProcessCompose
	}
	return func(ctx context.Context, stdout io.Writer, stderr io.Writer) error {
		args := []string{"install", processComposeInstallPackage}
		cmd := exec.CommandContext(ctx, "go", args...)
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		trace := logctx.TraceExec(ctx, "go", args, "")
		err := cmd.Run()
		trace(nil, err)
		return err
	}
}

func canPrompt(stdin io.Reader, explicit bool) bool {
	if stdin == nil {
		return false
	}
	if explicit {
		return true
	}
	f, ok := stdin.(*os.File)
	if !ok {
		return true
	}
	stat, err := f.Stat()
	if err != nil {
		return false
	}
	return stat.Mode()&os.ModeCharDevice != 0
}

func confirmInstall(stdin io.Reader, stderr io.Writer) bool {
	if stderr == nil {
		stderr = io.Discard
	}
	_, _ = fmt.Fprintf(stderr, "process-compose is required but was not found. Install it now with `go install %s`? [y/N] ", processComposeInstallPackage)
	line, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil && len(line) == 0 {
		_, _ = fmt.Fprintln(stderr)
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}

func missingProcessComposeError() error {
	return fmt.Errorf("process-compose is required; install it with `go install %s` or add it to PATH", processComposeInstallPackage)
}

func isExecRunner(r Runner) bool {
	switch r.(type) {
	case ExecRunner, *ExecRunner:
		return true
	default:
		return false
	}
}

func (b Backend) baseArgs(root string, controlPort int) []string {
	args := []string{"-f", filepath.Join(root, "process-compose.yaml")}
	return append(args, b.clientArgs(controlPort)...)
}

func (b Backend) clientArgs(controlPort int) []string {
	return []string{"--address", "127.0.0.1", "--port", strconv.Itoa(effectiveControlPort(controlPort))}
}

// effectiveControlPort returns the control port process-compose commands use:
// the configured one, or process-compose's own default when none is set.
func effectiveControlPort(controlPort int) int {
	if controlPort <= 0 {
		return 8080
	}
	return controlPort
}

// runTransientJob uses the native foreground workload lifecycle without adding
// or updating any process in the shared supervisor. Prerequisites were checked
// by the Platform; native --no-deps prevents a second copy of them being started.
func (b Backend) runTransientJob(ctx context.Context, target runtime.Target, name string, process Process) ([]byte, error) {
	return b.runTransientJobWithStreams(ctx, target, name, process, nil)
}

func (b Backend) runTransientJobStreams(ctx context.Context, target runtime.Target, name string, process Process, streams runtime.JobStreams) ([]byte, error) {
	return b.runTransientJobWithStreams(ctx, target, name, process, &streams)
}

func (b Backend) runTransientJobWithStreams(ctx context.Context, target runtime.Target, name string, process Process, streams *runtime.JobStreams) ([]byte, error) {
	if err := b.ValidateJob(runtime.JobSpec{Name: name, Transient: true}); err != nil {
		return nil, err
	}
	process.DependsOn = nil
	routeStdout := streams != nil && (streams.Stdout != nil || streams.Role == runtime.StreamRoleSave)
	if routeStdout {
		process.Command = "exec 1>&3 3>&-; " + process.Command
	}
	document, err := Marshal(File{Version: "0.5", Processes: map[string]Process{name: process}})
	if err != nil {
		return nil, err
	}
	directory, err := os.MkdirTemp("", "angee-process-job-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(directory) }()
	config := filepath.Join(directory, "process-compose.yaml")
	if err = os.WriteFile(config, document, 0600); err != nil {
		return nil, err
	}
	output := runtime.NewLimitedLogRead(maxJobOutputBytes)
	shutdown := manifestDefaultJobShutdown
	if process.Shutdown != nil && process.Shutdown.TimeoutSeconds > 0 {
		shutdown = time.Duration(process.Shutdown.TimeoutSeconds) * time.Second
	}
	args := []string{"--no-server", "--log-file", filepath.Join(directory, "process-compose.log"), "--log-no-color", "run", "--no-deps", "--config", config, name}
	options := foregroundOptions{isolated: true, waitDelay: shutdown + time.Second}
	if streams != nil {
		options.stdin = streams.Stdin
		if routeStdout {
			options.extraOutput = streams.Stdout
			if options.extraOutput == nil {
				options.extraOutput = io.Discard
			}
		}
	}
	err = b.runForeground(ctx, target.Root, target.EnvFile, output, output, options, args...)
	// Strip terminal controls (the window title names the host) before redacting,
	// so a secret an escape sequence splits is masked whole.
	safeOutput := logctx.RedactText(runtime.StripTerminalControls(output.String()))
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		// Startup/configuration failures may be written only to the native logger.
		// Retain its bounded tail before removing the private runtime directory.
		if strings.TrimSpace(safeOutput) == "" {
			if file, openErr := os.Open(filepath.Join(directory, "process-compose.log")); openErr == nil {
				if info, statErr := file.Stat(); statErr == nil {
					keep := int64(maxJobOutputBytes + 1)
					if info.Size() > keep {
						_, _ = file.Seek(info.Size()-keep, io.SeekStart)
					}
					collector := runtime.NewLimitedLogRead(maxJobOutputBytes)
					_, _ = io.Copy(collector, io.LimitReader(file, keep))
					safeOutput = logctx.RedactText(runtime.StripTerminalControls(collector.String()))
				}
				_ = file.Close()
			}
		}
		if diagnostics := strings.TrimSpace(runtime.LimitLogBytes(safeOutput, 2<<10)); diagnostics != "" {
			err = fmt.Errorf("%w; native output: %s", err, diagnostics)
		}
	}
	return []byte(safeOutput), err
}

const manifestDefaultJobShutdown = 10 * time.Second
