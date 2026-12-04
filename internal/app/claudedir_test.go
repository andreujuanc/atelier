package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/nofollow"
)

// TestSeedCopyForbiddenNamesStartingWithDots: what is under a forbidden
// source is never copied, even when its name starts with "..", which a
// path relative to the forbidden source then starts with too.
func TestSeedCopyForbiddenNamesStartingWithDots(t *testing.T) {
	user := t.TempDir()
	secret := filepath.Join(user, "projects", "..odd", "s.jsonl")
	if err := os.MkdirAll(filepath.Dir(secret), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte("SECRET-TRANSCRIPT"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(user, "skills"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(user, "projects", "..odd"), filepath.Join(user, "skills", "odd")); err != nil {
		t.Fatal(err)
	}
	// Next to a forbidden source, not under it: copied.
	if err := os.WriteFile(filepath.Join(user, "skills", "..fine.md"), []byte("fine"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	d, err := nofollow.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	c := &seedCopy{forbidden: forbiddenSources(user), dst: d}
	if err := c.refresh(filepath.Join(user, "skills"), "skills"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "skills", "odd")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a transcript under projects/ was carried over: %v", err)
	}
	if got := readFile(t, filepath.Join(dst, "skills", "..fine.md")); got != "fine" {
		t.Errorf("skills/..fine.md = %q", got)
	}
}

// TestPruneClaudeDirPastUnreadableDir: a directory in projects/ that
// cannot be read does not stop the prune: a symlink further on goes all
// the same, with a warning.
func TestPruneClaudeDirPastUnreadableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	root := t.TempDir()
	var out bytes.Buffer
	a := &App{Paths: config.Paths{Workspace: root, StateDir: filepath.Join(root, "state")}, Out: &out}
	task := &model.Task{Slug: "pruned"}
	dir := a.Paths.ClaudeDir(task.Slug)
	locked := filepath.Join(dir, "projects", "a")
	keep := filepath.Join(dir, "projects", "b", "t.jsonl")
	link := filepath.Join(dir, "projects", "b", "link.jsonl")
	for _, d := range []string{locked, filepath.Dir(keep)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(keep, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", link); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) })

	a.pruneClaudeDir(task)
	if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("symlink left in projects/: %v", err)
	}
	if readFile(t, keep) != "{}\n" {
		t.Error("transcript removed")
	}
	if !bytes.Contains(out.Bytes(), []byte("warning: task pruned:")) {
		t.Errorf("no warning for the unreadable dir: %q", out.String())
	}
}

// TestPruneClaudeDirKeepsHistory: closing a task keeps its input history
// (atl learn tells pasted text from typed with it) as a plain file, and
// removes the rest of the Claude dir but projects/; a history.jsonl that is
// a symlink goes.
func TestPruneClaudeDirKeepsHistory(t *testing.T) {
	root := t.TempDir()
	var out bytes.Buffer
	a := &App{Paths: config.Paths{Workspace: root, StateDir: filepath.Join(root, "state")}, Out: &out}
	for _, c := range []struct {
		slug string
		link bool
	}{{"plain", false}, {"linked", true}} {
		task := &model.Task{Slug: c.slug}
		dir := a.Paths.ClaudeDir(task.Slug)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		hist := filepath.Join(dir, "history.jsonl")
		if c.link {
			if err := os.Symlink("/etc/passwd", hist); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(hist, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		other := filepath.Join(dir, ".claude.json")
		if err := os.WriteFile(other, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		a.pruneClaudeDir(task)
		_, err := os.Lstat(hist)
		if c.link && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: symlinked history.jsonl kept: %v", c.slug, err)
		}
		if !c.link && readFile(t, hist) != "{}\n" {
			t.Errorf("%s: history.jsonl removed", c.slug)
		}
		if _, err := os.Lstat(other); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: .claude.json kept: %v", c.slug, err)
		}
	}
}

// TestWriteClaudeStateTrustsEach: each dir given is trusted, by its path
// and by its resolved one when that differs (an ro repo whose path is a
// symlink); what Claude Code set for a project is kept.
func TestWriteClaudeStateTrustsEach(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir()) // only docs is a symlink
	if err != nil {
		t.Fatal(err)
	}
	taskDir := filepath.Join(root, "task")
	real := filepath.Join(root, "real-docs")
	docs := filepath.Join(root, "docs")
	for _, d := range []string{taskDir, real} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(real, docs); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := os.WriteFile(filepath.Join(dst, ".claude.json"), []byte(`{"projects":{"`+docs+`":{"allowedTools":["x"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := nofollow.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := writeClaudeState(d, []string{taskDir, docs}, "", ""); err != nil {
		t.Fatal(err)
	}
	var st struct {
		Projects map[string]struct {
			Trusted bool  `json:"hasTrustDialogAccepted"`
			Tools   []any `json:"allowedTools"`
		} `json:"projects"`
	}
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(dst, ".claude.json"))), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Projects) != 3 || !st.Projects[taskDir].Trusted || !st.Projects[docs].Trusted || !st.Projects[real].Trusted ||
		len(st.Projects[docs].Tools) != 1 {
		t.Errorf("projects: %+v", st.Projects)
	}
}
