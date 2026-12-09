package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// pump runs cmd and feeds the resulting messages back into m, as Bubble
// Tea would, until none are left (at most 1000 commands). Batches are
// flattened; messages skip reports true for (timers the test does not
// wait for, say) are dropped; skip may be nil. It reports whether one of
// the messages was tea.Quit.
func pump(m tea.Model, cmd tea.Cmd, skip func(tea.Msg) bool) bool {
	quit := false
	queue := []tea.Cmd{cmd}
	for n := 0; len(queue) > 0 && n < 1000; n++ {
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
			if skip != nil && skip(msg) {
				continue
			}
			_, next := m.Update(msg)
			queue = append(queue, next)
		}
	}
	return quit
}

// fits fails the test (without stopping it) if a line of view is wider
// than w or, when h > 0, view has more than h lines; what prefixes the
// errors. It reports whether view fits.
func fits(t testing.TB, view string, w, h int, what string) bool {
	t.Helper()
	ok := true
	lines := strings.Split(view, "\n")
	if h > 0 && len(lines) > h {
		t.Errorf("%s: %d lines, want at most %d", what, len(lines), h)
		ok = false
	}
	for _, l := range lines {
		if lw := ansi.StringWidth(l); lw > w {
			t.Errorf("%s: line wider than %d (%d): %q", what, w, lw, ansi.Strip(l))
			ok = false
		}
	}
	return ok
}

// lastOf returns the last message of type T in msgs (the messages a test
// model scheduled, say); it fails the test if there is none.
func lastOf[T tea.Msg](t testing.TB, msgs []tea.Msg) T {
	t.Helper()
	var last T
	found := false
	for _, x := range msgs {
		if m, ok := x.(T); ok {
			last, found = m, true
		}
	}
	if !found {
		t.Fatalf("no %T among the %d scheduled messages", last, len(msgs))
	}
	return last
}
