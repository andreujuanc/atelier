package tui

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
)

// freshSetup is a new machine's setup: Docker answers, the task image is
// not built.
func freshSetup() *app.SetupStatus {
	return &app.SetupStatus{Sandbox: true, Items: []app.SetupItem{
		{ID: app.SetupDocker, Name: "Docker", State: app.SetupOK, Required: true, Text: "daemon 27.3.1"},
		{ID: app.SetupImage, Name: "Task image", State: app.SetupMissing, Required: true, Key: "H",
			Text: "atelier-task is not built: task sessions run in containers made from it", Fix: "atl image build --agents claude"},
		{ID: app.SetupHarness, Name: "Default harness", State: app.SetupOK, Key: "H", Text: "none: sessions run the agent installed"},
	}}
}

// claudeNoToken is a setup with a Claude-only image and no token.
func claudeNoToken() *app.SetupStatus {
	return &app.SetupStatus{Sandbox: true, Installed: []harness.Name{harness.Claude}, Known: true, Claude: true, Items: []app.SetupItem{
		{ID: app.SetupDocker, Name: "Docker", State: app.SetupOK, Required: true, Text: "daemon 27.3.1"},
		{ID: app.SetupImage, Name: "Task image", State: app.SetupOK, Required: true, Key: "H", Text: "atelier-task: Claude Code"},
		{ID: app.SetupHarness, Name: "Default harness", State: app.SetupOK, Key: "H", Text: "none: sessions run the one installed, Claude Code"},
		{ID: app.SetupToken, Name: "Claude token", State: app.SetupMissing, Required: true, Key: "H", Fix: "atl token",
			Text: "not set: Claude Code sessions need it"},
	}}
}

// TestSetupChecklist: without tasks, the details pane starts with the
// checklist, then the welcome; with tasks the top bar says the setup is
// incomplete instead. Once done, neither; the welcome names the agents.
func TestSetupChecklist(t *testing.T) {
	fb := &fakeBackend{setup: freshSetup()}
	m, _ := newTest(t, fb)
	v := checkView(t, m, 120, 40)
	for _, want := range []string{"Set up", "✓ Docker", "✗ Task image", "atelier-task is not built", "H Harnesses screen: b builds it",
		"g every detail", "Welcome to atelier", "n      create a task"} {
		if !strings.Contains(v, want) {
			t.Errorf("checklist: no %q in\n%s", want, v)
		}
	}
	if strings.Index(v, "Set up") > strings.Index(v, "Welcome") {
		t.Error("the checklist is not above the welcome")
	}
	if strings.Contains(strings.Split(v, "\n")[0], "setup incomplete") {
		t.Errorf("top bar hint while the pane shows the checklist: %q", strings.Split(v, "\n")[0])
	}
	// Narrow: no details pane, so the top bar says it.
	m.Update(tea.WindowSizeMsg{Width: 36, Height: 20})
	if v := checkView(t, m, 36, 20); !strings.Contains(strings.Split(v, "\n")[0], "setup incomplete") {
		t.Errorf("narrow, no hint:\n%s", v)
	}

	// With tasks: the hint in the top bar, the task in the pane.
	fb2 := &fakeBackend{tasks: sampleTasks(), setup: claudeNoToken()}
	m2, _ := newTest(t, fb2)
	v = checkView(t, m2, 120, 40)
	if top := strings.Split(v, "\n")[0]; !strings.Contains(top, "setup incomplete (g)") {
		t.Errorf("top bar %q", top)
	}
	if strings.Contains(v, "Set up ─") {
		t.Errorf("checklist with tasks:\n%s", v)
	}

	// Done: no hint, no checklist; the welcome says which agents.
	done := claudeNoToken()
	done.Items[3].State, done.Done = app.SetupOK, true
	fb3 := &fakeBackend{setup: done}
	m3, _ := newTest(t, fb3)
	v = checkView(t, m3, 120, 40)
	if strings.Contains(v, "setup incomplete") || strings.Contains(v, "Set up ─") ||
		!strings.Contains(v, "✓ Agents in the task image: Claude Code (claude)") {
		t.Errorf("done:\n%s", v)
	}
}

// TestSetupRefresh: the setup is asked at start, on its own tick (every
// setupEvery, not the 1s list tick), never twice at once, and again after
// a change asked for while one is in flight.
func TestSetupRefresh(t *testing.T) {
	fb := &fakeBackend{setup: freshSetup()}
	m, sched := newTest(t, fb)
	if fb.setupCalls != 1 || m.setup == nil || m.setup.Done {
		t.Fatalf("start: %d calls, %+v", fb.setupCalls, m.setup)
	}
	found := false
	for _, msg := range *sched {
		found = found || msg == (setupTickMsg{})
	}
	if !found {
		t.Fatalf("no setup tick scheduled: %v", *sched)
	}
	for i := 0; i < 5; i++ {
		_, cmd := m.Update(listTickMsg{})
		drain(m, cmd)
	}
	if fb.setupCalls != 1 {
		t.Errorf("list ticks asked the setup: %d calls", fb.setupCalls)
	}
	*sched = nil
	_, cmd := m.Update(setupTickMsg{})
	drain(m, cmd)
	if fb.setupCalls != 2 || len(*sched) != 1 || (*sched)[0] != (setupTickMsg{}) {
		t.Errorf("setup tick: %d calls, scheduled %v", fb.setupCalls, *sched)
	}
	// In flight: a tick starts nothing; a change asks once it ends.
	m.Update(setupTickMsg{}) // its check is not run: in flight
	if !m.setupChecking {
		t.Fatal("not in flight")
	}
	_, cmd = m.Update(setupTickMsg{})
	drain(m, cmd)
	if fb.setupCalls != 2 {
		t.Errorf("a tick while in flight asked: %d", fb.setupCalls)
	}
	if c := m.refreshSetup(); c != nil || !m.setupAgain {
		t.Fatal("refresh while in flight did not wait")
	}
	fb.setup = claudeNoToken()
	_, cmd = m.Update(setupMsg{*freshSetup()}) // the stale one ends
	drain(m, cmd)
	if fb.setupCalls != 3 || m.setupChecking || m.setupAgain || m.setupItem(app.SetupToken) == nil {
		t.Errorf("after the stale result: %d calls, %+v", fb.setupCalls, m.setup)
	}
}

// TestSetupView: g shows every item with its fix (the harness items point
// to the Harnesses screen); H opens that screen from it and esc comes
// back; esc closes it. Every size stays in the screen.
func TestSetupView(t *testing.T) {
	fb := &fakeBackend{setup: claudeNoToken()}
	fb.setup.Items = append(fb.setup.Items, app.SetupItem{ID: app.SetupAgyAuth, Name: "Antigravity login", State: app.SetupWarn,
		Text: "not logged in — press H", Fix: "atl harness login antigravity", Key: "H"})
	m, _ := newTest(t, fb)
	m.saveHarness = func(string) error { return nil }
	n := fb.setupCalls
	key(m, "g")
	if m.mode != modeSetup || fb.setupCalls != n+1 {
		t.Fatalf("g: %v, %d calls", m.mode, fb.setupCalls)
	}
	v := checkView(t, m, 120, 40)
	for _, want := range []string{"Setup", "1 thing(s) to set up before sessions can start.", "✗ Claude token", "H Harnesses screen: l logs in Claude Code",
		"or run: atl token", "! Antigravity login  (optional)", "not logged in — press H", "H Harnesses screen: l logs in Antigravity",
		"H harnesses", "esc close"} {
		if !strings.Contains(v, want) {
			t.Errorf("no %q in\n%s", want, v)
		}
	}
	for _, gone := range []string{"I build", "T token", "default agent"} {
		if strings.Contains(v, gone) {
			t.Errorf("%q still in\n%s", gone, v)
		}
	}
	for _, k := range []string{"I", "T"} {
		key(m, k)
		if m.mode != modeSetup {
			t.Errorf("%s in the view: %v", k, m.mode)
		}
	}
	key(m, "H")
	if m.mode != modeHarnesses || fb.count("HarnessReport") == 0 {
		t.Fatalf("H in the view: %v", m.mode)
	}
	key(m, "esc")
	if m.mode != modeSetup {
		t.Errorf("back from the Harnesses screen: %v", m.mode)
	}
	for _, size := range [][2]int{{120, 40}, {80, 24}, {50, 14}, {30, 10}, {12, 6}} {
		m.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		checkView(t, m, size[0], size[1])
		key(m, "H")
		checkView(t, m, size[0], size[1])
		key(m, "esc")
	}
	key(m, "esc")
	if m.mode != modeNormal {
		t.Errorf("esc: %v", m.mode)
	}
	// The checklist in the pane at every size too.
	fb2 := &fakeBackend{setup: freshSetup()}
	m2, _ := newTest(t, fb2)
	for _, size := range [][2]int{{200, 50}, {80, 24}, {41, 12}, {40, 8}, {30, 10}, {12, 6}} {
		m2.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		v := m2.View().Content
		lines := strings.Split(v, "\n")
		if len(lines) > size[1] {
			t.Errorf("%v: %d lines", size, len(lines))
		}
		for _, l := range lines {
			if ansi.StringWidth(l) > size[0] {
				t.Errorf("%v: line too wide: %q", size, ansi.Strip(l))
			}
		}
	}
}

// TestSetupKeysInHelp: the key reference lists the setup keys: H, the
// Harnesses screen, instead of the old I, T and H.
func TestSetupKeysInHelp(t *testing.T) {
	m, _ := newTest(t, &fakeBackend{})
	key(m, "?")
	v := plainView(m)
	for _, want := range []string{"Setup", "the setup checklist", "harnesses: add, log in, default, image"} {
		if !strings.Contains(v, want) {
			t.Errorf("no %q in\n%s", want, v)
		}
	}
	for _, gone := range []string{"build the task image (asks agents)", "log in an agent (atl token", "the default agent"} {
		if strings.Contains(v, gone) {
			t.Errorf("%q still in\n%s", gone, v)
		}
	}
}

func bytesBuf(s string) *bytes.Buffer { return bytes.NewBufferString(s) }

// TestSetupStale: after the Harnesses screen ran an atl command the items
// it may change show as being checked until a SetupStatus asked
// afterwards arrives; one in flight before does not count.
func TestSetupStale(t *testing.T) {
	fb := &fakeBackend{setup: freshSetup()}
	m, _ := newTest(t, fb)
	m.harnessRun = "atl image build"
	_, cmd := m.Update(execDoneMsg{op: "harness"})
	v := plainView(m)
	if !strings.Contains(v, "… Task image") || !strings.Contains(v, "checking…") || strings.Contains(v, "is not built") {
		t.Errorf("after the build, not checking:\n%s", v)
	}
	if !m.statusOK || m.status != "atl image build finished" {
		t.Errorf("status %q", m.status)
	}
	fb.setup = claudeNoToken()
	drain(m, cmd)
	if v := plainView(m); strings.Contains(v, "checking…") || len(m.setupStale) != 0 {
		t.Errorf("after the refresh:\n%s", v)
	}
	// A check in flight when the login was stored: its result is not
	// the answer.
	m.setupChecking = true
	m.harnessRun = "atl harness login claude"
	m.Update(execDoneMsg{op: "harness", err: errors.New("exit status 1"), stderr: bytesBuf("atl: no token\n")})
	if !m.setupAgain || !m.setupStale[app.SetupToken] || !m.statusErr || m.status != "atl harness login claude: no token" {
		t.Fatalf("in flight: %v %v %q", m.setupAgain, m.setupStale, m.status)
	}
	_, cmd = m.Update(setupMsg{*claudeNoToken()})
	if !m.setupStale[app.SetupToken] {
		t.Error("the stale result cleared the mark")
	}
	drain(m, cmd)
	if len(m.setupStale) != 0 {
		t.Errorf("still stale: %v", m.setupStale)
	}
}

// TestSetupHarnessImmediate: the default the Harnesses screen saves shows
// at once, in the checklist and on the screen, even while a stale check
// is in flight; with $ATL_HARNESS from the user's environment it says to
// change that.
func TestSetupHarnessImmediate(t *testing.T) {
	fb := &fakeBackend{setup: freshSetup(), harnesses: harnessReport()}
	m, _ := newTest(t, fb)
	m.saveHarness = func(string) error { return nil }
	key(m, "H")
	m.setupChecking = true // a check started before
	m.Update(harnessSetMsg{name: "antigravity"})
	if m.setup.Preferred != harness.Antigravity || !m.setupStale[app.SetupHarness] {
		t.Fatalf("not at once: %+v", m.setup)
	}
	if r := m.harnesses.report; r.Default != harness.Antigravity || !r.Info(harness.Antigravity).Default || r.Info(harness.Claude).Default {
		t.Errorf("screen not at once: %+v", r)
	}
	m.Update(setupMsg{*freshSetup()}) // the stale one
	if m.setup.Preferred != harness.Antigravity {
		t.Errorf("the stale result undid it: %q", m.setup.Preferred)
	}
	m.setupChecking = false

	env := claudeNoToken()
	env.Preferred, env.PreferredFrom = harness.Claude, "$ATL_HARNESS"
	fb.setup = env
	drain(m, m.refreshSetup())
	m.Update(harnessSetMsg{name: "antigravity"})
	if !m.statusErr || !strings.Contains(m.status, "change or unset it") || !strings.Contains(m.status, "saved in atelier.toml") {
		t.Errorf("env: %q", m.status)
	}
}

// TestSetupViewShort: on a short screen the setup view keeps what is
// missing: it lists missing items first and cuts those done.
func TestSetupViewShort(t *testing.T) {
	s := claudeNoToken()
	s.Items = append(s.Items, app.SetupItem{ID: app.SetupAgyAuth, Name: "Antigravity login", State: app.SetupWarn,
		Text: "no $GEMINI_API_KEY", Fix: "export GEMINI_API_KEY where atl runs"})
	fb := &fakeBackend{tasks: sampleTasks(), setup: s}
	m, _ := newTest(t, fb)
	key(m, "g")
	v := plainView(m)
	if strings.Index(v, "✗ Claude token") > strings.Index(v, "✓ Docker") || strings.Index(v, "! Antigravity login") > strings.Index(v, "✓ Docker") {
		t.Errorf("missing items not first:\n%s", v)
	}
	if !strings.Contains(v, "fix: export GEMINI_API_KEY") || strings.Contains(v, "optional: export") {
		t.Errorf("fix text:\n%s", v)
	}
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 12})
	v = checkView(t, m, 80, 12)
	if !strings.Contains(v, "✗ Claude token") || strings.Contains(v, "✓ Docker") {
		t.Errorf("short screen:\n%s", v)
	}
}

// TestLearnExecNilStderr: a learnExec without a tail (as the selector's
// build had) takes a command that writes to stderr without panicking.
func TestLearnExecNilStderr(t *testing.T) {
	var term bytes.Buffer
	x := &learnExec{cmd: exec.Command("sh", "-c", "echo boom >&2; exit 1"), what: "atl image build"}
	x.SetStdin(strings.NewReader("\n"))
	x.SetStdout(&term)
	x.SetStderr(&term)
	if err := x.Run(); err == nil || !strings.Contains(term.String(), "boom") || !strings.Contains(term.String(), "atl image build failed") {
		t.Errorf("run: %v %q", err, term.String())
	}
}

// missingImage is freshSetup as SetupStatus says it: the image is not on
// the daemon, atl builds it.
func missingImage() *app.SetupStatus {
	s := freshSetup()
	s.Image, s.SharedImage, s.ImageMissing = "atelier-task", true, true
	return s
}

// TestSetupImageOffer: when the first setup result says the task image
// is not built, the Harnesses screen opens by itself (b there builds it);
// esc dismisses it for the run (later results, the checklist and H
// stay).
func TestSetupImageOffer(t *testing.T) {
	fb := &fakeBackend{setup: missingImage(), harnesses: harnessReport()}
	m, _ := newTest(t, fb)
	if m.mode != modeHarnesses || fb.count("HarnessReport") == 0 {
		t.Fatalf("not offered: mode %v", m.mode)
	}
	if v := plainView(m); !strings.Contains(v, "Harnesses") || !strings.Contains(v, "b build") {
		t.Errorf("screen:\n%s", v)
	}
	key(m, "esc")
	if m.mode != modeNormal {
		t.Fatalf("esc: %v", m.mode)
	}
	for i := 0; i < 3; i++ {
		_, cmd := m.Update(setupTickMsg{})
		drain(m, cmd)
		drain(m, m.refreshSetup())
	}
	if m.mode != modeNormal {
		t.Fatalf("offered again: %v", m.mode)
	}
	if v := plainView(m); !strings.Contains(v, "✗ Task image") || !strings.Contains(v, "H Harnesses screen: b builds it") {
		t.Errorf("checklist gone:\n%s", v)
	}
	key(m, "H")
	if m.mode != modeHarnesses {
		t.Errorf("H: %v", m.mode)
	}
	key(m, "esc")

	// H pressed before the first result: no offer on top of it.
	fb2 := &fakeBackend{setup: missingImage()}
	m2 := New(context.Background(), fb2)
	m2.after = func(time.Duration, tea.Msg) tea.Cmd { return nil }
	m2.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	key(m2, "H")
	key(m2, "esc")
	drain(m2, m2.Init())
	if m2.mode != modeNormal {
		t.Errorf("offered after H: %v", m2.mode)
	}
}

// TestSetupImageNoOffer: no offer when Docker is down, the sandbox is
// off, the image is custom or it is there.
func TestSetupImageNoOffer(t *testing.T) {
	down := &app.SetupStatus{Sandbox: true, Items: []app.SetupItem{
		{ID: app.SetupDocker, Name: "Docker", State: app.SetupMissing, Required: true, Text: "cannot reach the Docker daemon"},
		{ID: app.SetupImage, Name: "Task image", State: app.SetupMissing, Required: true, Text: "not checked: Docker does not answer"},
	}}
	custom := missingImage()
	custom.Image, custom.SharedImage, custom.CustomImage = "corp/dev", false, true
	custom.Items[1].Key = ""
	present := claudeNoToken()
	present.Image = "atelier-task"
	for _, c := range []struct {
		name  string
		setup *app.SetupStatus
	}{
		{"docker down", down},
		{"sandbox off", &app.SetupStatus{Items: []app.SetupItem{{ID: app.SetupAgents, Name: "Agent CLIs", State: app.SetupMissing, Required: true}}}},
		{"custom image", custom},
		{"image present", present},
	} {
		fb := &fakeBackend{setup: c.setup}
		m, _ := newTest(t, fb)
		if m.mode != modeNormal {
			t.Errorf("%s: offered (%v)", c.name, m.mode)
		}
		if c.name == "docker down" && !strings.Contains(plainView(m), "✗ Docker") {
			t.Errorf("docker down: no checklist:\n%s", plainView(m))
		}
	}
}

// TestSetupImageOfferNotLater: the offer opens only as the first setup
// result arrives with the screen free; one that arrives while a dialog or
// the filter has the keyboard is not offered later (not on the keystroke
// that closes it, nor the next ones, nor after the next result).
func TestSetupImageOfferNotLater(t *testing.T) {
	fb := &fakeBackend{setup: missingImage()}
	m := New(context.Background(), fb)
	m.after = func(time.Duration, tea.Msg) tea.Cmd { return nil }
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	key(m, "/") // the filter is open when the first result arrives
	drain(m, m.Init())
	if m.mode != modeFilter {
		t.Fatalf("offered over the filter: %v", m.mode)
	}
	key(m, "esc")
	key(m, "j")
	if m.mode != modeNormal {
		t.Fatalf("offered once the filter closed: %v", m.mode)
	}
	_, cmd := m.Update(setupTickMsg{})
	drain(m, cmd)
	key(m, "k")
	if m.mode != modeNormal {
		t.Errorf("offered after the next result: %v", m.mode)
	}
	if v := plainView(m); !strings.Contains(v, "✗ Task image") {
		t.Errorf("checklist gone:\n%s", v)
	}
}

// TestSetupViewKey: g ("get started") opens and closes the setup view;
// S no longer opens it: in the list it asks to restart the selected task
// (nothing restarts unconfirmed); in the view it does nothing.
func TestSetupViewKey(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), setup: claudeNoToken()}
	m, _ := newTest(t, fb)
	key(m, "S")
	if m.mode != modeAsk || m.ask == nil || m.ask.title != "Restart task" {
		t.Errorf("S: %v", m.mode)
	}
	key(m, "esc")
	if m.mode != modeNormal || fb.count("RestartTask") != 0 {
		t.Errorf("S, esc: mode %v, %d restarts", m.mode, fb.count("RestartTask"))
	}
	key(m, "g")
	if m.mode != modeSetup || !strings.Contains(plainView(m), "1 thing(s) to set up") {
		t.Fatalf("g: %v", m.mode)
	}
	key(m, "S")
	if m.mode != modeSetup {
		t.Errorf("S in the view: %v", m.mode)
	}
	key(m, "g")
	if m.mode != modeNormal {
		t.Errorf("g in the view: %v", m.mode)
	}
}
