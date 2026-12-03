package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/model"
)

// TestSessionHarnessChoice: with claude and agy both on PATH and no
// preference, `atl session` without a terminal fails with the choices and
// how to make one, creating nothing; --harness picks one.
func TestSessionHarnessChoice(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	root := setup(t)
	t.Setenv("ATL_HARNESS", "")
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	stub := []byte("#!/bin/sh\n[ \"$1\" = --version ] && exec echo stub\nexec sleep 60\n")
	for _, b := range []string{"claude", "agy"} {
		if err := os.WriteFile(filepath.Join(bin, b), stub, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if code, _, errs := atl(t, "new", "x", "--repo", "api", "--no-fetch"); code != 0 {
		t.Fatalf("new x: %d %s", code, errs)
	}

	for _, args := range [][]string{{"session", "x"}, {"open", "x", "--new"}, {"open", "x"}} {
		code, out, errs := atl(t, args...)
		if code != exitErr || out != "" {
			t.Errorf("%v: exit %d, out %q", args, code, out)
		}
		for _, want := range []string{"several agent harnesses are available (claude, antigravity)", "--harness", "atelier.toml", "1. claude", "2. antigravity"} {
			if !strings.Contains(errs, want) {
				t.Errorf("%v: stderr %q lacks %q", args, errs, want)
			}
		}
	}
	if code, out, _ := atl(t, "show", "x"); code != 0 || strings.Contains(out, "claude-") || strings.Contains(out, "agy-") {
		t.Fatalf("a session was created before the choice: %d\n%s", code, out)
	}

	code, out, errs := atl(t, "session", "x", "--harness", "agy")
	if code != 0 || !strings.HasPrefix(out, "agy-") {
		t.Fatalf("session --harness agy: %d %q %s", code, out, errs)
	}
	t.Setenv("ATL_HARNESS", "claude")
	if code, out, errs := atl(t, "session", "x"); code != 0 || !strings.HasPrefix(out, "claude-") {
		t.Fatalf("session with harness = claude: %d %q %s", code, out, errs)
	}

	for _, c := range []struct {
		args []string
		msg  string
	}{
		{[]string{"session", "x", "--harness", "gemini"}, `unknown agent harness "gemini"`},
		{[]string{"open", "x", "--session", "1", "--harness", "agy"}, "--harness is for a new session"},
		{[]string{"resume", "x", "--harness", "agy"}, "unknown flag: --harness"},
	} {
		if code, _, errs := atl(t, c.args...); code != exitUsage || !strings.Contains(errs, c.msg) {
			t.Errorf("%v: exit %d %q, want usage %q", c.args, code, errs, c.msg)
		}
	}
}

func TestAskHarness(t *testing.T) {
	names := harnessNames(t)
	for in, want := range map[string]string{
		"2\n":             "antigravity",
		"1\n":             "claude",
		"3\nagy\n":        "antigravity",
		"\n\nclaude-code": "claude",
	} {
		var w strings.Builder
		got, remember, err := askHarness(context.Background(), strings.NewReader(in), &w, names, "")
		if err != nil || string(got) != want || remember {
			t.Errorf("%q: %q, %v, %v; want %s", in, got, remember, err, want)
		}
		if !strings.Contains(w.String(), "  1. claude\n  2. antigravity\n") || strings.Contains(w.String(), "from now on") {
			t.Errorf("%q: prompt %q", in, w.String())
		}
	}
	var w strings.Builder
	if _, _, err := askHarness(context.Background(), strings.NewReader("9\n"), &w, names, ""); err == nil || !strings.Contains(w.String(), `"9" is not one of them`) {
		t.Errorf("EOF after a bad answer: %v, %q", err, w.String())
	}

	// With a workspace: a y/N question after the pick (default no).
	for in, want := range map[string]bool{"2\ny\n": true, "2\nYES\n": true, "2\n\n": false, "2\nn\n": false, "2\n": false, "2\nmaybe\n": false} {
		var w strings.Builder
		got, remember, err := askHarness(context.Background(), strings.NewReader(in), &w, names, "me")
		if err != nil || got != harness.Antigravity || remember != want {
			t.Errorf("%q: %q, %v, %v; want remember %v", in, got, remember, err, want)
		}
		if !strings.Contains(w.String(), "Use antigravity for new sessions in workspace me from now on (harness in atelier.toml)? [y/N] ") {
			t.Errorf("%q: prompt %q", in, w.String())
		}
	}
}

// TestAskHarnessCancel: Ctrl-C (the context done) ends either question at
// once with no pick, even though the terminal read is still blocked.
func TestAskHarnessCancel(t *testing.T) {
	names := harnessNames(t)
	for _, c := range []struct {
		name, typed string
		workspace   string
	}{
		{"harness question", "", ""},
		{"save question", "2\n", "me"},
	} {
		pr, pw := io.Pipe()
		defer pw.Close()
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			if c.typed != "" {
				pw.Write([]byte(c.typed))
			}
			time.Sleep(50 * time.Millisecond)
			cancel()
		}()
		var w strings.Builder
		done := make(chan struct{})
		var got harness.Name
		var remember bool
		var err error
		go func() {
			got, remember, err = askHarness(ctx, pr, &w, names, c.workspace)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: askHarness ignored the cancel", c.name)
		}
		if !errors.Is(err, context.Canceled) || got != "" || remember {
			t.Errorf("%s: %q, %v, %v; want context.Canceled", c.name, got, remember, err)
		}
		cancel()
	}
}

func TestRememberHarness(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "atelier.toml")
	if err := os.WriteFile(path, []byte("# atelier workspace me\n[sandbox]\nimage = \"i\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var w strings.Builder
	rememberHarness(&w, dir, harness.Antigravity)
	got, _ := os.ReadFile(path)
	if string(got) != "# atelier workspace me\nharness = \"antigravity\"\n[sandbox]\nimage = \"i\"\n" || w.String() != "harness = \"antigravity\" saved in "+path+"\n" {
		t.Fatalf("file %q, said %q", got, w.String())
	}
	w.Reset()
	rememberHarness(&w, t.TempDir(), harness.Claude) // no atelier.toml
	if !strings.HasPrefix(w.String(), "warning: claude not saved as the workspace's harness: ") {
		t.Fatalf("failure said %q", w.String())
	}
}

func harnessNames(t *testing.T) []harness.Name {
	t.Helper()
	return []harness.Name{harness.Claude, harness.Antigravity}
}

// atl show names a session's harness when it is not Claude Code, and
// --json always does.
func TestShowHarness(t *testing.T) {
	d := &app.TaskDetail{Task: model.Task{ID: 1, Slug: "x", Branch: "atl/x"}, Sessions: []model.Session{
		{ID: 1, Name: "claude-1", State: model.StateIdle, ClaudeSessionID: "c1"},
		{ID: 2, State: model.StateIdle, Harness: "antigravity", ClaudeSessionID: "conv-2"},
	}}
	var b strings.Builder
	writeShow(&b, d)
	out := b.String()
	for _, want := range []string{"  1 claude-1  idle", "    claude id   c1\n", "  2 agy-2  idle", "    harness     antigravity\n", "    conv id     conv-2\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("show lacks %q:\n%s", want, out)
		}
	}
	if strings.Count(out, "harness") != 1 {
		t.Errorf("harness shown for claude:\n%s", out)
	}
	js := showJSON(d)
	if js.Sessions[0].Harness != "claude" || js.Sessions[1].Harness != "antigravity" {
		t.Errorf("json sessions %+v", js.Sessions)
	}
}
