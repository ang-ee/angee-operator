package gitdriver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ang-ee/angee-operator/internal/git"
	"github.com/ang-ee/angee-operator/internal/logctx"
	"github.com/ang-ee/angee-operator/internal/vcs"
)

var errPathSwapped = errors.New("path swapped")

// recordingDest installs a slot by copying the stage to its path. At each
// identity check, which must name that path, it records whether the cache
// already lists a worktree at the path, and it fails the check numbered fail
// (counting from 1).
type recordingDest struct {
	client     git.Client
	primary    string
	path       string
	fail       int
	registered []bool
	// staged is the stage ReplaceFrom installed from.
	staged string
}

func (d *recordingDest) Lstat() (fs.FileInfo, bool, error) {
	info, err := os.Lstat(d.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	return info, err == nil, err
}

func (d *recordingDest) IsEmptyDirectory() (bool, error) {
	entries, err := os.ReadDir(d.path)
	return err == nil && len(entries) == 0, err
}

func (d *recordingDest) MkdirAll(mode fs.FileMode) error { return os.MkdirAll(d.path, mode) }

func (d *recordingDest) ReplaceFrom(_ context.Context, stage string) error {
	d.staged = stage
	return os.CopyFS(d.path, os.DirFS(stage))
}

func (d *recordingDest) VerifyPathIdentity(path string) error {
	if path != d.path {
		return fmt.Errorf("VerifyPathIdentity(%s), want the installed path %s", path, d.path)
	}
	registered, err := d.client.WorktreeRegistered(context.Background(), d.primary, d.path)
	if err != nil {
		return err
	}
	d.registered = append(d.registered, registered)
	if len(d.registered) == d.fail {
		return errPathSwapped
	}
	return nil
}

func (d *recordingDest) RemoveAll() error { return os.RemoveAll(d.path) }

// A worktree slot is installed, its path checked, the cache's registration
// pointed at the path, and the path checked again. When the check after the
// repair fails, Add fails, removes the checkout and prunes the registration.
func TestAddWorktreeChecksThePathAfterTheRepair(t *testing.T) {
	ctx := context.Background()
	primary, _ := clone(t)
	client := git.New()
	slot := vcs.Slot{Mode: vcs.ModeWorktree, Primary: primary, Path: filepath.Join(t.TempDir(), "slot"), BaseRef: "main", BaseRemote: "origin"}
	dest := &recordingDest{client: client, primary: primary, path: slot.Path, fail: 2}

	if err := New(client).Add(ctx, slot, dest, nil); !errors.Is(err, errPathSwapped) {
		t.Fatalf("Add() error = %v, want the failed check after the repair", err)
	}
	if want := []bool{false, true}; !slices.Equal(dest.registered, want) {
		t.Fatalf("cache listed the slot path at each check = %v, want %v (one check before the repair, one after)", dest.registered, want)
	}
	if _, err := os.Lstat(slot.Path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("slot after the failed Add: Lstat error = %v, want it removed", err)
	}
	if list := gitOutput(t, primary, "worktree", "list", "--porcelain"); strings.Count(list, "worktree ") != 1 {
		t.Fatalf("cache worktrees after the failed Add:\n%s\nwant only the cache's own", list)
	}
}

// AddStaged makes the worktree in the stage root it is given, at StagePath of
// it, where a caller can name it before git runs, and removes the root
// however the add ends: once the worktree is installed, and when a slot of
// another mode is refused.
func TestAddStagedStagesInTheRootItIsGiven(t *testing.T) {
	ctx := context.Background()
	primary, _ := clone(t)
	client := git.New()
	t.Setenv("TMPDIR", t.TempDir())
	root, err := StageRoot()
	if err != nil {
		t.Fatalf("StageRoot() error = %v", err)
	}
	if !strings.HasPrefix(filepath.Base(root), "angee-worktree-stage-") || filepath.Dir(root) != filepath.Clean(os.Getenv("TMPDIR")) {
		t.Fatalf("StageRoot() = %s, want an angee-worktree-stage-… directory in TMPDIR", root)
	}
	slot := vcs.Slot{Mode: vcs.ModeWorktree, Primary: primary, Path: filepath.Join(t.TempDir(), "slot"), BaseRef: "main", BaseRemote: "origin"}
	dest := &recordingDest{client: client, primary: primary, path: slot.Path}
	if err := New(client).AddStaged(ctx, slot, dest, root); err != nil {
		t.Fatalf("AddStaged() error = %v", err)
	}
	if dest.staged != StagePath(root) {
		t.Errorf("installed from %s, want the stage %s", dest.staged, StagePath(root))
	}
	if _, err := os.Lstat(root); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the stage root after AddStaged: Lstat error = %v, want it removed", err)
	}
	if registered, err := client.WorktreeRegistered(ctx, primary, slot.Path); err != nil || !registered {
		t.Errorf("WorktreeRegistered(slot) = %v, %v, want the installed worktree", registered, err)
	}

	if root, err = StageRoot(); err != nil {
		t.Fatalf("StageRoot() error = %v", err)
	}
	if err := New(client).AddStaged(ctx, vcs.Slot{Mode: vcs.ModeClone}, nil, root); !errors.Is(err, vcs.ErrUnsupported) {
		t.Fatalf("AddStaged(clone) error = %v, want vcs.ErrUnsupported", err)
	}
	if _, err := os.Lstat(root); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the stage root after a refused AddStaged: Lstat error = %v, want it removed", err)
	}
}

// A worktree starts at the first ref baseRefs lists, the one Status counts a
// slot without an upstream against: the base's remote counterpart, else the
// local base, else the base as given, for git to resolve. The cache's own
// main comes second even when the remote rewrote main away from it.
func TestStartRefIsTheFirstBaseRef(t *testing.T) {
	ctx := context.Background()
	dir, remote := clone(t)
	advanceRemote(t, dir, remote, "develop")
	run(t, dir, "tag", "v1")
	run(t, dir, "branch", "local-only")
	rewritten, _ := clone(t)
	rewriteRemote(t, rewritten, filepath.Join(filepath.Dir(rewritten), "remote.git"))
	client := git.New()
	for _, tc := range []struct {
		dir        string
		base       string
		bases      []string
		start      string
		fromRemote bool
	}{
		{dir: dir, base: "main", bases: []string{"origin/main", "main"}, start: "origin/main", fromRemote: true},
		{dir: rewritten, base: "main", bases: []string{"origin/main", "main"}, start: "origin/main", fromRemote: true},
		{dir: dir, base: "develop", bases: []string{"origin/develop"}, start: "origin/develop", fromRemote: true},
		{dir: dir, base: "v1", bases: []string{"v1"}, start: "v1"},
		{dir: dir, base: "local-only", bases: []string{"local-only"}, start: "local-only"},
		{dir: dir, base: "missing", start: "missing"},
		{dir: dir, base: ""},
	} {
		if got := baseRefs(ctx, client, tc.dir, tc.base, "origin"); !slices.Equal(got, tc.bases) {
			t.Errorf("baseRefs(%q) = %q, want %q", tc.base, got, tc.bases)
		}
		start, fromRemote := startRef(ctx, client, tc.dir, tc.base, "origin")
		if start != tc.start || fromRemote != tc.fromRemote {
			t.Errorf("startRef(%q) = %q, %v, want %q, %v", tc.base, start, fromRemote, tc.start, tc.fromRemote)
		}
	}
}

// A worktree slot of a cache whose own main the remote has rewritten away
// starts at origin/main, the fetched base, detached or on its new branch, and
// Add warns, naming both refs and their commits, that the slot leaves out
// the commit only the cache's main holds. A cache main the remote already
// holds (behind it) is no divergence, and Add says nothing; nor when the
// slot's branch exists, since the slot then starts on it.
func TestAddCutsAWorktreeFromTheRemoteBaseAndNamesALocalMainItLeavesOut(t *testing.T) {
	for _, tc := range []struct {
		name    string
		branch  string
		prepare func(t *testing.T, primary, remote string)
		warns   bool
	}{
		{name: "detached, main rewritten away", prepare: rewriteRemote, warns: true},
		{name: "new branch, main rewritten away", branch: "feature", prepare: rewriteRemote, warns: true},
		{name: "detached, main behind", prepare: func(t *testing.T, primary, remote string) { advanceRemote(t, primary, remote, "main") }},
		{name: "detached, main up to date"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary, remote := clone(t)
			oldMain := gitOutput(t, primary, "rev-parse", "main")
			if tc.prepare != nil {
				tc.prepare(t, primary, remote)
			}
			fetched := gitOutput(t, primary, "rev-parse", "origin/main")
			var log bytes.Buffer
			ctx := logctx.With(context.Background(), slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelWarn})))
			client := git.New()
			slot := vcs.Slot{Mode: vcs.ModeWorktree, Primary: primary, Path: filepath.Join(t.TempDir(), "slot"), Branch: tc.branch, BaseRef: "main", BaseRemote: "origin"}
			if err := New(client).Add(ctx, slot, &recordingDest{client: client, primary: primary, path: slot.Path}, nil); err != nil {
				t.Fatalf("Add() error = %v", err)
			}
			if got := gitOutput(t, slot.Path, "rev-parse", "HEAD"); got != fetched {
				t.Errorf("the slot starts at %s, want the fetched origin/main %s, not the cache's main %s", got, fetched, oldMain)
			}
			if got := gitOutput(t, primary, "rev-parse", "main"); got != oldMain {
				t.Errorf("the cache's main moved to %s; Add must leave it at %s", got, oldMain)
			}
			warning := log.String()
			want := []string{"starts at origin/main (" + vcs.ShortID(fetched) + ")", "not at main (" + vcs.ShortID(oldMain) + ")", "main holds 1 commit(s) origin/main does not"}
			for _, part := range want {
				if tc.warns != strings.Contains(warning, part) {
					t.Errorf("warnings = %q; want %q in them: %v", warning, part, tc.warns)
				}
			}
			if !tc.warns && warning != "" {
				t.Errorf("warnings = %q, want none", warning)
			}
		})
	}
}

// A slot mode the git driver does not know is refused before anything is
// made, and a clone, which no cache lists, never exists as a registration.
func TestLifecycleModes(t *testing.T) {
	ctx := context.Background()
	driver := New(git.New())
	if err := driver.Add(ctx, vcs.Slot{Mode: "jj"}, nil, nil); !errors.Is(err, vcs.ErrUnsupported) {
		t.Fatalf("Add(mode jj) error = %v, want vcs.ErrUnsupported", err)
	}
	if exists, err := driver.Exists(ctx, vcs.Slot{Mode: vcs.ModeClone, Path: t.TempDir()}); exists || err != nil {
		t.Fatalf("Exists(clone) = %v, %v, want false", exists, err)
	}
}

// RepointRegistration points one worktree's registration at where it was
// moved, keeping its link's form, relative or absolute, and touches no other
// worktree's.
func TestRepointRegistrationKeepsTheLinksForm(t *testing.T) {
	ctx := context.Background()
	client := git.New()
	version, err := client.Version(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, relative := range []bool{false, true} {
		if relative && !git.VersionAtLeast(version, git.RelativeWorktreesVersion) {
			continue
		}
		primary, _ := clone(t)
		base := t.TempDir()
		slot, other := filepath.Join(base, "slot"), filepath.Join(base, "other")
		for _, path := range []string{slot, other} {
			run(t, primary, "-c", fmt.Sprintf("worktree.useRelativePaths=%t", relative), "worktree", "add", "-q", "--detach", path)
		}
		otherLink, err := os.ReadFile(filepath.Join(other, ".git"))
		if err != nil {
			t.Fatal(err)
		}
		moved := filepath.Join(base, ".slot-aside")
		if err := os.Rename(slot, moved); err != nil {
			t.Fatal(err)
		}
		if err := RepointRegistration(moved, moved, primary); err != nil {
			t.Fatalf("RepointRegistration(relative %t) error = %v", relative, err)
		}
		if ok, err := client.WorktreeRegistered(ctx, primary, moved); err != nil || !ok {
			t.Fatalf("worktree at %s registered = %v, %v, want it", moved, ok, err)
		}
		list := gitOutput(t, primary, "worktree", "list", "--porcelain")
		if strings.Contains(list, "prunable") {
			t.Errorf("relative %t: a registration is prunable:\n%s", relative, list)
		}
		admin := strings.TrimSpace(strings.TrimPrefix(gitOutput(t, moved, "rev-parse", "--git-dir"), "gitdir: "))
		link, err := os.ReadFile(filepath.Join(admin, "gitdir"))
		if err != nil {
			t.Fatal(err)
		}
		if filepath.IsAbs(strings.TrimSpace(string(link))) == relative {
			t.Errorf("relative %t: the registration's link is %q", relative, link)
		}
		if got, err := os.ReadFile(filepath.Join(other, ".git")); err != nil || string(got) != string(otherLink) {
			t.Errorf("relative %t: the other worktree's .git = %q, want %q", relative, got, otherLink)
		}
		if out := gitOutput(t, moved, "status", "--short"); out != "" {
			t.Errorf("relative %t: git status in the moved worktree = %q", relative, out)
		}
	}
}
