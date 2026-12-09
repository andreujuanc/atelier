package tui

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/workspace"
)

const wsTestRoot = "/home/u/atelier/workspaces"

// fakeWorkspaces backs a selector: Load returns rows; Prepare plans a
// workspace (refused for the names in refuse), with settings, skipped and
// notes, its repos dir resolved ("~/" is /home/u) and its image (image);
// Create adds one (or adopts a directory) unless createErr, recording the
// agents of the plan.
type fakeWorkspaces struct {
	rows      []workspace.Entry
	loads     int
	prepared  []string
	cfgs      []workspace.Config // the settings of each Prepare
	builds    []string           // BuildCmd calls: "name list"
	build     bool               // BuildCmd is set
	buildCmd  []string           // the command BuildCmd returns (nil: true)
	created   []string
	agents    [][]harness.Name // the Agents of each plan created
	refuse    map[string]error
	createErr error
	settings  []workspace.PlannedSetting
	skipped   []string
	notes     []string
	image     string                                                       // the plan's [sandbox] image ("": none)
	info      *app.ImageInfo                                               // ImageAgents's answer (nil: not set)
	asked     []string                                                     // ImageAgents calls: the tags
	reposErr  map[string]error                                             // Prepare's refusal of a repos dir, by the path typed
	hostOnly  bool                                                         // the sandbox is off
	probe     func(ctx context.Context, tag string) (app.ImageInfo, error) // overrides info
}

func (f *fakeWorkspaces) selector(preselect string) WorkspaceSelector {
	s := WorkspaceSelector{
		Root: wsTestRoot, Home: "/home/u", Preselect: preselect, HostOnly: f.hostOnly,
		Load: func(context.Context) ([]workspace.Entry, error) {
			f.loads++
			return append([]workspace.Entry(nil), f.rows...), nil
		},
		Prepare: func(name string, cfg workspace.Config) (*workspace.Plan, error) {
			f.prepared = append(f.prepared, name)
			f.cfgs = append(f.cfgs, cfg)
			if err := f.refuse[name]; err != nil {
				return nil, err
			}
			if err := f.reposErr[cfg.Repos]; err != nil {
				return nil, err
			}
			adopt := false
			for _, r := range f.rows {
				adopt = adopt || r.Name == name
			}
			settings := f.settings
			if cfg.Harness != "" {
				settings = append(append([]workspace.PlannedSetting(nil), settings...), workspace.PlannedSetting{Key: "harness", Value: cfg.Harness, From: "--harness"})
			}
			dir := wsTestRoot + "/" + name
			repos := dir + "/repos"
			switch r := cfg.Repos; {
			case strings.HasPrefix(r, "~/"):
				repos = "/home/u/" + r[2:]
			case strings.HasPrefix(r, "/"):
				repos = r
			case r != "":
				repos = "/home/u/cwd/" + r
			}
			c := cfg
			if f.image != "" {
				c.Sandbox = &workspace.SandboxConfig{Image: f.image}
			}
			return &workspace.Plan{Name: name, Dir: dir, Adopt: adopt, Config: c, Settings: settings, Skipped: f.skipped, Notes: f.notes, ReposDir: repos}, nil
		},
		Create: func(p *workspace.Plan) error {
			f.created = append(f.created, p.Name)
			f.agents = append(f.agents, p.Agents)
			if f.createErr != nil {
				return f.createErr
			}
			for i := range f.rows {
				if f.rows[i].Name == p.Name {
					f.rows[i].Workspace = true
					return nil
				}
			}
			f.rows = append(f.rows, wsRow(p.Name, true))
			return nil
		},
	}
	if f.info != nil || f.probe != nil {
		s.ImageAgents = func(ctx context.Context, tag string) (app.ImageInfo, error) {
			f.asked = append(f.asked, tag)
			if f.probe != nil {
				return f.probe(ctx, tag)
			}
			return *f.info, nil
		}
	}
	if f.build {
		s.BuildCmd = func(name, list string) *exec.Cmd {
			f.builds = append(f.builds, name+" "+list)
			if f.buildCmd != nil {
				return exec.Command(f.buildCmd[0], f.buildCmd[1:]...)
			}
			return exec.Command("true")
		}
	}
	return s
}

func wsRow(name string, ws bool) workspace.Entry {
	return workspace.Entry{Name: name, Dir: wsTestRoot + "/" + name, Workspace: ws}
}

// drainWS runs cmd and feeds the resulting messages back into m; it
// reports whether one of them was tea.Quit.
func drainWS(m *WorkspacePicker, cmd tea.Cmd) bool {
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
		default:
			_, next := m.Update(msg)
			queue = append(queue, next)
		}
	}
	return quit
}

func newWSTest(t *testing.T, f *fakeWorkspaces, preselect string) *WorkspacePicker {
	t.Helper()
	m := NewWorkspacePicker(context.Background(), f.selector(preselect))
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 20})
	drainWS(m, m.Init())
	return m
}

// wsKey sends key k and reports whether the selector quit.
// wsKey presses k. enter on an empty repos dir types ~/src first: it has
// no default (TestWorkspacePickerReposDir presses it on an empty one).
func wsKey(m *WorkspacePicker, k string) bool {
	if k == "enter" && m.mode == wsRepos && m.reposInput.Value() == "" {
		m.reposInput.SetValue("~/src")
	}
	_, cmd := m.Update(keyMsg(k))
	return drainWS(m, cmd)
}

func wsView(m *WorkspacePicker) string { return ansi.Strip(m.View().Content) }

func sampleWorkspaces() []workspace.Entry {
	return []workspace.Entry{wsRow("alpha", true), wsRow("beta", true), wsRow("old", false)}
}

// TestWorkspacePickerView: a plain list, the name and the path; a
// directory without atelier.toml dimmed and marked not adopted.
func TestWorkspacePickerView(t *testing.T) {
	f := &fakeWorkspaces{rows: sampleWorkspaces()}
	m := newWSTest(t, f, "")
	v := wsView(m)
	for _, want := range []string{
		"atelier  workspaces  ~/atelier/workspaces",
		" alpha  ~/atelier/workspaces/alpha ",
		" beta   ~/atelier/workspaces/beta ",
		" old    ~/atelier/workspaces/old  not adopted ",
		"enter open  n new workspace  / filter",
	} {
		if !strings.Contains(v, want) {
			t.Errorf("view lacks %q:\n%s", want, v)
		}
	}
	if strings.Contains(v, "open\n") || strings.Contains(v, "waiting") {
		t.Errorf("counts shown:\n%s", v)
	}
	// The path dimmed; the directory without atelier.toml dimmed.
	raw := m.View().Content
	if !strings.Contains(raw, dimStyle.Render("  ~/atelier/workspaces/beta")) || !strings.Contains(raw, dimStyle.Render("old  ")) ||
		!strings.Contains(raw, warnStyle.Bold(false).Render("  not adopted")) {
		t.Errorf("not dimmed:\n%q", raw)
	}
	// No preselection: the first row.
	if r := m.selected(); r == nil || r.Name != "alpha" {
		t.Fatalf("selected %v", r)
	}
	// Every size, also with the adopt confirmation: no line wider than
	// the screen, never more lines.
	for _, adopt := range []bool{false, true} {
		if adopt {
			f.settings = []workspace.PlannedSetting{{Key: "repos", Value: "~/src/work", From: workspace.DevcontainerFile}}
			f.skipped = []string{"CLAUDE_CODE_OAUTH_TOKEN: a secret, never written to atelier.toml (on the host, `atl token` stores it)"}
			m.Update(tea.WindowSizeMsg{Width: 100, Height: 20})
			wsKey(m, "G")
			wsKey(m, "enter")
			if m.mode != wsAdopt {
				t.Fatalf("no confirmation: %v", m.mode)
			}
		}
		for w := 0; w <= 60; w += 3 {
			for _, h := range []int{0, 1, 2, 4, 7} {
				m.Update(tea.WindowSizeMsg{Width: w, Height: h})
				v := m.View().Content
				if h > 0 && w > 0 && strings.Count(v, "\n")+1 > h {
					t.Fatalf("%dx%d: %d lines", w, h, strings.Count(v, "\n")+1)
				}
				for _, l := range strings.Split(v, "\n") {
					if ansi.StringWidth(l) > w {
						t.Fatalf("%dx%d: line too wide: %q", w, h, ansi.Strip(l))
					}
				}
			}
		}
	}
}

func TestWorkspacePickerOpen(t *testing.T) {
	f := &fakeWorkspaces{rows: sampleWorkspaces()}
	m := newWSTest(t, f, "beta")
	if r := m.selected(); r == nil || r.Name != "beta" {
		t.Fatalf("preselected %v", r)
	}
	wsKey(m, "k")
	wsKey(m, "up") // stops at the top
	if r := m.selected(); r.Name != "alpha" {
		t.Fatalf("after up: %s", r.Name)
	}
	wsKey(m, "jj") // one event, two moves
	if r := m.selected(); r.Name != "old" {
		t.Fatalf("after jj: %s", r.Name)
	}
	// A preselection that is gone: the first row.
	m = newWSTest(t, f, "gone")
	if r := m.selected(); r.Name != "alpha" {
		t.Fatalf("preselected gone: %s", r.Name)
	}
	// enter on a workspace opens it (quits with its name).
	wsKey(m, "j")
	if !wsKey(m, "enter") || m.Chosen() != "beta" {
		t.Fatalf("enter: chosen %q", m.Chosen())
	}
	if len(f.prepared) != 0 {
		t.Errorf("opening prepared %v", f.prepared)
	}
	// q and ctrl+c quit without a choice.
	for _, k := range []string{"q", "ctrl+c"} {
		m = newWSTest(t, f, "")
		if !wsKey(m, k) || m.Chosen() != "" {
			t.Errorf("%s: chosen %q", k, m.Chosen())
		}
	}
}

// TestWorkspacePickerAdopt: enter on a directory without atelier.toml
// shows what adopting it writes (Prepare: nothing written yet); y adopts
// it, n and esc cancel, other keys do nothing.
func TestWorkspacePickerAdopt(t *testing.T) {
	f := &fakeWorkspaces{rows: sampleWorkspaces(), notes: []string{`tmux_socket = "default": …`},
		settings: []workspace.PlannedSetting{
			{Key: "repos", Value: "~/src/work", From: workspace.DevcontainerFile},
			{Key: "sandbox.mounts", Value: "~/.work.npmrc", From: workspace.DevcontainerFile},
		},
		skipped: []string{"ANTHROPIC_API_KEY: a secret, never written to atelier.toml"}}
	m := newWSTest(t, f, "old")
	for _, cancel := range []string{"n", "esc"} {
		if wsKey(m, "enter") || m.mode != wsAdopt || m.Chosen() != "" {
			t.Fatalf("enter on old: mode %v chosen %q", m.mode, m.Chosen())
		}
		v := wsView(m)
		for _, want := range []string{
			"Adopt ~/atelier/workspaces/old as workspace old?",
			"It writes atelier.toml (keeping what is there) with:",
			"• repos = ~/src/work (from .devcontainer/devcontainer.json)",
			"• sandbox.mounts = ~/.work.npmrc (from .devcontainer/devcontainer.json)",
			"• skipped ANTHROPIC_API_KEY: a secret",
			"• note: tmux_socket",
			"Adopt it? y/n",
			"y adopt (as `atl workspace new old` does)  n/esc cancel",
		} {
			if !strings.Contains(v, want) {
				t.Errorf("confirmation lacks %q:\n%s", want, v)
			}
		}
		if strings.Contains(v, "~/atelier/workspaces/alpha") {
			t.Errorf("the list under the confirmation:\n%s", v)
		}
		if wsKey(m, "x"); m.mode != wsAdopt {
			t.Fatal("x left the confirmation")
		}
		if wsKey(m, cancel) || m.mode != wsNormal || len(f.created) != 0 {
			t.Fatalf("%s did not cancel: mode %v, created %v", cancel, m.mode, f.created)
		}
	}
	wsKey(m, "enter")
	if wsKey(m, "y") {
		t.Fatal("adopting quit")
	}
	if len(f.created) != 1 || f.created[0] != "old" || m.mode != wsNormal {
		t.Fatalf("created %v, mode %v", f.created, m.mode)
	}
	v := wsView(m)
	if !strings.Contains(v, "workspace old adopted — enter opens it; note: tmux_socket") || strings.Contains(v, "not adopted") {
		t.Errorf("after adopt:\n%s", v)
	}
	if r := m.selected(); r.Name != "old" || !r.Workspace || f.loads != 2 {
		t.Fatalf("selected %+v, loads %d", r, f.loads)
	}
	if !wsKey(m, "enter") || m.Chosen() != "old" {
		t.Fatalf("open adopted: %q", m.Chosen())
	}
	// Nothing to write: said.
	f = &fakeWorkspaces{rows: sampleWorkspaces()}
	m = newWSTest(t, f, "old")
	wsKey(m, "enter")
	if v := wsView(m); !strings.Contains(v, "no settings: every one at its default") {
		t.Errorf("no settings:\n%s", v)
	}
	// A failure is shown; back to the list.
	f.createErr = errors.New("workspace path too long")
	wsKey(m, "y")
	if m.mode != wsNormal || !strings.Contains(wsView(m), "workspace path too long") {
		t.Errorf("adopt error: mode %v\n%s", m.mode, wsView(m))
	}
}

// TestWorkspacePickerRefused: when adopting would be refused (a box's
// workspace whose repos are not known), enter and n show why and how,
// and nothing is asked or written.
func TestWorkspacePickerRefused(t *testing.T) {
	const hint = "/home/u/atelier/workspaces/box has a database (a devcontainer box's workspace?) and no repos were found"
	f := &fakeWorkspaces{rows: append(sampleWorkspaces(), wsRow("box", false)), refuse: map[string]error{"box": &workspace.AdoptDBError{Name: "box", Dir: wsTestRoot + "/box"}}}
	m := newWSTest(t, f, "box")
	m.Update(tea.WindowSizeMsg{Width: 250, Height: 20})
	// From the list: why, and its repos dir asked (the new workspace's
	// steps).
	if wsKey(m, "enter") || m.mode != wsRepos || len(f.created) != 0 || !strings.Contains(wsView(m), hint) || m.newName != "box" {
		t.Fatalf("enter on box: mode %v, created %v\n%s", m.mode, f.created, wsView(m))
	}
	wsKey(m, "esc")
	if len(f.created) != 0 || m.mode != wsNormal {
		t.Fatalf("esc after the hint: mode %v, created %v", m.mode, f.created)
	}
	wsKey(m, "n")
	typeWS(m, "box")
	wsKey(m, "enter") // repos
	wsKey(m, "enter") // agents
	if wsKey(m, "enter") || len(f.created) != 0 || m.mode != wsRepos || !strings.Contains(wsView(m), hint) {
		t.Fatalf("n box: created %v, mode %v\n%s", f.created, m.mode, wsView(m))
	}
	// Any other refusal is said at the name, before the next steps.
	f.refuse["long"] = errors.New("workspace path /home/u/atelier/workspaces/long is too long for the gate socket")
	wsKey(m, "esc")
	wsKey(m, "n")
	typeWS(m, "long")
	if wsKey(m, "enter") || m.mode != wsNew || !strings.Contains(wsView(m), "✗ workspace path /home/u/atelier/workspaces/long is too long for the gate socket") {
		t.Errorf("n long: mode %v\n%s", m.mode, wsView(m))
	}
}

func TestWorkspacePickerNew(t *testing.T) {
	f := &fakeWorkspaces{rows: sampleWorkspaces()}
	m := newWSTest(t, f, "")
	wsKey(m, "n")
	if m.mode != wsNew || !strings.Contains(wsView(m), "new workspace> ") {
		t.Fatalf("n: mode %v\n%s", m.mode, wsView(m))
	}
	// Letters typed go to the prompt, not to the list's keys.
	for _, c := range []struct{ typed, want string }{
		{"", "type the new workspace's name"},
		{"Bad", "invalid workspace name"},
		{"alpha", "workspace alpha already exists"},
	} {
		m.nameInput.SetValue(c.typed)
		if wsKey(m, "enter") || len(f.created) != 0 || m.mode != wsNew {
			t.Fatalf("%q: created %v, mode %v", c.typed, f.created, m.mode)
		}
		if v := wsView(m); !strings.Contains(v, c.want) {
			t.Errorf("%q: no %q:\n%s", c.typed, c.want, v)
		}
	}
	// Invalid while typing: said at once; an existing directory without
	// atelier.toml: it would be adopted.
	m.nameInput.SetValue("")
	typeWS(m, "X")
	if v := wsView(m); !strings.Contains(v, "invalid workspace name") {
		t.Errorf("typing X:\n%s", v)
	}
	m.nameInput.SetValue("")
	typeWS(m, "old")
	if v := wsView(m); !strings.Contains(v, "~/atelier/workspaces/old exists without atelier.toml: it is adopted (asked at the end)  enter next") {
		t.Errorf("typing old:\n%s", v)
	}
	// The steps, then the adopt confirmation, as from the list.
	wsKey(m, "enter")
	wsKey(m, "enter")
	wsKey(m, "enter")
	if m.mode != wsAdopt || len(f.created) != 0 || !strings.Contains(wsView(m), "Adopt ~/atelier/workspaces/old as workspace old?") {
		t.Fatalf("n old: mode %v, created %v\n%s", m.mode, f.created, wsView(m))
	}
	wsKey(m, "y")
	if len(f.created) != 1 || !strings.Contains(wsView(m), "workspace old adopted — enter opens it") {
		t.Errorf("n old y: created %v\n%s", f.created, wsView(m))
	}
	// esc cancels.
	wsKey(m, "n")
	wsKey(m, "esc")
	if m.mode != wsNormal || len(f.created) != 1 {
		t.Fatalf("esc: mode %v", m.mode)
	}
	// A new one is created at once, listed and selected; q in the name is
	// typed.
	wsKey(m, "n")
	typeWS(m, "aq-1")
	wsKey(m, "enter")
	wsKey(m, "enter")
	if wsKey(m, "enter") {
		t.Fatal("create quit")
	}
	if len(f.created) != 2 || f.created[1] != "aq-1" || m.mode != wsNormal {
		t.Fatalf("created %v, mode %v", f.created, m.mode)
	}
	if r := m.selected(); r == nil || r.Name != "aq-1" {
		t.Fatalf("selected %v", r)
	}
	if v := wsView(m); !strings.Contains(v, "workspace aq-1 created") || !strings.Contains(v, "aq-1   ~/atelier/workspaces/aq-1") {
		t.Errorf("after create:\n%s", v)
	}
	// A failure keeps the prompt, with the error.
	f.createErr = errors.New("permission denied")
	wsKey(m, "n")
	typeWS(m, "zz")
	wsKey(m, "enter")
	wsKey(m, "enter")
	wsKey(m, "enter")
	if m.mode != wsNew || !strings.Contains(wsView(m), "permission denied") {
		t.Errorf("create error: mode %v\n%s", m.mode, wsView(m))
	}
}

func typeWS(m *WorkspacePicker, s string) {
	for _, r := range s {
		wsKey(m, string(r))
	}
}

func TestWorkspacePickerFilter(t *testing.T) {
	f := &fakeWorkspaces{rows: sampleWorkspaces()}
	m := newWSTest(t, f, "")
	wsKey(m, "/")
	typeWS(m, "a")
	if v := wsView(m); strings.Contains(v, "old ") || len(m.vis) != 2 || !strings.Contains(v, "alpha ") || !strings.Contains(v, "beta ") {
		t.Errorf("filter a:\n%s", v)
	}
	if r := m.selected(); r.Name != "alpha" {
		t.Fatalf("filtered selection %s", r.Name)
	}
	wsKey(m, "down")
	wsKey(m, "enter") // apply
	if m.mode != wsNormal || m.filter != "a" || m.selected().Name != "beta" {
		t.Fatalf("apply: mode %v filter %q sel %s", m.mode, m.filter, m.selected().Name)
	}
	if !strings.Contains(wsView(m), "filter: /a") {
		t.Errorf("no filter hint:\n%s", wsView(m))
	}
	wsKey(m, "esc") // clears, the selection stays
	if m.filter != "" || len(m.vis) != 3 || m.selected().Name != "beta" {
		t.Fatalf("esc: filter %q, %d rows, sel %s", m.filter, len(m.vis), m.selected().Name)
	}
	wsKey(m, "/")
	typeWS(m, "zzz")
	if v := wsView(m); !strings.Contains(v, "no workspaces match /zzz") {
		t.Errorf("no match:\n%s", v)
	}
	wsKey(m, "enter")
	if wsKey(m, "enter") || m.Chosen() != "" {
		t.Fatal("enter with nothing shown opened something")
	}
}

func TestWorkspacePickerEmpty(t *testing.T) {
	f := &fakeWorkspaces{}
	m := NewWorkspacePicker(context.Background(), f.selector(""))
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 20})
	if v := wsView(m); !strings.Contains(v, "loading…") {
		t.Errorf("before load:\n%s", v)
	}
	drainWS(m, m.Init())
	if v := wsView(m); !strings.Contains(v, "no workspaces in ~/atelier/workspaces yet — press n to create one") {
		t.Errorf("empty:\n%s", v)
	}
	if wsKey(m, "enter") || m.Chosen() != "" {
		t.Fatal("enter on nothing")
	}
	wsKey(m, "n")
	typeWS(m, "first")
	wsKey(m, "enter")
	wsKey(m, "enter")
	wsKey(m, "enter")
	if r := m.selected(); r == nil || r.Name != "first" {
		t.Fatalf("selected %v", r)
	}
	// A list that cannot be read is said.
	m = NewWorkspacePicker(context.Background(), WorkspaceSelector{Root: "/r", Load: func(context.Context) ([]workspace.Entry, error) {
		return nil, fmt.Errorf("open /r: permission denied")
	}})
	drainWS(m, m.Init())
	if v := wsView(m); !strings.Contains(v, "cannot list the workspaces in /r: open /r: permission denied") {
		t.Errorf("load error:\n%s", v)
	}
}

// TestSwitchWorkspaceKey: w leaves the task TUI for the workspace
// selector like q quits (once no operation is in flight); q or ctrl+c
// meanwhile make it a plain quit. The workspace's name is on the status
// line.
func TestSwitchWorkspaceKey(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	m, _ := newTest(t, fb)
	m.Update(tea.WindowSizeMsg{Width: 200, Height: 40})
	if !strings.Contains(plainView(m), "w workspace") {
		t.Errorf("help lacks w:\n%s", plainView(m))
	}
	if !isQuit(press(m, "w")) || !m.SwitchRequested() {
		t.Fatal("idle w does not quit to switch")
	}

	m, _ = newTest(t, fb)
	m.workspace = "alpha"
	lines := strings.Split(plainView(m), "\n")
	// The top bar names the workspace.
	if hd := lines[0]; !strings.HasPrefix(hd, " atelier  alpha") || ansi.StringWidth(hd) > 120 {
		t.Errorf("top bar %q", hd)
	}
	op := press(m, "s")
	if isQuit(press(m, "w")) || !m.quitRequested || !m.switching {
		t.Fatal("w quit with an op in flight")
	}
	if !strings.Contains(plainView(m), "switching workspace when they finish") {
		t.Errorf("no notice:\n%s", plainView(m))
	}
	if _, cmd := m.Update(op()); !isQuit(cmd) || !m.SwitchRequested() {
		t.Fatal("no switch after the op ended")
	}

	// q after w: a plain quit.
	m, _ = newTest(t, fb)
	op = press(m, "s")
	press(m, "w")
	press(m, "q")
	if _, cmd := m.Update(op()); !isQuit(cmd) || m.SwitchRequested() {
		t.Fatal("q after w still switches")
	}
	// ctrl+c after w forces a quit, no switch.
	m, _ = newTest(t, fb)
	press(m, "s")
	press(m, "w")
	if !isQuit(press(m, "ctrl+c")) || !m.Forced() || m.SwitchRequested() {
		t.Fatal("ctrl+c after w")
	}
	// w while in an input mode is typed, not a switch.
	m, _ = newTest(t, fb)
	key(m, "/")
	key(m, "w")
	if m.switching || m.filter != "w" {
		t.Fatalf("w in the filter: switching %v filter %q", m.switching, m.filter)
	}
}

// TestWorkspacePickerNarrow: too narrow for the box, the list takes the
// whole width (the selected row highlighted across it).
func TestWorkspacePickerNarrow(t *testing.T) {
	f := &fakeWorkspaces{rows: sampleWorkspaces()}
	m := newWSTest(t, f, "")
	for _, size := range [][2]int{{22, 20}, {100, 6}} {
		m.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		if m.boxed() {
			t.Fatalf("%v: boxed", size)
		}
		found := false
		for _, l := range strings.Split(m.View().Content, "\n") {
			if strings.Contains(ansi.Strip(l), "alpha") {
				found = true
				if w := ansi.StringWidth(l); w != size[0] {
					t.Errorf("%v: selected row %d cells wide: %q", size, w, ansi.Strip(l))
				}
			}
		}
		if !found {
			t.Errorf("%v: no alpha row:\n%s", size, wsView(m))
		}
	}
}

// TestWorkspacePickerTheme: the selector's colours follow the terminal's
// background as the task list's do (its inputs too).
func TestWorkspacePickerTheme(t *testing.T) {
	t.Cleanup(func() { applyTheme(true) })
	m := newWSTest(t, &fakeWorkspaces{rows: sampleWorkspaces()}, "")
	dark := m.nameInput.Styles().Focused.Prompt.GetForeground()
	m.Update(tea.BackgroundColorMsg{Color: color.White})
	if isDark || m.nameInput.Styles().Focused.Prompt.GetForeground() == dark {
		t.Fatal("a light background kept the dark colours")
	}
	m.Update(tea.BackgroundColorMsg{Color: color.Black})
	if !isDark || m.nameInput.Styles().Focused.Prompt.GetForeground() != dark {
		t.Fatal("a dark background did not bring the dark colours back")
	}
}

// TestWorkspacePickerNewSteps: after its name, a new workspace asks its
// repos dir, the agents of its task image and, when both, its default
// agent; it is created with repos and harness set as answered, then the
// selector offers to build its image (atl -w <name> image build) and
// opens it, built or not.
func TestWorkspacePickerNewSteps(t *testing.T) {
	f := &fakeWorkspaces{rows: sampleWorkspaces(), build: true}
	m := newWSTest(t, f, "")
	wsKey(m, "n")
	typeWS(m, "work")
	wsKey(m, "enter")
	if m.mode != wsRepos || !strings.Contains(wsView(m), "repos dir> ") || !strings.Contains(wsView(m), "step 2 of 4") {
		t.Fatalf("after the name: %v\n%s", m.mode, wsView(m))
	}
	typeWS(m, "~/src/work")
	wsKey(m, "enter")
	v := wsView(m)
	if m.mode != wsAgents || !strings.Contains(v, "New workspace work: agents") || !strings.Contains(v, "1  Claude Code") ||
		!strings.Contains(v, "3  Both") || !strings.Contains(v, "step 3 of 4") || m.choice.picked() != "claude" {
		t.Fatalf("agents step: %v\n%s", m.mode, v)
	}
	wsKey(m, "3")
	v = wsView(m)
	if m.mode != wsDefault || !strings.Contains(v, "default harness") || !strings.Contains(v, "No default") || len(f.created) != 0 {
		t.Fatalf("default step: %v\n%s", m.mode, v)
	}
	if m.choice.picked() != "" {
		t.Errorf("default preselected %q, want no default", m.choice.picked())
	}
	if wsKey(m, "2") { // Antigravity
		t.Fatal("quit before the build question")
	}
	// The repos dir made absolute; the agents recorded.
	if len(f.created) != 1 || !reflect.DeepEqual(f.cfgs[len(f.cfgs)-1], workspace.Config{Repos: "/home/u/src/work", Harness: "antigravity"}) ||
		fmt.Sprint(f.agents) != "[[claude antigravity]]" {
		t.Fatalf("created %v with %+v, agents %v", f.created, f.cfgs, f.agents)
	}
	v = wsView(m)
	q := buildText(m)
	if m.mode != wsBuild || !strings.Contains(v, "Workspace work created") || !strings.Contains(v, "harness = antigravity (from --harness)") ||
		!strings.Contains(q, "Build its own task image atelier-task-work (once built; until then the shared atelier-task) with Claude Code and Antigravity now?") ||
		!strings.Contains(q, "`atl -w work image build --agents claude,antigravity --yes`") {
		t.Fatalf("build question: %v\n%s\n%s", m.mode, v, q)
	}
	_, cmd := m.Update(keyMsg("y"))
	if cmd == nil || len(f.builds) != 1 || f.builds[0] != "work claude,antigravity" {
		t.Fatalf("y: builds %v", f.builds)
	}
	if !drainWS(m, func() tea.Msg { return wsBuiltMsg{} }) || m.Chosen() != "work" {
		t.Errorf("after the build: chosen %q", m.Chosen())
	}

	// One agent: no default step, no harness written; n opens it unbuilt.
	f = &fakeWorkspaces{rows: sampleWorkspaces(), build: true}
	m = newWSTest(t, f, "")
	wsKey(m, "n")
	typeWS(m, "solo")
	wsKey(m, "enter")
	wsKey(m, "enter")
	wsKey(m, "2") // Antigravity
	if m.mode != wsBuild || !reflect.DeepEqual(f.cfgs[len(f.cfgs)-1], workspace.Config{Repos: "/home/u/src"}) || fmt.Sprint(f.agents) != "[[antigravity]]" {
		t.Fatalf("one agent: %v %+v %v", m.mode, f.cfgs, f.agents)
	}
	if q := buildText(m); !strings.Contains(q, "with Antigravity now?") {
		t.Errorf("build question:\n%s", q)
	}
	if !wsKey(m, "n") || m.Chosen() != "solo" || len(f.builds) != 0 {
		t.Errorf("n: chosen %q, builds %v", m.Chosen(), f.builds)
	}

	// esc at the question stays in the selector; esc at a step cancels.
	f = &fakeWorkspaces{rows: sampleWorkspaces(), build: true}
	m = newWSTest(t, f, "")
	wsKey(m, "n")
	typeWS(m, "later")
	wsKey(m, "enter")
	wsKey(m, "enter")
	wsKey(m, "enter")
	if wsKey(m, "esc") || m.mode != wsNormal || m.Chosen() != "" || !strings.Contains(wsView(m), "workspace later created — enter opens it") {
		t.Errorf("esc at the question: %v\n%s", m.mode, wsView(m))
	}
	for _, steps := range [][]string{{}, {"enter"}, {"enter", "3"}} {
		wsKey(m, "n")
		typeWS(m, "gone")
		wsKey(m, "enter")
		for _, k := range steps {
			wsKey(m, k)
		}
		wsKey(m, "esc")
		if m.mode != wsNormal || len(f.created) != 1 || !strings.Contains(wsView(m), "new workspace cancelled") {
			t.Errorf("esc after %v: %v, created %v", steps, m.mode, f.created)
		}
	}

	// Every step fits a small screen.
	for _, size := range [][2]int{{100, 20}, {60, 12}, {30, 8}, {12, 5}} {
		m.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		wsKey(m, "n")
		typeWS(m, "fit")
		for _, k := range []string{"enter", "enter", "3"} {
			wsKey(m, k)
			lines := strings.Split(m.View().Content, "\n")
			if len(lines) > size[1] {
				t.Errorf("%v after %s: %d lines", size, k, len(lines))
			}
			for _, l := range lines {
				if ansi.StringWidth(l) > size[0] {
					t.Errorf("%v after %s: too wide %q", size, k, ansi.Strip(l))
				}
			}
		}
		wsKey(m, "esc")
	}
}

// buildText is the build question, unwrapped.
func buildText(m *WorkspacePicker) string {
	return ansi.Strip(strings.Join(m.buildLines(1000, 100), " "))
}

// TestWorkspacePickerSharedImage: the agents step asks the shared task
// image what it has and preselects it; the build installs only what was
// chosen (written as the workspace's tables). A workspace with its own image names it; a custom one is
// not offered a build.
func TestWorkspacePickerSharedImage(t *testing.T) {
	f := &fakeWorkspaces{rows: sampleWorkspaces(), build: true,
		info: &app.ImageInfo{Present: true, Agents: []harness.Name{harness.Claude, harness.Antigravity}}}
	m := newWSTest(t, f, "")
	wsKey(m, "n")
	typeWS(m, "second")
	wsKey(m, "enter")
	wsKey(m, "enter")
	in := strings.Join(m.choice.intro, " ")
	if m.mode != wsAgents || fmt.Sprint(f.asked) != "[atelier-task]" || m.choice.picked() != "claude,antigravity" ||
		!strings.Contains(in, "The shared atelier-task has Claude Code and Antigravity now.") ||
		!strings.Contains(in, "Repos dir: ~/src.") {
		t.Fatalf("agents step: %v %v %q\n%s", m.mode, f.asked, m.choice.picked(), in)
	}
	wsKey(m, "1") // Claude Code only
	if fmt.Sprint(f.agents) != "[[claude]]" || m.mode != wsBuild {
		t.Fatalf("recorded %v, mode %v", f.agents, m.mode)
	}
	if q := buildText(m); !strings.Contains(q, "with Claude Code now? It runs") || strings.Contains(q, "kept") ||
		!strings.Contains(q, "--agents claude --yes") {
		t.Errorf("build question: %s", q)
	}
	m.Update(keyMsg("y"))
	if fmt.Sprint(f.builds) != "[second claude]" {
		t.Errorf("builds %v", f.builds)
	}

	// Its own image: named, nothing kept.
	f = &fakeWorkspaces{rows: sampleWorkspaces(), build: true, image: "corp/dev",
		info: &app.ImageInfo{Present: true, Agents: []harness.Name{harness.Antigravity}}}
	m = newWSTest(t, f, "")
	wsKey(m, "n")
	typeWS(m, "own")
	wsKey(m, "enter")
	wsKey(m, "enter")
	if fmt.Sprint(f.asked) != "[corp/dev]" || !strings.Contains(strings.Join(m.choice.intro, " "), "its task image corp/dev ([sandbox] image)") ||
		m.choice.picked() != "antigravity" {
		t.Fatalf("own image: %v %q %v", f.asked, m.choice.picked(), m.choice.intro)
	}
	wsKey(m, "1")
	if q := buildText(m); !strings.Contains(q, "--agents claude --yes") || strings.Contains(q, "kept") {
		t.Errorf("own image build: %s", q)
	}

	// A custom image: no build question.
	f = &fakeWorkspaces{rows: sampleWorkspaces(), build: true, image: "corp/dev",
		info: &app.ImageInfo{Present: true, Agents: []harness.Name{harness.Claude}, Custom: true}}
	m = newWSTest(t, f, "")
	wsKey(m, "n")
	typeWS(m, "cust")
	wsKey(m, "enter")
	wsKey(m, "enter")
	wsKey(m, "1")
	if m.mode != wsNormal || len(f.created) != 1 || !strings.Contains(m.status, "custom image corp/dev: atl doesn't build it") {
		t.Errorf("custom: %v %q", m.mode, m.status)
	}

	// The probe in flight: esc cancels, a late answer is ignored.
	block := make(chan struct{})
	f = &fakeWorkspaces{rows: sampleWorkspaces(), build: true, probe: func(ctx context.Context, tag string) (app.ImageInfo, error) {
		<-block
		return app.ImageInfo{}, errors.New("docker: not reachable")
	}}
	m = newWSTest(t, f, "")
	wsKey(m, "n")
	typeWS(m, "slow")
	wsKey(m, "enter")
	m.reposInput.SetValue("~/src")
	_, cmd := m.Update(keyMsg("enter"))
	_, cmd = m.Update(cmd()) // the repos dir checked (Prepare)
	if m.mode != wsProbe || !strings.Contains(wsView(m), "Asking the task image atelier-task") {
		t.Fatalf("probe: %v\n%s", m.mode, wsView(m))
	}
	wsKey(m, "esc")
	close(block)
	m.Update(cmd())
	if m.mode != wsNormal {
		t.Errorf("late answer: %v", m.mode)
	}
	// A failing probe: Claude Code preselected.
	f.probe = func(context.Context, string) (app.ImageInfo, error) {
		return app.ImageInfo{}, errors.New("docker: not reachable")
	}
	wsKey(m, "n")
	typeWS(m, "slow")
	wsKey(m, "enter")
	wsKey(m, "enter")
	if m.mode != wsAgents || m.choice.picked() != "claude" {
		t.Errorf("failed probe: %v %q", m.mode, m.choice.picked())
	}
}

// TestWorkspacePickerReposDir: the repos dir has no default: the input
// starts empty, its placeholder names no default, and enter on it empty
// is refused (with $ATL_REPOS set too); a path Prepare refuses says why;
// the path is resolved and shown with the repos found.
func TestWorkspacePickerReposDir(t *testing.T) {
	t.Setenv("ATL_REPOS", "/home/u/code")
	f := &fakeWorkspaces{rows: sampleWorkspaces(), reposErr: map[string]error{
		"~/src/missing": &workspace.ReposError{Path: "/home/u/src/missing", Msg: "repos (from --repos): /home/u/src/missing does not exist"}}}
	m := newWSTest(t, f, "")
	wsKey(m, "n")
	typeWS(m, "work")
	wsKey(m, "enter")
	if v := wsView(m); !strings.Contains(v, "repos dir> the directory that holds your git repos (required)") || strings.Contains(v, "empty") || m.reposInput.Value() != "" {
		t.Errorf("placeholder:\n%s", v)
	}
	n := len(f.prepared)
	_, cmd := m.Update(keyMsg("enter")) // empty, not through wsKey
	drainWS(m, cmd)
	if m.mode != wsRepos || !m.statusErr || !strings.Contains(m.status, "type the directory that holds your git repos (there is no default)") || len(f.prepared) != n {
		t.Fatalf("empty: %v %q", m.mode, m.status)
	}
	typeWS(m, "~/src/missing")
	wsKey(m, "enter")
	if m.mode != wsRepos || !m.statusErr || !strings.Contains(m.status, "/home/u/src/missing does not exist") {
		t.Fatalf("missing dir: %v %q", m.mode, m.status)
	}
	m.reposInput.SetValue("~/src")
	wsKey(m, "enter")
	if m.mode != wsAgents || !strings.Contains(strings.Join(m.choice.intro, " "), "Repos dir: ~/src.") {
		t.Fatalf("existing dir: %v %q", m.mode, m.status)
	}
	wsKey(m, "1")
	if got := f.cfgs[len(f.cfgs)-1].Repos; got != "/home/u/src" {
		t.Errorf("repos written %q", got)
	}
}

// TestWorkspacePickerHostOnly: with the sandbox off the agents step asks
// which agents the user will run, and nothing offers a build.
func TestWorkspacePickerHostOnly(t *testing.T) {
	f := &fakeWorkspaces{rows: sampleWorkspaces(), hostOnly: true}
	m := newWSTest(t, f, "")
	wsKey(m, "n")
	typeWS(m, "here")
	wsKey(m, "enter")
	wsKey(m, "enter")
	in := strings.Join(m.choice.intro, " ")
	if !strings.Contains(in, "Which agents will you use? Install them on this machine") || strings.Contains(in, "task image") {
		t.Errorf("intro: %s", in)
	}
	wsKey(m, "2")
	if m.mode != wsNormal || fmt.Sprint(f.agents) != "[[antigravity]]" || !strings.Contains(m.status, "workspace here created") {
		t.Errorf("after: %v %v %q", m.mode, f.agents, m.status)
	}
}

// TestWorkspacePickerBuildFails: the build's command writing to stderr
// and failing (it crashed the selector) leaves the selector with its last
// line, the workspace selected.
func TestWorkspacePickerBuildFails(t *testing.T) {
	f := &fakeWorkspaces{rows: sampleWorkspaces(), build: true,
		buildCmd: []string{"sh", "-c", "echo 'pulling base' >&2; echo 'atl: cannot reach the Docker daemon' >&2; exit 1"}}
	m := newWSTest(t, f, "")
	wsKey(m, "n")
	typeWS(m, "boom")
	wsKey(m, "enter")
	wsKey(m, "enter")
	wsKey(m, "1")
	if m.mode != wsBuild {
		t.Fatalf("mode %v", m.mode)
	}
	// What y runs, as Bubble Tea runs it: the terminal's streams set.
	x, done := m.buildExec(m.created)
	var term strings.Builder
	x.SetStdin(strings.NewReader("\n"))
	x.SetStdout(&term)
	x.SetStderr(&term)
	err := x.Run()
	if err == nil || !strings.Contains(term.String(), "cannot reach the Docker daemon") {
		t.Fatalf("run: %v %q", err, term.String())
	}
	if drainWS(m, func() tea.Msg { return done(err) }) || m.Chosen() != "" {
		t.Fatalf("a failed build opened the workspace")
	}
	if m.mode != wsNormal || !m.statusErr || m.status != "atl image build: cannot reach the Docker daemon — enter opens boom" || m.selName != "boom" {
		t.Errorf("after: %v %q %q", m.mode, m.status, m.selName)
	}
	if !wsKey(m, "enter") || m.Chosen() != "boom" {
		t.Errorf("enter: %q", m.Chosen())
	}
}

// TestWorkspacePickerPrepareAsync: Prepare (a scan of the repos dir, git
// run in each directory: slow on a network or hung file system) runs off
// the Update loop at each step, once; while it runs keys wait, but esc,
// which drops its answer.
func TestWorkspacePickerPrepareAsync(t *testing.T) {
	f := &fakeWorkspaces{rows: sampleWorkspaces()}
	s := f.selector("old")
	release := make(chan struct{}) // lets one Prepare through
	prep := s.Prepare
	s.Prepare = func(name string, cfg workspace.Config) (*workspace.Plan, error) {
		<-release
		return prep(name, cfg)
	}
	m := NewWorkspacePicker(context.Background(), s)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 20})
	drainWS(m, m.Init())
	// press presses k: Update must not wait for Prepare.
	press := func(k string) tea.Cmd {
		t.Helper()
		done := make(chan tea.Cmd, 1)
		go func() { _, cmd := m.Update(keyMsg(k)); done <- cmd }()
		select {
		case cmd := <-done:
			return cmd
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: Update waits for Prepare", k)
			return nil
		}
	}
	// answer lets the Prepare of cmd through and returns its answer.
	answer := func(cmd tea.Cmd) tea.Msg {
		t.Helper()
		if cmd == nil {
			t.Fatal("no Prepare started")
		}
		msgs := make(chan tea.Msg, 1)
		go func() { msgs <- cmd() }()
		release <- struct{}{}
		return <-msgs
	}

	// enter on a directory without atelier.toml: checking, said; other
	// keys wait; the answer asks to adopt it, Prepare run once.
	cmd := press("enter")
	if m.mode != wsNormal || m.preparing == "" || !strings.Contains(wsView(m), "working… checking what adopting old writes…") {
		t.Fatalf("enter on old: mode %v\n%s", m.mode, wsView(m))
	}
	if press("q") != nil || press("k") != nil || m.selName != "old" {
		t.Fatalf("keys while checking: selected %q", m.selName)
	}
	m.Update(answer(cmd))
	if m.mode != wsAdopt || m.preparing != "" || fmt.Sprint(f.prepared) != "[old]" {
		t.Fatalf("adopt: mode %v, prepared %v", m.mode, f.prepared)
	}
	// esc drops the check: its late answer is ignored.
	wsKey(m, "esc")
	cmd = press("enter")
	press("esc")
	if m.mode != wsNormal || m.preparing != "" {
		t.Fatalf("esc: mode %v, preparing %q", m.mode, m.preparing)
	}
	m.Update(answer(cmd))
	if m.mode != wsNormal || m.adopt != nil {
		t.Fatalf("late answer: mode %v", m.mode)
	}

	// The new workspace's steps: its name, its repos dir, its agents.
	wsKey(m, "n")
	typeWS(m, "work")
	cmd = press("enter")
	press("x")
	if m.mode != wsNew || m.nameInput.Value() != "work" || !strings.Contains(wsView(m), "working… checking workspace work…") {
		t.Fatalf("name: mode %v %q\n%s", m.mode, m.nameInput.Value(), wsView(m))
	}
	m.Update(answer(cmd))
	if m.mode != wsRepos {
		t.Fatalf("after name: mode %v", m.mode)
	}
	m.reposInput.SetValue("~/src")
	cmd = press("enter")
	if m.mode != wsRepos || !strings.Contains(wsView(m), "working… checking the repos dir ~/src…") {
		t.Fatalf("repos: mode %v\n%s", m.mode, wsView(m))
	}
	m.Update(answer(cmd))
	if m.mode != wsAgents || m.newRepos != "/home/u/src" {
		t.Fatalf("after repos: mode %v %q", m.mode, m.newRepos)
	}
	cmd = press("1")
	if m.mode != wsAgents || len(f.created) != 0 || !strings.Contains(wsView(m), "working… planning workspace work…") {
		t.Fatalf("agents: mode %v, created %v\n%s", m.mode, f.created, wsView(m))
	}
	_, next := m.Update(answer(cmd))
	drainWS(m, next)
	if m.mode != wsNormal || fmt.Sprint(f.created) != "[work]" || fmt.Sprint(f.agents) != "[[claude]]" {
		t.Fatalf("created %v %v, mode %v", f.created, f.agents, m.mode)
	}
}
