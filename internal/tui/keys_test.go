package tui

import (
	"reflect"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/model"
)

// TestNavKey: the list keys every dialog shares, clamped to the rows;
// k/j only with navLetters, shift+tab/tab only with navTab.
func TestNavKey(t *testing.T) {
	all := navLetters | navTab
	for _, tc := range []struct {
		key    string
		cur, n int
		set    navSet
		want   int
		ok     bool
	}{
		{"up", 3, 5, 0, 2, true},
		{"ctrl+p", 3, 5, 0, 2, true},
		{"up", 0, 5, 0, 0, true},
		{"down", 3, 5, 0, 4, true},
		{"ctrl+n", 3, 5, 0, 4, true},
		{"down", 4, 5, 0, 4, true},
		{"pgup", 15, 30, 0, 15 - dialogPage, true},
		{"pgup", 3, 30, 0, 0, true},
		{"pgdown", 3, 30, 0, 3 + dialogPage, true},
		{"pgdown", 25, 30, 0, 29, true},
		{"home", 4, 5, 0, 0, true},
		{"end", 0, 5, 0, 4, true},
		{"end", 0, 0, all, 0, true}, // no rows: 0
		{"k", 3, 5, navLetters, 2, true},
		{"j", 3, 5, navLetters, 4, true},
		{"k", 3, 5, navTab, 3, false}, // letters type into a filter
		{"j", 3, 5, 0, 3, false},
		{"shift+tab", 3, 5, navTab, 2, true},
		{"tab", 3, 5, navTab, 4, true},
		{"shift+tab", 3, 5, navLetters, 3, false},
		{"tab", 3, 5, navLetters, 3, false},
		{"enter", 3, 5, all, 3, false},
		{"x", 3, 5, all, 3, false},
	} {
		got, ok := navKey(tc.key, tc.cur, tc.n, tc.set)
		if got != tc.want || ok != tc.ok {
			t.Errorf("navKey(%q, %d, %d, %b) = %d, %v; want %d, %v", tc.key, tc.cur, tc.n, tc.set, got, ok, tc.want, tc.ok)
		}
	}
}

// TestNavDeltaPage: page is asked only for pgup/pgdown (the main list's
// is a layout).
func TestNavDeltaPage(t *testing.T) {
	calls := 0
	page := func() int { calls++; return 7 }
	for _, k := range []string{"up", "down", "home", "end", "j", "q"} {
		navDelta(k, 3, page, navLetters)
	}
	if calls != 0 {
		t.Errorf("page asked %d times for keys that do not page", calls)
	}
	if d, ok := navDelta("pgdown", 3, page, 0); d != 7 || !ok {
		t.Errorf("pgdown: %d, %v", d, ok)
	}
	if d, ok := navDelta("pgup", 3, page, 0); d != -7 || !ok {
		t.Errorf("pgup: %d, %v", d, ok)
	}
}

// TestKeepTail: a dialog cut to h lines keeps its last k (the keys),
// dropping the lines above them first.
func TestKeepTail(t *testing.T) {
	lines := []string{"a", "b", "c", "d", "", "keys"}
	for _, tc := range []struct {
		k, h int
		want []string
	}{
		{2, 6, []string{"a", "b", "c", "d", "", "keys"}},
		{2, 9, []string{"a", "b", "c", "d", "", "keys"}},
		{2, 4, []string{"a", "b", "", "keys"}},
		{3, 4, []string{"a", "d", "", "keys"}},
		{2, 2, []string{"", "keys"}},
		{2, 1, []string{"keys"}},     // the keys do not fit: their end
		{3, 2, []string{"", "keys"}}, // k >= h
		{9, 3, []string{"d", "", "keys"}},
	} {
		in := append([]string(nil), lines...)
		if got := keepTail(in, tc.k, tc.h); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("keepTail(k %d, h %d) = %q; want %q", tc.k, tc.h, got, tc.want)
		}
	}
}

// TestJoinBlocks: a blank line between non-empty blocks when sep is set;
// empty blocks take no line or separator.
func TestJoinBlocks(t *testing.T) {
	blocks := [][]string{{"head"}, nil, {"why", "• x"}, {}, {"last"}}
	if got, want := joinBlocks(blocks, true), []string{"head", "", "why", "• x", "", "last"}; !reflect.DeepEqual(got, want) {
		t.Errorf("sep: %q; want %q", got, want)
	}
	if got, want := joinBlocks(blocks, false), []string{"head", "why", "• x", "last"}; !reflect.DeepEqual(got, want) {
		t.Errorf("no sep: %q; want %q", got, want)
	}
	if got := joinBlocks([][]string{nil, {"a"}}, true); !reflect.DeepEqual(got, []string{"a"}) {
		t.Errorf("empty first block: %q", got)
	}
}

// TestReplayRunes: several runes in one event replay one at a time; a
// single rune, a named key or one with alt/ctrl is left to the caller.
func TestReplayRunes(t *testing.T) {
	var got []string
	h := func(msg tea.KeyPressMsg) tea.Cmd { got = append(got, msg.String()); return nil }
	if _, ok := replayRunes(textKey("j/a"), h); !ok || !reflect.DeepEqual(got, []string{"j", "/", "a"}) {
		t.Errorf("replayed %q (ok %v)", got, ok)
	}
	got = nil
	for _, msg := range []tea.KeyPressMsg{textKey("j"), keyMsg("down"), {Code: tea.KeyExtended, Text: "jk", Mod: tea.ModAlt}} {
		if _, ok := replayRunes(msg, h); ok {
			t.Errorf("%q replayed", msg.String())
		}
	}
	if len(got) != 0 {
		t.Errorf("handled %q", got)
	}
}

// TestListKeysUnified: the list keys behave alike across the main list,
// the workspace selector, the learnings view and the dialogs.
func TestListKeysUnified(t *testing.T) {
	// Main list (beta, alpha, gamma, delta under their headers): home/end
	// and ctrl+n/ctrl+p.
	m, _ := newTest(t, &fakeBackend{tasks: sampleTasks()})
	for _, step := range []struct{ key, want string }{
		{"end", "delta"}, {"ctrl+p", "gamma"}, {"home", "beta"}, {"ctrl+n", "alpha"},
	} {
		key(m, step.key)
		if s := m.selected().Task.Slug; s != step.want {
			t.Fatalf("main list %s: %s, want %s", step.key, s, step.want)
		}
	}

	// Workspace selector: ctrl+n/ctrl+p.
	ws := newWSTest(t, &fakeWorkspaces{rows: sampleWorkspaces()}, "")
	wsKey(ws, "ctrl+n")
	if r := ws.selected(); r.Name != "beta" {
		t.Fatalf("workspaces ctrl+n: %s", r.Name)
	}
	wsKey(ws, "ctrl+p")
	if r := ws.selected(); r.Name != "alpha" {
		t.Fatalf("workspaces ctrl+p: %s", r.Name)
	}

	// Learnings: ctrl+n/ctrl+p.
	lm := openLearn(t, sampleLearnings())
	sel := lm.learn.sel
	key(lm, "ctrl+n")
	if lm.learn.sel != sel+1 {
		t.Fatalf("learnings ctrl+n: %d, want %d", lm.learn.sel, sel+1)
	}
	key(lm, "ctrl+p")
	if lm.learn.sel != sel {
		t.Fatalf("learnings ctrl+p: %d, want %d", lm.learn.sel, sel)
	}

	// Harness picker: shift+tab goes back up, as tab goes down.
	hp := newHarnessPicker(3, "gamma", harnessSession, &harness.ChoiceError{Available: []harness.Name{harness.Claude, harness.Antigravity}})
	hp.update(keyMsg("tab"))
	if hp.picked() != harness.Antigravity {
		t.Fatalf("harness picker tab: %q", hp.picked())
	}
	hp.update(keyMsg("shift+tab"))
	if hp.picked() != harness.Claude {
		t.Fatalf("harness picker shift+tab: %q", hp.picked())
	}

	// Session picker: tab/shift+tab move as in the other dialogs.
	sp := newSessionPicker(1, "x", []app.SessionChoice{
		{Session: model.Session{ID: 1, LastEventAt: t0}},
		{Session: model.Session{ID: 2, LastEventAt: t0.Add(-time.Minute)}},
	})
	if sp.cursor != 1 {
		t.Fatalf("session picker starts on %d", sp.cursor)
	}
	sp.update(keyMsg("tab"))
	if sp.cursor != 2 {
		t.Fatalf("session picker tab: %d", sp.cursor)
	}
	sp.update(keyMsg("shift+tab"))
	sp.update(keyMsg("shift+tab"))
	if sp.cursor != 0 {
		t.Fatalf("session picker shift+tab: %d", sp.cursor)
	}

	// A choice: pgdown/pgup reach its ends.
	c := newChoice("t", nil, []choiceOpt{{value: "a"}, {value: "b"}, {value: "c"}}, "b")
	c.update("pgdown")
	if c.picked() != "c" {
		t.Fatalf("choice pgdown: %s", c.picked())
	}
	c.update("pgup")
	if c.picked() != "a" {
		t.Fatalf("choice pgup: %s", c.picked())
	}
}
