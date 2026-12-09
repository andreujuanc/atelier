package tui

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/andreujuanc/atelier/internal/app"
)

// fakeRepos validates "~/src" (repos api, web) and "~/other" (repo app)
// only, recording what it saves.
type fakeRepos struct {
	saved   []string
	saveErr error
}

func (f *fakeRepos) validate(path string) (string, []string, error) {
	switch path {
	case "~/src":
		return "/home/u/src", []string{"api", "web"}, nil
	case "~/other":
		return "/home/u/other", []string{"app"}, nil
	}
	return "", nil, errors.New(path + " does not exist: give the directory that holds your git repos")
}

func (f *fakeRepos) save(abs string) error {
	if f.saveErr != nil {
		return f.saveErr
	}
	f.saved = append(f.saved, abs)
	return nil
}

// runPrompt feeds the prompt's commands back into it, as Bubble Tea
// would; it reports whether one quit. Timers (the display of the repos
// found) are not waited for.
func runPrompt(m *reposPromptModel, cmd tea.Cmd) bool {
	quit := false
	queue := []tea.Cmd{cmd}
	for n := 0; len(queue) > 0 && n < 100; n++ {
		c := queue[0]
		queue = queue[1:]
		if c == nil {
			continue
		}
		switch msg := c().(type) {
		case nil:
		case tea.BatchMsg:
			queue = append(queue, msg...)
		case tea.QuitMsg:
			quit = true
		case reposShownMsg, spinTickMsg:
		default:
			_, next := m.Update(msg)
			queue = append(queue, next)
		}
	}
	return quit
}

func promptKey(m *reposPromptModel, k string) bool {
	_, cmd := m.Update(keyMsg(k))
	return runPrompt(m, cmd)
}

func promptView(m *reposPromptModel) string { return ansi.Strip(m.View().Content) }

// TestReposPrompt: atl's prompt before the TUI: empty, no default; enter
// on nothing asks for a path; a refused path says why and asks again; an
// accepted one is saved and shown with its repos, then atl goes on (any
// key at once); esc leaves without saving.
func TestReposPrompt(t *testing.T) {
	f := &fakeRepos{}
	m := newReposPromptModel(ReposPrompt{Workspace: "me", Home: "/home/u", File: "/home/u/atelier/workspaces/me/atelier.toml",
		Reason: "repos dir not set: set repos in /home/u/atelier/workspaces/me/atelier.toml or $ATL_REPOS", Validate: f.validate, Save: f.save})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	v := promptView(m)
	for _, want := range []string{"atelier  me", "Where are your git repos?", "There is no default.", "! repos dir not set: set repos in", "repos dir>", "enter check and save"} {
		if !strings.Contains(v, want) {
			t.Errorf("no %q in\n%s", want, v)
		}
	}
	if m.ask.input.Value() != "" || m.ask.input.Placeholder != "" {
		t.Errorf("prefilled: %q %q", m.ask.input.Value(), m.ask.input.Placeholder)
	}
	if promptKey(m, "enter") || !strings.Contains(promptView(m), "✗ type the directory that holds your git repos") {
		t.Errorf("empty enter:\n%s", promptView(m))
	}
	promptKey(m, "~/nope")
	if promptKey(m, "enter") || !strings.Contains(promptView(m), "✗ ~/nope does not exist") || len(f.saved) != 0 {
		t.Errorf("refused:\n%s", promptView(m))
	}
	m.ask.input.SetValue("~/src")
	if promptKey(m, "enter") || len(f.saved) != 1 || f.saved[0] != "/home/u/src" || m.ask.abs != "/home/u/src" {
		t.Fatalf("accepted: %v %q", f.saved, m.ask.abs)
	}
	v = promptView(m)
	for _, want := range []string{"✓ Repos dir: ~/src", "2 git repos: api, web", "Saved as repos in ~/atelier/workspaces/me/atelier.toml."} {
		if !strings.Contains(v, want) {
			t.Errorf("no %q in\n%s", want, v)
		}
	}
	if !promptKey(m, "x") || m.ask.abs != "/home/u/src" {
		t.Errorf("any key goes on: %q", m.ask.abs)
	}

	// A failed save is said, and asked again.
	f2 := &fakeRepos{saveErr: errors.New("read-only file system")}
	m = newReposPromptModel(ReposPrompt{Validate: f2.validate, Save: f2.save})
	promptKey(m, "~/src")
	if promptKey(m, "enter") || m.ask.abs != "" || !strings.Contains(promptView(m), "✗ not saved: read-only file system") {
		t.Errorf("failed save:\n%s", promptView(m))
	}
	if !promptKey(m, "esc") || m.ask.abs != "" {
		t.Errorf("esc: %q", m.ask.abs)
	}
	m = newReposPromptModel(ReposPrompt{Validate: f2.validate, Save: f2.save})
	if !promptKey(m, "ctrl+c") || m.ask.abs != "" {
		t.Errorf("ctrl+c: %q", m.ask.abs)
	}
	// Every size stays on the screen.
	for _, size := range [][2]int{{100, 30}, {40, 10}, {12, 4}} {
		m.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		lines := strings.Split(m.View().Content, "\n")
		if len(lines) > size[1] {
			t.Errorf("%v: %d lines", size, len(lines))
		}
		for _, l := range lines {
			if ansi.StringWidth(l) > size[0] {
				t.Errorf("%v: too wide: %q", size, ansi.Strip(l))
			}
		}
	}
}

// TestSetupReposKey: R (main view and setup view) opens the repos prompt,
// empty; a refused path says why; a saved one restarts atl on it once
// nothing runs; without a workspace R says so; esc leaves it unchanged.
func TestSetupReposKey(t *testing.T) {
	fb := &fakeBackend{setup: claudeNoToken()}
	fb.setup.Items = append([]app.SetupItem{{ID: app.SetupRepos, Name: "Repos dir", State: app.SetupOK, Required: true, Key: "R", Text: "/home/u/src"}}, fb.setup.Items...)
	m, _ := newTest(t, fb)
	key(m, "R")
	if m.mode != modeNormal || !strings.Contains(m.status, "no workspace is active") {
		t.Fatalf("R without a workspace: %v %q", m.mode, m.status)
	}
	f := &fakeRepos{}
	m.validateRepos, m.saveRepos, m.home, m.reposFile = f.validate, f.save, "/home/u", "/home/u/ws/atelier.toml"
	key(m, "g")
	key(m, "R")
	if m.mode != modeRepos || m.reposAsk == nil || m.reposAsk.input.Value() != "" {
		t.Fatalf("R in the setup view: %v", m.mode)
	}
	v := checkView(t, m, 120, 40)
	for _, want := range []string{"Repos dir", "Where are your git repos?", "Now: /home/u/src.", "repos dir>"} {
		if !strings.Contains(v, want) {
			t.Errorf("no %q in\n%s", want, v)
		}
	}
	key(m, "esc")
	if m.mode != modeSetup || m.status != "repos dir unchanged" {
		t.Errorf("esc: %v %q", m.mode, m.status)
	}
	key(m, "R")
	key(m, "~/nope")
	key(m, "enter")
	if m.mode != modeRepos || !strings.Contains(checkView(t, m, 120, 40), "✗ ~/nope does not exist") {
		t.Errorf("refused: %v", m.mode)
	}
	m.reposAsk.input.SetValue("~/src")
	_, cmd := m.Update(keyMsg("enter"))
	drain(m, cmd)
	if len(f.saved) != 1 || !m.reposChanged || !m.restarting || !m.RestartRequested() ||
		!strings.Contains(m.status, "repos dir: ~/src (2 git repos: api, web), saved in atelier.toml: restarting atl on it") {
		t.Errorf("saved: %v changed %v restarting %v %q", f.saved, m.reposChanged, m.restarting, m.status)
	}

	// $ATL_REPOS overrides atelier.toml: said, no restart.
	m2, _ := newTest(t, &fakeBackend{setup: claudeNoToken()})
	m2.validateRepos, m2.saveRepos, m2.reposEnv = f.validate, f.save, true
	key(m2, "R")
	if v := checkView(t, m2, 120, 40); !strings.Contains(v, "$ATL_REPOS is set in your environment") {
		t.Errorf("env note:\n%s", v)
	}
	m2.reposAsk.input.SetValue("~/src")
	key(m2, "enter")
	if m2.reposChanged || !m2.statusErr || !strings.Contains(m2.status, "$ATL_REPOS in your environment overrides it") {
		t.Errorf("with $ATL_REPOS: %v %q", m2.reposChanged, m2.status)
	}
}

// TestReposPromptLeaveDuringCheck: leaving the prompt before atl (esc or
// ctrl+c) while the typed path is being checked saves nothing, even when
// the check says yes after.
func TestReposPromptLeaveDuringCheck(t *testing.T) {
	for _, k := range []string{"esc", "ctrl+c"} {
		f := &fakeRepos{}
		m := newReposPromptModel(ReposPrompt{Validate: f.validate, Save: f.save})
		m.ask.input.SetValue("~/src")
		_, check := m.Update(keyMsg("enter"))
		if !m.ask.checking {
			t.Fatalf("%s: enter does not check", k)
		}
		if !promptKey(m, k) {
			t.Errorf("%s does not leave", k)
		}
		runPrompt(m, check) // the check's answer comes after
		if len(f.saved) != 0 || m.ask.abs != "" {
			t.Errorf("%s during the check: saved %v, abs %q", k, f.saved, m.ask.abs)
		}
	}
}

// TestSetupReposLeaveDuringCheck: esc on R's prompt while the typed path is
// being checked leaves the repos dir unchanged, even when the check says
// yes after; and the late answer is not taken for the next prompt's.
func TestSetupReposLeaveDuringCheck(t *testing.T) {
	m, _ := newTest(t, &fakeBackend{setup: claudeNoToken()})
	f := &fakeRepos{}
	m.validateRepos, m.saveRepos, m.home = f.validate, f.save, "/home/u"
	key(m, "R")
	m.reposAsk.input.SetValue("~/src")
	first := press(m, "enter")
	key(m, "esc")
	if m.reposAsk != nil || m.status != "repos dir unchanged" {
		t.Fatalf("esc during the check: %v %q", m.reposAsk != nil, m.status)
	}
	drain(m, first)
	if len(f.saved) != 0 || m.reposChanged || m.status != "repos dir unchanged" {
		t.Errorf("after esc: saved %v changed %v %q", f.saved, m.reposChanged, m.status)
	}

	// Asked again: the first check's late answer is not this one's.
	key(m, "R")
	m.reposAsk.input.SetValue("~/src")
	first = press(m, "enter")
	key(m, "esc")
	key(m, "R")
	m.reposAsk.input.SetValue("~/other")
	second := press(m, "enter")
	drain(m, first)
	if len(f.saved) != 0 || m.reposChanged || m.reposAsk == nil || !m.reposAsk.checking {
		t.Fatalf("stale answer taken: saved %v changed %v %q", f.saved, m.reposChanged, m.status)
	}
	drain(m, second)
	if len(f.saved) != 1 || f.saved[0] != "/home/u/other" || !m.reposChanged || !strings.Contains(m.status, "repos dir: ~/other") {
		t.Errorf("second check: saved %v changed %v %q", f.saved, m.reposChanged, m.status)
	}
}

func TestAbbrevHome(t *testing.T) {
	for _, c := range []struct{ home, p, want string }{
		{"/home/u", "/home/u", "~"},
		{"/home/u", "/home/u/src/a", "~/src/a"},
		{"/home/u", "/home/user/a", "/home/user/a"},
		{"/home/u", "/srv/a", "/srv/a"},
		{"", "/home/u/a", "/home/u/a"},
		{"/", "/a", "/a"},
	} {
		if got := abbrevHome(c.home, c.p); got != c.want {
			t.Errorf("abbrevHome(%q, %q) = %q, want %q", c.home, c.p, got, c.want)
		}
	}
}
