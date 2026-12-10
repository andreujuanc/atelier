package app

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/gitx"
	"github.com/andreujuanc/atelier/internal/model"
)

// lockedAs reports whether git lists the worktree wt of repo as locked
// with reason.
func lockedAs(t *testing.T, repo, wt, reason string) bool {
	t.Helper()
	for _, rec := range strings.Split(git(t, repo, "worktree", "list", "--porcelain"), "\n\n") {
		if strings.HasPrefix(rec, "worktree "+wt+"\n") {
			return strings.Contains(rec+"\n", "\nlocked "+reason+"\n")
		}
	}
	return false
}

// TestLockWorktrees: a task's worktree is made locked; one left unlocked
// (by an earlier atl) is reported by doctor, which locks nothing, and
// locked by the pass atl runs when it starts.
func TestLockWorktrees(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "docs", "main")
	if _, err := e.app.NewTask(ctx, NewTaskOpts{Title: "x", Repos: []RepoArg{{"api", model.ModeRW}, {"docs", model.ModeRO}}}); err != nil {
		t.Fatal(err)
	}
	api, wt := e.canonical("api"), e.app.Paths.WorktreePath("x", "api")
	if !lockedAs(t, api, wt, "atl task x") {
		t.Fatalf("new worktree not locked:\n%s", git(t, api, "worktree", "list", "--porcelain"))
	}
	git(t, api, "worktree", "unlock", wt)
	if c := e.app.checkWorktrees(ctx); c.Level() != "warn" || !strings.HasPrefix(c.Detail, "task x, repo api: worktree "+wt+": not locked; ") {
		t.Fatalf("doctor: %+v", c)
	}
	if strings.Contains(git(t, api, "worktree", "list", "--porcelain"), "\nlocked") {
		t.Fatal("locked by doctor")
	}
	if err := e.app.LockWorktrees(ctx); err != nil {
		t.Fatal(err)
	}
	if !lockedAs(t, api, wt, "atl task x") {
		t.Fatalf("not locked by the pass:\n%s", git(t, api, "worktree", "list", "--porcelain"))
	}
}

// TestRepairWorktrees: a worktree whose registration a prune deleted is
// reported by the lock pass and doctor, with how to repair it, and atl
// repair registers it again.
func TestRepairWorktrees(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	if _, err := e.app.NewTask(ctx, NewTaskOpts{Title: "x", Repos: []RepoArg{{"api", model.ModeRW}}}); err != nil {
		t.Fatal(err)
	}
	api, wt := e.canonical("api"), e.app.Paths.WorktreePath("x", "api")
	git(t, api, "worktree", "unlock", wt)
	if err := os.Rename(wt, wt+".hidden"); err != nil {
		t.Fatal(err)
	}
	git(t, api, "worktree", "prune")
	if err := os.Rename(wt+".hidden", wt); err != nil {
		t.Fatal(err)
	}

	err := e.app.LockWorktrees(ctx)
	if !errors.Is(err, gitx.ErrUnregistered) || !strings.Contains(err.Error(), "task x, repo api: ") ||
		!strings.HasSuffix(err.Error(), "; repair it with `atl repair x`") {
		t.Fatalf("LockWorktrees: %v", err)
	}
	if c := e.app.checkWorktrees(ctx); c.Level() != "warn" || c.Detail != err.Error() {
		t.Fatalf("doctor: %+v", c)
	}
	if repaired, err := e.app.RepairWorktrees(ctx, "x"); err != nil || !slices.Equal(repaired, []string{"api"}) {
		t.Fatalf("RepairWorktrees = %v, %v", repaired, err)
	}
	if err := e.app.LockWorktrees(ctx); err != nil {
		t.Fatal(err)
	}
	if !lockedAs(t, api, wt, "atl task x") {
		t.Fatalf("repaired worktree not locked:\n%s", git(t, api, "worktree", "list", "--porcelain"))
	}
}

// TestContainerStartLocksWorktrees: starting a task's container locks its
// worktrees that are not.
func TestContainerStartLocksWorktrees(t *testing.T) {
	e, _ := sandboxEnv(t)
	ctx := context.Background()
	api, wt := e.app.Paths.RepoPath("api"), e.app.Paths.WorktreePath("box", "api")
	if err := os.MkdirAll(api, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, api, "init", "-q", "-b", "main")
	git(t, api, "commit", "-q", "--allow-empty", "-m", "initial")
	git(t, api, "worktree", "add", "-q", "-b", "atl/box", wt)
	e.task(t, "box", model.StatusActive, true, model.TaskRepo{Name: "api", Mode: model.ModeRW})
	if _, err := e.app.NewSession(ctx, "box", ""); err != nil {
		t.Fatal(err)
	}
	if !lockedAs(t, api, wt, "atl task box") {
		t.Fatalf("not locked:\n%s", git(t, api, "worktree", "list", "--porcelain"))
	}
}
