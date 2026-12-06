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
		{ID: app.SetupImage, Name: "Task image", State: app.SetupMissing, Required: true, Key: "I",
			Text: "atelier-task is not built: task sessions run in containers made from it", Fix: "atl image build --agents claude"},
		{ID: app.SetupHarness, Name: "Default agent", State: app.SetupOK, Key: "H", Text: "none: sessions run the agent installed"},
	}}
}

// claudeNoToken is a setup with a Claude-only image and no token.
func claudeNoToken() *app.SetupStatus {
	return &app.SetupStatus{Sandbox: true, Installed: []harness.Name{harness.Claude}, Known: true, Claude: true, Items: []app.SetupItem{
		{ID: app.SetupDocker, Name: "Docker", State: app.SetupOK, Required: true, Text: "daemon 27.3.1"},
		{ID: app.SetupImage, Name: "Task image", State: app.SetupOK, Required: true, Key: "I", Text: "atelier-task: Claude Code"},
		{ID: app.SetupHarness, Name: "Default agent", State: app.SetupOK, Key: "H", Text: "none: sessions run the one installed, Claude Code"},
		{ID: app.SetupToken, Name: "Claude token", State: app.SetupMissing, Required: true, Key: "T", Fix: "atl token",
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
	for _, want := range []string{"Set up", "✓ Docker", "✗ Task image", "atelier-task is not built", "I build it (choose its agents)",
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

// TestSetupImageKey: I asks which agents (preselecting what the workspace
// prefers or has), then runs atl image build with them, and asks the
// setup again when it ends.
func TestSetupImageKey(t *testing.T) {
	fb := &fakeBackend{setup: freshSetup()}
	m, _ := newTest(t, fb)
	var lists []string
	m.imageCmd = func(list string) *exec.Cmd {
		lists = append(lists, list)
		return exec.Command("true")
	}
	key(m, "I")
	if m.mode != modeChoice || m.choice == nil || m.choice.picked() != "claude" {
		t.Fatalf("I: mode %v, choice %+v", m.mode, m.choice)
	}
	v := checkView(t, m, 120, 40)
	for _, want := range []string{"Build the task image", "1  Claude Code", "2  Antigravity", "3  Both", "atl image build here"} {
		if !strings.Contains(v, want) {
			t.Errorf("no %q in\n%s", want, v)
		}
	}
	key(m, "esc")
	if m.mode != modeNormal || len(lists) != 0 || m.status != "task image not built" {
		t.Errorf("esc: %v %v %q", m.mode, lists, m.status)
	}
	key(m, "I")
	key(m, "down")
	key(m, "down")
	cmd := press(m, "enter")
	if cmd == nil || m.mode != modeNormal || len(lists) != 1 || lists[0] != "claude,antigravity" {
		t.Fatalf("enter on Both: %v %v", m.mode, lists)
	}
	n := fb.setupCalls
	drain(m, func() tea.Msg { return execDoneMsg{op: "image"} })
	if !strings.Contains(m.status, "atl image build finished") || !m.statusOK || fb.setupCalls != n+1 {
		t.Errorf("after the build: %q, %d calls", m.status, fb.setupCalls)
	}
	drain(m, func() tea.Msg {
		return execDoneMsg{op: "image", err: errors.New("exit status 1"), stderr: bytesBuf("step 3\natl: image build: no space left on device\n")}
	})
	if m.status != "atl image build: image build: no space left on device" || !m.statusErr {
		t.Errorf("failed build: %q", m.status)
	}

	// The preselection: what the workspace has and prefers; a number picks.
	fb.setup = claudeNoToken()
	fb.setup.Preferred = harness.Antigravity
	drain(m, m.refreshSetup())
	key(m, "I")
	if m.choice.picked() != "claude,antigravity" || !strings.Contains(plainView(m), "Rebuild the task image") {
		t.Errorf("preselected %q", m.choice.picked())
	}
	press(m, "2")
	if lists[len(lists)-1] != "antigravity" || m.mode != modeNormal {
		t.Errorf("2: %v", lists)
	}

	// Sandbox off: nothing to build.
	fb.setup = &app.SetupStatus{Done: true}
	drain(m, m.refreshSetup())
	key(m, "I")
	if m.mode != modeNormal || !strings.Contains(m.status, "sandbox is off") {
		t.Errorf("sandbox off: %v %q", m.mode, m.status)
	}
}

// TestSetupTokenKey: T always runs atl token (a fresh machine before its
// image exists, an agy-only image, a token to renew); afterwards it notes
// when Claude Code sessions would not use the token here.
func TestSetupTokenKey(t *testing.T) {
	fb := &fakeBackend{setup: claudeNoToken()}
	m, _ := newTest(t, fb)
	runs := 0
	var agents []string
	m.tokenCmd = func(agent string) *exec.Cmd {
		runs++
		agents = append(agents, agent)
		return exec.Command("true")
	}
	if cmd := press(m, "T"); cmd == nil || runs != 1 || agents[0] != "claude" {
		t.Fatalf("T with the token missing: %d runs %q", runs, agents)
	}
	n := fb.setupCalls
	drain(m, func() tea.Msg { return execDoneMsg{op: "token"} })
	if m.status != "atl token --agent claude finished" || fb.setupCalls != n+1 {
		t.Errorf("after atl token: %q %d", m.status, fb.setupCalls)
	}
	agyOnly := &app.SetupStatus{Sandbox: true, Known: true, Installed: []harness.Name{harness.Antigravity}, Antigravity: true, Done: true}
	for i, c := range []struct {
		name  string
		setup *app.SetupStatus
		note  string
	}{
		{"set", func() *app.SetupStatus {
			s := claudeNoToken()
			s.Items[3].State, s.Items[3].Text = app.SetupOK, "stored by atl token on 2026-05-01"
			return s
		}(), ""},
		{"fresh, no image yet", freshSetup(), ""},
		// atl token logs in the one installed, Antigravity.
		{"agy-only image", agyOnly, ""},
		{"claude preferred, agy-only image", func() *app.SetupStatus { s := *agyOnly; s.Preferred = harness.Claude; return &s }(),
			"Claude Code is neither in the task image nor the default agent"},
		{"sandbox off", &app.SetupStatus{Done: true}, "the sandbox is off"},
	} {
		fb.setup = c.setup
		drain(m, m.refreshSetup())
		cmd := press(m, "T")
		if cmd == nil || runs != i+2 || agents[i+1] != "" {
			t.Errorf("%s: T did not run atl token (%d runs)", c.name, runs)
		}
		// The setup as it was when the token was stored.
		fb.setup = c.setup
		drain(m, func() tea.Msg { return execDoneMsg{op: "token"} })
		if !strings.HasPrefix(m.status, "atl token finished") || (c.note == "") != (m.status == "atl token finished") ||
			!strings.Contains(m.status, c.note) {
			t.Errorf("%s: %q", c.name, m.status)
		}
	}
}

// TestSetupTokenAgent: T logs in the agent whose login is missing (with
// --agent), asks which when both are, or when none is and atl token could
// not pick one itself (both installed, no default agent).
func TestSetupTokenAgent(t *testing.T) {
	agyItem := app.SetupItem{ID: app.SetupAgyAuth, Name: "Antigravity login", State: app.SetupMissing, Required: true, Key: "T",
		Text: "not logged in — press T", Fix: "atl token --agent antigravity"}
	both := func(claudeOK, agyOK bool) *app.SetupStatus {
		s := claudeNoToken()
		s.Installed, s.Antigravity = []harness.Name{harness.Claude, harness.Antigravity}, true
		s.Items = append(s.Items, agyItem)
		if claudeOK {
			s.Items[3].State = app.SetupOK
		}
		if agyOK {
			s.Items[4].State = app.SetupOK
		}
		return s
	}
	fb := &fakeBackend{setup: both(false, false)}
	m, _ := newTest(t, fb)
	var agents []string
	m.tokenCmd = func(agent string) *exec.Cmd {
		agents = append(agents, agent)
		return exec.Command("true")
	}
	// Both missing: a choice; 2 picks Antigravity.
	key(m, "T")
	if m.mode != modeChoice || len(agents) != 0 || !strings.Contains(plainView(m), "both need a login") {
		t.Fatalf("T with both missing: %v %q", m.mode, agents)
	}
	if cmd := press(m, "2"); cmd == nil || len(agents) != 1 || agents[0] != "antigravity" {
		t.Fatalf("2: %q", agents)
	}
	drain(m, func() tea.Msg { return execDoneMsg{op: "token"} })
	if m.status != "atl token --agent antigravity finished" {
		t.Errorf("after: %q", m.status)
	}
	// esc cancels.
	key(m, "T")
	key(m, "esc")
	if m.mode != modeNormal || len(agents) != 1 || m.status != "no login started" {
		t.Errorf("esc: %v %q %q", m.mode, agents, m.status)
	}
	// One missing: that one, no question.
	for _, c := range []struct {
		claudeOK, agyOK bool
		want            string
	}{{true, false, "antigravity"}, {false, true, "claude"}} {
		fb.setup = both(c.claudeOK, c.agyOK)
		drain(m, m.refreshSetup())
		if cmd := press(m, "T"); cmd == nil || agents[len(agents)-1] != c.want {
			t.Errorf("only %s missing: %q", c.want, agents)
		}
	}
	// Nothing missing, both installed: a default agent lets atl token
	// pick; without one, T asks.
	fb.setup = both(true, true)
	fb.setup.Preferred = harness.Antigravity
	drain(m, m.refreshSetup())
	n := len(agents)
	if cmd := press(m, "T"); cmd == nil || len(agents) != n+1 || agents[n] != "" {
		t.Errorf("default agent: %q", agents)
	}
	fb.setup = both(true, true)
	drain(m, m.refreshSetup())
	key(m, "T")
	if m.mode != modeChoice || len(agents) != n+1 {
		t.Errorf("no default agent: %v %q", m.mode, agents)
	}
	if cmd := press(m, "1"); cmd == nil || agents[len(agents)-1] != "claude" {
		t.Errorf("1: %q", agents)
	}
}

// TestSetupHarnessKey: H picks the default agent (preselecting the
// current one) and saves it; "ask each time" removes it.
func TestSetupHarnessKey(t *testing.T) {
	fb := &fakeBackend{setup: claudeNoToken()}
	fb.setup.Preferred = harness.Antigravity
	m, _ := newTest(t, fb)
	key(m, "H")
	if m.mode != modeNormal || !strings.Contains(m.status, "no workspace is active") {
		t.Fatalf("H without a workspace: %v %q", m.mode, m.status)
	}
	var saved []string
	var saveErr error
	m.saveHarness = func(name string) error {
		saved = append(saved, name)
		return saveErr
	}
	key(m, "H")
	if m.mode != modeChoice || m.choice.picked() != "antigravity" {
		t.Fatalf("H: %v %+v", m.mode, m.choice)
	}
	if v := checkView(t, m, 120, 40); !strings.Contains(v, "Default agent") || !strings.Contains(v, "3  Ask each time") {
		t.Errorf("dialog:\n%s", v)
	}
	n := fb.setupCalls
	key(m, "down")
	key(m, "enter")
	if len(saved) != 1 || saved[0] != "" || !strings.Contains(m.status, "no default agent") || fb.setupCalls != n+1 {
		t.Errorf("ask each time: %v %q %d", saved, m.status, fb.setupCalls)
	}
	key(m, "H")
	key(m, "1")
	if saved[1] != "claude" || m.status != "default agent: Claude Code (claude) (harness in atelier.toml)" {
		t.Errorf("claude: %v %q", saved, m.status)
	}
	saveErr = errors.New("read-only file system")
	key(m, "H")
	key(m, "2")
	if !m.statusErr || !strings.Contains(m.status, "read-only file system") {
		t.Errorf("failed save: %q", m.status)
	}
}

// TestSetupView: g shows every item with its fix; the setup keys work in
// it and come back to it; esc closes it. Every size stays in the screen.
func TestSetupView(t *testing.T) {
	fb := &fakeBackend{setup: claudeNoToken()}
	fb.setup.Items = append(fb.setup.Items, app.SetupItem{ID: app.SetupAgyAuth, Name: "Antigravity login", State: app.SetupWarn,
		Text: "not logged in — press T", Fix: "atl token --agent antigravity", Key: "T"})
	m, _ := newTest(t, fb)
	m.saveHarness = func(string) error { return nil }
	n := fb.setupCalls
	key(m, "g")
	if m.mode != modeSetup || fb.setupCalls != n+1 {
		t.Fatalf("g: %v, %d calls", m.mode, fb.setupCalls)
	}
	v := checkView(t, m, 120, 40)
	for _, want := range []string{"Setup", "1 thing(s) to set up before sessions can start.", "✗ Claude token", "T store a Claude Code token (atl token --agent claude)",
		"or run: atl token", "! Antigravity login  (optional)", "not logged in — press T", "T log in to Antigravity (atl token --agent antigravity)", "esc close"} {
		if !strings.Contains(v, want) {
			t.Errorf("no %q in\n%s", want, v)
		}
	}
	key(m, "H")
	if m.mode != modeChoice {
		t.Fatalf("H in the view: %v", m.mode)
	}
	key(m, "esc")
	if m.mode != modeSetup {
		t.Errorf("back from the choice: %v", m.mode)
	}
	for _, size := range [][2]int{{120, 40}, {80, 24}, {50, 14}, {30, 10}, {12, 6}} {
		m.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		checkView(t, m, size[0], size[1])
		key(m, "I")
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

// TestSetupKeysInHelp: the key reference lists the setup keys.
func TestSetupKeysInHelp(t *testing.T) {
	m, _ := newTest(t, &fakeBackend{})
	key(m, "?")
	v := plainView(m)
	for _, want := range []string{"Setup", "the setup checklist", "build the task image (asks agents)", "log in an agent (atl token", "the default agent"} {
		if !strings.Contains(v, want) {
			t.Errorf("no %q in\n%s", want, v)
		}
	}
}

func bytesBuf(s string) *bytes.Buffer { return bytes.NewBufferString(s) }

// TestSetupImageChoice: I preselects what the image has, the agents
// recorded and the default; it names the shared image; cancelling a
// rebuild says cancelled; a custom image is not offered.
func TestSetupImageChoice(t *testing.T) {
	s := claudeNoToken()
	s.Image, s.SharedImage, s.Recorded = "atelier-task", true, []harness.Name{harness.Antigravity}
	fb := &fakeBackend{setup: s}
	m, _ := newTest(t, fb)
	m.imageCmd = func(string) *exec.Cmd { return exec.Command("true") }
	key(m, "I")
	v := plainView(m)
	if m.choice == nil || m.choice.picked() != "claude,antigravity" || !strings.Contains(v, "Rebuild the task image") {
		t.Fatalf("I: %+v\n%s", m.choice, v)
	}
	if in := strings.Join(m.choice.intro, " "); !strings.Contains(in, "the task image atelier-task (shared by workspaces without [sandbox] image)") ||
		!strings.Contains(in, "Other workspaces use it too") {
		t.Errorf("intro: %s", in)
	}
	key(m, "esc")
	if m.status != "cancelled: the task image is unchanged" {
		t.Errorf("esc on a rebuild: %q", m.status)
	}

	own := claudeNoToken()
	own.Image = "corp/dev"
	fb.setup = own
	drain(m, m.refreshSetup())
	key(m, "I")
	if in := strings.Join(m.choice.intro, " "); !strings.Contains(in, "corp/dev ([sandbox] image)") || strings.Contains(in, "Other workspaces") {
		t.Errorf("own image: %s", in)
	}
	key(m, "esc")

	custom := claudeNoToken()
	custom.Image, custom.CustomImage = "corp/dev", true
	fb.setup = custom
	drain(m, m.refreshSetup())
	key(m, "I")
	if m.mode != modeNormal || m.status != "custom image corp/dev: atl doesn't build it (rebuild it the way it was built)" {
		t.Errorf("custom: %v %q", m.mode, m.status)
	}
}

// TestSetupStale: after I or T the items they change show as being
// checked until a SetupStatus asked afterwards arrives; one in flight
// before does not count.
func TestSetupStale(t *testing.T) {
	fb := &fakeBackend{setup: freshSetup()}
	m, _ := newTest(t, fb)
	_, cmd := m.Update(execDoneMsg{op: "image"})
	v := plainView(m)
	if !strings.Contains(v, "… Task image") || !strings.Contains(v, "checking…") || strings.Contains(v, "is not built") {
		t.Errorf("after the build, not checking:\n%s", v)
	}
	fb.setup = claudeNoToken()
	drain(m, cmd)
	if v := plainView(m); strings.Contains(v, "checking…") || len(m.setupStale) != 0 {
		t.Errorf("after the refresh:\n%s", v)
	}
	// A check in flight when the token was stored: its result is not
	// the answer.
	m.setupChecking = true
	_, cmd = m.Update(execDoneMsg{op: "token"})
	if cmd != nil || !m.setupAgain || !m.setupStale[app.SetupToken] {
		t.Fatalf("in flight: %v %v", m.setupAgain, m.setupStale)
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

// TestSetupHarnessImmediate: H's choice shows at once (the I choice
// preselects it) even while a stale check is in flight; with
// $ATL_HARNESS from the user's environment, H says to change it.
func TestSetupHarnessImmediate(t *testing.T) {
	fb := &fakeBackend{setup: freshSetup()}
	m, _ := newTest(t, fb)
	m.saveHarness = func(string) error { return nil }
	m.setupChecking = true // a check started before
	m.Update(harnessSetMsg{name: "antigravity"})
	if m.setup.Preferred != harness.Antigravity || !m.setupStale[app.SetupHarness] || !strings.Contains(plainView(m), "checking…") {
		t.Fatalf("not at once: %+v", m.setup)
	}
	m.Update(setupMsg{*freshSetup()}) // the stale one
	if m.setup.Preferred != harness.Antigravity {
		t.Errorf("the stale result undid H: %q", m.setup.Preferred)
	}
	m.setupChecking = false
	key(m, "I")
	if m.choice == nil || m.choice.picked() != "antigravity" {
		t.Errorf("I after H: %+v", m.choice)
	}
	key(m, "esc")

	env := claudeNoToken()
	env.Preferred, env.PreferredFrom = harness.Claude, "$ATL_HARNESS"
	fb.setup = env
	drain(m, m.refreshSetup())
	key(m, "H")
	if v := plainView(m); !strings.Contains(v, "$ATL_HARNESS is set in your environment") {
		t.Errorf("H dialog:\n%s", v)
	}
	key(m, "2")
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
// is not built, I's dialog opens by itself, preselected as I's; esc
// dismisses it for the run (later results, the checklist and I stay).
func TestSetupImageOffer(t *testing.T) {
	fb := &fakeBackend{setup: missingImage()}
	fb.setup.Preferred = harness.Antigravity
	m, _ := newTest(t, fb)
	if m.mode != modeChoice || m.choice == nil || m.choice.picked() != "antigravity" || m.choice.back != modeNormal {
		t.Fatalf("not offered: mode %v, choice %+v", m.mode, m.choice)
	}
	if v := plainView(m); !strings.Contains(v, "Build the task image") || !strings.Contains(strings.Join(m.choice.intro, " "), "atelier-task (shared by") {
		t.Errorf("dialog:\n%s", v)
	}
	key(m, "esc")
	if m.mode != modeNormal || m.status != "task image not built" {
		t.Fatalf("esc: %v %q", m.mode, m.status)
	}
	for i := 0; i < 3; i++ {
		_, cmd := m.Update(setupTickMsg{})
		drain(m, cmd)
		drain(m, m.refreshSetup())
	}
	if m.mode != modeNormal || m.choice != nil {
		t.Fatalf("offered again: %v", m.mode)
	}
	if v := plainView(m); !strings.Contains(v, "✗ Task image") || !strings.Contains(v, "I build it (choose its agents)") {
		t.Errorf("checklist gone:\n%s", v)
	}
	key(m, "I")
	if m.mode != modeChoice || m.choice.picked() != "antigravity" {
		t.Errorf("I: %v %+v", m.mode, m.choice)
	}
	key(m, "esc")

	// I pressed before the first result: no offer on top of it.
	fb2 := &fakeBackend{setup: missingImage()}
	m2 := New(context.Background(), fb2)
	m2.after = func(time.Duration, tea.Msg) tea.Cmd { return nil }
	m2.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	key(m2, "I")
	key(m2, "esc")
	drain(m2, m2.Init())
	if m2.mode != modeNormal {
		t.Errorf("offered after I: %v", m2.mode)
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
		if m.mode != modeNormal || m.choice != nil {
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
	if m.mode != modeFilter || m.choice != nil {
		t.Fatalf("offered over the filter: %v", m.mode)
	}
	key(m, "esc")
	key(m, "j")
	if m.mode != modeNormal || m.choice != nil {
		t.Fatalf("offered once the filter closed: %v", m.mode)
	}
	_, cmd := m.Update(setupTickMsg{})
	drain(m, cmd)
	key(m, "k")
	if m.mode != modeNormal || m.choice != nil {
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
