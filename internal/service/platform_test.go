package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ang-ee/angee-operator/internal/logctx"
	"github.com/ang-ee/angee-operator/internal/manifest"
	"github.com/ang-ee/angee-operator/internal/runtime"
	"github.com/ang-ee/angee-operator/internal/runtime/compose"
	"github.com/ang-ee/angee-operator/internal/runtime/proccompose"
)

func TestLoadStackMissingManifestExplainsNextStep(t *testing.T) {
	root := t.TempDir()
	platform, err := New(root)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	_, err = platform.LoadStack()
	if err == nil {
		t.Fatal("LoadStack() error is nil")
	}
	// A missing manifest is the normal "not in a stack yet" case; the message
	// should name the next step instead of leaking a raw file-open error.
	if !strings.Contains(err.Error(), "angee init") {
		t.Fatalf("error = %q, want it to suggest `angee init`", err)
	}
	if strings.Contains(err.Error(), "no such file or directory") {
		t.Fatalf("error = %q, want no raw open error", err)
	}
	// Callers branch on the missing-manifest case (WorkspaceCreatePreflight
	// treats it as "no host stack defaults"), so the friendlier message must
	// not cost the error its os.ErrNotExist identity.
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error = %q, want errors.Is(err, os.ErrNotExist)", err)
	}
}

type stubStatusBackend struct {
	statuses []runtime.ServiceStatus
	err      error
}

func (b stubStatusBackend) Build(context.Context, runtime.Target) error { return nil }
func (b stubStatusBackend) Up(context.Context, runtime.Target) error    { return nil }
func (b stubStatusBackend) UpForeground(context.Context, runtime.Target, io.Writer, io.Writer) error {
	return nil
}
func (b stubStatusBackend) Down(context.Context, runtime.Target) error    { return nil }
func (b stubStatusBackend) Start(context.Context, runtime.Target) error   { return nil }
func (b stubStatusBackend) Stop(context.Context, runtime.Target) error    { return nil }
func (b stubStatusBackend) Restart(context.Context, runtime.Target) error { return nil }
func (b stubStatusBackend) Logs(context.Context, runtime.LogsRequest) (<-chan string, error) {
	ch := make(chan string)
	close(ch)
	return ch, nil
}
func (b stubStatusBackend) StreamLogs(context.Context, runtime.LogsRequest) (<-chan string, error) {
	ch := make(chan string)
	close(ch)
	return ch, nil
}
func (b stubStatusBackend) Status(context.Context, runtime.StatusRequest) ([]runtime.ServiceStatus, error) {
	return b.statuses, b.err
}

func TestStackPrepareWritesSecretSafeGeneratedFiles(t *testing.T) {
	root := t.TempDir()
	stack := &manifest.Stack{
		Version: manifest.VersionCurrent,
		Kind:    manifest.KindStack,
		Name:    "notes",
		SecretsBackend: manifest.SecretsBackend{
			Type: "env-file",
			Path: ".env",
		},
		Secrets: map[string]manifest.Secret{
			"postgres-password": {Required: true, Import: "env:POSTGRES_PASSWORD"},
		},
		Ports: map[string]manifest.Port{
			"postgres": {Value: 5432},
		},
		Services: map[string]manifest.Service{
			"postgres": {
				Runtime: manifest.RuntimeContainer,
				Image:   "postgres:16",
				Env: map[string]string{
					"POSTGRES_PASSWORD": "${secret.postgres-password}",
				},
				Ports: []string{"127.0.0.1:${ports.postgres}:5432"},
			},
		},
	}
	if err := manifest.SaveFile(manifest.Path(root), stack); err != nil {
		t.Fatalf("SaveFile() error = %v", err)
	}
	t.Setenv("POSTGRES_PASSWORD", "super-secret")

	platform, err := New(root)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	compiled, err := platform.StackPrepare(context.Background())
	if err != nil {
		t.Fatalf("StackPrepare() error = %v", err)
	}
	text, err := compiled.Text()
	if err != nil {
		t.Fatalf("Text() error = %v", err)
	}
	if strings.Contains(text, "super-secret") {
		t.Fatal("compiled runtime files contain resolved secret")
	}
	if !strings.Contains(text, "${ANGEE_SECRET_POSTGRES_PASSWORD}") {
		t.Fatalf("compiled text missing secret env placeholder:\n%s", text)
	}
	envData, err := os.ReadFile(filepath.Join(root, ".env"))
	if err != nil {
		t.Fatalf("ReadFile(.env) error = %v", err)
	}
	if !strings.Contains(string(envData), "ANGEE_SECRET_POSTGRES_PASSWORD") || !strings.Contains(string(envData), "super-secret") {
		t.Fatalf("env file does not contain runtime secret env var: %s", envData)
	}
}

func TestStackPrepareNarratesPhasesInOrder(t *testing.T) {
	root := t.TempDir()
	stack := &manifest.Stack{
		Version: manifest.VersionCurrent,
		Kind:    manifest.KindStack,
		Name:    "narration-test",
	}
	if err := manifest.SaveFile(manifest.Path(root), stack); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	platform, err := NewWithBackends(root, stubStatusBackend{}, stubStatusBackend{})
	if err != nil {
		t.Fatalf("NewWithBackends: %v", err)
	}
	var logs bytes.Buffer
	ctx := logctx.With(t.Context(), slog.New(logctx.NewCLIHandler(&logs, slog.LevelDebug)))
	if _, err := platform.StackPrepare(ctx); err != nil {
		t.Fatalf("StackPrepare: %v", err)
	}

	output := logs.String()
	position := 0
	for _, phase := range []string{
		"loading stack",
		"materializing sources",
		"materializing declared workspaces",
		"compiling stack",
		"writing runtime files",
	} {
		start := "angee: " + phase + "\n"
		index := strings.Index(output[position:], start)
		if index < 0 {
			t.Fatalf("missing phase %q after byte %d in logs:\n%s", phase, position, output)
		}
		position += index + len(start)
		finished := "angee: finished " + phase + " duration="
		index = strings.Index(output[position:], finished)
		if index < 0 {
			t.Fatalf("missing duration-bearing completion for %q in logs:\n%s", phase, output)
		}
		position += index + len(finished)
	}
}

func TestEnvFileAtOpenBaoRuntimePathIsNeverScheduledForDeletion(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "run", "secrets.env")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(run): %v", err)
	}
	if err := os.WriteFile(path, []byte("KEEP=value\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(env): %v", err)
	}
	platform, err := New(root)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	stack := &manifest.Stack{SecretsBackend: manifest.SecretsBackend{Type: "env-file", Path: "run/secrets.env"}}
	if err := platform.writeRuntimeEnv(stack, nil); err != nil {
		t.Fatalf("writeRuntimeEnv: %v", err)
	}
	_, deletions, _, err := platform.runtimeArtifactDocuments(root, stack, &CompiledStack{}, nil)
	if err != nil {
		t.Fatalf("runtimeArtifactDocuments: %v", err)
	}
	if deletions["run/secrets.env"] {
		t.Fatal("active env-file backend path was scheduled for deletion")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "KEEP=value\n" {
		t.Fatalf("env-file contents = %q, %v", data, err)
	}
	alias := filepath.Join(root, ".env")
	if err := os.Symlink(filepath.Join("run", "secrets.env"), alias); err != nil {
		t.Fatalf("Symlink(env alias): %v", err)
	}
	stack.SecretsBackend.Path = ".env"
	if err := platform.writeRuntimeEnv(stack, nil); err != nil {
		t.Fatalf("writeRuntimeEnv(alias): %v", err)
	}
	_, deletions, _, err = platform.runtimeArtifactDocuments(root, stack, &CompiledStack{}, nil)
	if err != nil {
		t.Fatalf("runtimeArtifactDocuments(alias): %v", err)
	}
	if deletions["run/secrets.env"] {
		t.Fatal("symlinked active env-file backend target was scheduled for deletion")
	}
	if data, err := os.ReadFile(alias); err != nil || string(data) != "KEEP=value\n" {
		t.Fatalf("env-file alias contents = %q, %v", data, err)
	}
}

func TestRuntimeEnvDeletionRollsBackWhenEnvFileBecomesAlias(t *testing.T) {
	root := t.TempDir()
	candidate := filepath.Join(root, "run", "secrets.env")
	configured := filepath.Join(root, ".env")
	if err := os.MkdirAll(filepath.Dir(candidate), 0o755); err != nil {
		t.Fatalf("MkdirAll(run): %v", err)
	}
	if err := os.WriteFile(candidate, []byte("STALE=secret\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(candidate): %v", err)
	}
	if err := os.WriteFile(configured, []byte("ACTIVE=value\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(configured): %v", err)
	}
	platform, err := New(root)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	stack := &manifest.Stack{SecretsBackend: manifest.SecretsBackend{Type: "env-file", Path: ".env"}}
	_, deletions, modes, err := platform.runtimeArtifactDocuments(root, stack, &CompiledStack{}, nil)
	if err != nil {
		t.Fatalf("runtimeArtifactDocuments: %v", err)
	}
	if !deletions["run/secrets.env"] {
		t.Fatal("obsolete OpenBao runtime env was not scheduled for deletion")
	}
	opener := targetPathOpener(root, root, nil)
	expectations, err := captureRenderedDocumentExpectations(context.Background(), opener, map[string][]byte{"run/secrets.env": nil})
	if err != nil {
		t.Fatalf("captureRenderedDocumentExpectations: %v", err)
	}
	verifyEnv, closeEnv, err := platform.retainActiveEnvFile(stack, openAbsoluteGuardedPath)
	if err != nil {
		t.Fatalf("retainActiveEnvFile: %v", err)
	}
	defer closeEnv()
	if err := os.Remove(configured); err != nil {
		t.Fatalf("Remove(configured): %v", err)
	}
	if err := os.Symlink(filepath.Join("run", "secrets.env"), configured); err != nil {
		t.Fatalf("Symlink(alias): %v", err)
	}
	rollback, closeRuntime, _, err := applyRenderedDocuments(context.Background(), opener, root, nil, deletions, modes, expectations, false)
	if err != nil {
		t.Fatalf("applyRenderedDocuments: %v", err)
	}
	defer closeRuntime()
	if err := verifyEnv(); err == nil {
		t.Fatal("retained env-file identity accepted a new alias")
	}
	if err := rollback(); err != nil {
		t.Fatalf("rollback runtime deletion: %v", err)
	}
	data, err := os.ReadFile(candidate)
	if err != nil || string(data) != "STALE=secret\n" {
		t.Fatalf("restored candidate = %q, %v", data, err)
	}
}

func TestStackStatusMergesRuntimeStateAndHealth(t *testing.T) {
	root := t.TempDir()
	stack := &manifest.Stack{
		Version: manifest.VersionCurrent,
		Kind:    manifest.KindStack,
		Name:    "demo",
		Services: map[string]manifest.Service{
			"web":     {Runtime: manifest.RuntimeContainer, Image: "nginx"},
			"db":      {Runtime: manifest.RuntimeContainer, Image: "postgres:16"},
			"unknown": {Runtime: manifest.RuntimeContainer, Image: "alpine"},
		},
	}
	if err := manifest.SaveFile(manifest.Path(root), stack); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "docker-compose.yaml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(docker-compose.yaml): %v", err)
	}
	stub := stubStatusBackend{statuses: []runtime.ServiceStatus{
		{Name: "web", Runtime: "container", State: "running", Health: "healthy"},
		{Name: "db", Runtime: "container", State: "running", Health: "unhealthy"},
	}}
	platform, err := NewWithBackends(root, stub, stubStatusBackend{})
	if err != nil {
		t.Fatalf("NewWithBackends: %v", err)
	}
	resp, err := platform.StackStatus(context.Background())
	if err != nil {
		t.Fatalf("StackStatus: %v", err)
	}
	if got := resp.Services["web"]; got.Status != "running" || got.Health != "healthy" {
		t.Fatalf("web = %+v, want running/healthy", got)
	}
	if got := resp.Services["db"]; got.Status != "running" || got.Health != "unhealthy" {
		t.Fatalf("db = %+v, want running/unhealthy", got)
	}
	if got := resp.Services["unknown"]; got.Status != "declared" || got.Health != "" {
		t.Fatalf("unknown = %+v, want declared/empty health", got)
	}
}

func TestCompileContainerReadinessProbes(t *testing.T) {
	tests := map[string]struct {
		probe    *manifest.ReadyProbe
		wantTest []string
	}{
		"http": {
			probe: &manifest.ReadyProbe{HTTP: &manifest.ReadyHTTP{Port: 8080, Path: "/healthz?token=$TOKEN"}},
			wantTest: []string{
				"CMD-SHELL",
				"wget -qO- 'http://127.0.0.1:8080/healthz?token=$$TOKEN' >/dev/null 2>&1 || curl -fsS 'http://127.0.0.1:8080/healthz?token=$$TOKEN' >/dev/null",
			},
		},
		"tcp": {
			probe:    &manifest.ReadyProbe{TCP: &manifest.ReadyTCP{Port: 5432}},
			wantTest: []string{"CMD-SHELL", "nc -z 127.0.0.1 5432"},
		},
		"cmd": {
			probe:    &manifest.ReadyProbe{Cmd: []string{"sh", "-c", `test "$READY" = yes`}},
			wantTest: []string{"CMD", "sh", "-c", `test "$$READY" = yes`},
		},
		"file": {
			probe:    &manifest.ReadyProbe{File: "state/$ENV/ready file"},
			wantTest: []string{"CMD-SHELL", "test -s 'state/$$ENV/ready file'"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			tc.probe.Interval = "1500ms"
			tc.probe.Timeout = "750ms"
			tc.probe.Retries = readyRetries(4)
			tc.probe.StartPeriod = "2500ms"
			stack := compileReadinessStack(manifest.RuntimeContainer, tc.probe)
			compiled, err := Compile(stack, t.TempDir(), nil)
			if err != nil {
				t.Fatalf("Compile() error = %v", err)
			}
			healthcheck := compiled.Compose.Services["ready"].Healthcheck
			want := &compose.Healthcheck{
				Test:        tc.wantTest,
				Interval:    "1500ms",
				Timeout:     "750ms",
				Retries:     4,
				StartPeriod: "2500ms",
			}
			if !reflect.DeepEqual(healthcheck, want) {
				t.Fatalf("Healthcheck = %#v, want %#v", healthcheck, want)
			}
			if got := compiled.Compose.Services["dependent"].DependsOn["ready"].Condition; got != "service_healthy" {
				t.Fatalf("dependency condition = %q, want service_healthy", got)
			}
			rendered, err := compose.Marshal(compiled.Compose)
			if err != nil {
				t.Fatalf("compose.Marshal() error = %v", err)
			}
			wantFragment := composeHealthcheckFragment(tc.wantTest)
			if !bytes.Contains(rendered, []byte(wantFragment)) {
				t.Fatalf("rendered Compose missing exact healthcheck fragment\ngot:\n%s\nwant fragment:\n%s", rendered, wantFragment)
			}
			if !bytes.Contains(rendered, []byte("condition: service_healthy")) {
				t.Fatalf("rendered Compose missing healthy dependency:\n%s", rendered)
			}
		})
	}
}

func TestCompileStopParentOnly(t *testing.T) {
	root := t.TempDir()
	const input = `version: 1
kind: stack
name: graceful
services:
  worker:
    runtime: local
    command: [worker, two words, "it's", ""]
    stop_grace_period: 60s
    stop_parent_only: true
  other: {runtime: local, command: [other]}
  web: {runtime: container, image: web, command: [web], stop_parent_only: true}
jobs:
  build: {runtime: local, command: [build]}
`
	render := func(contents string) *CompiledStack {
		t.Helper()
		if err := os.WriteFile(manifest.Path(root), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		stack, err := manifest.LoadFile(manifest.Path(root))
		if err != nil {
			t.Fatal(err)
		}
		compiled, err := Compile(stack, root, nil)
		if err != nil {
			t.Fatal(err)
		}
		return compiled
	}
	compiled := render(input)
	processes := compiled.ProcessCompose.Processes
	if got := processes["worker"].Command; got != `exec worker 'two words' 'it'\''s' ''` {
		t.Fatalf("worker command = %q", got)
	}
	data, err := proccompose.Marshal(compiled.ProcessCompose)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("timeout_seconds: 60")) || bytes.Count(data, []byte("parent_only: true")) != 1 ||
		processes["other"].Command != "other" || processes["build"].Command != "build" {
		t.Fatalf("only the worker should exec and signal its parent only:\n%s", data)
	}
	with, err := compose.Marshal(compiled.Compose)
	if err != nil {
		t.Fatal(err)
	}
	without, err := compose.Marshal(render(strings.ReplaceAll(input, "stop_parent_only: true", "stop_parent_only: false")).Compose)
	if err != nil || !bytes.Equal(with, without) {
		t.Fatalf("parent-only changed Compose output: %s vs %s, %v", with, without, err)
	}
}

func TestCompileServiceStopGracePeriod(t *testing.T) {
	for _, runtimeType := range []manifest.Runtime{manifest.RuntimeContainer, manifest.RuntimeLocal} {
		t.Run(string(runtimeType), func(t *testing.T) {
			stack := compileReadinessStack(runtimeType, nil)
			service := stack.Services["ready"]
			service.StopGracePeriod = "1500ms"
			stack.Services["ready"] = service
			compiled, err := Compile(stack, t.TempDir(), nil)
			if err != nil {
				t.Fatalf("Compile() error = %v", err)
			}
			if runtimeType == manifest.RuntimeContainer {
				if got := compiled.Compose.Services["ready"].StopGracePeriod; got != "1500ms" {
					t.Fatalf("stop_grace_period = %q, want 1500ms", got)
				}
				return
			}
			shutdown := compiled.ProcessCompose.Processes["ready"].Shutdown
			if shutdown == nil || shutdown.TimeoutSeconds != 2 || shutdown.Signal != 15 {
				t.Fatalf("shutdown = %#v, want timeout_seconds 2 and SIGTERM", shutdown)
			}
		})
	}
}

func TestCompileLocalReadinessProbes(t *testing.T) {
	tests := map[string]struct {
		probe *manifest.ReadyProbe
		want  *proccompose.Probe
	}{
		"http": {
			probe: &manifest.ReadyProbe{HTTP: &manifest.ReadyHTTP{Port: 8080, Path: "/healthz"}},
			want: &proccompose.Probe{
				HTTPGet: &proccompose.HTTPGet{Host: "127.0.0.1", Port: "8080", Path: "/healthz", Scheme: "http"},
			},
		},
		"tcp": {
			probe: &manifest.ReadyProbe{TCP: &manifest.ReadyTCP{Port: 5432}},
			want:  &proccompose.Probe{Exec: &proccompose.ExecProbe{Command: "nc -z 127.0.0.1 5432"}},
		},
		"cmd": {
			probe: &manifest.ReadyProbe{Cmd: []string{"tool", "two words", "it's", "$HOME", ""}},
			want:  &proccompose.Probe{Exec: &proccompose.ExecProbe{Command: `tool 'two words' 'it'\''s' '$$HOME' ''`}},
		},
		"file": {
			probe: &manifest.ReadyProbe{File: "state/$ENV/ready file"},
			want:  &proccompose.Probe{Exec: &proccompose.ExecProbe{Command: "test -s 'state/$$ENV/ready file'"}},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			tc.probe.Interval = "1500ms"
			tc.probe.Timeout = "750ms"
			tc.probe.Retries = readyRetries(4)
			tc.probe.StartPeriod = "2500ms"
			tc.want.InitialDelaySeconds = 3
			tc.want.PeriodSeconds = 2
			tc.want.TimeoutSeconds = 1
			tc.want.FailureThreshold = 4
			stack := compileReadinessStack(manifest.RuntimeLocal, tc.probe)
			compiled, err := Compile(stack, t.TempDir(), nil)
			if err != nil {
				t.Fatalf("Compile() error = %v", err)
			}
			probe := compiled.ProcessCompose.Processes["ready"].ReadinessProbe
			if !reflect.DeepEqual(probe, tc.want) {
				t.Fatalf("ReadinessProbe = %#v, want %#v", probe, tc.want)
			}
			if got := compiled.ProcessCompose.Processes["dependent"].DependsOn["ready"].Condition; got != "process_healthy" {
				t.Fatalf("dependency condition = %q, want process_healthy", got)
			}
			rendered, err := proccompose.Marshal(compiled.ProcessCompose)
			if err != nil {
				t.Fatalf("proccompose.Marshal() error = %v", err)
			}
			wantFragment := processReadinessFragment(tc.want)
			if !bytes.Contains(rendered, []byte(wantFragment)) {
				t.Fatalf("rendered process-compose missing exact readiness fragment\ngot:\n%s\nwant fragment:\n%s", rendered, wantFragment)
			}
			if !bytes.Contains(rendered, []byte("condition: process_healthy")) {
				t.Fatalf("rendered process-compose missing healthy dependency:\n%s", rendered)
			}
		})
	}
}

func TestCompileLocalReadinessProbeRunsInServiceWorkdir(t *testing.T) {
	stack := compileReadinessStack(manifest.RuntimeLocal, &manifest.ReadyProbe{File: "dist/index.html"})
	ready := stack.Services["ready"]
	ready.Workdir = "app"
	stack.Services["ready"] = ready
	root := t.TempDir()
	compiled, err := Compile(stack, root, nil)
	if err != nil {
		t.Fatalf("Compile() error = %v", err)
	}
	probe := compiled.ProcessCompose.Processes["ready"].ReadinessProbe
	if probe == nil || probe.Exec == nil {
		t.Fatalf("ReadinessProbe = %#v, want an exec probe", probe)
	}
	if want := filepath.Join(root, "app"); probe.Exec.WorkingDir != want {
		t.Fatalf("exec probe working_dir = %q, want the service workdir %q", probe.Exec.WorkingDir, want)
	}
	if got := compiled.ProcessCompose.Processes["ready"].WorkingDir; got != probe.Exec.WorkingDir {
		t.Fatalf("probe working_dir %q differs from process working_dir %q", probe.Exec.WorkingDir, got)
	}
}

func TestReadinessDependencyConditions(t *testing.T) {
	stack := &manifest.Stack{
		Services: map[string]manifest.Service{
			"ready":   {Ready: &manifest.ReadyProbe{TCP: &manifest.ReadyTCP{Port: 8080}}},
			"started": {},
		},
		Jobs: map[string]manifest.Job{"migrate": {}},
	}
	composeDeps := composeDependsOn([]string{"ready", "started", "migrate", "external"}, stack)
	processDeps := processDependsOn([]string{"ready", "started", "migrate", "external"}, stack)
	composeWant := map[string]string{
		"ready": "service_healthy", "started": "service_started",
		"migrate": "service_completed_successfully", "external": "service_started",
	}
	processWant := map[string]string{
		"ready": "process_healthy", "started": "process_started",
		"migrate": "process_completed_successfully", "external": "process_started",
	}
	for name, want := range composeWant {
		if got := composeDeps[name].Condition; got != want {
			t.Errorf("compose dependency %q = %q, want %q", name, got, want)
		}
	}
	for name, want := range processWant {
		if got := processDeps[name].Condition; got != want {
			t.Errorf("process dependency %q = %q, want %q", name, got, want)
		}
	}
}

func TestCompileKeepsManagedJobsInNativeStartupGraphs(t *testing.T) {
	stack := &manifest.Stack{
		Name: "managed-jobs",
		Jobs: map[string]manifest.Job{
			"container-setup": {Runtime: manifest.RuntimeContainer, Image: "busybox", Command: []string{"true"}},
			"local-setup":     {Runtime: manifest.RuntimeLocal, Command: []string{"true"}},
		},
		Services: map[string]manifest.Service{
			"container-app": {Runtime: manifest.RuntimeContainer, Image: "busybox", DependsOn: []string{"container-setup"}},
			"local-app":     {Runtime: manifest.RuntimeLocal, Command: []string{"true"}, DependsOn: []string{"local-setup"}},
		},
	}
	stack.Defaults()
	if err := stack.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	compiled, err := Compile(stack, t.TempDir(), nil)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if _, ok := compiled.Compose.Services["container-setup"]; !ok {
		t.Fatal("container job missing from Compose startup graph")
	}
	if got := compiled.Compose.Services["container-app"].DependsOn["container-setup"].Condition; got != "service_completed_successfully" {
		t.Fatalf("container startup dependency = %q, want service_completed_successfully", got)
	}
	if _, ok := compiled.ProcessCompose.Processes["local-setup"]; !ok {
		t.Fatal("local job missing from process-compose startup graph")
	}
	if got := compiled.ProcessCompose.Processes["local-app"].DependsOn["local-setup"].Condition; got != "process_completed_successfully" {
		t.Fatalf("local startup dependency = %q, want process_completed_successfully", got)
	}
}

func TestCompileTransientJobInputsResolveSecretsWithoutExpandingDollarValues(t *testing.T) {
	stack := &manifest.Stack{
		Name: "job-inputs",
		Secrets: map[string]manifest.Secret{
			"token": {},
		},
		Jobs: map[string]manifest.Job{
			"root":  {Runtime: manifest.RuntimeLocal, Command: []string{"echo", "${inputs.value}"}, Env: map[string]string{"TOKEN": "${secret.token}"}},
			"child": {Runtime: manifest.RuntimeLocal, Command: []string{"echo", "fixed"}, DependsOn: []string{"root"}},
			"other": {Runtime: manifest.RuntimeLocal, Command: []string{"echo", "${inputs.value}"}},
		},
	}
	stack.Defaults()
	if err := stack.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	operation, err := jobOperationStack(stack, "root", true)
	if err != nil {
		t.Fatalf("jobOperationStack: %v", err)
	}
	if _, ok := operation.Jobs["other"]; ok {
		t.Fatal("independent input-bearing job included in selected operation")
	}
	if _, ok := operation.Jobs["child"]; !ok {
		t.Fatal("selected root's chained dependent missing from operation")
	}
	inputs := map[string]map[string]string{"root": {"value": "$HOME-literal"}}
	emitted, err := compile(operation, t.TempDir(), map[string]string{"token": "resolved-secret"}, inputs, false)
	if err != nil {
		t.Fatalf("compile emitted: %v", err)
	}
	if got := strings.Join(emitted.ProcessCompose.Processes["root"].Environment, "\n"); !strings.Contains(got, "${ANGEE_SECRET_TOKEN}") || strings.Contains(got, "resolved-secret") {
		t.Fatalf("emitted root environment = %q, want secret placeholder only", got)
	}
	transient, err := compile(operation, t.TempDir(), map[string]string{"token": "resolved-secret"}, inputs, true)
	if err != nil {
		t.Fatalf("compile transient: %v", err)
	}
	if got := strings.Join(transient.ProcessCompose.Processes["root"].Environment, "\n"); !strings.Contains(got, "resolved-secret") || strings.Contains(got, "${ANGEE_SECRET_TOKEN}") {
		t.Fatalf("transient root environment = %q, want resolved secret only", got)
	}
	if got := transient.ProcessCompose.Processes["root"].Command; !strings.Contains(got, "$HOME-literal") {
		t.Fatalf("root command = %q, want literal dollar-bearing input", got)
	}
	if got := transient.ProcessCompose.Processes["child"].Command; strings.Contains(got, "$HOME-literal") || !strings.Contains(got, "fixed") {
		t.Fatalf("child command = %q, want its declared command without root input", got)
	}
}

func TestCompileWithoutReadinessIsByteStable(t *testing.T) {
	const root = "/stack"
	stack := &manifest.Stack{
		Name: "demo",
		Services: map[string]manifest.Service{
			"docker": {Runtime: manifest.RuntimeContainer, Image: "nginx:alpine"},
			"local": {
				Runtime: manifest.RuntimeLocal, Command: []string{"go", "run", "./cmd/server"},
				Workdir: "app", After: []string{"docker"},
			},
		},
	}
	stack.Defaults()
	if err := stack.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	compiled, err := Compile(stack, root, nil)
	if err != nil {
		t.Fatalf("Compile() error = %v", err)
	}
	composeYAML, err := compose.Marshal(compiled.Compose)
	if err != nil {
		t.Fatalf("compose.Marshal() error = %v", err)
	}
	wantCompose := fmt.Sprintf(`name: %s
services:
    docker:
        image: nginx:alpine
        extra_hosts:
            - host.docker.internal:host-gateway
        stop_grace_period: 10s
        restart: on-failure
`, composeProjectName("demo", root))
	if !bytes.Equal(composeYAML, []byte(wantCompose)) {
		t.Fatalf("Compose output changed without ready\ngot:\n%s\nwant:\n%s", composeYAML, wantCompose)
	}
	processYAML, err := proccompose.Marshal(compiled.ProcessCompose)
	if err != nil {
		t.Fatalf("proccompose.Marshal() error = %v", err)
	}
	wantProcess := `version: "0.5"
processes:
    local:
        command: go run ./cmd/server
        working_dir: /stack/app
        depends_on:
            docker:
                condition: process_started
        shutdown:
            timeout_seconds: 10
            signal: 15
        log_location: /stack/run/logs/local.log
        log_configuration:
            flush_each_line: true
            disable_json: true
            no_color: true
            no_metadata: true
            add_timestamp: true
            timestamp_format: 2006-01-02T15:04:05.000Z07:00
            rotation:
                max_size_mb: 10
                max_backups: 3
        availability:
            restart: on_failure
`
	if !bytes.Equal(processYAML, []byte(wantProcess)) {
		t.Fatalf("process-compose output changed without ready\ngot:\n%s\nwant:\n%s", processYAML, wantProcess)
	}
}

// Every local service and job keeps its output in run/logs/<name>.log, past the
// supervisor's 1000-line buffer: plain text lines with a dated timestamp and the
// level, flushed per line and rotated by process-compose (#113). A name with a
// path separator gets no file, even one that would resolve back into run/logs.
func TestCompileKeepsLocalOutputInRunLogs(t *testing.T) {
	root := t.TempDir()
	stack := &manifest.Stack{
		Version:  manifest.VersionCurrent,
		Kind:     manifest.KindStack,
		Name:     "demo",
		Services: map[string]manifest.Service{"web": {Runtime: manifest.RuntimeLocal, Command: []string{"serve"}}},
		Jobs:     map[string]manifest.Job{"deps": {Runtime: manifest.RuntimeLocal, Command: []string{"install"}}},
	}
	stack.Defaults()
	compiled, err := Compile(stack, root, nil)
	if err != nil {
		t.Fatalf("Compile() error = %v", err)
	}
	wantConfig := &proccompose.LogConfig{
		FlushEachLine:   true,
		DisableJSON:     true,
		NoColor:         true,
		NoMetadata:      true,
		AddTimestamp:    true,
		TimestampFormat: "2006-01-02T15:04:05.000Z07:00",
		Rotation:        &proccompose.LogRotation{MaxSizeMB: 10, MaxBackups: 3},
	}
	for _, name := range []string{"web", "deps"} {
		process := compiled.ProcessCompose.Processes[name]
		if want := filepath.Join(root, "run", "logs", name+".log"); process.LogLocation != want {
			t.Errorf("%s log_location = %q, want %q", name, process.LogLocation, want)
		}
		if !reflect.DeepEqual(process.LogConfig, wantConfig) {
			t.Errorf("%s log_configuration = %+v, want %+v", name, process.LogConfig, wantConfig)
		}
	}
	for _, name := range []string{"../escape", "nested/name", "x/../web"} {
		if path, config := processLogFile(root, name); path != "" || config != nil {
			t.Errorf("processLogFile(%q) = %q, %+v; want no file", name, path, config)
		}
	}
}

func TestCompileRestartPolicies(t *testing.T) {
	stack := &manifest.Stack{
		Name: "demo",
		Services: map[string]manifest.Service{
			"web":        {Runtime: manifest.RuntimeContainer, Image: "nginx:alpine"},
			"web-no":     {Runtime: manifest.RuntimeContainer, Image: "nginx:alpine", Restart: manifest.RestartNo},
			"web-always": {Runtime: manifest.RuntimeContainer, Image: "nginx:alpine", Restart: manifest.RestartAlways},
			"worker":     {Runtime: manifest.RuntimeLocal, Command: []string{"worker"}},
			"worker-no":  {Runtime: manifest.RuntimeLocal, Command: []string{"worker"}, Restart: manifest.RestartNo},
			"worker-all": {Runtime: manifest.RuntimeLocal, Command: []string{"worker"}, Restart: manifest.RestartAlways},
		},
		Jobs: map[string]manifest.Job{
			"migrate": {Runtime: manifest.RuntimeContainer, Image: "example/app:latest", Command: []string{"migrate"}},
			"seed":    {Runtime: manifest.RuntimeLocal, Command: []string{"seed"}},
		},
	}
	stack.Defaults()
	if err := stack.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	compiled, err := Compile(stack, "/stack", nil)
	if err != nil {
		t.Fatalf("Compile() error = %v", err)
	}
	for name, want := range map[string]string{"web": "on-failure", "web-no": "no", "web-always": "unless-stopped", "migrate": ""} {
		if got := compiled.Compose.Services[name].Restart; got != want {
			t.Errorf("compose %s restart = %q, want %q", name, got, want)
		}
	}
	for name, want := range map[string]*proccompose.Availability{
		"worker":     {Restart: "on_failure"},
		"worker-no":  {Restart: "no"},
		"worker-all": {Restart: "always"},
		"seed":       nil,
	} {
		if got := compiled.ProcessCompose.Processes[name].Availability; !reflect.DeepEqual(got, want) {
			t.Errorf("process %s availability = %+v, want %+v", name, got, want)
		}
	}
	// `no` is quoted in both files: an unquoted no is false to a YAML 1.1 reader.
	composeYAML, err := compose.Marshal(compiled.Compose)
	if err != nil {
		t.Fatalf("compose.Marshal() error = %v", err)
	}
	if !bytes.Contains(composeYAML, []byte(`restart: "no"`)) {
		t.Errorf("compose YAML does not quote restart no:\n%s", composeYAML)
	}
	processYAML, err := proccompose.Marshal(compiled.ProcessCompose)
	if err != nil {
		t.Fatalf("proccompose.Marshal() error = %v", err)
	}
	if !bytes.Contains(processYAML, []byte(`restart: "no"`)) {
		t.Errorf("process-compose YAML does not quote restart no:\n%s", processYAML)
	}
}

func TestShellQuote(t *testing.T) {
	tests := map[string]string{
		"":           "''",
		"plain/path": "plain/path",
		"two words":  "'two words'",
		"it's":       `'it'\''s'`,
		"$HOME":      "'$HOME'",
	}
	for input, want := range tests {
		if got := shellQuote(input); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", input, got, want)
		}
	}
}

func composeHealthcheckFragment(healthcheckTest []string) string {
	var fragment strings.Builder
	fragment.WriteString("        healthcheck:\n            test:\n")
	for _, item := range healthcheckTest {
		_, _ = fmt.Fprintf(&fragment, "                - %s\n", item)
	}
	fragment.WriteString("            interval: 1500ms\n            timeout: 750ms\n            retries: 4\n            start_period: 2500ms\n")
	return fragment.String()
}

func processReadinessFragment(probe *proccompose.Probe) string {
	var fragment strings.Builder
	fragment.WriteString("        readiness_probe:\n")
	if probe.HTTPGet != nil {
		fragment.WriteString("            http_get:\n")
		_, _ = fmt.Fprintf(&fragment, "                host: %s\n                port: %q\n                path: %s\n                scheme: %s\n", probe.HTTPGet.Host, probe.HTTPGet.Port, probe.HTTPGet.Path, probe.HTTPGet.Scheme)
	} else {
		fragment.WriteString("            exec:\n")
		_, _ = fmt.Fprintf(&fragment, "                command: %s\n", probe.Exec.Command)
	}
	_, _ = fmt.Fprintf(
		&fragment,
		"            initial_delay_seconds: %d\n            period_seconds: %d\n            timeout_seconds: %d\n            failure_threshold: %d\n",
		probe.InitialDelaySeconds,
		probe.PeriodSeconds,
		probe.TimeoutSeconds,
		probe.FailureThreshold,
	)
	return fragment.String()
}

func readyRetries(value int) *int {
	return &value
}

func compileReadinessStack(runtimeType manifest.Runtime, probe *manifest.ReadyProbe) *manifest.Stack {
	ready := manifest.Service{Runtime: runtimeType, Ready: probe}
	dependent := manifest.Service{Runtime: runtimeType, After: []string{"ready"}}
	if runtimeType == manifest.RuntimeContainer {
		ready.Image = "example/ready:latest"
		dependent.Image = "example/dependent:latest"
	} else {
		ready.Command = []string{"ready-server"}
		dependent.Command = []string{"dependent-server"}
	}
	stack := &manifest.Stack{
		Name: "ready",
		Services: map[string]manifest.Service{
			"ready":     ready,
			"dependent": dependent,
		},
	}
	stack.Defaults()
	return stack
}

func TestRuntimeServiceStatesTreatsConnectionRefusedAsStopped(t *testing.T) {
	root := t.TempDir()
	stack := &manifest.Stack{
		Version: manifest.VersionCurrent,
		Kind:    manifest.KindStack,
		Name:    "demo",
		Services: map[string]manifest.Service{
			"web": {Runtime: manifest.RuntimeLocal, Command: []string{"true"}},
		},
	}
	if err := manifest.SaveFile(manifest.Path(root), stack); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "process-compose.yaml"), []byte("version: 0.5\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(process-compose.yaml): %v", err)
	}
	platform, err := NewWithBackends(root, stubStatusBackend{}, stubStatusBackend{err: errors.New("dial tcp 127.0.0.1:10002: connect: connection refused")})
	if err != nil {
		t.Fatalf("NewWithBackends: %v", err)
	}
	var logs bytes.Buffer
	ctx := logctx.With(t.Context(), slog.New(logctx.NewCLIHandler(&logs, slog.LevelWarn)))
	resp, err := platform.StackStatus(ctx)
	if err != nil {
		t.Fatalf("StackStatus: %v", err)
	}
	if got := resp.Services["web"].Status; got != "declared" {
		t.Fatalf("web status = %q, want declared", got)
	}
	if logs.Len() != 0 {
		t.Fatalf("logs = %q, want silent stopped supervisor", logs.String())
	}
}

func TestRuntimeServiceStatesWarnsAndMarksFailuresUnknown(t *testing.T) {
	root := t.TempDir()
	stack := &manifest.Stack{
		Version: manifest.VersionCurrent,
		Kind:    manifest.KindStack,
		Name:    "demo",
		Services: map[string]manifest.Service{
			"api": {Runtime: manifest.RuntimeContainer, Image: "nginx"},
			"web": {Runtime: manifest.RuntimeLocal, Command: []string{"true"}},
		},
	}
	if err := manifest.SaveFile(manifest.Path(root), stack); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	for _, name := range []string{"docker-compose.yaml", "process-compose.yaml"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("generated\n"), 0o644); err != nil {
			t.Fatalf("WriteFile(%s): %v", name, err)
		}
	}
	platform, err := NewWithBackends(
		root,
		stubStatusBackend{err: errors.New("docker daemon unreachable")},
		stubStatusBackend{err: errors.New("invalid status JSON")},
	)
	if err != nil {
		t.Fatalf("NewWithBackends: %v", err)
	}
	var logs bytes.Buffer
	ctx := logctx.With(t.Context(), slog.New(logctx.NewCLIHandler(&logs, slog.LevelWarn)))
	resp, err := platform.StackStatus(ctx)
	if err != nil {
		t.Fatalf("StackStatus: %v", err)
	}
	if got := resp.Services["api"].Status; got != "unknown" {
		t.Fatalf("api status = %q, want unknown", got)
	}
	if got := resp.Services["web"].Status; got != "unknown" {
		t.Fatalf("web status = %q, want unknown", got)
	}
	want := "warning: could not query docker compose status: docker daemon unreachable\n" +
		"warning: could not query process-compose status: invalid status JSON\n"
	if logs.String() != want {
		t.Fatalf("logs = %q, want %q", logs.String(), want)
	}
}

func TestPlatformInteractiveOptionConfiguresGit(t *testing.T) {
	nonInteractive, err := New(t.TempDir())
	if err != nil {
		t.Fatalf("New(default): %v", err)
	}
	if !nonInteractive.gitClient().NonInteractive {
		t.Fatal("default platform git client is interactive")
	}
	interactive, err := New(t.TempDir(), WithInteractive(true))
	if err != nil {
		t.Fatalf("New(interactive): %v", err)
	}
	if interactive.gitClient().NonInteractive {
		t.Fatal("interactive platform git client is non-interactive")
	}
}

func TestCompileOptionalJobInputs(t *testing.T) {
	stack := &manifest.Stack{
		Version: manifest.VersionCurrent, Kind: manifest.KindStack, Name: "optional-inputs",
		Jobs: map[string]manifest.Job{"work": {
			Runtime: manifest.RuntimeLocal,
			Command: []string{"tool", "${inputs.action | default('run')}"},
			Env:     map[string]string{"VALUE": "${inputs.value | default('')}"},
		}},
	}
	ordinary, err := Compile(stack, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := ordinary.ProcessCompose.Processes["work"]; got.Command != "tool run" || !reflect.DeepEqual(got.Environment, []string{"VALUE="}) {
		t.Fatalf("ordinary command = %#v", got)
	}
	explicit, err := compile(stack, t.TempDir(), nil, map[string]map[string]string{"work": {"action": "false", "value": "chosen"}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := explicit.ProcessCompose.Processes["work"]; got.Command != "tool false" || !reflect.DeepEqual(got.Environment, []string{"VALUE=chosen"}) {
		t.Fatalf("explicit command = %#v", got)
	}
}
