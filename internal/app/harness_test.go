package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/tmux"
	"github.com/andreujuanc/atelier/internal/workspace"
)

func claudeHarness(t *testing.T) harness.Harness {
	t.Helper()
	h, err := harness.Get("claude")
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestParseHarnessProbe(t *testing.T) {
	both := []harness.Name{harness.Claude, harness.Antigravity}
	for out, want := range map[string][]harness.Name{
		"":                   nil,
		"claude":             {harness.Claude},
		"agy\n":              {harness.Antigravity},
		"agy\nclaude\n":      both, // All's order, whatever the output's
		" claude \r\nagy":    both,
		"codex\nnot-claude":  nil,
		"/usr/bin/claude\n":  nil, // names, not paths
		"claude\nclaude\n\n": {harness.Claude},
	} {
		if got := parseHarnessProbe(out); !reflect.DeepEqual(got, want) {
			t.Errorf("parseHarnessProbe(%q) = %v, want %v", out, got, want)
		}
	}
}

// The probe's script, run by a real sh, prints the binaries it finds.
func TestHarnessProbeScript(t *testing.T) {
	args := harnessProbeArgs("c1", "")
	if want := []string{"exec", "c1", "sh", "-c"}; !reflect.DeepEqual(args[:4], want) || args[5] != harnessProbe ||
		!reflect.DeepEqual(args[6:], []string{"claude", "agy"}) {
		t.Fatalf("args %q", args)
	}
	// A project's PATH goes by value, as to a session (sandbox.ExecArgv).
	if got := harnessProbeArgs("c1", "/opt/p/bin"); !reflect.DeepEqual(got[:4], []string{"exec", "-e", "PATH=/opt/p/bin", "c1"}) || !reflect.DeepEqual(got[4:], args[2:]) {
		t.Fatalf("with a project PATH: %q", got)
	}
	// An image's probe runs the same script.
	if img := imageHarnessProbeArgs("i1", ""); args[4] != harnessProbeScript || !slices.Contains(img, harnessProbeScript) {
		t.Fatalf("scripts differ: %q, %q", args, img)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	cmd := exec.Command(sh, args[3:]...)
	cmd.Env = []string{"PATH=" + bin}
	out, err := cmd.Output()
	if err != nil || string(out) != "agy\n" {
		t.Fatalf("probe = %q, %v", out, err)
	}
	if got := parseHarnessProbe(string(out)); !reflect.DeepEqual(got, []harness.Name{harness.Antigravity}) {
		t.Fatalf("parsed %v", got)
	}
}

// TestClaudeVersion: Claude Code's version is the name of the file its
// binary links to, as Anthropic's installer lays it out: on the host, and
// in the probe's output, run by a real sh.
func TestClaudeVersion(t *testing.T) {
	for files, want := range map[string]string{
		"": "",
		"claude\n/home/u/.local/share/claude/versions/2.1.335\nagy\n/usr/bin/agy\n": "2.1.335",
		"claude\nagy\n/usr/bin/agy":                                      "",
		"claude\n/usr/lib/node_modules/@anthropic-ai/claude-code/cli.js": "",
		"/home/u/claude/versions/2.1.335-beta":                           "",
		"/home/u/claude/versions/2.1.335/bin":                            "",
	} {
		if got := claudeVersion(files); got != want {
			t.Errorf("claudeVersion(%q) = %q, want %q", files, got, want)
		}
	}

	root := t.TempDir()
	file := filepath.Join(root, "claude", "versions", "2.1.335")
	link := filepath.Join(root, "claude", "bin", "claude")
	for _, d := range []string{filepath.Dir(file), filepath.Dir(link)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(file, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	a := &App{LookPath: func(name string) (string, error) {
		if name == "claude" {
			return link, nil
		}
		return "", exec.ErrNotFound
	}}
	if _, got, err := a.availableHarnesses(context.Background(), &model.Task{Slug: "t"}, ""); err != nil || got != "2.1.335" {
		t.Errorf("on the host: %q, %v", got, err)
	}
	cmd := exec.Command("sh", harnessProbeArgs("c1", "")[3:]...)
	cmd.Env = []string{"PATH=" + filepath.Dir(link) + ":" + os.Getenv("PATH")}
	if out, err := cmd.Output(); err != nil || claudeVersion(string(out)) != "2.1.335" || !slices.Contains(parseHarnessProbe(string(out)), harness.Claude) {
		t.Errorf("probe = %q, %v", out, err)
	}
}

// TestSandboxInterruptHook: a session, new or resumed, gets the Interrupt
// hook when the Claude Code in its container is known to have it.
func TestSandboxInterruptHook(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	e.task(t, "boxed", model.StatusActive, true)
	check := func(step string, want bool) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(e.app.Paths.TaskDir("boxed"), ".claude", "settings.json"))
		if err != nil || strings.Contains(string(b), "hook Interrupt") != want {
			t.Errorf("%s: Interrupt hook installed = %v, want %v (%v)", step, !want, want, err)
		}
	}
	const at = "claude\n/home/u/.local/share/claude/versions/"
	fd.harnesses = at + "2.1.335\n"
	s, err := e.app.NewSession(ctx, "boxed", "claude")
	if err != nil {
		t.Fatal(err)
	}
	check("new session", true)
	for _, c := range []struct {
		probe string
		want  bool
	}{{at + "2.1.334\n", false}, {at + "2.1.354\n", true}, {"claude\n", false}} {
		if err := e.app.Store.SetClaudeSessionID(ctx, s.ID, "cid-1", e.app.now()); err != nil {
			t.Fatal(err)
		}
		if s, err = e.app.Store.GetSession(ctx, s.ID); err != nil {
			t.Fatal(err)
		}
		e.tmux(t, "kill-window", "-t", s.TmuxTarget)
		fd.harnesses = c.probe
		if n, err := e.app.Resume(ctx, "boxed"); err != nil || n != 1 {
			t.Fatalf("Resume = %d, %v", n, err)
		}
		check(fmt.Sprintf("resume with %q", c.probe), c.want)
	}
}

func TestAvailableHarnessesHost(t *testing.T) {
	for _, tc := range []struct {
		bins []string
		want []harness.Name
	}{
		{nil, nil},
		{[]string{"claude"}, []harness.Name{harness.Claude}},
		{[]string{"agy"}, []harness.Name{harness.Antigravity}},
		{[]string{"agy", "claude"}, []harness.Name{harness.Claude, harness.Antigravity}},
	} {
		a := &App{LookPath: func(file string) (string, error) {
			for _, b := range tc.bins {
				if b == file {
					return "/bin/" + file, nil
				}
			}
			return "", exec.ErrNotFound
		}}
		got, _, err := a.availableHarnesses(context.Background(), &model.Task{Slug: "t"}, "")
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%v: %v, %v; want %v", tc.bins, got, err, tc.want)
		}
	}
}

// addAgy puts a stub agy (the claude stub: it records argv, env and cwd)
// in the test env's bin.
func addAgy(t *testing.T, e *env) {
	t.Helper()
	bin := filepath.Join(filepath.Dir(e.out), "bin")
	stub, err := os.ReadFile(filepath.Join(bin, "claude"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "agy"), stub, 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestNewSessionHarness: with claude and agy both installed and no choice
// NewSession fails with a ChoiceError before it creates anything; an
// explicit choice or the workspace's preference picks one, which the row
// records and the window runs (named after it, with its instructions file).
func TestNewSessionHarness(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	t.Setenv(harness.EnvVar, "")
	e.task(t, "t", model.StatusActive, true, model.TaskRepo{Name: "docs", Mode: model.ModeRO})
	addAgy(t, e)

	_, err := e.app.NewSession(ctx, "t", "")
	var ce *harness.ChoiceError
	if !errors.As(err, &ce) || !reflect.DeepEqual(ce.Available, []harness.Name{harness.Claude, harness.Antigravity}) {
		t.Fatalf("NewSession = %v, want a ChoiceError", err)
	}
	if _, err := e.app.Open(ctx, "t", ""); !errors.As(err, &ce) {
		t.Fatalf("Open = %v, want a ChoiceError", err)
	}
	if _, err := e.app.OpenNew(ctx, "t", ""); !errors.As(err, &ce) {
		t.Fatalf("OpenNew = %v, want a ChoiceError", err)
	}
	if _, _, err := e.app.OpenOrChoose(ctx, "t", ""); !errors.As(err, &ce) {
		t.Fatalf("OpenOrChoose = %v, want a ChoiceError", err)
	}
	task, _ := e.app.Store.ResolveTask(ctx, "t")
	if ss, _ := e.app.Store.ListSessions(ctx, task.ID); len(ss) != 0 {
		t.Fatalf("sessions created before the choice: %+v", ss)
	}
	if e.app.Tmux.HasSession(ctx, "atl-t") {
		t.Fatal("tmux session created before the choice")
	}

	s, err := e.app.NewSession(ctx, "t", "agy")
	if err != nil {
		t.Fatal(err)
	}
	got := e.session(t, s.ID)
	if got.Harness != "antigravity" || got.Name != fmt.Sprintf("agy-%d", s.ID) {
		t.Fatalf("session %+v", got)
	}
	if name := e.tmux(t, "display-message", "-p", "-t", got.TmuxTarget, "#{window_name}"); name != got.Name {
		t.Errorf("window %q", name)
	}
	want := []string{"--add-dir", filepath.Join(e.app.Paths.TaskDir("t"), ".atl-ro", "docs")}
	if argv := e.argv(t, s.ID); !reflect.DeepEqual(argv, want) {
		t.Errorf("agy argv %q, want %q", argv, want)
	}
	dir := e.app.Paths.TaskDir("t")
	agents, err := os.ReadFile(filepath.Join(dir, "AGENTS.md"))
	if err != nil || !strings.Contains(string(agents), "T t") {
		t.Errorf("AGENTS.md: %q, %v", agents, err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".claude", "settings.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Claude settings written for an Antigravity session: %v", err)
	}

	// The workspace's preference; the flag wins over it.
	t.Setenv(harness.EnvVar, "claude-code")
	if s, err = e.app.NewSession(ctx, "t", ""); err != nil || s.Harness != "claude" || s.Name != fmt.Sprintf("claude-%d", s.ID) {
		t.Fatalf("preferred claude: %+v, %v", s, err)
	}
	if s, err = e.app.NewSession(ctx, "t", "antigravity"); err != nil || s.Harness != "antigravity" {
		t.Fatalf("flag over preference: %+v, %v", s, err)
	}

	// A preference or choice that is not installed is an error (no fallback).
	if err := os.Remove(filepath.Join(filepath.Dir(e.out), "bin", "agy")); err != nil {
		t.Fatal(err)
	}
	t.Setenv(harness.EnvVar, "agy")
	if _, err := e.app.NewSession(ctx, "t", ""); err == nil || !strings.Contains(err.Error(), "agent harness antigravity is not available") {
		t.Fatalf("missing preference: %v", err)
	}
	t.Setenv(harness.EnvVar, "")
	if _, err := e.app.NewSession(ctx, "t", "agy"); err == nil || !strings.Contains(err.Error(), "agy not found (available: claude); looked on PATH: install it there, or choose another with --harness") {
		t.Fatalf("missing choice: %v", err)
	}
	// Only claude: chosen without asking.
	if s, err = e.app.NewSession(ctx, "t", ""); err != nil || s.Harness != "claude" {
		t.Fatalf("only claude: %+v, %v", s, err)
	}
	// Nothing installed.
	if err := os.Remove(filepath.Join(filepath.Dir(e.out), "bin", "claude")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.NewSession(ctx, "t", ""); !errors.Is(err, harness.ErrNone) {
		t.Fatalf("none: %v", err)
	}
}

// TestResumeUsesRecordedHarness: a stopped session is resumed in the
// harness it ran in, whatever is preferred now, and not at all once that
// harness is gone.
func TestResumeUsesRecordedHarness(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.task(t, "t", model.StatusActive, true, model.TaskRepo{Name: "docs", Mode: model.ModeRO})
	addAgy(t, e)
	s, err := e.app.NewSession(ctx, "t", "antigravity")
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, s.ID)
	if err := e.app.Store.SetClaudeSessionID(ctx, s.ID, "conv-1", e.app.now()); err != nil {
		t.Fatal(err)
	}
	// agy keeps the conversation in its config dir (the user's ~/.gemini:
	// the sandbox is off), where OpenSession looks for it.
	putAgyConversation(t, filepath.Join(os.Getenv("HOME"), ".gemini"), "conv-1")
	t.Setenv(harness.EnvVar, "claude") // the preference is for new sessions only

	e.crash(t)
	os.Remove(filepath.Join(e.out, fmt.Sprintf("argv-%d", s.ID)))
	if n, err := e.app.Resume(ctx, "t"); err != nil || n != 1 {
		t.Fatalf("Resume = %d, %v", n, err)
	}
	want := []string{"--resume", "conv-1", "--add-dir", filepath.Join(e.app.Paths.TaskDir("t"), ".atl-ro", "docs")}
	if argv := e.argv(t, s.ID); !reflect.DeepEqual(argv, want) {
		t.Errorf("resumed argv %q, want %q", argv, want)
	}
	got := e.session(t, s.ID)
	if got.Harness != "antigravity" || got.Name != fmt.Sprintf("agy-%d", s.ID) || got.State != model.StateIdle {
		t.Fatalf("resumed %+v", got)
	}
	if name := e.tmux(t, "display-message", "-p", "-t", got.TmuxTarget, "#{window_name}"); name != got.Name {
		t.Errorf("window %q", name)
	}

	// Through OpenSession too, once ended.
	e.crash(t)
	if err := e.app.Store.SetSessionState(ctx, s.ID, model.StateEnded, e.app.now()); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(e.out, fmt.Sprintf("argv-%d", s.ID)))
	if _, err := e.app.OpenSession(ctx, "t", s.ID); err != nil {
		t.Fatal(err)
	}
	if argv := e.argv(t, s.ID); !reflect.DeepEqual(argv, want) {
		t.Errorf("OpenSession argv %q, want %q", argv, want)
	}

	// agy is not where atl looks (its PATH) but on the window's: with the
	// sandbox off a resume does not ask atl's PATH (crash recovery must not
	// fail on it), and the window runs agy.
	e.crash(t)
	bin := filepath.Join(filepath.Dir(e.out), "bin")
	winBin := t.TempDir()
	if err := os.Rename(filepath.Join(bin, "agy"), filepath.Join(winBin, "agy")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", winBin+string(os.PathListSeparator)+os.Getenv("PATH")) // the next tmux server's
	if _, err := e.app.lookPath("agy"); err == nil {
		t.Fatal("atl finds agy")
	}
	os.Remove(filepath.Join(e.out, fmt.Sprintf("argv-%d", s.ID)))
	if n, err := e.app.Resume(ctx, "t"); n != 1 || err != nil {
		t.Fatalf("Resume with agy on the window's PATH only = %d, %v", n, err)
	}
	if argv := e.argv(t, s.ID); !reflect.DeepEqual(argv, want) {
		t.Errorf("resumed argv %q, want %q", argv, want)
	}

	// agy is gone altogether: the session is not resumed in claude; the
	// window fails, and the session stays stopped (resumable). The window's
	// agy fails as "command not found" does rather than being removed, so an
	// agy on the PATH of the machine the tests run on is not run instead.
	e.crash(t)
	if err := os.WriteFile(filepath.Join(winBin, "agy"), []byte("#!/bin/sh\nexit 127\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The window dies at once, but atl tags it right after tmux made it: on
	// a loaded machine the tag could come first. atl's tmux tags only once
	// the window is gone, as it is on an idle one.
	tagAfterExit(t)
	n, err := e.app.Resume(ctx, "t")
	if n != 0 || err == nil || !strings.Contains(err.Error(), "exited before it could be tagged") {
		t.Fatalf("Resume without agy = %d, %v", n, err)
	}
	if st := e.session(t, s.ID).State; st != model.StateStopped {
		t.Errorf("state %s, want stopped", st)
	}
}

// tagAfterExit puts a tmux in front of the real one on PATH (atl's tmux
// client looks it up there on each call) that, before it tags a window
// (set-option of tmux.TagOption), waits up to 10 s for the window to be
// gone: a window whose command fails at once is then never tagged, however
// loaded the machine.
func tagAfterExit(t *testing.T) {
	t.Helper()
	real, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := `#!/bin/sh
tag= prev= target= sock=
for a do
	case $a in ` + tmux.TagOption + `) tag=1 ;; esac
	case $prev in -t) target=$a ;; -L) sock=$a ;; esac
	prev=$a
done
if [ -n "$tag" ]; then
	i=0
	while [ $i -lt 1000 ] && '` + real + `' -L "$sock" list-panes -t "$target" >/dev/null 2>&1; do
		sleep 0.01
		i=$((i + 1))
	done
fi
exec '` + real + `' "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestHarnessOnProjectPath: with the sandbox off, a new session finds a
// harness on the PATH the project sets for its sessions, not only on atl's.
func TestHarnessOnProjectPath(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	t.Setenv(harness.EnvVar, "")
	projBin := t.TempDir()
	task := projectPathTask(t, e, projBin, projBin+":"+os.Getenv("PATH"))
	got, _, err := e.app.availableHarnesses(ctx, task, "")
	if err != nil || !reflect.DeepEqual(got, []harness.Name{harness.Claude, harness.Antigravity}) {
		t.Fatalf("available %v, %v", got, err)
	}
	s, err := e.app.NewSession(ctx, "shopt", "agy")
	if err != nil || s.Harness != "antigravity" {
		t.Fatalf("NewSession = %+v, %v", s, err)
	}
	e.argv(t, s.ID) // the project's agy ran
}

// projectPathTask creates task shopt of project shop, whose [env] sets
// PATH to path, with a stub agy (the claude stub) in projBin.
func projectPathTask(t *testing.T, e *env, projBin, path string) *model.Task {
	t.Helper()
	stub, err := os.ReadFile(filepath.Join(filepath.Dir(e.out), "bin", "claude"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projBin, "agy"), stub, 0o755); err != nil {
		t.Fatal(err)
	}
	pf := e.app.Paths.ProjectFile("shop")
	if err := os.MkdirAll(filepath.Dir(pf), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pf, []byte("[env]\nPATH = \""+path+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	task := &model.Task{Slug: "shopt", Title: "shopt", Status: model.StatusActive, Branch: "atl/shopt", Project: "shop"}
	if err := e.app.Store.CreateTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.app.Paths.TaskDir("shopt"), 0o755); err != nil {
		t.Fatal(err)
	}
	return task
}

// TestHarnessNotOnProjectPath: with the sandbox off and a project that
// sets PATH, a harness only on atl's PATH is not available, as the window
// looks it up on the project's PATH only: choosing it is refused, saying
// where atl looked, before a window is started that could not run it.
func TestHarnessNotOnProjectPath(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	t.Setenv(harness.EnvVar, "")
	projBin := t.TempDir()
	task := projectPathTask(t, e, projBin, projBin) // claude is on atl's PATH only
	got, _, err := e.app.availableHarnesses(ctx, task, "")
	if err != nil || !reflect.DeepEqual(got, []harness.Name{harness.Antigravity}) {
		t.Fatalf("available %v, %v; want only antigravity", got, err)
	}
	_, err = e.app.NewSession(ctx, "shopt", "claude")
	if !errors.Is(err, harness.ErrNotAvailable) || !strings.Contains(err.Error(), "looked on the PATH project shop sets") {
		t.Fatalf("NewSession claude = %v, want ErrNotAvailable on the project's PATH", err)
	}
	if ss, err := e.app.Store.ListSessions(ctx, task.ID); err != nil || len(ss) != 0 {
		t.Fatalf("sessions %+v, %v; want none", ss, err)
	}
}

// TestSelectHarnessValidates: an unknown choice or preference is refused
// before the task's container is started, naming $ATL_HARNESS when the
// preference is the user's variable rather than atelier.toml's.
func TestSelectHarnessValidates(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	task := e.task(t, "boxed", model.StatusActive, true)
	t.Setenv(harness.EnvVar, "gemini")
	_, err := e.app.NewSession(ctx, "boxed", "")
	if err == nil || !strings.HasPrefix(err.Error(), "$ATL_HARNESS: unknown agent harness \"gemini\"") {
		t.Fatalf("unknown $ATL_HARNESS: %v", err)
	}
	if len(fd.find("run")) != 0 || len(fd.find("exec")) != 0 {
		t.Fatalf("the container was started for an unknown harness: %q", fd.calls)
	}
	if _, err := e.app.NewSession(ctx, "boxed", "codex"); err == nil || !strings.HasPrefix(err.Error(), "requested harness: unknown agent harness \"codex\"") {
		t.Fatalf("unknown --harness: %v", err)
	}
	// From atelier.toml: named so.
	e.app.Workspace = &workspace.Applied{Workspace: &workspace.Workspace{Name: "w"},
		Settings: []workspace.Setting{{Key: "harness", Var: harness.EnvVar, Value: "gemini", Source: workspace.FromFile}}}
	if _, err := e.app.selectHarness(ctx, task, ""); err == nil || !strings.Contains(err.Error(), "harness in atelier.toml") {
		t.Fatalf("unknown atelier.toml harness: %v", err)
	}
	e.app.Workspace.Settings[0].Source = workspace.FromEnv
	if _, err := e.app.selectHarness(ctx, task, ""); err == nil || !strings.HasPrefix(err.Error(), "$ATL_HARNESS:") {
		t.Fatalf("unknown harness from the environment: %v", err)
	}
	if len(fd.find("run")) != 0 {
		t.Fatalf("the container was started: %q", fd.calls)
	}
}

// TestSandboxHarnessDetection: with the sandbox on, the harnesses are
// looked for in the task's container (one docker exec), and a choice is
// asked for before any session exists.
func TestSandboxHarnessDetection(t *testing.T) {
	e, fd := sandboxEnv(t)
	t.Setenv("GEMINI_API_KEY", "test-key") // logged in: ready
	ctx := context.Background()
	t.Setenv(harness.EnvVar, "")
	e.task(t, "boxed", model.StatusActive, true)
	addAgy(t, e)
	fd.harnesses = "claude\nagy\n"
	_, err := e.app.NewSession(ctx, "boxed", "")
	var ce *harness.ChoiceError
	if !errors.As(err, &ce) {
		t.Fatalf("NewSession = %v, want a ChoiceError", err)
	}
	task, _ := e.app.Store.ResolveTask(ctx, "boxed")
	if ss, _ := e.app.Store.ListSessions(ctx, task.ID); len(ss) != 0 {
		t.Fatalf("sessions created before the choice: %+v", ss)
	}
	probes := 0
	for _, c := range fd.find("exec") {
		if c[1] == fakeContainerID && slices.Contains(c, harnessProbe) {
			probes++
		}
	}
	if probes != 1 {
		t.Fatalf("%d probes in the task container: %q", probes, fd.calls)
	}

	fd.harnesses = "agy"
	s, err := e.app.NewSession(ctx, "boxed", "")
	if err != nil || s.Harness != "antigravity" {
		t.Fatalf("only agy: %+v, %v", s, err)
	}
	if argv := e.argv(t, s.ID); strings.Join(argv, "") != "" {
		t.Errorf("agy argv %q", argv)
	}
	if cmd := e.tmux(t, "display-message", "-p", "-t", s.TmuxTarget, "#{pane_start_command}"); !strings.Contains(cmd, "atl-exec /bin/sh -c") || !strings.Contains(cmd, " atl-agy /run/atl/bin/atl agy") {
		t.Errorf("window command %q", cmd)
	}
	fd.harnesses = "claude"
	if _, err := e.app.NewSession(ctx, "boxed", "agy"); err == nil || !strings.Contains(err.Error(), "agy not found (available: claude); looked in the task's container (image ") || !strings.HasSuffix(err.Error(), " image build --agents claude,antigravity`, or choose another with --harness") {
		t.Fatalf("agy not in the image: %v", err)
	}
	// The image was rebuilt with agy, but the container, kept for the
	// session that runs in it, predates that: restart the task, no rebuild.
	fd.oldImage, fd.imageHarnesses = true, "claude\nagy"
	_, err = e.app.NewSession(ctx, "boxed", "agy")
	if err == nil || !strings.Contains(err.Error(), "agy not found (available: claude); looked in the task's container (image task-image): "+
		"the container predates the current task-image, which has it: restart the task onto it with `atl restart boxed` (S in the TUI), or choose another with --harness") {
		t.Fatalf("agy in the rebuilt image only: %v", err)
	}
	if !fd.oldImage {
		t.Fatal("the container was replaced under a running session")
	}
	// Not in the rebuilt image either: rebuild.
	fd.imageHarnesses = "claude"
	if _, err := e.app.NewSession(ctx, "boxed", "agy"); err == nil || strings.Contains(err.Error(), "restart") || !strings.Contains(err.Error(), "image build") {
		t.Fatalf("agy in no image: %v", err)
	}
	// A session of a harness the container lacks is resumed after a
	// restart too.
	stopped := &model.Session{TaskID: task.ID, State: model.StateStopped, ClaudeSessionID: "conv-9", Harness: "antigravity"}
	if err := e.app.Store.CreateSession(ctx, stopped); err != nil {
		t.Fatal(err)
	}
	putAgyConversation(t, e.app.Paths.AgyDir("boxed"), "conv-9")
	fd.imageHarnesses = "claude\nagy"
	if _, err := e.app.OpenSession(ctx, "boxed", stopped.ID); err == nil || !strings.Contains(err.Error(), "is no longer found in the task's container, which predates the current task-image that has it: "+
		"restart the task onto it with `atl restart boxed` (S in the TUI), then resume the session") {
		t.Fatalf("resume in a container older than the image: %v", err)
	}
	fd.oldImage = false
	fd.harnesses = " "
	if _, err := e.app.NewSession(ctx, "boxed", ""); !errors.Is(err, harness.ErrNone) {
		t.Fatalf("none in the image: %v", err)
	}
}

func TestHostHarnessChecks(t *testing.T) {
	missing := func(name string) Check { return fail(name, "not found on PATH") }
	found := func(name string) Check { return pass(name, "1.0") }
	for _, tc := range []struct {
		name         string
		claude, agy  Check
		claudeOK     bool
		claudeWarn   bool
		agyOK        bool
		claudeDetail string
	}{
		{"claude only", found("claude"), missing("agy"), true, false, true, "1.0"},
		{"agy only", missing("claude"), found("agy"), true, true, true, "sessions run Antigravity"},
		{"both", found("claude"), found("agy"), true, false, true, "1.0"},
		{"none", missing("claude"), missing("agy"), false, false, true, "not found on PATH"},
		{"agy broken", found("claude"), fail("agy", "agy --version: exit status 1"), true, false, false, "1.0"},
	} {
		c, a := hostHarnessChecks(tc.claude, tc.agy)
		if c.OK != tc.claudeOK || c.Warn != tc.claudeWarn || a.OK != tc.agyOK || !strings.Contains(c.Detail, tc.claudeDetail) {
			t.Errorf("%s: claude %+v, agy %+v", tc.name, c, a)
		}
	}
}

// TestAgyResumeOptionLikeID: a conversation id that starts with "-" (it
// comes from a hook, so from the task) is not resumed: as agy's separate
// --resume argument it would be an option. Nothing is started.
func TestAgyResumeOptionLikeID(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.task(t, "t", model.StatusActive, true)
	addAgy(t, e)
	s, err := e.app.NewSession(ctx, "t", "agy")
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, s.ID)
	if err := e.app.Store.SetClaudeSessionID(ctx, s.ID, "--dangerously-skip", e.app.now()); err != nil {
		t.Fatal(err)
	}
	e.crash(t)
	os.Remove(filepath.Join(e.out, fmt.Sprintf("argv-%d", s.ID)))
	n, err := e.app.Resume(ctx, "t")
	if n != 0 || err == nil || !strings.Contains(err.Error(), `conversation id "--dangerously-skip" looks like an option`) {
		t.Fatalf("Resume = %d, %v", n, err)
	}
	if e.app.Tmux.HasSession(ctx, "atl-t") {
		t.Error("a window was started")
	}
	if st := e.session(t, s.ID).State; st != model.StateStopped {
		t.Errorf("state %s, want stopped", st)
	}
}

// TestRebuildAgents: the "not available" hint rebuilds the image with
// what it has plus what was asked, Claude Code when that is nothing.
func TestRebuildAgents(t *testing.T) {
	agy, _ := harness.Get("agy")
	claude, _ := harness.Get("claude")
	for _, c := range []struct {
		avail []harness.Name
		asked harness.Harness
		want  string
	}{
		{[]harness.Name{harness.Claude}, agy, "claude,antigravity"},
		{[]harness.Name{harness.Antigravity}, claude, "claude,antigravity"},
		{nil, agy, "antigravity"},
		{nil, nil, "claude"},
		{[]harness.Name{harness.Antigravity}, nil, "antigravity"},
	} {
		if got := HarnessList(rebuildAgents(c.avail, c.asked)); got != c.want {
			t.Errorf("rebuildAgents(%v, %v) = %s, want %s", c.avail, c.asked, got, c.want)
		}
	}
}

// TestNewSessionReadiness: a new session picks among the ready harnesses,
// installed in the task's container and logged in (as atl harness ls
// says), asking (AskHarness) whenever several are, the default only
// preselected; with nobody to ask the default is used. Readiness costs
// no version probe container.
func TestNewSessionReadiness(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	t.Setenv(harness.EnvVar, "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("AGY_ADC_AUTH", "")
	e.task(t, "boxed", model.StatusActive, true)
	addAgy(t, e)
	fd.harnesses = "claude\nagy\n"
	fd.imageAgy = true

	// agy is installed but not logged in: Claude Code is the only ready
	// one, taken without asking even by a caller that asks.
	e.app.AskHarness = true
	s, err := e.app.NewSession(ctx, "boxed", "")
	if err != nil || s.Harness != "claude" {
		t.Fatalf("only claude ready: %+v, %v", s, err)
	}
	_, err = e.app.NewSession(ctx, "boxed", "agy")
	if !errors.Is(err, harness.ErrNotLoggedIn) || !strings.Contains(err.Error(), "`atl harness login antigravity`") {
		t.Fatalf("agy not logged in: %v", err)
	}
	// A default not ready does not block a caller that asks: the choice
	// of the one ready, the default shown as not ready...
	t.Setenv(harness.EnvVar, "agy")
	var ce *harness.ChoiceError
	_, err = e.app.NewSession(ctx, "boxed", "")
	if !errors.As(err, &ce) || ce.Unavailable != harness.Antigravity || ce.Default != "" ||
		!reflect.DeepEqual(ce.Available, []harness.Name{harness.Claude}) ||
		!reflect.DeepEqual(ce.Unready, []harness.Unready{{Name: harness.Antigravity, Why: harness.WhyNotLoggedIn}}) {
		t.Fatalf("default not ready, asking caller: %v (%+v)", err, ce)
	}
	// ...but blocks with nobody to ask.
	e.app.AskHarness = false
	if _, err = e.app.NewSession(ctx, "boxed", ""); !errors.Is(err, harness.ErrNotLoggedIn) || errors.As(err, &ce) {
		t.Fatalf("default not ready, nobody to ask: %v", err)
	}
	// Claude Code the default and not logged in: no login check before
	// the container when the user can be asked past it.
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv(harness.EnvVar, "claude")
	if _, err = e.app.NewSession(ctx, "boxed", ""); !errors.Is(err, harness.ErrNotLoggedIn) || !strings.Contains(err.Error(), "atl harness login claude") {
		t.Fatalf("claude default not logged in, nobody to ask: %v", err)
	}
	e.app.AskHarness = true
	if _, err = e.app.NewSession(ctx, "boxed", ""); !errors.As(err, &ce) || ce.Unavailable != harness.Claude ||
		!reflect.DeepEqual(ce.Available, []harness.Name{harness.Antigravity}) {
		t.Fatalf("claude default not logged in, asking caller: %v", err)
	}
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", testToken)
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv(harness.EnvVar, "")

	// Both ready: a caller that asks gets the choice, the default
	// preselected...
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv(harness.EnvVar, "agy")
	_, err = e.app.NewSession(ctx, "boxed", "")
	if !errors.As(err, &ce) || ce.Default != harness.Antigravity || !reflect.DeepEqual(ce.Available, []harness.Name{harness.Claude, harness.Antigravity}) {
		t.Fatalf("asking caller: %v, want a ChoiceError preselecting antigravity", err)
	}
	// ...and none without a default.
	t.Setenv(harness.EnvVar, "")
	if _, err = e.app.NewSession(ctx, "boxed", ""); !errors.As(err, &ce) || ce.Default != "" {
		t.Fatalf("asking caller, no default: %v", err)
	}
	// Nobody to ask: the default, else an error naming how to set one.
	e.app.AskHarness = false
	t.Setenv(harness.EnvVar, "agy")
	if s, err = e.app.NewSession(ctx, "boxed", ""); err != nil || s.Harness != "antigravity" {
		t.Fatalf("default with nobody to ask: %+v, %v", s, err)
	}
	t.Setenv(harness.EnvVar, "")
	if _, err = e.app.NewSession(ctx, "boxed", ""); !errors.As(err, &ce) || !strings.Contains(err.Error(), "--harness") {
		t.Fatalf("no default, nobody to ask: %v", err)
	}
	for _, c := range fd.calls {
		if slices.Contains(c, harnessVersionProbe) {
			t.Fatalf("a version probe at a session start: %q", c)
		}
	}
}

// TestExpiredTokenReady: a stored Claude Code token over a year old has
// probably expired, but only Anthropic knows: it still counts as logged in
// (ready: a new session takes it), and atl harness ls, the session start,
// the setup checklist and doctor all warn instead.
func TestExpiredTokenReady(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	t.Setenv(harness.EnvVar, "")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	e.task(t, "boxed", model.StatusActive, true)
	fd.harnesses = "claude\n"
	now := time.Now()
	for _, c := range []struct {
		age   time.Duration
		warn  bool       // the session start and atl harness ls warn
		setup SetupState // the setup checklist's token item
		level string     // doctor's claude token check
	}{
		{10 * 24 * time.Hour, false, SetupOK, "ok"},
		{340 * 24 * time.Hour, false, SetupWarn, "warn"},
		{400 * 24 * time.Hour, true, SetupWarn, "warn"},
	} {
		e.app.Now = func() time.Time { return now.Add(-c.age) }
		if err := e.app.StoreToken(storedTestToken); err != nil {
			t.Fatal(err)
		}
		e.app.Now = func() time.Time { return now }
		login, ok := e.app.HarnessLogin(harness.Claude)
		if !ok || strings.Contains(login, "expired?") != c.warn {
			t.Errorf("age %v: HarnessLogin = %q, %v", c.age, login, ok)
		}
		if err := e.app.harnessLoginErr(harness.Claude); err != nil {
			t.Errorf("age %v: not ready: %v", c.age, err)
		}
		if w := e.app.claudeTokenWarning(); (w != "") != c.warn || (c.warn && !strings.Contains(w, "harness login claude")) {
			t.Errorf("age %v: warning %q", c.age, w)
		}
		// Every surface agrees: none says missing or fails while it is ready.
		if item := e.app.setupTokenItem("", "atl"); item.State != c.setup {
			t.Errorf("age %v: setup %+v", c.age, item)
		}
		if chk := e.app.checkClaudeToken(); chk.Level() != c.level {
			t.Errorf("age %v: doctor %s %q", c.age, chk.Level(), chk.Detail)
		}
	}
	var out strings.Builder
	e.app.Out = &out
	if s, err := e.app.NewSession(ctx, "boxed", ""); err != nil || s.Harness != "claude" {
		t.Fatalf("expired token: %+v, %v", s, err)
	}
	if !strings.Contains(out.String(), "warning: the Claude Code token stored on") {
		t.Errorf("no warning at the session start: %q", out.String())
	}
}
