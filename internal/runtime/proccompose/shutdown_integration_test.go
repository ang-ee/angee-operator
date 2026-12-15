//go:build !windows

package proccompose

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ang-ee/angee-operator/internal/runtime"
)

// Slow: use a real supervisor to check both the named update and the next stop.
func TestNativeStartReplacesStoppedDefinition(t *testing.T) {
	if testing.Short() {
		t.Skip("slow native supervisor integration")
	}
	requireProcessComposeIntegration(t)
	root := writeCompiledConfig(t, `version: "0.5"
processes:
  worker:
    command: sleep 30
    shutdown: {timeout_seconds: 2, signal: 15}
`)
	t.Setenv("PC_LOG_FILE", filepath.Join(root, "supervisor.log"))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	b := NewBackend()
	target := runtime.Target{Root: root, ControlPort: scratchControlPort(t), Services: []string{"worker"}}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = b.Down(cleanup, target)
	})
	if err := b.Up(ctx, target); err != nil {
		t.Fatal(err)
	}
	wait := func(running bool) {
		t.Helper()
		for {
			state, err := b.processState(ctx, target, "worker")
			if err == nil && state != nil && (running && state.IsRunning || !running && alreadyStopped(state)) {
				return
			}
			if ctx.Err() != nil {
				t.Fatalf("worker did not reach running=%t: %+v, %v", running, state, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	wait(true)
	if err := b.Stop(ctx, target); err != nil {
		t.Fatal(err)
	}
	wait(false)
	target.Configuration = []byte(`processes:
  worker:
    command: exec sleep 31
    environment: [MODE=current]
    shutdown: {timeout_seconds: 3, signal: 15, parent_only: true}
`)
	if err := b.Start(ctx, target); err != nil {
		t.Fatal(err)
	}
	wait(true)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(target.ControlPort)+"/process/info/worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	setProcessToken(req, target.Root, target.EnvFile)
	resp, err := controlPlaneClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var live struct {
		Command     string   `json:"command"`
		Environment []string `json:"environment"`
		Shutdown    struct {
			ParentOnly bool `json:"parentOnly"`
			Timeout    int  `json:"shutDownTimeout"`
		} `json:"shutDownParams"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&live); err != nil {
		t.Fatal(err)
	}
	if live.Command != "exec sleep 31" || len(live.Environment) != 1 || live.Environment[0] != "MODE=current" || !live.Shutdown.ParentOnly || live.Shutdown.Timeout != 3 {
		t.Fatalf("supervisor did not install current definition: %+v", live)
	}
	if err := b.Down(ctx, target); err != nil {
		t.Fatal(err)
	}
}

// Slow: the supervisor must wait out a real grace before killing the group.
func TestParentOnlyTERMAndGroupKill(t *testing.T) {
	if testing.Short() {
		t.Skip("slow native supervisor integration")
	}
	requireProcessComposeIntegration(t)
	doc, err := compiledFile(runtime.Target{Configuration: []byte(`version: "0.5"
processes:
  worker:
    command: exec sh worker.sh parent
    shutdown: {timeout_seconds: 2, signal: 15, parent_only: true}
`)})
	if err != nil {
		t.Fatal(err)
	}
	config, err := Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	root := writeCompiledConfig(t, string(config))
	t.Setenv("PC_LOG_FILE", filepath.Join(root, "supervisor.log"))
	// Both processes record TERM and keep working beyond the grace. Bound
	// their own lifetimes even if a supervisor fails to kill the group.
	const script = `trap 'echo term > "$1.term"' TERM
echo $$ > "$1.pid"
if [ "$1" = parent ]; then sh worker.sh child & fi
i=0
while [ "$i" -lt 300 ]; do sleep 0.05; i=$((i+1)); done
`
	if err := os.WriteFile(filepath.Join(root, "worker.sh"), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	b := NewBackend()
	target := runtime.Target{Root: root, ControlPort: scratchControlPort(t), Services: []string{"worker"}}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = b.Down(cleanup, target)
	})
	if err := b.Up(ctx, target); err != nil {
		t.Fatal(err)
	}
	pid := func(role string) int {
		t.Helper()
		for ctx.Err() == nil {
			data, _ := os.ReadFile(filepath.Join(root, role+".pid"))
			if n, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && n > 0 {
				return n
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("%s did not start", role)
		return 0
	}
	parent, child := pid("parent"), pid("child")
	state, err := b.processState(ctx, target, "worker")
	if err != nil || state == nil || state.PID != parent {
		t.Fatalf("supervisor tracks %+v, want exec'd pid %d: %v", state, parent, err)
	}
	start := time.Now()
	if err := b.Stop(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "parent.term")); err != nil {
		t.Errorf("parent missed TERM: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "child.term")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("child received TERM, stat error %v", err)
	}
	for _, p := range []int{parent, child} {
		for !errors.Is(syscall.Kill(p, 0), syscall.ESRCH) {
			if time.Since(start) > 5*time.Second {
				t.Fatalf("pid %d survived the grace", p)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if elapsed := time.Since(start); elapsed < 2*time.Second {
		t.Fatalf("process group died after %s, before the grace", elapsed)
	}
}
