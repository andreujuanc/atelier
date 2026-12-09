package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/andreujuanc/atelier/internal/gen"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/nofollow"
)

// ownsInstructions counts a CLAUDE.md that atl can rewrite and remove (a
// file, or a symlink it replaces) as atl's, not a dir or a FIFO there.
func TestOwnsInstructionsClaudeMD(t *testing.T) {
	for _, c := range []struct {
		name string
		make func(p string) error
		want bool
	}{
		{"missing", func(string) error { return nil }, false},
		{"file", func(p string) error { return os.WriteFile(p, []byte("x\n"), 0o644) }, true},
		{"symlink", func(p string) error { return os.Symlink("/nonexistent", p) }, true},
		{"empty dir", func(p string) error { return os.Mkdir(p, 0o755) }, false},
		{"dir", func(p string) error {
			if err := os.Mkdir(p, 0o755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(p, "notes"), nil, 0o644)
		}, false},
		{"fifo", func(p string) error { return syscall.Mkfifo(p, 0o644) }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := c.make(filepath.Join(dir, "CLAUDE.md")); err != nil {
				t.Fatal(err)
			}
			d, err := nofollow.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			if got, err := ownsInstructions(d, "CLAUDE.md"); err != nil || got != c.want {
				t.Errorf("ownsInstructions = %v, %v; want %v", got, err, c.want)
			}
		})
	}
}

// A dir in place of CLAUDE.md is not atl's: a rename leaves it (no
// warning) and still rewrites atl's AGENTS.md; closing leaves it as it is.
func TestClaudeMDDirLeftAlone(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Fix login", Repos: []RepoArg{{"api", model.ModeRW}}, NoFetch: true})
	if err != nil {
		t.Fatal(err)
	}
	dir := e.app.Paths.TaskDir(task.Slug)
	if err := gen.WriteInstructions(dir, gen.AgentsMD, *task, e.app.repoInfos(task)); err != nil {
		t.Fatal(err)
	}
	claude := filepath.Join(dir, "CLAUDE.md")
	if err := os.Remove(claude); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(claude, 0o755); err != nil {
		t.Fatal(err)
	}
	mine := filepath.Join(claude, "mine")
	if err := os.WriteFile(mine, []byte("the user's\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := e.app.Out.(*bytes.Buffer)
	out.Reset()
	if _, err := e.app.Rename(ctx, task.Slug, "Fix the login"); err != nil {
		t.Fatal(err)
	}
	if w := out.String(); strings.Contains(w, "warning") {
		t.Errorf("rename warned: %q", w)
	}
	if md := readFile(t, filepath.Join(dir, gen.AgentsMD)); !strings.Contains(md, "Fix the login") {
		t.Errorf("AGENTS.md not rewritten:\n%s", md)
	}

	out.Reset()
	e.app.removeTaskDir(task.Slug)
	if w := out.String(); strings.Contains(w, "CLAUDE.md") {
		t.Errorf("close warned about CLAUDE.md: %q", w)
	}
	if got := readFile(t, mine); got != "the user's\n" {
		t.Errorf("%s = %q", mine, got)
	}
}

// atl add and atl rm, like atl rename, rewrite CLAUDE.md only where it is:
// a deleted one is not made again (the next launch writes it), while
// atl's AGENTS.md is still rewritten; an ro add does not make a task dir
// that is gone either.
func TestRepoChangesDoNotCreateInstructions(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "docs", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Read docs", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	dir := e.app.Paths.TaskDir(task.Slug)
	claude := filepath.Join(dir, "CLAUDE.md")
	agents := filepath.Join(dir, gen.AgentsMD)
	if err := gen.WriteInstructions(dir, gen.AgentsMD, *task, e.app.repoInfos(task)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(claude); err != nil {
		t.Fatal(err)
	}
	if _, err := addOneRepo(ctx, e.app, task.Slug, RepoArg{Name: "docs", Mode: model.ModeRO}, true); err != nil {
		t.Fatal(err)
	}
	if exists(claude) {
		t.Error("atl add made the deleted CLAUDE.md again")
	}
	if md := readFile(t, agents); !strings.Contains(md, "**docs**") {
		t.Errorf("atl add did not rewrite AGENTS.md:\n%s", md)
	}
	if _, err := removeOneRepo(ctx, e.app, task.Slug, "docs", false); err != nil {
		t.Fatal(err)
	}
	if exists(claude) {
		t.Error("atl rm made the deleted CLAUDE.md again")
	}
	if md := readFile(t, agents); strings.Contains(md, "**docs**") {
		t.Errorf("atl rm did not rewrite AGENTS.md:\n%s", md)
	}

	// The task dir is gone (its worktree with it): an ro add warns and
	// makes nothing.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	out := e.app.Out.(*bytes.Buffer)
	out.Reset()
	if _, err := addOneRepo(ctx, e.app, task.Slug, RepoArg{Name: "docs", Mode: model.ModeRO}, true); err != nil {
		t.Fatal(err)
	}
	if exists(dir) {
		t.Error("an ro add made the task dir again")
	}
	if w := out.String(); !strings.Contains(w, "repo docs added but the task's instructions not updated") {
		t.Errorf("output: %q", w)
	}
}
