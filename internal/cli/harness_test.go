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
		for _, want := range []string{"several agent harnesses are ready (claude, antigravity)", "--harness", "harness default <name>", "1. claude", "2. antigravity"} {
			if !strings.Contains(errs, want) {
				t.Errorf("%v: stderr %q lacks %q", args, errs, want)
			}
		}
	}
	// Only its Sessions: the temp dir in its paths may hold "claude-".
	if code, out, _ := atl(t, "show", "x"); code != 0 || !strings.Contains(out, "\nSessions\n  (none)\n") {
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

// TestAskHarness: the numbered prompt takes a number or a name, asks again
// on a bad answer, and an empty answer takes the default (none: asks
// again); there is no "from now on" question any more.
func TestAskHarness(t *testing.T) {
	names := harnessNames(t)
	for _, c := range []struct {
		in   string
		def  harness.Name
		want string
	}{
		{"2\n", "", "antigravity"},
		{"1\n", harness.Antigravity, "claude"},
		{"3\nagy\n", "", "antigravity"},
		{"\n\nclaude-code", "", "claude"},
		{"\n", harness.Antigravity, "antigravity"},
		{"\n", harness.Claude, "claude"},
		{"  \n", harness.Antigravity, "antigravity"},
	} {
		var w strings.Builder
		got, err := askHarness(context.Background(), strings.NewReader(c.in), &w, &harness.ChoiceError{Available: names, Default: c.def})
		if err != nil || string(got) != c.want {
			t.Errorf("%q (default %q): %q, %v; want %s", c.in, c.def, got, err, c.want)
		}
		if strings.Contains(w.String(), "from now on") {
			t.Errorf("%q: prompt %q", c.in, w.String())
		}
	}
	var w strings.Builder
	askHarness(context.Background(), strings.NewReader("1\n"), &w, &harness.ChoiceError{Available: names, Default: harness.Antigravity})
	if !strings.Contains(w.String(), "  1. claude\n  2. antigravity (default)\n") || !strings.Contains(w.String(), "Harness [1-2, enter = 2]: ") {
		t.Errorf("prompt with a default %q", w.String())
	}
	w.Reset()
	askHarness(context.Background(), strings.NewReader("1\n"), &w, &harness.ChoiceError{Available: names,
		Unready: []harness.Unready{{Name: "codex", Why: harness.WhyNotLoggedIn}}})
	if !strings.Contains(w.String(), "  1. claude\n  2. antigravity\n     codex: not logged in (atl harness ls)\nHarness [1-2]: ") {
		t.Errorf("prompt without a default %q", w.String())
	}
	// The default not ready: said, marked among those not ready, the
	// question asked even of one, the workspace's atl command named.
	w.Reset()
	got, err := askHarness(context.Background(), strings.NewReader("1\n"), &w, &harness.ChoiceError{Available: names[:1], Unavailable: harness.Antigravity,
		Unready: []harness.Unready{{Name: harness.Antigravity, Why: harness.WhyNotLoggedIn}}, Atl: "atl -w me"})
	if err != nil || got != harness.Claude || !strings.Contains(w.String(), "The default agent harness, antigravity, is not ready.\n") ||
		!strings.Contains(w.String(), "  1. claude\n     antigravity (default): not logged in (atl -w me harness ls)\nHarness [1-1]: ") {
		t.Errorf("default not ready: %q, %v, %q", got, err, w.String())
	}
	w.Reset()
	if _, err := askHarness(context.Background(), strings.NewReader("9\n"), &w, &harness.ChoiceError{Available: names}); err == nil || !strings.Contains(w.String(), `"9" is not one of them`) {
		t.Errorf("EOF after a bad answer: %v, %q", err, w.String())
	}
	// EOF on its own (ctrl+d) is no answer, even with a default.
	if _, err := askHarness(context.Background(), strings.NewReader(""), &w, &harness.ChoiceError{Available: names, Default: harness.Claude}); err == nil {
		t.Error("EOF took the default")
	}
}

// TestAskHarnessCancel: Ctrl-C (the context done) ends the question at
// once with no pick, even though the terminal read is still blocked.
func TestAskHarnessCancel(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	var w strings.Builder
	done := make(chan struct{})
	var got harness.Name
	var err error
	go func() {
		got, err = askHarness(ctx, pr, &w, &harness.ChoiceError{Available: harnessNames(t), Default: harness.Claude})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("askHarness ignored the cancel")
	}
	if !errors.Is(err, context.Canceled) || got != "" {
		t.Errorf("%q, %v; want context.Canceled", got, err)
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
