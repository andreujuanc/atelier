package tui

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
)

// harnessReport is a workspace with its own image: Claude Code ready and
// the default, Antigravity installed but not logged in; one task on an
// older image.
func harnessReport() *app.HarnessReport {
	return &app.HarnessReport{Sandbox: true, Image: "atelier-task-me", Present: true, Managed: true,
		Default: harness.Claude, DefaultFrom: "atelier.toml", Stale: []string{"gamma"},
		Harnesses: []app.HarnessInfo{
			{Name: harness.Claude, State: app.HarnessReady, Enabled: true, Installed: true, Version: "2.1.0 (Claude Code)",
				LoggedIn: true, Login: "stored token (2026-01-02)", Default: true},
			{Name: harness.Antigravity, State: app.HarnessNotLoggedIn, Enabled: true, Installed: true, Version: "1.4.2"},
		}}
}

// harnessesTest is a TUI on fb with the Harnesses screen open, the atl
// commands it runs recorded in ran.
func harnessesTest(t *testing.T, fb *fakeBackend) (m *Model, ran *[]string) {
	t.Helper()
	m, _ = newTest(t, fb)
	var cmds []string
	m.atlCmd = func(args ...string) *exec.Cmd {
		cmds = append(cmds, strings.Join(args, " "))
		return exec.Command("true")
	}
	key(m, "H")
	if m.mode != modeHarnesses {
		t.Fatalf("H: mode %v", m.mode)
	}
	return m, &cmds
}

// TestHarnessesScreen: H opens the screen: a row per supported harness
// with its status, version (asked second), login and the default; the
// image; the tasks on an older image; the keys. It fits every size, and
// esc closes it.
func TestHarnessesScreen(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), harnesses: harnessReport()}
	m, _ := harnessesTest(t, fb)
	if fb.count("HarnessReport") != 2 || fb.calls[len(fb.calls)-2].args[0] != false || fb.last("HarnessReport").args[0] != true {
		t.Fatalf("reports asked: %+v", fb.calls)
	}
	v := checkView(t, m, 120, 40)
	for _, want := range []string{"Harnesses", "image atelier-task-me (the workspace's own)",
		"Claude Code (claude)", "ready  default", "version 2.1.0 (Claude Code) · login stored token (2026-01-02)",
		"Antigravity (agy)", "not logged in", "version 1.4.2 · login no",
		"default claude (atelier.toml): preselected for new sessions", "1 task(s) on an older image: gamma  S restarts them",
		"a add", "x rm", "l login", "c config", "d default", "u update", "b build", "S restart", "r refresh", "esc back"} {
		if !strings.Contains(v, want) {
			t.Errorf("no %q in\n%s", want, v)
		}
	}
	for _, size := range [][2]int{{80, 24}, {50, 14}, {30, 10}, {12, 6}} {
		m.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		checkView(t, m, size[0], size[1])
	}
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	// Every key visible at 80 columns, on two lines: in the box and in the
	// help under the status line.
	if v := checkView(t, m, 80, 24); strings.Count(v, "a add  x rm  l login  c config  d default  u update  b build  S restart") != 2 ||
		strings.Count(v, "r refresh  esc back") != 2 || !strings.Contains(v, "Antigravity (agy)") || !strings.Contains(v, "gamma  S restarts them") {
		t.Errorf("80x24:\n%s", v)
	}
	key(m, "esc")
	if m.mode != modeNormal {
		t.Errorf("esc: %v", m.mode)
	}

	// Before the report: checking; a failed one says why.
	fb.harnessErr = errors.New("docker: daemon gone")
	m.harnesses = nil
	key(m, "H")
	if v := plainView(m); !strings.Contains(v, "✗ docker: daemon gone") {
		t.Errorf("failed report:\n%s", v)
	}
}

// TestHarnessesScreenStates: the image line for a legacy, custom or
// missing image, and with the sandbox off (no image keys then); a
// default from $ATL_HARNESS says it overrides atelier.toml.
func TestHarnessesScreenStates(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(r *app.HarnessReport)
		want []string
		not  []string
	}{
		{"legacy", func(r *app.HarnessReport) { r.Image, r.Legacy, r.Own = "atelier-task", true, "atelier-task-me" },
			[]string{"image atelier-task (shared legacy image; b moves it to atelier-task-me)"}, nil},
		{"custom", func(r *app.HarnessReport) { r.Image, r.Custom, r.Managed = "corp/dev", true, false },
			[]string{"image corp/dev (user-managed: [sandbox] image; atl does not build it)"}, nil},
		{"missing", func(r *app.HarnessReport) { r.Present = false },
			[]string{"image atelier-task-me (not built: b builds it)"}, nil},
		{"sandbox off", func(r *app.HarnessReport) { *r = app.HarnessReport{Harnesses: r.Harnesses} },
			[]string{"sandbox off ($ATL_SANDBOX=off): sessions run the harnesses on PATH", "no default: new sessions ask when several are ready", "d default", "c config"},
			[]string{"b build", "x rm", "S restart", "u update"}},
		{"token warning", func(r *app.HarnessReport) {
			r.Harnesses[0].Warning = "the Claude Code token stored on 2025-01-02 is over a year old"
		},
			[]string{"! the Claude Code token stored on 2025-01-02 is over a year old"}, nil},
		{"env default", func(r *app.HarnessReport) { r.DefaultFrom = "$ATL_HARNESS" },
			[]string{"default claude: $ATL_HARNESS in your environment overrides atelier.toml"}, nil},
	} {
		r := harnessReport()
		c.edit(r)
		m, _ := harnessesTest(t, &fakeBackend{harnesses: r})
		v := checkView(t, m, 120, 40)
		for _, want := range c.want {
			if !strings.Contains(v, want) {
				t.Errorf("%s: no %q in\n%s", c.name, want, v)
			}
		}
		for _, not := range c.not {
			if strings.Contains(v, not) {
				t.Errorf("%s: %q in\n%s", c.name, not, v)
			}
		}
	}
}

// TestHarnessesScreenActions: add, remove, build, update and log in run the atl
// commands on the terminal for the harness under the cursor (add,
// remove and build only when the app allows them: its refusal is shown
// instead); back from one the screen, the setup and the default are
// asked again.
func TestHarnessesScreenActions(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), harnesses: harnessReport()}
	m, ran := harnessesTest(t, fb)
	synced := 0
	m.syncDefault = func() error { synced++; return nil }
	for _, k := range []string{"a", "x", "l", "b", "u"} {
		key(m, k)
	}
	key(m, "down")
	key(m, "a")
	key(m, "x")
	key(m, "l")
	want := []string{"harness add claude", "harness rm claude", "harness login claude", "image build", "harness update",
		"harness add antigravity", "harness rm antigravity", "harness login antigravity"}
	if strings.Join(*ran, "|") != strings.Join(want, "|") || fb.count("CheckManagedImage") != 6 {
		t.Fatalf("ran %q, %d checks", *ran, fb.count("CheckManagedImage"))
	}
	if m.mode != modeHarnesses {
		t.Fatalf("mode %v", m.mode)
	}

	// Back from the terminal: reported, the default taken, both asked
	// again.
	reports, setups := fb.count("HarnessReport"), fb.setupCalls
	_, cmd := m.Update(execDoneMsg{op: "harness"})
	drain(m, cmd)
	if !m.statusOK || m.status != "atl harness login antigravity finished" || synced != 1 ||
		fb.count("HarnessReport") != reports+2 || fb.setupCalls != setups+1 || m.mode != modeHarnesses {
		t.Errorf("after: %q synced %d, %d reports, %d setups, mode %v", m.status, synced, fb.count("HarnessReport")-reports, fb.setupCalls-setups, m.mode)
	}

	// Refused by the app: said, nothing run; log in is still offered.
	fb.managedErr = errors.New("the workspace's task image corp/dev is a user-managed image ([sandbox] image)")
	n := len(*ran)
	for _, k := range []string{"a", "x", "u", "b"} {
		key(m, k)
		if len(*ran) != n || !m.statusErr || !strings.Contains(m.status, "user-managed image") {
			t.Errorf("%s refused: ran %q, status %q", k, *ran, m.status)
		}
	}
	if !strings.HasPrefix(m.status, "atl image build: ") {
		t.Errorf("refusal names the command: %q", m.status)
	}
	key(m, "l")
	if len(*ran) != n+1 {
		t.Errorf("l refused: %q", *ran)
	}
	key(m, "r")
	if fb.count("HarnessReport") != reports+4 {
		t.Errorf("r: %d reports", fb.count("HarnessReport")-reports)
	}
}

// TestHarnessesScreenDefault: d makes the harness under the cursor the
// default (shown at once), or removes the default when it is it already;
// no workspace, no saving.
func TestHarnessesScreenDefault(t *testing.T) {
	fb := &fakeBackend{harnesses: harnessReport()}
	m, _ := harnessesTest(t, fb)
	var saved []string
	m.saveHarness = func(name string) error { saved = append(saved, name); return nil }
	key(m, "down")
	msg := press(m, "d")()
	if len(saved) != 1 || saved[0] != "antigravity" {
		t.Fatalf("d on antigravity: %v", saved)
	}
	m.Update(msg)
	if r := m.harnesses.report; r.Default != harness.Antigravity || !r.Info(harness.Antigravity).Default || r.Info(harness.Claude).Default ||
		!strings.Contains(m.status, "default harness: Antigravity (agy)") {
		t.Errorf("not shown at once: %+v %q", r, m.status)
	}
	key(m, "up")
	m.harnesses.report = harnessReport() // claude is the default
	key(m, "d")
	if len(saved) != 2 || saved[1] != "" || !strings.Contains(m.status, "no default harness") {
		t.Fatalf("d on the default: %v %q", saved, m.status)
	}
	m.saveHarness = nil
	key(m, "d")
	if !strings.Contains(m.status, "no workspace is active") {
		t.Errorf("no workspace: %q", m.status)
	}
}

// TestHarnessesScreenRestart: S with one task on an older image asks as
// S on that task does (and waits for it the same way); with several it
// asks, then runs atl restart --stale on the terminal; with none it says
// so. Cancelled, either question is back on the screen.
func TestHarnessesScreenRestart(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), harnesses: harnessReport(), setup: claudeNoToken()}
	m, ran := harnessesTest(t, fb)
	key(m, "S")
	if m.mode != modeAsk || m.ask == nil || m.ask.title != "Restart task" || !strings.Contains(strings.Join(m.ask.text, " "), "Restart gamma?") {
		t.Fatalf("S, one stale: %v %+v", m.mode, m.ask)
	}
	key(m, "esc")
	if m.mode != modeHarnesses || fb.count("RestartTask") != 0 || !strings.Contains(m.status, "restart of gamma cancelled") {
		t.Fatalf("esc, one stale: %v %q", m.mode, m.status)
	}
	key(m, "S")
	key(m, "y")
	if c := fb.last("RestartTask"); c == nil || c.args[0] != "gamma" || m.mode != modeNormal {
		t.Fatalf("restart: %v %+v", m.mode, fb.calls)
	}

	fb.harnesses.Stale = []string{"alpha", "gamma"}
	key(m, "H")
	key(m, "S")
	if m.mode != modeAsk || m.ask.title != "Restart tasks" || !strings.Contains(strings.Join(m.ask.text, " "), "alpha, gamma") {
		t.Fatalf("S, several: %v %+v", m.mode, m.ask)
	}
	key(m, "esc")
	if m.mode != modeHarnesses || len(*ran) != 0 {
		t.Fatalf("esc: %v %q", m.mode, *ran)
	}
	key(m, "S")
	key(m, "y")
	if strings.Join(*ran, "|") != "restart --stale" || m.mode != modeHarnesses {
		t.Fatalf("y: %q %v", *ran, m.mode)
	}

	fb.harnesses.Stale = nil
	key(m, "r")
	key(m, "S")
	if m.mode != modeHarnesses || !strings.Contains(m.status, "nothing to restart") {
		t.Errorf("S, none: %v %q", m.mode, m.status)
	}
}

// TestHarnessesScreenRestartOne: S on the screen opened from the setup
// view (g), cancelled, is back on the screen, then esc in the setup
// view; yes closes the screen and cancels its refresh (a report still in
// flight asks for no versions), and waits in the restart dialog while
// things run in the task.
func TestHarnessesScreenRestartOne(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), harnesses: harnessReport(), setup: claudeNoToken()}
	m, _ := newTest(t, fb)
	key(m, "g")
	key(m, "H")
	key(m, "S")
	key(m, "n")
	if m.mode != modeHarnesses {
		t.Fatalf("n: %v", m.mode)
	}
	key(m, "esc")
	if m.mode != modeSetup {
		t.Fatalf("esc: %v", m.mode)
	}

	key(m, "H")
	quick := press(m, "r") // in flight
	ctx := m.harnesses.ctx
	fb.addBusy = func() []string { return []string{"npm run dev"} }
	key(m, "S")
	key(m, "y")
	if ctx.Err() == nil {
		t.Errorf("y: the refresh in flight not cancelled")
	}
	if m.mode != modeRestart || m.restart == nil || !m.restart.plain {
		t.Fatalf("y, busy: %v %+v", m.mode, m.restart)
	}
	msg := quick()
	reports := fb.count("HarnessReport")
	if _, cmd := m.Update(msg); cmd != nil {
		drain(m, cmd)
		t.Errorf("the quick report of the closed screen asked for more (%d report(s))", fb.count("HarnessReport")-reports)
	}
}

// TestHarnessKeysGone: I and T no longer do anything in the task list;
// H opens the Harnesses screen.
func TestHarnessKeysGone(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), harnesses: harnessReport(), setup: freshSetup()}
	m, _ := newTest(t, fb)
	for _, k := range []string{"I", "T"} {
		key(m, k)
		if m.mode != modeNormal || fb.count("HarnessReport") != 0 {
			t.Errorf("%s: mode %v", k, m.mode)
		}
	}
	key(m, "H")
	if m.mode != modeHarnesses {
		t.Errorf("H: %v", m.mode)
	}
	key(m, "H")
	if m.mode != modeNormal {
		t.Errorf("H again: %v", m.mode)
	}
}

// TestHarnessesScreenCancel: each refresh has its own context; a new
// refresh, or closing the screen, cancels the one before, so its probe
// containers do not pile up.
func TestHarnessesScreenCancel(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), harnesses: harnessReport()}
	m, _ := harnessesTest(t, fb)
	s := m.harnesses
	s.ctx, s.cancel = context.WithCancel(context.Background()) // as if one were in flight
	first := s.ctx
	key(m, "r")
	if first.Err() == nil || s.ctx == first {
		t.Fatalf("r: the refresh before not cancelled")
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	second := s.ctx
	key(m, "esc")
	if second.Err() == nil || m.mode != modeNormal {
		t.Fatalf("esc: the refresh in flight not cancelled (mode %v)", m.mode)
	}
}

// TestHarnessesScreenConfig: c opens the settings form of the harness
// under the cursor, filled from atelier.toml (args and env shell-quoted);
// tab and enter move, enter on the last field saves what the fields say
// (split as a shell would) through the app; a refusal, or a line that
// does not split, stays in the form; esc leaves it unchanged. It fits
// 80x24 with its keys.
func TestHarnessesScreenConfig(t *testing.T) {
	fb := &fakeBackend{harnesses: harnessReport(), settings: map[harness.Name]harness.Settings{
		harness.Antigravity: {Model: "gemini-3-pro", Args: []string{"--mode", "plan it"}, Env: map[string]string{"B": "2", "A": "x y"}},
	}}
	m, _ := harnessesTest(t, fb)
	key(m, "down")
	key(m, "c")
	f := m.harnConfig
	if m.mode != modeHarnessConfig || f == nil || f.n != harness.Antigravity || f.inputs[cfgModel].Value() != "gemini-3-pro" ||
		f.inputs[cfgArgs].Value() != "--mode 'plan it'" || f.inputs[cfgEnv].Value() != "'A=x y' B=2" {
		t.Fatalf("c: mode %v form %+v", m.mode, f)
	}
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	v := checkView(t, m, 80, 24)
	for _, want := range []string{"Settings — Antigravity (agy)", "Model  gemini-3-pro", "Args   --mode 'plan it'", "Env    'A=x y' B=2",
		"tab/↑/↓ move  enter next/save  ctrl+s save  esc cancel"} {
		if strings.Count(v, want) < 1 {
			t.Errorf("no %q in\n%s", want, v)
		}
	}
	key(m, "tab")
	key(m, "end")
	typeText(m, " --sandbox")
	key(m, "enter") // to env
	key(m, "end")
	typeText(m, " C='q \"r\"'")
	key(m, "enter") // saves
	c := fb.last("SetHarnessSettings")
	want := harness.Settings{Model: "gemini-3-pro", Args: []string{"--mode", "plan it", "--sandbox"}, Env: map[string]string{"A": "x y", "B": "2", "C": `q "r"`}}
	if c == nil || c.args[0] != harness.Antigravity || !c.args[1].(harness.Settings).Equal(want) {
		t.Fatalf("saved %+v", c)
	}
	if m.mode != modeHarnesses || m.harnConfig != nil || !m.statusOK || !strings.Contains(m.status, "settings of antigravity saved: new sessions use them") {
		t.Fatalf("after save: %v %q", m.mode, m.status)
	}

	// Refused by the app: said in the form, which stays.
	fb.settingsErr = errors.New("env.GEMINI_API_KEY: part of Antigravity's login, and atelier.toml never holds secrets")
	key(m, "c")
	key(m, "ctrl+s")
	if m.mode != modeHarnessConfig || !strings.Contains(plainView(m), "✗ env.GEMINI_API_KEY: part of Antigravity's login") {
		t.Errorf("refused:\n%s", plainView(m))
	}
	// A line that does not split: said, not saved.
	saves := fb.count("SetHarnessSettings")
	key(m, "tab")
	typeText(m, " 'open")
	key(m, "ctrl+s")
	if fb.count("SetHarnessSettings") != saves || !strings.Contains(m.harnConfig.err, "args: an unterminated single quote") {
		t.Errorf("bad args: %q", m.harnConfig.err)
	}
	key(m, "tab")
	key(m, "end")
	typeText(m, " NOEQUALS")
	key(m, "shift+tab")
	key(m, "end")
	key(m, "backspace")
	key(m, "backspace")
	key(m, "backspace")
	key(m, "backspace")
	key(m, "backspace")
	key(m, "backspace")
	key(m, "ctrl+s")
	if fb.count("SetHarnessSettings") != saves || !strings.Contains(m.harnConfig.err, `env: "NOEQUALS" is not KEY=VALUE`) {
		t.Errorf("bad env: %q", m.harnConfig.err)
	}
	key(m, "esc")
	if m.mode != modeHarnesses || m.harnConfig != nil || !strings.Contains(m.status, "settings of antigravity unchanged") {
		t.Errorf("esc: %v %q", m.mode, m.status)
	}
}

// TestHarnessesScreenConfigLossless: a field a one-line input cannot hold
// (a newline or tab in its text, or over cfgCharLimit characters) is
// shown, not edited, and saved as the file has it; a field left as it
// opened is saved as the file has it too, not as its text reads back.
func TestHarnessesScreenConfigLossless(t *testing.T) {
	long := strings.Repeat("x", cfgCharLimit+1)
	orig := harness.Settings{Model: " opus ", Args: []string{"--append-system-prompt", "line one\nline two"},
		Env: map[string]string{"LONG": long, "T": "a\tb"}}
	fb := &fakeBackend{harnesses: harnessReport(), settings: map[harness.Name]harness.Settings{harness.Claude: orig}}
	m, _ := harnessesTest(t, fb)
	key(m, "c")
	f := m.harnConfig
	if f == nil || f.n != harness.Claude || f.locked != [numCfgFields]bool{false, true, true} || f.focus != cfgModel {
		t.Fatalf("c: %+v", f)
	}
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	v := plainView(m)
	for _, want := range []string{"Args   kept as written: change it with atl harness config or in atelier.toml",
		"has a newline, tab or other control character"} {
		if !strings.Contains(v, want) {
			t.Errorf("no %q in\n%s", want, v)
		}
	}
	// tab skips the shown fields; typing there does nothing.
	key(m, "tab")
	if f.focus != cfgModel {
		t.Errorf("tab: focus %d", f.focus)
	}
	key(m, "ctrl+s") // nothing edited: the file's, model spaces and all
	if c := fb.last("SetHarnessSettings"); c == nil || !c.args[1].(harness.Settings).Equal(orig) {
		t.Fatalf("saved %+v", c)
	}
	key(m, "c")
	key(m, "end")
	typeText(m, "x")
	key(m, "enter") // the only field: saves
	want := orig
	want.Model = "opus x" // trimmed, once edited
	if c := fb.last("SetHarnessSettings"); c == nil || !c.args[1].(harness.Settings).Equal(want) {
		t.Fatalf("saved %+v", c)
	}
}

// TestHarnessesScreenFreshVersions: the quick report keeps the versions
// shown until the probed ones arrive, but only of the same image: after
// an update (a new image ID) the old ones are not shown.
func TestHarnessesScreenFreshVersions(t *testing.T) {
	fb := &fakeBackend{harnesses: harnessReport()}
	fb.harnesses.ImageID = "sha256:old"
	m, _ := harnessesTest(t, fb)
	s := m.harnesses
	quick := func(id string) {
		r := *harnessReport()
		r.ImageID = id
		r.Harnesses = slices.Clone(r.Harnesses)
		for i := range r.Harnesses {
			r.Harnesses[i].Version = ""
		}
		s.seq++
		m.Update(harnessReportMsg{seq: s.seq, r: r}) // the versions it asks for are not run
	}
	quick("sha256:old")
	if v := s.report.Info(harness.Claude).Version; v != "2.1.0 (Claude Code)" {
		t.Errorf("same image: %q", v)
	}
	quick("sha256:new")
	if v := s.report.Info(harness.Claude).Version; v != "" || !strings.Contains(plainView(m), "version … · login") {
		t.Errorf("new image: %q\n%s", v, plainView(m))
	}
}
