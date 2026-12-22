package gitx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// testLock is the reason the tests' worktrees are locked with.
const testLock = "atl test"

// lockOf is the lock file of registration id in repo ("" if none).
func lockOf(t *testing.T, repo, id string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repo, ".git", "worktrees", id, "locked"))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	must(t, err)
	return string(data)
}

// pruneHidden runs `git worktree prune` and a gc that prunes worktrees in
// repo while the worktree wt is out of sight, as it is from another task's
// container, then puts it back.
func pruneHidden(t *testing.T, repo, wt string) {
	t.Helper()
	must(t, os.Rename(wt, wt+".hidden"))
	git(t, repo, "worktree", "prune")
	git(t, repo, "-c", "gc.worktreePruneExpire=now", "gc", "--quiet")
	must(t, os.Rename(wt+".hidden", wt))
}

// unlocked is a worktree of f on branch atl/<name> at <dir>/api, unlocked
// as an earlier atl left it.
func (f fixture) unlocked(t *testing.T, ctx context.Context, name string) string {
	t.Helper()
	wt := filepath.Join(f.root, name, "api")
	must(t, AddWorktree(ctx, f.repo, wt, "atl/"+name, "origin/main", to(f.origin), testLock, ""))
	git(t, f.repo, "worktree", "unlock", wt)
	return wt
}

// TestAddWorktreeLocks: a new worktree is locked with the reason given, so
// a prune where it cannot be seen keeps its registration.
func TestAddWorktreeLocks(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	wt, _ := f.addWorktree(t, ctx, "x")
	if got := lockOf(t, f.repo, "wt-x"); got != testLock+"\n" {
		t.Fatalf("lock %q", got)
	}
	pruneHidden(t, f.repo, wt)
	if err := CheckWorktree(ctx, wt, f.repo); err != nil {
		t.Fatal(err)
	}
}

// TestLockWorktree: an unlocked worktree is ErrUnlocked to
// CheckWorktreeLock, which locks nothing, and gets locked; a lock there is
// kept, and a path that is no worktree is left alone; then a prune where
// the worktree cannot be seen keeps it.
func TestLockWorktree(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	wt := f.unlocked(t, ctx, "x")
	if err := CheckWorktreeLock(f.repo, wt); !errors.Is(err, ErrUnlocked) || lockOf(t, f.repo, "api") != "" {
		t.Fatalf("CheckWorktreeLock = %v", err)
	}
	must(t, LockWorktree(f.repo, wt, "atl task x"))
	must(t, CheckWorktreeLock(f.repo, wt))
	must(t, LockWorktree(f.repo, wt, "atl task other"))
	if got := lockOf(t, f.repo, "api"); got != "atl task x\n" {
		t.Fatalf("lock %q", got)
	}
	for _, path := range []string{filepath.Join(f.root, "none"), f.root} {
		must(t, LockWorktree(f.repo, path, "atl task none"))
	}
	if names := mustReadDir(t, filepath.Join(f.repo, ".git", "worktrees")); len(names) != 1 {
		t.Fatalf("registrations %v", names)
	}
	pruneHidden(t, f.repo, wt)
	if err := CheckWorktree(ctx, wt, f.repo); err != nil {
		t.Fatal(err)
	}
}

// TestRepairWorktree: a worktree whose registration a prune deleted is
// ErrUnregistered, and is registered again, locked, on its branch, its
// files and their changes as they were; a second repair does nothing.
func TestRepairWorktree(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	wt := f.unlocked(t, ctx, "x")
	commitFile(t, wt, "a.txt", "a\n", "a")
	head := git(t, wt, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(wt, "README.md"), "changed\n")
	writeFile(t, filepath.Join(wt, "new.txt"), "new\n")
	pruneHidden(t, f.repo, wt)
	if err := LockWorktree(f.repo, wt, testLock); !errors.Is(err, ErrUnregistered) {
		t.Fatalf("LockWorktree: %v", err)
	}
	if ok, err := RepairWorktree(ctx, f.repo, wt, "atl/x", testLock); !ok || err != nil {
		t.Fatalf("RepairWorktree: %v, %v", ok, err)
	}
	if got := lockOf(t, f.repo, "api"); got != testLock+"\n" {
		t.Errorf("lock %q", got)
	}
	if got := git(t, wt, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD %s, want %s", got, head)
	}
	if got := git(t, wt, "status", "--porcelain"); got != "M README.md\n?? new.txt" {
		t.Errorf("status %q", got)
	}
	if ok, err := RepairWorktree(ctx, f.repo, wt, "atl/x", testLock); ok || err != nil {
		t.Fatalf("second RepairWorktree: %v, %v", ok, err)
	}
}

// TestRepairWorktreeNameTaken: a worktree whose registration a prune
// deleted, and whose name a new worktree took since (its .git now names
// that one's), is ErrUnregistered; the repair gives it one of its own and
// leaves the other as it is.
func TestRepairWorktreeNameTaken(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	lost := f.unlocked(t, ctx, "x")
	commitFile(t, lost, "a.txt", "a\n", "a")
	pruneHidden(t, f.repo, lost)
	other := f.unlocked(t, ctx, "y")
	must(t, LockWorktree(f.repo, other, testLock))
	if err := LockWorktree(f.repo, lost, testLock); !errors.Is(err, ErrUnregistered) {
		t.Fatalf("LockWorktree: %v", err)
	}
	if ok, err := RepairWorktree(ctx, f.repo, lost, "atl/x", testLock); !ok || err != nil {
		t.Fatalf("RepairWorktree: %v, %v", ok, err)
	}
	for wt, branch := range map[string]string{lost: "atl/x", other: "atl/y"} {
		if err := CheckWorktree(ctx, wt, f.repo); err != nil {
			t.Fatal(err)
		}
		if got := git(t, wt, "branch", "--show-current"); got != branch {
			t.Errorf("%s: branch %q, want %q", wt, got, branch)
		}
		if got := git(t, wt, "status", "--porcelain"); got != "" {
			t.Errorf("%s: status %q", wt, got)
		}
	}
}

// TestRepairWorktreeRefuses: a branch that is gone, or that another
// worktree has checked out, is refused, and nothing is registered.
func TestRepairWorktreeRefuses(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	wt := f.unlocked(t, ctx, "x")
	pruneHidden(t, f.repo, wt)
	f.addWorktree(t, ctx, "y")
	for _, branch := range []string{"atl/gone", "atl/y"} {
		if _, err := RepairWorktree(ctx, f.repo, wt, branch, testLock); err == nil {
			t.Errorf("%s: repaired", branch)
		}
	}
	if names := mustReadDir(t, filepath.Join(f.repo, ".git", "worktrees")); len(names) != 1 {
		t.Fatalf("registrations %v", names)
	}
}

// TestRepairWorktreeStaleRegistration: a worktree whose .git names another
// registration while its own survives is ErrUnregistered; the repair
// replaces its own (on its branch, so not "in use" by itself) with a new
// one, the only one left for it.
func TestRepairWorktreeStaleRegistration(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	wt, _ := f.addWorktree(t, ctx, "x")
	writeFile(t, filepath.Join(wt, ".git"), "gitdir: "+filepath.Join(f.repo, ".git", "worktrees", "other")+"\n")
	if err := LockWorktree(f.repo, wt, testLock); !errors.Is(err, ErrUnregistered) {
		t.Fatalf("LockWorktree: %v", err)
	}
	if ok, err := RepairWorktree(ctx, f.repo, wt, "atl/x", "atl task x"); !ok || err != nil {
		t.Fatalf("RepairWorktree: %v, %v", ok, err)
	}
	if names := mustReadDir(t, filepath.Join(f.repo, ".git", "worktrees")); len(names) != 1 {
		t.Fatalf("registrations %v", names)
	}
	if got := lockOf(t, f.repo, "wt-x"); got != "atl task x\n" {
		t.Errorf("lock %q", got)
	}
	if err := CheckWorktree(ctx, wt, f.repo); err != nil {
		t.Fatal(err)
	}
	if got := git(t, wt, "branch", "--show-current"); got != "atl/x" {
		t.Errorf("branch %q", got)
	}
}
