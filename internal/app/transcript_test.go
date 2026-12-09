package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/model"
)

// TestTranscriptReadIsConfined: the gate recorded a transcript path inside
// the task's Claude dir, then the task changed what is there. atl show,
// atl transcript and the picker must not read another file through it, nor
// hang on a FIFO; a recorded path elsewhere is not read at all.
func TestTranscriptReadIsConfined(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	task := &model.Task{Slug: "boxed", Title: "Boxed", Status: model.StatusActive, Branch: "atl/boxed"}
	if err := e.app.Store.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	// The user's own transcript, which no task may read.
	userProj := filepath.Join(config.ClaudeConfigDir(), "projects", "-x")
	secret := filepath.Join(userProj, "user-session.jsonl")
	writeTestFile(t, secret, `{"type":"user","message":{"content":"SECRET-OF-THE-USER"}}`+"\n")
	outside := filepath.Join(e.root, "elsewhere.jsonl")
	writeTestFile(t, outside, `{"type":"user","message":{"content":"SECRET-OF-THE-USER elsewhere"}}`+"\n")

	proj := filepath.Join(e.app.Paths.ClaudeDir("boxed"), "projects", "p")
	path := filepath.Join(proj, "s.jsonl")
	writeTestFile(t, path, `{"type":"user","message":{"content":"the task's own prompt"}}`+"\n")
	s := &model.Session{TaskID: task.ID, State: model.StateIdle, TranscriptPath: path}
	if err := e.app.Store.CreateSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	if turns, err := e.app.Transcript(ctx, "boxed", s.ID, 0); err != nil || len(turns) != 1 || turns[0].Text != "the task's own prompt" {
		t.Fatalf("own transcript: %+v, %v", turns, err)
	}

	read := func(what string) {
		t.Helper()
		done := make(chan string, 1)
		go func() {
			var got []string
			if turns, err := e.app.Transcript(ctx, "boxed", s.ID, 0); err == nil {
				for _, tr := range turns {
					got = append(got, tr.Text)
				}
			}
			if d, err := e.app.Show(ctx, "boxed"); err == nil {
				got = append(got, d.SessionTitles[s.ID])
			}
			done <- strings.Join(got, " | ")
		}()
		select {
		case got := <-done:
			if strings.Contains(got, "SECRET") {
				t.Errorf("%s: read %q", what, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: reading the transcript blocked", what)
		}
	}

	os.Remove(path)
	if err := os.Symlink(secret, path); err != nil {
		t.Fatal(err)
	}
	read("the transcript swapped for a symlink to the user's")

	os.Remove(path)
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Fatal(err)
	}
	read("the transcript swapped for a FIFO")

	os.RemoveAll(proj)
	if err := os.Symlink(userProj, proj); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(userProj, "s.jsonl"), `{"type":"user","message":{"content":"SECRET-OF-THE-USER too"}}`+"\n")
	read("a directory on the way swapped for a symlink")

	if err := e.app.Store.SetTranscriptPath(ctx, s.ID, outside); err != nil {
		t.Fatal(err)
	}
	read("a recorded path outside the Claude dirs")
	if _, err := e.app.Transcript(ctx, "boxed", s.ID, 0); err == nil || !strings.Contains(err.Error(), "not read") {
		t.Errorf("a path outside the Claude dirs: %v", err)
	}

	// Its ".." may have stayed in the task's dir as the gate resolved
	// them (after a symlink): as written, they lead to the user's.
	rel, err := filepath.Rel(e.app.Paths.ClaudeDir("boxed"), secret)
	if err != nil {
		t.Fatal(err)
	}
	dotdot := filepath.Join(e.app.Paths.ClaudeDir("boxed"), "projects") + "/../" + rel
	if filepath.Clean(dotdot) != secret {
		t.Fatalf("test setup: %s cleans to %s", dotdot, filepath.Clean(dotdot))
	}
	if err := e.app.Store.SetTranscriptPath(ctx, s.ID, dotdot); err != nil {
		t.Fatal(err)
	}
	read("a recorded path that is not clean")
}

// claudeRoot, the match openTranscript reads by and atl learn finds the
// input history by, takes a path below the task's Claude dir or the
// user's (as configured or resolved), and nothing else.
func TestClaudeRoot(t *testing.T) {
	e := newTaskEnv(t)
	task := &model.Task{Slug: "boxed"}
	taskDir := e.app.Paths.ClaudeDir(task.Slug)
	userReal := filepath.Join(e.root, "user-claude")
	userLink := filepath.Join(e.root, "user-claude-link")
	for _, d := range []string{taskDir, userReal} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(userReal, userLink); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", userLink)

	for _, c := range []struct {
		path      string
		root, rel string // root "" when not matched
	}{
		{filepath.Join(taskDir, "projects", "p", "s.jsonl"), taskDir, "projects/p/s.jsonl"},
		{filepath.Join(taskDir, "history.jsonl"), taskDir, "history.jsonl"},
		{filepath.Join(userLink, "projects", "s.jsonl"), userLink, "projects/s.jsonl"},
		{filepath.Join(userReal, "projects", "s.jsonl"), userLink, "projects/s.jsonl"}, // the resolved dir
		{taskDir + "/a/../b.jsonl", taskDir, "b.jsonl"},                                // lexical: openTranscript refuses it as unclean
		{taskDir, "", ""},
		{userReal, "", ""},
		{taskDir + "/../x.jsonl", "", ""},
		{taskDir + "/..", "", ""},
		{taskDir + "x/s.jsonl", "", ""}, // a sibling sharing the prefix
		{userReal + "x/s.jsonl", "", ""},
		{filepath.Join(e.root, "elsewhere.jsonl"), "", ""},
		{"projects/s.jsonl", "", ""}, // relative
		{"", "", ""},
	} {
		root, rel, ok := e.app.claudeRoot(task, c.path)
		if ok != (c.root != "") || root != c.root || rel != c.rel {
			t.Errorf("claudeRoot(%q) = %q, %q, %v; want %q, %q", c.path, root, rel, ok, c.root, c.rel)
		}
	}

	// With no user dir known, only the task's counts.
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("HOME", "")
	if root, _, ok := e.app.claudeRoot(task, filepath.Join(taskDir, "s.jsonl")); !ok || root != taskDir {
		t.Errorf("no user dir: task's path: %q, %v", root, ok)
	}
	if _, _, ok := e.app.claudeRoot(task, filepath.Join(userReal, "s.jsonl")); ok {
		t.Error("no user dir: the former user's path matched")
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
