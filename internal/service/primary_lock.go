package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"syscall"

	"github.com/ang-ee/angee-operator/internal/fslock"
)

// errPrimaryLockNotHeld marks a failure to take a primary's lock, as opposed
// to a failure of the work done under it, so a caller can still do what needs
// no lock: a rollback removes its own slot through the slot's guard and skips
// the prune.
var errPrimaryLockNotHeld = errors.New("primary lock not held")

// primaryLockError is a failure to take a primary's lock: err, the reason,
// marked errPrimaryLockNotHeld.
type primaryLockError struct{ err error }

func (e primaryLockError) Error() string { return e.err.Error() }

func (e primaryLockError) Unwrap() []error { return []error{e.err, errPrimaryLockNotHeld} }

// withPrimaryLock runs fn holding the cross-process lock of the primary at
// path (a git source's cache), so two stacks, or a stack and the CLI, that
// share it take turns on what could interleave badly: its worktree
// registrations (adding and pruning worktrees) and its remotes (clone, fetch,
// pull, push). The verbs on a slot take no lock: git's ref transactions keep
// each ref update whole, and they never prune registrations.
//
// Lock order: the stack mutation lease, then the root lock, then a primary's
// lock, which is always the last one taken. fslock is not reentrant, so fn
// must not take the same primary's lock again: code that runs under it calls
// materializeSourceLocked, never materializeSource.
//
// A failure to take the lock matches errPrimaryLockNotHeld. A wait that
// ANGEE_LOCK_TIMEOUT ends is a CONFLICT, and a lock file that cannot be
// created says to make the cache's directory writable.
func withPrimaryLock(ctx context.Context, primary string, fn func() error) error {
	return withCheckoutLock(ctx, primary, "source cache", fn)
}

// withCheckoutLock runs fn holding the cross-process lock of the checkout at
// path, a noun in its messages (a source cache, a template checkout), beside
// it (primaryLockPath), as withPrimaryLock describes. Template checkouts'
// locks are always the last taken too: one is held to refresh its checkout,
// and a render holds those of its templates' checkouts, in sorted order
// (prepareTemplateRender), and neither takes any other lock.
func withCheckoutLock(ctx context.Context, path, noun string, fn func() error) error {
	lockPath, err := primaryLockPath(path)
	if err != nil {
		return primaryLockError{fmt.Errorf("lock %s %s: %w", noun, path, err)}
	}
	lock := fslock.New(lockPath).ReportWait(slog.LevelWarn, fmt.Sprintf("waiting for %s %s: another angee process is changing it", noun, path))
	ran := false
	err = lock.With(ctx, func() error {
		ran = true
		return fn()
	})
	if err == nil || ran {
		return err
	}
	return primaryLockError{checkoutLockFailure(path, noun, lockPath, err)}
}

// withCheckoutLocks runs fn holding the lock of every checkout at paths, a
// noun in its messages, taken in the order of paths (withCheckoutLock).
func withCheckoutLocks(ctx context.Context, paths []string, noun string, fn func() error) error {
	if len(paths) == 0 {
		return fn()
	}
	return withCheckoutLock(ctx, paths[0], noun, func() error {
		return withCheckoutLocks(ctx, paths[1:], noun, fn)
	})
}

// checkoutLockFailure says why the lock of the checkout at path, a noun,
// lockPath, was not taken, and what to do about it.
func checkoutLockFailure(path, noun, lockPath string, err error) error {
	switch {
	case errors.Is(err, fslock.ErrTimeout):
		hint := "Retry when it finishes."
		return &OperationError{
			Code:    CodeConflict,
			Paths:   []string{path},
			Hint:    hint,
			Summary: fmt.Sprintf("another angee process is changing %s %s (%v). %s", noun, path, err, hint),
			Err:     err,
		}
	case errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS):
		hint := fmt.Sprintf("Make %s writable; to bind-mount the cache into a container, mount that directory rather than the cache alone.", filepath.Dir(lockPath))
		return &OperationError{
			Code:    CodePreconditionFailed,
			Paths:   []string{lockPath},
			Hint:    hint,
			Summary: fmt.Sprintf("%s %s cannot be locked: its lock file goes beside it, and %v. %s", noun, path, err, hint),
			Err:     err,
		}
	}
	return err
}

// primaryLockPath is the lock file of the primary at path (or of a template
// checkout, withCheckoutLock), beside it as <parent>/.<name>.angee.lock:
// outside the primary, which does not exist before its first clone. A primary reached through a symlink is locked
// beside its target, so every path to one primary takes the same lock. A
// primary that does not exist yet is locked beside its path; any other
// failure to resolve it is returned, rather than locking another file.
func primaryLockPath(primary string) (string, error) {
	resolved, err := filepath.EvalSymlinks(primary)
	switch {
	case err == nil:
		primary = resolved
	case !errors.Is(err, fs.ErrNotExist):
		return "", err
	}
	return filepath.Join(filepath.Dir(primary), "."+filepath.Base(primary)+".angee.lock"), nil
}
