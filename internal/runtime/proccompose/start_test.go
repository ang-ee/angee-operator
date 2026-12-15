package proccompose

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ang-ee/angee-operator/internal/runtime"
)

func TestStartPreflightsEveryProcess(t *testing.T) {
	for _, status := range []string{"missing", "Terminating", "UnknownState"} {
		t.Run(status, func(t *testing.T) {
			states := map[string]processListEntry{"web": {Status: "Disabled"}}
			if status != "missing" {
				states["api"] = processListEntry{Status: status}
			}
			project := newFakeProject("/stack", states)
			target := runtime.Target{Root: "/stack", ControlPort: project.serve(t), Configuration: []byte(namedConfiguration), Services: []string{"web", "api"}}
			err := (Backend{Runner: project}).Start(t.Context(), target)
			var absent *runtime.ProcessNotLoadedError
			switch status {
			case "missing":
				if !errors.As(err, &absent) || absent.Replacing || absent.Name != "api" || absent.ControlPort != target.ControlPort {
					t.Errorf("missing process error = %v", err)
				}
			case "Terminating":
				if err == nil || !strings.Contains(err.Error(), "is stopping") || !strings.Contains(err.Error(), "retry") {
					t.Errorf("stopping process error = %v", err)
				}
			default:
				if err == nil || !strings.Contains(err.Error(), status) {
					t.Errorf("unknown status error = %v", err)
				}
			}
			if len(project.writes()) != 0 || len(project.startedProcesses()) != 0 {
				t.Fatalf("mutations before preflight completed: %v %v", project.writes(), project.startedProcesses())
			}
		})
	}
}

func TestStartRechecksLaterServices(t *testing.T) {
	project := newFakeProject("/stack", map[string]processListEntry{
		"web": {Status: "Completed"}, "api": {Status: "Restarting"},
	})
	project.processes["web"].afterPost = func(processListEntry) processListEntry {
		project.processes["api"].state.Status = "Terminating"
		return project.launched("web")
	}
	target := runtime.Target{Root: "/stack", ControlPort: project.serve(t), Configuration: []byte(namedConfiguration), Services: []string{"web", "api"}}
	err := (Backend{Runner: project}).Start(t.Context(), target)
	if err == nil || !strings.Contains(err.Error(), "is stopping") || !slices.Equal(project.postedProcesses(), []string{"web"}) {
		t.Fatalf("posts during teardown: %v, error %v", project.postedProcesses(), err)
	}
}

func TestStartDisappearedAfterPreflight(t *testing.T) {
	project := newFakeProject("/stack", map[string]processListEntry{"web": {Status: "Completed"}})
	target := runtime.Target{Root: "/stack", ControlPort: project.serve(t), Configuration: []byte(namedConfiguration), Services: []string{"web"}}
	plan, err := (Backend{Runner: project}).PlanStart(t.Context(), target)
	if err != nil {
		t.Fatal(err)
	}
	project.mu.Lock()
	delete(project.processes, "web")
	project.mu.Unlock()
	err = plan.Run(t.Context(), target.Services)
	var missing *runtime.ProcessNotLoadedError
	if !errors.As(err, &missing) || !missing.Replacing || len(project.writes()) != 0 {
		t.Fatalf("expected retry after preflight, got %v, writes %v", err, project.writes())
	}
}

func TestUpdateDisappearedDuringInactivityCheck(t *testing.T) {
	project := newFakeProject("/stack", nil)
	target := runtime.Target{Root: "/stack", ControlPort: project.serve(t)}
	_, err := (Backend{}).processSafelyInactive(t.Context(), target, "web")
	var missing *runtime.ProcessNotLoadedError
	if !errors.As(err, &missing) || !missing.Replacing {
		t.Fatalf("expected retry during update, got %v", err)
	}
}

func TestApplyDisappearedAfterUpdate(t *testing.T) {
	project := newFakeProject("/stack", map[string]processListEntry{"web": {Status: "Completed"}})
	project.processes["web"].afterPost = func(processListEntry) processListEntry {
		delete(project.processes, "web")
		return processListEntry{}
	}
	target := runtime.Target{Root: "/stack", ControlPort: project.serve(t)}
	err := (Backend{Runner: project}).applyProcess(t.Context(), target, "web", map[string]any{"command": "new"})
	var missing *runtime.ProcessNotLoadedError
	if !errors.As(err, &missing) || !missing.Replacing || project.restartCount() != 0 {
		t.Fatalf("expected retry after update, got %v, restarts %d", err, project.restartCount())
	}
}

func TestStartRefusesTeardownDuringUpdate(t *testing.T) {
	for _, status := range []string{"missing", "Terminating"} {
		t.Run(status, func(t *testing.T) {
			project := newFakeProject("/stack", map[string]processListEntry{"web": {Status: "Completed"}})
			project.processes["web"].afterPost = func(processListEntry) processListEntry {
				if status == "missing" {
					delete(project.processes, "web")
				}
				return processListEntry{Status: status}
			}
			target := runtime.Target{Root: "/stack", ControlPort: project.serve(t), Configuration: []byte(namedConfiguration), Services: []string{"web"}}
			err := (Backend{Runner: project}).Start(t.Context(), target)
			var missing *runtime.ProcessNotLoadedError
			var stopping *runtime.ProcessStoppingError
			if status == "missing" && (!errors.As(err, &missing) || !missing.Replacing) || status == "Terminating" && !errors.As(err, &stopping) {
				t.Fatalf("after update %s: %v", status, err)
			}
		})
	}
}

func TestStartAppliesDefinitionByState(t *testing.T) {
	for _, tc := range []struct {
		status        string
		posts, starts int
	}{
		{"Disabled", 1, 1},
		{"Completed", 1, 0},
		{"Error", 1, 0},
		{"Skipped", 1, 0},
		{"Restarting", 1, 0},
		{"Pending", 0, 0},
		{"Launching", 0, 0},
		{"Launched", 0, 0},
		{"Running", 0, 0},
	} {
		t.Run(tc.status, func(t *testing.T) {
			project := newFakeProject("/stack", map[string]processListEntry{"web": {Status: tc.status}})
			target := runtime.Target{Root: "/stack", ControlPort: project.serve(t), Configuration: []byte(namedConfiguration), Services: []string{"web"}}
			if err := (Backend{Runner: project}).Start(t.Context(), target); err != nil {
				t.Fatal(err)
			}
			// The fake supervisor runs a changed terminal process itself.
			if len(project.postedProcesses()) != tc.posts || len(project.startedProcesses()) != tc.starts || project.restartCount() != 0 {
				t.Fatalf("posts %v, starts %v, restarts %d", project.postedProcesses(), project.startedProcesses(), project.restartCount())
			}
		})
	}
}

func TestStartRawStartOnceInOrder(t *testing.T) {
	project := newFakeProject("/stack", map[string]processListEntry{
		"worker": {Status: "Completed"}, "web": {Status: "Disabled"}, "db": {Status: "Disabled"},
	})
	// worker has an unchanged definition. web depends on db, but start
	// must never expand the selection.
	config := []byte(`processes:
  worker: {command: old}
  web: {command: serve, depends_on: {db: {condition: process_started}}}
  db: {command: database}
`)
	target := runtime.Target{Root: "/stack", ControlPort: project.serve(t), Configuration: config, Services: []string{"worker", "web"}}
	if err := (Backend{Runner: project}).Start(t.Context(), target); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(project.postedProcesses(), []string{"web"}) || !slices.Equal(project.startedProcesses(), target.Services) {
		t.Fatalf("posts %v, starts %v", project.postedProcesses(), project.startedProcesses())
	}
}
