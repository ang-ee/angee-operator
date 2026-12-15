package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ang-ee/angee-operator/internal/logctx"
	"github.com/ang-ee/angee-operator/internal/manifest"
	"github.com/ang-ee/angee-operator/internal/runtime"
)

const defaultProcessComposeControlPort = 8080

// devLogFollowTail bounds the recent container-log backlog `angee dev` replays
// before it follows live output. Container services now survive across dev
// sessions, so an unbounded `docker compose logs --follow` would dump the whole
// accumulated history on every start; this keeps just enough recent context to
// orient the user while still surfacing live lines.
const devLogFollowTail = 50

// devLogFollowRetryDelay spaces re-attach attempts for the `angee dev` container
// log follower. A follow ends when a container is recreated (clean EOF) or when
// no containers are up yet (`docker compose logs` returns at once); the delay
// keeps the re-attach loop from hot-spinning in those cases while still picking
// a container that `angee restart` brings back up shortly after.
const devLogFollowRetryDelay = time.Second

func (p *Platform) StackBuild(ctx context.Context, services []string) (err error) {
	defer stackOperation("stack.build", "Stack build").annotate(&err)
	ctx, release, err := p.beginMutation(ctx, "stack")
	if err != nil {
		return err
	}
	defer release()
	stack, err := p.LoadStack()
	if err != nil {
		return err
	}
	if err := p.bootstrapOpenBao(ctx, stack, nil, nil); err != nil {
		return err
	}
	compiled, err := p.StackPrepare(ctx)
	if err != nil {
		return err
	}
	stack, err = p.LoadStack()
	if err != nil {
		return err
	}
	selected, err := selectRuntimeServices(stack, services, manifest.RuntimeContainer)
	if err != nil {
		return err
	}
	if len(compiled.Compose.Services) == 0 || len(selected) == 0 && len(services) > 0 {
		return nil
	}
	return p.composeBackend.Build(ctx, runtime.Target{Root: p.root, Services: selected, EnvFile: p.runtimeEnvFile(stack)})
}

func (p *Platform) StackUp(ctx context.Context, services []string, build bool) (err error) {
	defer stackOperation("stack.up", "Stack up").annotate(&err)
	ctx, release, err := p.beginMutation(ctx, "stack")
	if err != nil {
		return err
	}
	defer release()
	stack, err := p.LoadStack()
	if err != nil {
		return err
	}
	if err := p.bootstrapOpenBao(ctx, stack, nil, nil); err != nil {
		return err
	}
	compiled, err := p.StackPrepare(ctx)
	if err != nil {
		return err
	}
	stack, err = p.LoadStack()
	if err != nil {
		return err
	}
	selected, err := selectRuntimeServices(stack, services, manifest.RuntimeContainer)
	if err != nil {
		return err
	}
	if len(compiled.Compose.Services) == 0 || len(selected) == 0 && len(services) > 0 {
		return nil
	}
	if len(services) == 0 {
		// No explicit selection: start the WHOLE compiled compose. It carries
		// exactly the container services plus compile-contributed ones (the
		// caddy edge) — a manifest-derived list silently skips the edge, so a
		// fresh `angee up` served no ingress (StackDev already passes no filter).
		selected = nil
	}
	return p.composeBackend.Up(ctx, runtime.Target{Root: p.root, Services: selected, Build: build, EnvFile: p.runtimeEnvFile(stack)})
}

func (p *Platform) StackUpForeground(ctx context.Context, services []string, build bool, stdout io.Writer, stderr io.Writer) error {
	ctx, release, err := p.beginMutation(ctx, "stack")
	if err != nil {
		return err
	}
	defer release()
	stack, err := p.LoadStack()
	if err != nil {
		return err
	}
	if err := p.bootstrapOpenBao(ctx, stack, stdout, stderr); err != nil {
		return err
	}
	compiled, err := p.StackPrepare(ctx)
	if err != nil {
		return err
	}
	stack, err = p.LoadStack()
	if err != nil {
		return err
	}
	selected, err := selectRuntimeServices(stack, services, manifest.RuntimeContainer)
	if err != nil {
		return err
	}
	if len(compiled.Compose.Services) == 0 || len(selected) == 0 && len(services) > 0 {
		return nil
	}
	if len(services) == 0 {
		// No explicit selection: start the WHOLE compiled compose. It carries
		// exactly the container services plus compile-contributed ones (the
		// caddy edge) — a manifest-derived list silently skips the edge, so a
		// fresh `angee up` served no ingress (StackDev already passes no filter).
		selected = nil
	}
	return p.composeBackend.UpForeground(ctx, runtime.Target{Root: p.root, Services: selected, Build: build, EnvFile: p.runtimeEnvFile(stack)}, stdout, stderr)
}

func (p *Platform) StackDev(ctx context.Context, build bool) error {
	ctx, release, err := p.beginMutation(ctx, "stack")
	if err != nil {
		return err
	}
	defer release()
	stack, err := p.LoadStack()
	if err != nil {
		return err
	}
	if err := p.bootstrapOpenBao(ctx, stack, nil, nil); err != nil {
		return err
	}
	compiled, err := p.StackPrepare(ctx)
	if err != nil {
		return err
	}
	stack, err = p.LoadStack()
	if err != nil {
		return err
	}
	if len(compiled.Compose.Services) > 0 {
		if err := p.composeBackend.Up(ctx, runtime.Target{Root: p.root, Build: build, EnvFile: p.runtimeEnvFile(stack)}); err != nil {
			return err
		}
	}
	if len(compiled.ProcessCompose.Processes) > 0 {
		if err := p.procBackend.Up(ctx, runtime.Target{Root: p.root, EnvFile: p.runtimeEnvFile(stack), ControlPort: processComposeControlPort(stack)}); err != nil {
			return err
		}
	}
	return nil
}

func (p *Platform) StackDevForeground(ctx context.Context, build bool, stdout io.Writer, stderr io.Writer) error {
	ctx, release, err := p.beginMutation(ctx, "stack")
	if err != nil {
		return err
	}
	defer release()
	stack, err := p.LoadStack()
	if err != nil {
		return err
	}
	if err := p.bootstrapOpenBao(ctx, stack, stdout, stderr); err != nil {
		return err
	}
	compiled, err := p.StackPrepare(ctx)
	if err != nil {
		return err
	}
	stack, err = p.LoadStack()
	if err != nil {
		return err
	}
	hasContainers := len(compiled.Compose.Services) > 0
	hasLocal := len(compiled.ProcessCompose.Processes) > 0

	// Nothing rendered to run yet: fall back to following whatever logs the
	// backends can produce so `angee dev` against an empty stack still tails.
	if !hasContainers && !hasLocal {
		logs, err := p.StackLogs(ctx, nil, true, 0)
		if err != nil {
			return err
		}
		for line := range logs {
			if _, err := io.WriteString(stdout, line); err != nil {
				return err
			}
		}
		return nil
	}

	// Build container images up front when requested, before any service
	// starts. Building inside the concurrent group would race a local service
	// that depends on a freshly-built container against the build itself.
	if build && hasContainers {
		if err := p.composeBackend.Build(ctx, runtime.Target{Root: p.root, EnvFile: p.runtimeEnvFile(stack)}); err != nil {
			return err
		}
	}
	// Container services are deliberately detached from the dev command's
	// lifetime. Ctrl-C ends log following and the local process supervisor;
	// explicit `angee down` remains the owner of container shutdown.
	if hasContainers {
		if err := p.composeBackend.Up(ctx, runtime.Target{Root: p.root, EnvFile: p.runtimeEnvFile(stack)}); err != nil {
			return err
		}
	}

	// stdout/stderr may be a single shared writer (the operator streams both
	// through one HTTP response). The container log follower and local process
	// supervisor can write concurrently, so guard non-file sinks with a mutex.
	// Pass *os.File sinks through untouched so the local supervisor keeps its
	// real TTY and per-service colouring.
	so, se := stdout, stderr
	if stdout == stderr {
		if w := guardDevSink(stdout); w != stdout {
			so, se = w, w
		}
	} else {
		so = guardDevSink(stdout)
		se = guardDevSink(stderr)
	}

	// The local process supervisor owns the dev command's lifetime. The
	// container log follower is a detached tail alongside it: its exit — a clean
	// EOF when `angee restart <svc>` recreates a container, or a transient docker
	// hiccup — must NOT tear down the local supervisor, so it re-attaches with a
	// short backoff while the dev context is alive and never cancels its sibling.
	// Ctrl-C cancels ctx and stops both; the local supervisor's own exit cancels
	// the follower via the derived context.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	var devErr, jobsErr error
	if len(stack.Jobs) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			jobsErr = p.watchDevJobs(runCtx, stack, hasLocal, se)
		}()
	}
	if hasContainers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.followDevContainerLogs(runCtx, stack, so, se)
		}()
	}
	if hasLocal {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// The supervisor is the dev command's foreground process. It outlives
			// its processes (--keep-project), so it returns on Ctrl-C, `angee
			// down` or a supervisor failure; cancel the detached follower then so
			// it stops re-attaching and the command ends.
			defer cancel()
			devErr = p.procBackend.UpForeground(runCtx, runtime.Target{Root: p.root, EnvFile: p.runtimeEnvFile(stack), ControlPort: processComposeControlPort(stack)}, so, se)
		}()
	}
	wg.Wait()
	if devErr != nil {
		return devErr
	}
	return jobsErr
}

// watchDevJobs waits for the jobs `angee dev` started to finish and reports what
// they left broken. As soon as they finish, a failed job, a restarting service,
// or a skipped service or job is printed to stderr while the rest of the stack
// keeps running, and the *StackFailureError is returned so the command exits
// non-zero when it ends. A job found waiting on a service the runtime keeps
// restarting is printed while the wait goes on. It returns nil for a healthy
// bring-up, and when ctx ends first (Ctrl-C, `angee down`, or the supervisor
// failing) because the runtime is then shutting down and its states no longer
// describe the bring-up.
func (p *Platform) watchDevJobs(ctx context.Context, stack *manifest.Stack, hasLocal bool, stderr io.Writer) error {
	// The foreground supervisor starts concurrently with this watch. Until it
	// answers, its jobs read as never run, which awaitJobs counts as finished,
	// so wait for it first. Once it answers it has registered every process.
	if hasLocal && !p.awaitSupervisor(ctx, stack) {
		return nil
	}
	status, err := awaitJobs(ctx, p, 0, nil, func(job, reason string) {
		fmt.Fprintf(stderr, "angee dev: job %s is %s\n", job, reason)
	})
	if err != nil || ctx.Err() != nil {
		return nil
	}
	failure := stackFailure(status)
	if failure != nil {
		fmt.Fprintf(stderr, "angee dev: %v\n", failure)
	}
	return failure
}

// awaitSupervisor polls the process-compose supervisor until it answers a
// status query, and reports false when ctx ends first.
func (p *Platform) awaitSupervisor(ctx context.Context, stack *manifest.Stack) bool {
	ticker := time.NewTicker(awaitJobsInterval)
	defer ticker.Stop()
	for {
		if _, err := p.procBackend.Status(ctx, runtime.StatusRequest{Root: p.root, EnvFile: p.runtimeEnvFile(stack), ControlPort: processComposeControlPort(stack)}); err == nil {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

// followDevContainerLogs tails detached container logs for `angee dev`, writing
// each line to stdout. It re-attaches after every stream ends so a container
// recreated by `angee restart` from another shell is followed again, backing off
// between attempts and giving up quietly once ctx is cancelled (Ctrl-C or the
// local supervisor exiting). A follow that fails to start is surfaced as a
// warning on stderr rather than swallowed; neither an error nor an EOF changes
// the dev exit code.
func (p *Platform) followDevContainerLogs(ctx context.Context, stack *manifest.Stack, stdout io.Writer, stderr io.Writer) {
	for ctx.Err() == nil {
		lines, err := p.composeBackend.StreamLogs(ctx, runtime.LogsRequest{Root: p.root, EnvFile: p.runtimeEnvFile(stack), Follow: true, Tail: devLogFollowTail})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			fmt.Fprintf(stderr, "angee dev: following container logs failed: %v (retrying)\n", err)
		} else {
			for line := range lines {
				if _, werr := io.WriteString(stdout, line); werr != nil {
					// The dev output sink is gone; stop following rather than
					// spin re-attaching to a writer that will keep failing.
					return
				}
			}
		}
		// The stream ended: a clean EOF (recreated container), a startup error,
		// or an immediate return because no containers are up. Wait before
		// re-attaching so a persistently-empty project or a flapping docker
		// daemon can't turn the loop into a busy-wait.
		select {
		case <-ctx.Done():
			return
		case <-time.After(devLogFollowRetryDelay):
		}
	}
}

// guardDevSink wraps w so concurrent writes from the two dev backends serialize,
// unless w is an *os.File: exec passes those to each child as the real terminal
// fd (no parent-side copier goroutine, so no Go-level race), and the children
// need that TTY to keep their colouring.
func guardDevSink(w io.Writer) io.Writer {
	if _, ok := w.(*os.File); ok {
		return w
	}
	return &syncWriter{w: w}
}

// syncWriter serializes concurrent writes from the two dev backends to a
// shared, non-*os.File sink (e.g. the operator's HTTP response writer). os/exec
// runs a copier goroutine per child process for such sinks, so without this the
// two streams race on the underlying writer.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func (p *Platform) StackDown(ctx context.Context) (err error) {
	defer stackOperation("stack.down", "Stack down").annotate(&err)
	ctx, release, err := p.beginMutation(ctx, "stack")
	if err != nil {
		return err
	}
	defer release()
	stack, err := p.LoadStack()
	if err != nil {
		return err
	}
	// Local workers may still need the database and broker while draining.
	target := runtime.Target{Root: p.root, EnvFile: p.runtimeEnvFile(stack)}
	// A supervisor keeps its definitions in memory even if its file goes
	// missing. Conversely, a generated project can outlive a manifest edit.
	_, statErr := os.Stat(filepath.Join(p.root, "process-compose.yaml"))
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	if statErr == nil || declaresLocalProcesses(stack) {
		local := target
		local.ControlPort = processComposeControlPort(stack)
		if err := p.procBackend.Down(ctx, local); err != nil {
			failure := fmt.Errorf("cannot confirm local shutdown on 127.0.0.1:%d: %w", local.ControlPort, err)
			file := filepath.Join(p.root, "docker-compose.yaml")
			if _, statErr := os.Stat(file); errors.Is(statErr, os.ErrNotExist) {
				return failure
			}
			args := []string{"docker", "compose", "-f", file}
			if _, err := os.Stat(target.EnvFile); err == nil {
				args = append(args, "--env-file", target.EnvFile)
			}
			return fmt.Errorf("%w. Leaving Compose services running. After verifying that local processes have stopped, run on the stack host: %s",
				failure, shellCommand(append(args, "down")))
		}
	}
	if _, statErr := os.Stat(filepath.Join(p.root, "docker-compose.yaml")); statErr == nil {
		return p.composeBackend.Down(ctx, target)
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	return nil
}

func declaresLocalProcesses(stack *manifest.Stack) bool {
	for _, service := range stack.Services {
		if service.Runtime == manifest.RuntimeLocal {
			return true
		}
	}
	for _, job := range stack.Jobs {
		if job.Runtime == manifest.RuntimeLocal {
			return true
		}
	}
	return false
}

func (p *Platform) ServiceUp(ctx context.Context, names []string) error {
	return p.serviceRuntimeAction(ctx, "up", names)
}

func (p *Platform) ServiceStart(ctx context.Context, names []string) error {
	return p.serviceRuntimeAction(ctx, "start", names)
}

func (p *Platform) ServiceStop(ctx context.Context, names []string) error {
	return p.serviceRuntimeAction(ctx, "stop", names)
}

func (p *Platform) ServiceRestart(ctx context.Context, names []string) error {
	return p.serviceRuntimeAction(ctx, "restart", names)
}

func (p *Platform) StackLogs(ctx context.Context, services []string, follow bool, tail int) (<-chan string, error) {
	return p.StackLogsLimited(ctx, services, follow, tail, 0)
}

// StackLogsLimited reads the last tail lines of each service or job (0:
// runtime.DefaultLogTail; see logTail), or replays them before following live.
// A buffered read is kept within maxBytes (0: no limit) as a whole, once both
// runtimes' lines are labelled and joined, its last whole lines in read order
// kept (runtime.LimitLogBytes). Read order is the container lines, then the
// local lines grouped by service in the order requested, so a small limit can
// leave out the services read first. Only the last maxBytes+1 bytes are held
// while the read is collected. A follow is not limited.
func (p *Platform) StackLogsLimited(ctx context.Context, services []string, follow bool, tail, maxBytes int) (<-chan string, error) {
	stack, err := p.LoadStack()
	if err != nil {
		return nil, err
	}
	container := []string{}
	local := []string{}
	if len(services) == 0 {
		for _, name := range sortedKeys(stack.Services) {
			switch stack.Services[name].Runtime {
			case manifest.RuntimeContainer:
				container = append(container, name)
			case manifest.RuntimeLocal:
				local = append(local, name)
			}
		}
	} else {
		container, local, err = splitRuntimeLogTargets(stack, services)
		if err != nil {
			return nil, err
		}
	}
	if tail, err = logTail(tail, local, follow); err != nil {
		return nil, err
	}
	// follow streams line-by-line (StreamLogs) so subscribers see logs live;
	// a bounded read (follow=false) keeps the buffered Logs path unchanged.
	logsFor := func(backend runtime.Backend, req runtime.LogsRequest) (<-chan string, error) {
		if follow {
			return backend.StreamLogs(ctx, req)
		}
		return backend.Logs(ctx, req)
	}
	var channels []<-chan string
	targetCount := len(container) + len(local)
	if len(services) > 0 && len(local) > 0 {
		attempts, err := p.latestJobAttempts(ctx)
		if err != nil {
			return nil, err
		}
		observed := p.runtimeServiceStates(ctx, stack)
		remaining := make([]string, 0, len(local))
		width := 0
		if targetCount > 1 {
			for _, name := range services {
				width = max(width, len(name))
			}
		}
		for _, name := range local {
			if attempt, exists := attempts[name]; exists && attempt.owns(observed[name]) {
				channels = append(channels, p.isolatedJobLogs(ctx, name, attempt, tail, follow, width))
			} else {
				remaining = append(remaining, name)
			}
		}
		local = remaining
	}
	if statusArtifactExists(filepath.Join(p.root, "docker-compose.yaml")) && len(container) > 0 {
		ch, err := logsFor(p.composeBackend, runtime.LogsRequest{Root: p.root, Services: container, Follow: follow, EnvFile: p.runtimeEnvFile(stack), Tail: tail})
		if err != nil {
			return nil, err
		}
		channels = append(channels, ch)
	}
	if statusArtifactExists(filepath.Join(p.root, "process-compose.yaml")) && len(local) > 0 {
		// Lines are labelled with their service whenever the read covers
		// more than one, as docker compose labels its own.
		ch, err := logsFor(p.procBackend, runtime.LogsRequest{Root: p.root, Services: local, Follow: follow, EnvFile: p.runtimeEnvFile(stack), Tail: tail, NoPrefix: targetCount == 1, ControlPort: processComposeControlPort(stack)})
		if err != nil {
			return nil, err
		}
		channels = append(channels, ch)
	}
	if len(channels) == 0 {
		ch := make(chan string)
		close(ch)
		return ch, nil
	}
	if follow {
		// Interleave the backends concurrently so a live stream from one
		// doesn't wait for the other to drain.
		return runtime.MergeStreams(ctx, channels...), nil
	}
	out := make(chan string)
	go func() {
		defer close(out)
		if maxBytes <= 0 {
			for _, ch := range channels {
				for line := range ch {
					out <- line
				}
			}
			return
		}
		read := runtime.NewLimitedLogRead(maxBytes)
		for _, ch := range channels {
			for line := range ch {
				read.Add(line)
			}
		}
		out <- read.String()
	}()
	return out, nil
}

func (p *Platform) serviceRuntimeAction(ctx context.Context, action string, names []string) (retErr error) {
	defer serviceOperation(action, names).annotate(&retErr)
	ctx, release, err := p.beginMutation(ctx, "service")
	if err != nil {
		return err
	}
	defer release()
	if len(names) == 0 {
		return fmt.Errorf("at least one service name is required")
	}
	stack, err := p.LoadStack()
	if err != nil {
		return err
	}
	if action == "up" {
		if err := p.bootstrapOpenBao(ctx, stack, nil, nil); err != nil {
			return err
		}
	}
	compiled, err := p.stackPrepare(ctx, nil, true, "", false, action == "restart" || action == "start")
	if err != nil {
		return err
	}
	stack, err = p.LoadStack()
	if err != nil {
		return err
	}
	container, local, err := splitRuntimeServices(stack, names)
	if err != nil {
		return err
	}
	containerTarget := runtime.Target{Root: p.root, Services: container, EnvFile: p.runtimeEnvFile(stack)}
	localTarget := runtime.Target{Root: p.root, Services: local, EnvFile: p.runtimeEnvFile(stack), ControlPort: processComposeControlPort(stack)}
	finish := logctx.Step(ctx, action+" services", slog.Any("services", names))
	defer func() { finish(retErr) }()
	switch action {
	case "up":
		if len(container) > 0 {
			if err := p.composeBackend.Up(ctx, containerTarget); err != nil {
				return err
			}
		}
		if len(local) > 0 {
			return p.procBackend.Up(ctx, localTarget)
		}
		return nil
	case "start":
		return p.startRuntimeServices(ctx, compiled, names, containerTarget, localTarget)
	case "stop":
		if len(container) > 0 {
			if err := p.composeBackend.Stop(ctx, containerTarget); err != nil {
				return err
			}
		}
		if len(local) > 0 {
			return p.procBackend.Stop(ctx, localTarget)
		}
		return nil
	case "restart":
		if len(container) > 0 {
			if err := p.applyRuntimeConfiguration(ctx, compiled, manifest.RuntimeContainer, p.composeBackend, containerTarget); err != nil {
				return err
			}
		}
		if len(local) > 0 {
			return p.applyRuntimeConfiguration(ctx, compiled, manifest.RuntimeLocal, p.procBackend, localTarget)
		}
		return nil
	default:
		return fmt.Errorf("unknown service runtime action %q", action)
	}
}

// startRuntimeServices prepares both sides of a mixed selection before
// executing either. A missing local process must leave containers untouched.
func (p *Platform) startRuntimeServices(ctx context.Context, compiled *CompiledStack, names []string, containers, local runtime.Target) error {
	plan := make(runtime.StartPlan)
	for _, group := range []struct {
		kind    manifest.Runtime
		backend runtime.Backend
		target  runtime.Target
	}{
		{manifest.RuntimeContainer, p.composeBackend, containers},
		{manifest.RuntimeLocal, p.procBackend, local},
	} {
		target := group.target
		if len(target.Services) == 0 {
			continue
		}
		config, err := p.compiledRuntimeConfiguration(compiled, group.kind)
		if err != nil {
			return err
		}
		target.Configuration = config
		if len(target.Services) == len(names) {
			return group.backend.Start(ctx, target)
		}
		planner, ok := group.backend.(runtime.StartPlanner)
		if !ok {
			return fmt.Errorf("%s runtime cannot preflight a mixed start", group.kind)
		}
		actions, err := planner.PlanStart(ctx, target)
		if err != nil {
			return err
		}
		maps.Copy(plan, actions)
	}
	return plan.Run(ctx, names)
}

func (p *Platform) applyRuntimeConfiguration(ctx context.Context, compiled *CompiledStack, kind manifest.Runtime, backend runtime.Backend, target runtime.Target) error {
	configuration, err := p.compiledRuntimeConfiguration(compiled, kind)
	if err != nil {
		return err
	}
	target.Configuration = configuration
	applier, ok := backend.(runtime.ApplyBackend)
	if !ok {
		return fmt.Errorf("%s runtime cannot apply the prepared configuration", kind)
	}
	return applier.Apply(ctx, target)
}

func processComposeControlPort(stack *manifest.Stack) int {
	if stack == nil {
		return defaultProcessComposeControlPort
	}
	if port, ok := stack.Ports["process_compose"]; ok && port.Value > 0 {
		return port.Value
	}
	if port, ok := stack.Ports["process-compose"]; ok && port.Value > 0 {
		return port.Value
	}
	return defaultProcessComposeControlPort
}

func splitRuntimeServices(stack *manifest.Stack, names []string) ([]string, []string, error) {
	return splitByRuntime(names, "service", func(name string) (manifest.Runtime, bool) {
		service, ok := stack.Services[name]
		return service.Runtime, ok
	})
}

// splitRuntimeLogTargets is splitRuntimeServices for log reads, which also
// accept job names: a job's last run keeps its output in the runtime (the
// process-compose log buffer or the exited container) until the stack goes
// down.
func splitRuntimeLogTargets(stack *manifest.Stack, names []string) ([]string, []string, error) {
	return splitByRuntime(names, "service or job", func(name string) (manifest.Runtime, bool) {
		if service, ok := stack.Services[name]; ok {
			return service.Runtime, true
		}
		job, ok := stack.Jobs[name]
		return job.Runtime, ok
	})
}

// splitByRuntime splits names into container and local ones by the runtime
// runtimeOf reports, failing for a name it does not know as a kind.
func splitByRuntime(names []string, kind string, runtimeOf func(string) (manifest.Runtime, bool)) ([]string, []string, error) {
	container := []string{}
	local := []string{}
	for _, name := range names {
		name = strings.TrimSpace(name)
		runtimeKind, ok := runtimeOf(name)
		if !ok {
			return nil, nil, &NotFoundError{Kind: kind, Name: name}
		}
		switch runtimeKind {
		case manifest.RuntimeContainer:
			container = append(container, name)
		case manifest.RuntimeLocal:
			local = append(local, name)
		default:
			return nil, nil, fmt.Errorf("%s %q has unsupported runtime %q", kind, name, runtimeKind)
		}
	}
	return container, local, nil
}

func selectRuntimeServices(stack *manifest.Stack, names []string, runtimeKind manifest.Runtime) ([]string, error) {
	if len(names) == 0 {
		selected := make([]string, 0)
		for _, name := range sortedKeys(stack.Services) {
			if stack.Services[name].Runtime == runtimeKind {
				selected = append(selected, name)
			}
		}
		return selected, nil
	}
	selected := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		service, ok := stack.Services[name]
		if !ok {
			return nil, &NotFoundError{Kind: "service", Name: name}
		}
		if service.Runtime != runtimeKind {
			return nil, fmt.Errorf("service %q uses runtime %q, not %q", name, service.Runtime, runtimeKind)
		}
		selected = append(selected, name)
	}
	return selected, nil
}

// serviceOperation names a service action, such as `Restart service "web"`.
func serviceOperation(action string, names []string) operation {
	verb := strings.ToUpper(action[:1]) + action[1:]
	op := operation{name: "service." + action}
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = strconv.Quote(name)
	}
	switch len(names) {
	case 0:
		op.title = verb + " services"
	case 1:
		op.title = fmt.Sprintf("%s service %s", verb, quoted[0])
		op.service = names[0]
	default:
		op.title = fmt.Sprintf("%s services %s", verb, strings.Join(quoted, ", "))
	}
	return op
}
