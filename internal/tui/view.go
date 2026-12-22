package tui

import (
	"fmt"
	"image/color"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/learn"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/palette"
	"github.com/andreujuanc/atelier/internal/textutil"
)

// dotFor returns the glyph (one cell) and style of a task row's state dot.
func dotFor(k dotKind) (string, lipgloss.Style) {
	st := k.state()
	if st == "" {
		return " ", lipgloss.NewStyle()
	}
	return palette.StateLook(st).Glyph, stateStyle(st)
}

// legends explain the list row marks (help line): the first that fits is
// shown, none when neither does. Built by applyTheme.
var legends []string

func buildLegends() []string {
	dots := dimStyle.Render("● ") + waitStyle.Render("waiting") + dimStyle.Render("/") +
		runStyle.Render("running") + dimStyle.Render("/") + idleStyle.Render("idle")
	star := "  " + warnStyle.Render("*") + dimStyle.Render(" uncommitted")
	return []string{
		dots + "  " + stopStyle.Render("○") + dimStyle.Render(" stopped") + star,
		dots + star,
	}
}

// minSplitWidth is the narrowest terminal that shows the details pane.
const minSplitWidth = 40

// clean makes a user-supplied string safe to render on one line: control
// characters (newlines, tabs, ESC, …) become spaces and runs of spaces
// collapse to one.
func clean(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			if !space {
				b.WriteByte(' ')
			}
			space = true
			continue
		}
		space = false
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// fit truncates s (which may contain ANSI) to w cells and pads it to w.
func fit(s string, w int) string {
	if w <= 0 {
		return ""
	}
	s = ansi.Truncate(s, w, "…")
	if pad := w - ansi.StringWidth(s); pad > 0 {
		s += strings.Repeat(" ", pad)
	}
	return s
}

// trunc truncates plain or styled s to w cells.
func trunc(s string, w int) string {
	if w <= 0 {
		return ""
	}
	return ansi.Truncate(s, w, "…")
}

// --- layout ---

// layout is where the parts of the main screen go for the current size.
type layout struct {
	header bool // the top bar is shown
	bodyH  int  // rows between the top bar and the status line
	boxed  bool // the panes have borders
	split  bool // the details pane is shown next to the list
	// outer widths of the panes (the list takes the whole width unsplit)
	listW, detailW int
	// what the panes hold inside their borders
	listInW, listInH, detailInW, detailInH int
	help                                   []string // the help lines under the status line
	status                                 []string // the status line, or the rows an error wraps to
}

// maxStatusRows is how many rows an error in the status line may wrap to
// on a terminal h rows high: one on a short one, else up to a quarter of
// it, at most 6.
func maxStatusRows(h int) int {
	if h < 12 {
		return 1
	}
	return min(h/4, 6)
}

func (m *Model) layout() layout {
	w, h := m.width, m.height
	var l layout
	l.header = h >= 10
	l.help = m.helpLines(w)
	l.status = m.statusLines(w, maxStatusRows(h))
	l.bodyH = h - len(l.status) - len(l.help)
	if l.header {
		l.bodyH--
	}
	if l.bodyH < 0 {
		l.bodyH = 0
	}
	l.boxed = w >= 24 && l.bodyH >= 5
	l.split = w >= minSplitWidth
	inset, insetH := 0, 0
	if l.boxed {
		inset, insetH = 4, 2
	}
	switch {
	case l.split && l.boxed:
		l.listW = listWidth(w)
		l.detailW = w - l.listW - 1 // a column between the boxes
	case l.split:
		l.listW = listWidth(w)
		l.detailW = w - l.listW - 3 // " │ "
	default:
		l.listW, l.detailW = w, w
	}
	l.listInW, l.detailInW = max(l.listW-inset, 1), max(l.detailW-inset, 1)
	l.listInH = max(l.bodyH-insetH, 0)
	l.detailInH = l.listInH
	return l
}

// listWidth is the task list's width in a split view of width w.
func listWidth(w int) int {
	lw := w * 2 / 5
	if lw < 26 {
		lw = 26
	}
	if lw > 52 {
		lw = 52
	}
	return lw
}

// panel draws lines in a rounded box w×h with title set in its top border;
// focused boxes are drawn in the primary colour. h < 2 draws nothing.
func panel(title, right string, lines []string, w, h int, focused bool) []string {
	return panelB(title, right, "", lines, w, h, focused)
}

// panelB is panel with bottom set at the right of its bottom border.
func panelB(title, right, bottom string, lines []string, w, h int, focused bool) []string {
	if w < 4 || h < 2 {
		return nil
	}
	bc := border
	if focused {
		bc = primary
	}
	bs := lipgloss.NewStyle().Foreground(bc)
	ts := lipgloss.NewStyle().Bold(true)
	if focused {
		ts = ts.Foreground(primary)
	}
	inner := w - 2
	// ╭─ title ───── right ─╮
	top := bs.Render("╭─")
	used := 1 // of inner: the dash after the corner
	if t := clean(title); t != "" && inner > 6 {
		t = trunc(t, inner-5)
		top += " " + ts.Render(t) + " "
		used += ansi.StringWidth(t) + 2
	}
	rw := ansi.StringWidth(right)
	if right == "" || used+rw+3 > inner {
		right, rw = "", 0
	}
	if right != "" {
		top += bs.Render(strings.Repeat("─", inner-used-rw-3)) + " " + right + " " + bs.Render("─╮")
	} else {
		top += bs.Render(strings.Repeat("─", max(inner-used, 0)) + "╮")
	}
	out := make([]string, 0, h)
	out = append(out, top)
	side := bs.Render("│")
	for i := 0; i < h-2; i++ {
		l := ""
		if i < len(lines) {
			l = lines[i]
		}
		out = append(out, side+" "+fit(l, inner-2)+" "+side)
	}
	if bw := ansi.StringWidth(bottom); bottom != "" && bw+4 <= inner {
		return append(out, bs.Render("╰"+strings.Repeat("─", inner-bw-3))+" "+bottom+" "+bs.Render("─╯"))
	}
	return append(out, bs.Render("╰"+strings.Repeat("─", inner)+"╯"))
}

// rule is a section heading: the label, then a line to width w.
func rule(label string, w int) string {
	l := headerStyle.Render(label)
	n := w - ansi.StringWidth(label) - 1
	if n <= 0 {
		return trunc(l, w)
	}
	return l + " " + ruleStyle.Render(strings.Repeat("─", n))
}

// render draws the screen.
func (m *Model) render() string {
	w, h := m.width, m.height
	if w <= 0 || h <= 0 {
		return ""
	}
	l := m.layout()
	var lines []string
	if l.header {
		lines = append(lines, m.headerLine(w))
	}
	switch {
	case m.learn != nil:
		lines = append(lines, m.learnBody(l, w)...)
	case m.res != nil:
		lines = append(lines, m.resBody(l, w)...)
	default:
		lines = append(lines, m.bodyLines(l, w)...)
	}
	if over := m.overlay(w, len(lines)); over != nil {
		lines = composite(lines, over, w)
	}
	lines = append(append(lines, l.status...), l.help...)
	if len(lines) > h {
		lines = lines[len(lines)-h:]
	}
	return strings.Join(lines, "\n")
}

// bodyLines draws the panes (exactly l.bodyH lines).
func (m *Model) bodyLines(l layout, w int) []string {
	h := l.bodyH
	if h <= 0 {
		return nil
	}
	editing := m.mode == modeNotes
	var body []string
	switch {
	case !l.split && editing:
		// Too narrow for the split: the details pane (with the editor)
		// takes the whole body while editing.
		body = m.detailPane(l, w, h, true)
	case !l.split:
		body = m.listPane(l, w, h)
	case l.boxed:
		left := m.listPane(l, l.listW, h)
		right := m.detailPane(l, l.detailW, h, editing)
		for i := 0; i < h; i++ {
			body = append(body, fit(at(left, i), l.listW)+" "+at(right, i))
		}
	default:
		left := m.listLines(l.listInW, h)
		right := m.detailLines(l.detailInW, h)
		sep := sepStyle.Render(" │ ")
		for i := 0; i < h; i++ {
			body = append(body, fit(at(left, i), l.listW)+sep+trunc(at(right, i), l.detailW))
		}
	}
	for len(body) < h {
		body = append(body, "")
	}
	return body[:h]
}

func at(lines []string, i int) string {
	if i < len(lines) {
		return lines[i]
	}
	return ""
}

// listPane is the task list, boxed when there is room.
func (m *Model) listPane(l layout, w, h int) []string {
	if !l.boxed {
		return m.listLines(w, h)
	}
	inner := m.listLines(w-4, h-2)
	bottom := m.scrollHint(h - 2)
	n := 0
	for _, r := range m.rows {
		if r.isTask() {
			n++
		}
	}
	title := "Tasks"
	right := ""
	if m.filter != "" {
		right = dimStyle.Render("/"+clean(m.filter)) + " " + labelStyle.Render(fmt.Sprintf("%d/%d", n, len(m.tasks)))
	} else if m.loaded {
		right = labelStyle.Render(strconv.Itoa(n))
	}
	return panelB(title, right, bottom, inner, w, h, m.mode != modeNotes)
}

// detailPane is the details pane, boxed when there is room.
func (m *Model) detailPane(l layout, w, h int, focused bool) []string {
	if !l.boxed {
		return m.detailLines(w, h)
	}
	inner := m.detailLines(w-4, h-2)
	title, right := "", ""
	if t := m.notesTask(); t != nil {
		title = t.Task.Slug
		if op, ok := m.busy[t.Task.ID]; ok {
			right = keyStyle.Render(m.spinner()) + " " + dimStyle.Render(trunc(clean(op), max(w/3, 8)))
		}
	}
	return panel(title, right, inner, w, h, focused)
}

// headerLine is the top bar: the brand and workspace at the left, what the
// sessions are doing at the right.
func (m *Model) headerLine(w int) string {
	left := brandStyle.Render(" atelier ")
	if ws := clean(m.workspace); ws != "" {
		left += " " + titleStyle.Render(ws)
	}
	switch {
	case m.updating:
		left += "  " + keyStyle.Render(m.spinner()) + dimStyle.Render(" updating atl")
	case m.updated != "":
		left += "  " + okStyle.Render("✓") + dimStyle.Render(" atl "+clean(m.updated)+", restarting")
	case m.available != "":
		left += "  " + markStyle.Render("↑ atl "+clean(m.available)) + " " + keyStyle.Render("U") + descStyle.Render(" update")
	}
	if m.proposed > 0 {
		noun := "learnings"
		if m.proposed == 1 {
			noun = "learning"
		}
		left += "  " + markStyle.Render(fmt.Sprintf("%d %s to review", m.proposed, noun)) + " " +
			dimStyle.Render("(") + keyStyle.Render("L") + dimStyle.Render(")")
	}
	if hint := m.setupHint(w >= minSplitWidth); hint != "" {
		left += "  " + hint
	}
	parts := m.sessionCounts()
	if m.res != nil {
		// The monitor view's: whether docker answers, how old the sizes are.
		parts = m.resHeader()
	}
	// Drop items from the left of the right side until it fits.
	for len(parts) > 0 {
		right := strings.Join(parts, dimStyle.Render("  "))
		if pad := w - ansi.StringWidth(left) - ansi.StringWidth(right) - 1; pad >= 2 {
			return left + strings.Repeat(" ", pad) + right + " "
		}
		parts = parts[1:]
	}
	return trunc(left, w)
}

// sessionCounts are the top bar's right: how many sessions of the open
// tasks are in each state, and how many open tasks there are.
func (m *Model) sessionCounts() []string {
	counts := map[model.SessionState]int{}
	open := 0
	for _, t := range m.tasks {
		if !t.Task.Status.Open() {
			continue
		}
		open++
		for _, s := range t.Sessions {
			counts[s.State]++
		}
	}
	var parts []string
	for _, st := range []model.SessionState{model.StateWaiting, model.StateRunning, model.StateIdle, model.StateStopped} {
		if n := counts[st]; n > 0 {
			look := palette.StateLook(st)
			parts = append(parts, stateStyle(st).Render(look.Glyph)+" "+
				stateStyle(st).Render(strconv.Itoa(n))+dimStyle.Render(" "+string(st)))
		}
	}
	if m.loaded {
		noun := "open tasks"
		if open == 1 {
			noun = "open task"
		}
		parts = append(parts, dimStyle.Render(strconv.Itoa(open)+" "+noun))
	}
	return parts
}

func (m *Model) listLines(w, h int) []string {
	if h <= 0 {
		return nil
	}
	if len(m.rows) == 0 {
		if !m.loaded {
			return []string{dimStyle.Render(trunc("loading…", w))}
		}
		if m.filter != "" {
			return []string{dimStyle.Render(trunc("no tasks match /"+clean(m.filter), w)),
				"", descStyle.Render(trunc("esc clears the filter", w))}
		}
		return []string{dimStyle.Render(trunc("no tasks — press n to create one", w)), "",
			trunc(keyStyle.Render("n")+descStyle.Render(" new task  ")+keyStyle.Render("A")+descStyle.Render(" assistant"), w)}
	}
	off, end := m.listWindow(h)
	var out []string
	for i := off; i < end; i++ {
		out = append(out, m.rowLine(m.rows[i], i == m.selIdx, w))
	}
	return out
}

// groupLine renders status group header r at width w: the status, its
// task count (shown/total when the closed limit leaves some out) and a rule.
func (r row) groupLine(w int) string {
	c := lipgloss.NewStyle().Foreground(statusColor(r.status)).Bold(true)
	label := strings.ToUpper(string(r.status))
	count := strconv.Itoa(r.count)
	if r.total > r.count {
		count += "/" + strconv.Itoa(r.total)
	}
	text := " " + c.Render(label) + " " + labelStyle.Render(count)
	used := ansi.StringWidth(" "+label+" "+count) + 1
	if n := w - used; n > 0 {
		text += " " + ruleStyle.Render(strings.Repeat("─", n))
	}
	return trunc(text, w)
}

// rowLine renders list row r at width w, highlighted if sel.
func (m *Model) rowLine(r row, sel bool, w int) string {
	if r.header {
		return r.groupLine(w)
	}
	t := r.task
	agg := aggregate(t.Sessions)
	glyph, dotStyle := dotFor(agg)
	busy := ""
	if _, ok := m.busy[t.Task.ID]; ok {
		busy = " " + m.spinner()
	}
	star := ""
	if t.Task.Status.Open() && m.dirty[t.Task.ID] {
		star = "*"
	}
	// The list shows the title only (the slug is in the details pane).
	title := taskTitle(t.Task)
	// Width budget after the bar, the dot and busy suffix; the star is kept
	// even when the title has to be truncated.
	avail := w - 3 - ansi.StringWidth(busy)
	titleT := trunc(title, avail-len(star))
	if avail-ansi.StringWidth(titleT)-len(star) < 0 || titleT == "" {
		star = ""
	}
	base, starStyle, busyStyle := lipgloss.NewStyle(), warnStyle, keyStyle
	switch {
	case !t.Task.Status.Open():
		base = dimStyle
	case agg == dotWaiting:
		base = base.Bold(true) // a session waits for you: stand out
	}
	lead := " "
	if sel {
		base = onSelected(base).Bold(true)
		starStyle = onSelected(starStyle)
		busyStyle = onSelected(busyStyle)
		dotStyle = dotStyle.Background(surface)
		lead = barStyle.Render("▌")
	}
	line := base.Render(titleT)
	if star != "" {
		line += starStyle.Render(star)
	}
	if busy != "" {
		line += busyStyle.Render(busy)
	}
	// The last session activity at the right, when there is room.
	age := ""
	if a := lastActivity(t.Sessions); !a.IsZero() && t.Task.Status.Open() {
		age = humanAge(m.now().Sub(a))
	}
	used := ansi.StringWidth(titleT + star + busy)
	if age != "" && used+2+len(age) <= w-3 {
		as := dimStyle
		pad := strings.Repeat(" ", w-3-used-len(age))
		if sel {
			as, pad = onSelected(dimStyle), selStyle.Render(pad)
		}
		line += pad + as.Render(age)
	} else if sel {
		if n := w - 3 - used; n > 0 {
			line += selStyle.Render(strings.Repeat(" ", n))
		}
	}
	// The dot keeps its colour on the selected row; the space after it
	// takes the row's base style so the highlight is continuous.
	sep := " "
	if sel {
		sep = selStyle.Render(" ")
	}
	if w < 3 {
		return trunc(lead+dotStyle.Render(glyph), w)
	}
	return trunc(lead+dotStyle.Render(glyph)+sep+line, w)
}

// detailLines renders the details pane (width w, height h) of the task
// being edited, else the selected one: its details, then the notes area
// filling the remaining height.
func (m *Model) detailLines(w, h int) []string {
	t := m.notesTask()
	if w <= 0 || h <= 0 {
		return nil
	}
	if t == nil {
		if len(m.rows) == 0 {
			if m.loaded && m.filter == "" && len(m.tasks) == 0 {
				if m.setupPending() {
					// What is missing first: sessions cannot start yet.
					out := append(m.setupLines(w), "")
					return append(out, welcomeLines(w, "")...)
				}
				return welcomeLines(w, m.agentsLine())
			}
			return nil
		}
		return []string{dimStyle.Render(trunc("no task selected", w))}
	}
	info := m.infoLines(t, w)
	keep, notesH := notesLayout(len(info), h)
	out := append(info[:keep:keep], m.notesLines(t, w, notesH)...)
	if len(out) > h {
		out = out[:h]
	}
	return out
}

// infoLines renders task t's details (title … sessions, resources) at
// width w.
func (m *Model) infoLines(t *app.TaskView, w int) []string {
	if t == nil {
		return nil
	}
	task := t.Task
	var out []string
	add := func(s string) { out = append(out, trunc(s, w)) }
	kv := func(k, v string) { add(labelStyle.Render(fmt.Sprintf("%-9s", k)) + " " + v) }

	title := taskTitle(task)
	// The title, the status at the right when there is room.
	st := chip(string(task.Status), statusColor(task.Status))
	if m.dirty[task.ID] && task.Status.Open() {
		st = warnStyle.Render("*") + " " + st
	}
	if sw := ansi.StringWidth(st); w-sw-2 >= 12 {
		tt := trunc(title, w-sw-2)
		add(titleStyle.Render(tt) + strings.Repeat(" ", w-ansi.StringWidth(tt)-sw) + st)
	} else {
		add(titleStyle.Render(title))
	}
	kv("slug", clean(task.Slug))
	kv("status", lipgloss.NewStyle().Foreground(statusColor(task.Status)).Render(clean(string(task.Status))))
	if p := clean(task.Project); p != "" {
		kv("project", lipgloss.NewStyle().Foreground(purple).Render(p))
	}
	kv("branch", textutil.OrDash(clean(task.Branch)))
	kv("ports", "+"+strconv.Itoa(task.PortOffset))
	kv("dir", clean(m.be.TaskDir(task.Slug)))
	if d := clean(firstLine(task.Description)); d != "" {
		kv("desc", d)
	}
	if c := m.changes[task.ID]; c != nil {
		out = append(out, m.changeLines(c, w)...)
	}

	add(rule("Repos", w))
	out = append(out, m.repoLines(task, w)...)
	add(rule("Sessions", w))
	out = append(out, m.sessionLines(t.Sessions, w)...)
	return append(out, m.resourceLines(task, w)...)
}

// changeLines renders c, a task's last status change or release, at width
// w for the details pane: the steps and warnings it told, then a spinner
// while it runs, else how it ended (its error whole).
func (m *Model) changeLines(c *statusChange, w int) []string {
	heading, running, done := "Status → "+string(c.to), "changing…", "✓ changed"
	if c.level != 0 {
		heading, running, done = releaseTexts(c.level)
	}
	out := []string{rule(heading, w)}
	add := func(s string, st lipgloss.Style) {
		for _, l := range wrapText(clean(s), max(w-1, 1), max(w-1, 1), st) {
			out = append(out, " "+l)
		}
	}
	for _, l := range c.lines {
		st := dimStyle
		if strings.HasPrefix(l, "warning:") {
			st = warnStyle
		}
		add(l, st)
	}
	switch {
	case !c.done:
		add(m.spinner()+" "+running, keyStyle)
	case c.err != nil:
		add("✗ "+c.err.Error(), errStyle)
	default:
		add(done, okStyle)
	}
	return out
}

// repoLines lists task's repos at width w for the details pane: with
// their state (missing, dirty, ...) once the details read for the task
// have it.
func (m *Model) repoLines(task model.Task, w int) []string {
	var out []string
	add := func(s string) { out = append(out, trunc(s, w)) }
	var status []app.RepoStatus
	if m.detail != nil && m.detail.Task.ID == task.ID {
		status = m.detail.RepoStatus
	}
	nameW := 0
	for _, r := range task.Repos {
		nameW = max(nameW, ansi.StringWidth(clean(r.Name)))
	}
	for _, r := range status {
		nameW = max(nameW, ansi.StringWidth(clean(r.Name)))
	}
	repoLine := func(mode model.Mode, name string) string {
		ms := dimStyle
		if mode == model.ModeRW {
			ms = keyStyle
		}
		return " " + ms.Render(fmt.Sprintf("%-2s", clean(string(mode)))) + "  " + padRight(clean(name), nameW)
	}
	if len(status) == 0 {
		for _, r := range task.Repos {
			add(repoLine(r.Mode, r.Name) + baseSuffix(r.BaseBranch))
		}
	}
	for _, r := range status {
		line := repoLine(r.Mode, r.Name)
		switch {
		case r.Err == "missing" && !task.Status.Open():
			// done/cancelled tasks have their worktrees removed
			line += dimStyle.Render("  removed")
		case r.Err == "missing":
			line += errStyle.Render("  missing")
		case r.Err != "":
			line += errStyle.Render("  error: " + clean(firstLine(r.Err)))
		case r.Dirty:
			line += warnStyle.Render(" *")
		}
		add(line + baseSuffix(r.BaseBranch))
	}
	if len(task.Repos) == 0 && len(status) == 0 {
		add(dimStyle.Render(" none"))
	}
	return out
}

// maxEndedShown is how many ended sessions the details pane lists.
const maxEndedShown = 3

// sessionLines lists sessions (oldest first) at width w for the details
// pane, what matters first as the pane may cut the end: the waiting ones,
// the other live ones, the stopped ones, then the last ended ones, newest
// first, and how many more ended.
func (m *Model) sessionLines(sessions []model.Session, w int) []string {
	var byRank [4][]model.Session
	for _, s := range sessions {
		r := 1
		switch s.State {
		case model.StateWaiting:
			r = 0
		case model.StateStopped:
			r = 2
		case model.StateEnded:
			r = 3
		}
		byRank[r] = append(byRank[r], s)
	}
	ended := byRank[3]
	slices.Reverse(ended)
	more := max(len(ended)-maxEndedShown, 0)
	byRank[3] = ended[:len(ended)-more]
	sessions = slices.Concat(byRank[:]...)
	var out []string
	add := func(s string) { out = append(out, trunc(s, w)) }
	if len(sessions) == 0 {
		add(dimStyle.Render(" none — ") + keyStyle.Render("s") + dimStyle.Render(" starts one"))
	}
	now := m.now()
	sessW := 0
	for _, s := range sessions {
		sessW = max(sessW, ansi.StringWidth(sessionName(s)))
	}
	for _, s := range sessions {
		age := "-"
		if !s.LastEventAt.IsZero() {
			age = humanAge(now.Sub(s.LastEventAt))
		}
		glyph := sessionGlyph(s.State)
		st := stateStyle(s.State)
		name := padRight(sessionName(s), sessW)
		state := fmt.Sprintf("%-7s", clean(string(s.State)))
		if h := harnessTag(s); h != "" {
			age += "  " + h
		}
		var line string
		switch s.State {
		case model.StateWaiting:
			line = " " + st.Render(glyph+" "+name+"  "+state) + "  " + dimStyle.Render(age) + "  " + waitStyle.Render("◀ needs you")
		case model.StateEnded:
			line = dimStyle.Render(" " + glyph + " " + name + "  " + state + "  " + age)
		default:
			line = " " + st.Render(glyph) + " " + name + "  " + st.Render(state) + "  " + dimStyle.Render(age)
		}
		add(line)
	}
	if more > 0 {
		add(dimStyle.Render(fmt.Sprintf("   … %d more ended", more)))
	}
	return out
}

// sessionName is s's window name, else its row id.
func sessionName(s model.Session) string {
	if n := clean(s.Name); n != "" {
		return n
	}
	return harness.WindowName(s.Harness, s.ID)
}

// harnessTag names the agent harness s runs in when it is not Claude Code
// (the default, left unsaid), e.g. "antigravity".
func harnessTag(s model.Session) string {
	h, err := harness.Get(s.Harness)
	if err != nil || h.Name() == harness.Claude {
		return ""
	}
	return string(h.Name())
}

// sessionGlyph is the dot of a session in the session lists ("·" for a
// state the palette draws blank).
func sessionGlyph(st model.SessionState) string {
	if g := palette.StateLook(st).Glyph; g != " " {
		return g
	}
	return "·"
}

// taskTitle is t's title to show, its slug when the title is blank.
func taskTitle(t model.Task) string {
	if s := clean(t.Title); s != "" {
		return s
	}
	return clean(t.Slug)
}

// statusLines is the status line; an error too long for it is shown whole
// instead, wrapped to at most rows rows (the last cut short if it needs
// more), under a row of what is in progress, if anything.
func (m *Model) statusLines(w, rows int) []string {
	st := clean(m.status)
	plain := m.mode != modeFilter && m.mode != modeRename &&
		(m.mode != modeNotes || m.notes == nil || m.notes.ask == askNone) && !m.learnAsking()
	if !plain || !m.statusErr || st == "" || rows <= 1 || w <= 1 {
		return []string{m.statusLine(w)}
	}
	busy := ""
	if ops := m.busyOps(); len(ops) > 0 {
		busy = keyStyle.Render(m.spinner()+" working… ") + dimStyle.Render(clean(strings.Join(ops, ", ")))
	}
	need := ansi.StringWidth("✗ " + st)
	if busy != "" {
		need += ansi.StringWidth(busy) + 2
	}
	if need <= w {
		return []string{m.statusLine(w)}
	}
	var out []string
	if busy != "" {
		out = append(out, trunc(busy, w))
	}
	wrapped := strings.Split(ansi.Wrap("✗ "+st, w, ""), "\n")
	if n := rows - len(out); len(wrapped) > n {
		wrapped = wrapped[:n]
		wrapped[n-1] = ansi.Truncate(strings.TrimRight(wrapped[n-1], " "), w-1, "") + "…"
	}
	for _, l := range wrapped {
		out = append(out, errStyle.Render(trunc(strings.TrimRight(l, " "), w)))
	}
	return out
}

// statusLine is the status line on one row: what does not fit is cut.
func (m *Model) statusLine(w int) string {
	var s string
	switch {
	case m.mode == modeFilter:
		return trunc(m.filterInput.View(), w)
	case m.mode == modeNotes && m.notes != nil && m.notes.ask != askNone:
		what := "your changes"
		if m.notes.saving {
			what = "your newer edits (the save in progress goes on)"
		}
		q := "discard " + what + " to the notes of " + clean(m.notes.slug) + "? y/n"
		if m.notes.ask == askQuit {
			q = "quit and discard " + what + " to the notes of " + clean(m.notes.slug) + "? y/n"
		}
		return trunc(markStyle.Render("? "+q), w)
	case m.learnAsking():
		return trunc(markStyle.Render("? quit and discard your edit to learning "+strconv.FormatInt(m.learn.edit.id, 10)+"? y/n"), w)
	case m.mode == modeRename:
		return trunc(m.renameInput.View(), w)
	}
	if ops := m.busyOps(); len(ops) > 0 {
		s = keyStyle.Render(m.spinner()+" working… ") + dimStyle.Render(clean(strings.Join(ops, ", ")))
		if m.status != "" {
			s += "  "
		}
	}
	if st := clean(m.status); st != "" {
		switch {
		case m.statusErr:
			s += errStyle.Render("✗ " + st)
		case m.statusOK:
			s += okStyle.Render("✓ ") + st
		default:
			s += st
		}
	}
	// At the right, when they fit: the filter, and where the keys are.
	var tags []string
	if m.filter != "" {
		tags = append(tags, dimStyle.Render("filter /"+clean(m.filter))+descStyle.Render(" (esc clears)"))
	}
	if m.mode == modeNormal || m.mode == modeResources {
		tags = append(tags, keyStyle.Render("?")+descStyle.Render(" all keys"))
	}
	for len(tags) > 0 {
		tag := strings.Join(tags, "   ")
		if pad := w - ansi.StringWidth(s) - ansi.StringWidth(tag); pad >= 2 {
			return s + strings.Repeat(" ", pad) + tag
		}
		tags = tags[:len(tags)-1]
	}
	return trunc(s, w)
}

// confirmWrap is the widest the confirm dialog's text runs.
const confirmWrap = 72

// lines renders the confirm dialog's text (width w, height h): its box
// and the keys under it stay at the bottom; a text too long for the rest
// scrolls (scroll, kept in range here), a line saying where it is.
func (c *confirmState) lines(w, h int) []string {
	if w <= 0 || h <= 0 {
		return nil
	}
	ww := min(w, confirmWrap)
	wrap := func(s string, st lipgloss.Style) []string { return wrapText(s, ww, w, st) }
	bullet := func(s string) []string { return hangText("• ", s, ww, w, lipgloss.NewStyle()) }
	p := c.asked()
	var what, repos []string
	if c.rm != nil && len(c.rm.add) > 0 {
		what = bullet("first add " + clean(summary(c.rm.add)))
	}
	for _, l := range p.Lines() {
		what = append(what, bullet(clean(l))...)
	}
	for _, l := range p.RepoLines() {
		// repo names are checked: no clean, which would collapse the padding
		name, _, _ := strings.Cut(l, " ")
		loss := strings.TrimLeft(l[len(name):], " ")
		repos = append(repos, hangText(l[:len(l)-len(loss)], loss, ww, w, lipgloss.NewStyle())...)
	}
	blocks := [][]string{wrap(clean(p.Question()), titleStyle), what, repos}
	if p.NeedsForce() {
		blocks = append(blocks, wrap("There is work that is not committed or not pushed. It will be deleted.", errStyle.Bold(true)))
	}
	var tick []string
	keys := []helpItem{{"enter", "confirm"}, {"esc", "cancel"}}
	if label := c.tick(); label != "" {
		tick = append(tick, trunc(checkbox(c.ticked, label), w))
		if c.unticked {
			tick = append(tick, wrap("Tick the box with space to confirm.", markStyle)...)
		}
		keys = slices.Insert(keys, 0, helpItem{"space", "tick/untick"})
	}
	if label := c.option(); label != "" {
		// Optional: its label wraps under itself, after the box.
		tick = append(tick, hangText(checkGlyph(c.ticked)+" ", clean(label), ww, w, lipgloss.NewStyle())...)
		switch {
		case c.replanning && c.waiting:
			tick = append(tick, wrap("Checking what that removes… enter goes on once it is known.", markStyle)...)
		case c.replanning:
			tick = append(tick, wrap("Checking what that removes…", dimStyle)...)
		case c.optErr != "":
			tick = append(tick, wrap(clean(c.optErr), errStyle)...)
		}
		keys = slices.Insert(keys, 0, helpItem{"space", "tick/untick"})
	}
	if c.held {
		tick = append(tick, wrap("This opened after you moved on: press enter again to confirm.", markStyle)...)
	}
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k.styled()
	}
	blocks = append(blocks, tick, []string{trunc(strings.Join(parts, "   "), w)})
	for _, sep := range []bool{true, false} {
		if out := joinBlocks(blocks, sep); len(out) <= h {
			return out
		}
	}
	text := joinBlocks(blocks[:len(blocks)-2], false)
	foot := joinBlocks(blocks[len(blocks)-2:], false)
	if h-len(foot)-1 < 1 {
		foot = tick // no room for the keys: the help line under the dialog has them
	}
	room := h - len(foot) - 1 // the line that says where the text is
	if room < 1 {
		out := append(text, foot...)
		return out[len(out)-h:]
	}
	c.scroll = max(min(c.scroll, len(text)-room), 0)
	end := c.scroll + room
	at := dimStyle.Render(trunc(fmt.Sprintf("↑/↓ %d-%d of %d", c.scroll+1, end, len(text)), w))
	return append(append(text[c.scroll:end:end], at), foot...)
}

// joinBlocks joins a dialog's blocks of lines, the empty ones skipped,
// with a blank line between two when sep is set (unset, to save lines on
// a short terminal).
func joinBlocks(blocks [][]string, sep bool) []string {
	var out []string
	for _, b := range blocks {
		if len(b) == 0 {
			continue
		}
		if sep && len(out) > 0 {
			out = append(out, "")
		}
		out = append(out, b...)
	}
	return out
}

// keepTail cuts a dialog's lines out to at most h, keeping their last k
// (its keys): the lines just above those go first, then, when even the k
// do not fit, the top of what is left.
func keepTail(out []string, k, h int) []string {
	if len(out) <= h {
		return out
	}
	k = min(k, len(out))
	out = append(out[:max(h-k, 0)], out[len(out)-k:]...)
	if len(out) > h {
		out = out[len(out)-h:]
	}
	return out
}

// wrapText wraps a dialog's text s at ww cells, each line cut to w cells
// and drawn in st.
func wrapText(s string, ww, w int, st lipgloss.Style) []string {
	var out []string
	for _, l := range strings.Split(ansi.Wrap(s, ww, ""), "\n") {
		out = append(out, st.Render(trunc(strings.TrimRight(l, " "), w)))
	}
	return out
}

// hangText wraps s as wrapText does after lead, which starts its first
// line: the lines after it start under s, as wide in as lead. A lead that
// leaves s too little room (under 20 cells and under half of ww) does not
// hang: lead and s wrap together at ww.
func hangText(lead, s string, ww, w int, st lipgloss.Style) []string {
	n := ansi.StringWidth(lead)
	if ww-n < min(20, ww/2) {
		return wrapText(lead+s, ww, w, st)
	}
	out := wrapText(s, max(ww-n, 1), max(w-n, 1), st)
	for i, l := range out {
		if i > 0 {
			lead = strings.Repeat(" ", n)
		}
		out[i] = trunc(lead+l, w)
	}
	return out
}

// checkbox is a dialog's tick box and its label; ticked, the box is drawn
// as the warning it is.
func checkbox(ticked bool, label string) string {
	return checkGlyph(ticked) + " " + label
}

// checkGlyph is a dialog's tick box, drawn as checkbox draws it.
func checkGlyph(ticked bool) string {
	if ticked {
		return errStyle.Bold(true).Render("[x]")
	}
	return dimStyle.Render("[ ]")
}

// baseSuffix shows the origin branch a rw repo's task branch started from
// ("" when unknown, e.g. ro repos).
func baseSuffix(branch string) string {
	if branch == "" {
		return ""
	}
	return dimStyle.Render("  ← " + clean(branch))
}

// helpItem is a key and what it does; a blank key is plain text.
type helpItem struct{ key, desc string }

// listHelp is the help of the task list: its keys.
var listHelp = []helpItem{
	{"n", "new"}, {"enter", "open"}, {"s", "session"}, {"r", "resume"}, {"a", "repos"},
	{"m", "notes"}, {"t", "rename"}, {"d", "done"}, {"c", "cancel"}, {"p", "pr"}, {"D", "diff"},
	{"A", "assistant"}, {"1-5", "status"}, {"/", "filter"}, {"w", "workspace"}, {"q", "quit"},
}

// listKeys is listHelp as plain text.
var listKeys = helpPlain(listHelp)

func (h helpItem) plain() string {
	switch {
	case h.key == "":
		return h.desc
	case h.desc == "":
		return h.key
	}
	return h.key + " " + h.desc
}

func (h helpItem) styled() string {
	switch {
	case h.key == "":
		return descStyle.Render(h.desc)
	case h.desc == "":
		return keyStyle.Render(h.key)
	}
	return keyStyle.Render(h.key) + descStyle.Render(" "+h.desc)
}

func helpPlain(items []helpItem) string {
	parts := make([]string, len(items))
	for i, it := range items {
		parts[i] = it.plain()
	}
	return strings.Join(parts, "  ")
}

// helpStyled renders items at width w, truncated with "…".
func helpStyled(items []helpItem, w int) string {
	parts := make([]string, len(items))
	for i, it := range items {
		parts[i] = it.styled()
	}
	return trunc(strings.Join(parts, "  "), w)
}

// helpLines is the help under the status line: one line, but the task
// list's keys, and the Harnesses screen's, wrap onto a second one when they
// do not fit the width (and the terminal has 8 lines or more), at a
// two-space gap between keys. The legend (see legends) follows the task
// list's keys on their last line when it fits.
func (m *Model) helpLines(w int) []string {
	if m.mode == modeHarnesses && m.height >= 8 {
		// Its keys wrap too, as they do in its box.
		var r *app.HarnessReport
		if m.harnesses != nil {
			r = m.harnesses.report
		}
		return helpRows(harnessKeys(r), w, 2)
	}
	if m.mode == modeResources && m.height >= 8 {
		return helpRows(m.resHelp(), w, 2)
	}
	if m.mode != modeNormal || m.height < 8 || ansi.StringWidth(listKeys) <= w {
		return []string{m.helpLine(w)}
	}
	n := 1 // keys on the first line: as many as fit, at least one
	for n < len(listHelp) && ansi.StringWidth(helpPlain(listHelp[:n+1])) <= w {
		n++
	}
	groups := [][]helpItem{listHelp[:n]}
	if n < len(listHelp) {
		groups = append(groups, listHelp[n:]) // truncated when it does not fit either
	}
	out := make([]string, len(groups))
	for i, g := range groups {
		out[i] = helpStyled(g, w)
	}
	last := helpPlain(groups[len(groups)-1])
	for _, l := range legends {
		if ansi.StringWidth(last)+3+ansi.StringWidth(l) <= w {
			out[len(out)-1] += "   " + l
			break
		}
	}
	return out
}

func (m *Model) helpLine(w int) string {
	var items []helpItem
	switch m.mode {
	case modeForm:
		items = []helpItem{{"enter/↓", "next"}, {"↑", "prev"}, {"tab", "next/complete project"},
			{"enter/space", "on Repos picks"}, {"space/←/→", "on Base toggles"}, {"ctrl+b", "backlog"},
			{"enter", "on Backlog creates"}, {"esc", "cancel"}}
	case modePicker:
		space := "none/rw/ro"
		if m.pickTask != nil {
			space = "none/rw/ro; in task: keep/rw (ro)/remove"
		}
		items = []helpItem{{"", "type to filter"}, {"↑/↓", "move"}, {"space", space},
			{"enter", "confirm"}, {"esc", "clear filter/cancel"}}
	case modeSessions:
		items = []helpItem{{"↑/↓", "move"}, {"enter", "open (live: attach, past: resume)"}, {"esc", "cancel"}}
	case modeHarness:
		items = []helpItem{{"↑/↓", "move"}, {"enter", "start with it"}, {"esc", "cancel"}}
	case modeFilter:
		items = []helpItem{{"", "type to filter"}, {"enter", "apply"}, {"esc", "clear"}, {"↑/↓", "move"}}
	case modeHelp:
		items = []helpItem{{"", "any key closes"}}
	case modeNotes:
		e := m.notes
		switch {
		case e == nil:
		case e.ask == askQuit:
			items = []helpItem{{"y", "quit atl (unsaved notes are lost)"}, {"", "any other key: back to editing"}}
		case e.ask != askNone:
			items = []helpItem{{"y", "discard and leave"}, {"", "any other key: back to editing"}}
		case e.conflict:
			return errStyle.Render(trunc("notes changed meanwhile: ctrl+s overwrite with your text  ctrl+r reload theirs (drops your edits)  esc leave", w))
		default:
			items = []helpItem{{"", "editing notes of " + clean(e.slug) + ":"}, {"ctrl+s", "save"},
				{"esc", "leave (asks if unsaved)"}, {"ctrl+r", "reload (drops edits)"}, {"enter", "new line"},
				{"↑/↓", "move"}, {"ctrl+c", "quit"}}
		}
	case modeNotesLoading:
		slug := ""
		if m.notesLoad != nil {
			slug = m.notesLoad.slug
		}
		items = []helpItem{{"", m.spinner() + " loading the notes of " + clean(slug) + "…"}, {"esc", "cancel"}}
	case modeRename:
		if m.statusErr && m.status != "" {
			// a refused title: the error replaces the help until the next edit
			return errStyle.Render(trunc("✗ "+clean(m.status), w))
		}
		items = []helpItem{{"", "new title for " + clean(m.renameSlug) + " (slug, branch and dirs stay)"},
			{"enter", "save"}, {"esc", "cancel"}}
	case modeConfirm:
		items = []helpItem{{"enter", "confirm"}, {"esc/n", "cancel"}}
		switch {
		case m.confirm != nil && m.confirm.tick() != "":
			items = []helpItem{{"space", "tick/untick"}, {"enter", "confirm (box ticked)"}, {"esc/n", "cancel"}}
		case m.confirm != nil && m.confirm.option() != "":
			items = []helpItem{{"space", "tick/untick"}, {"enter", "confirm"}, {"esc/n", "cancel"}}
		}
	case modeRestart:
		items = []helpItem{{"space", "tick/untick"}, {"enter", "force restart (box ticked)"}, {"esc/n", "cancel"}}
	case modeLearnings:
		items = m.learnHelp()
	case modeResources:
		items = m.resHelp()
	case modeLearnEdit:
		if m.learnAsking() {
			items = []helpItem{{"y", "quit atl (the edit is lost)"}, {"", "any other key: back to editing"}}
			break
		}
		items = []helpItem{{"", "editing the learning:"}, {"enter/ctrl+s", "save"}, {"esc", "cancel"}, {"", "one line, at most " + strconv.Itoa(learn.MaxLearningText) + " characters"}}
	case modeRepos:
		items = []helpItem{{"enter", "check and save"}, {"esc", "leave"}}
	case modeSetup:
		items = []helpItem{{"H", "harnesses: image, logins, default"}, {"R", "repos dir"}, {"r", "refresh"}, {"esc/g", "close"}}
	case modeHarnesses:
		var r *app.HarnessReport
		if m.harnesses != nil {
			r = m.harnesses.report
		}
		items = harnessKeys(r) // no room for ↑/↓ at 80 columns
	case modeHarnessConfig:
		items = harnessConfigHelp
	case modeAsk:
		yes := ""
		if m.ask != nil {
			yes = m.ask.yesKey
		}
		items = []helpItem{{"enter/y", yes}, {"esc/n", "cancel"}}
	default:
		s := helpStyled(listHelp, w)
		for _, l := range legends {
			if ansi.StringWidth(listKeys)+3+ansi.StringWidth(l) <= w {
				return s + "   " + l
			}
		}
		return s
	}
	return helpStyled(items, w)
}

// --- overlays ---

// overlay is the dialog drawn over the body (h rows above the status
// line), nil when none is open.
func (m *Model) overlay(w, h int) *dialog {
	if h <= 0 || w <= 0 {
		return nil
	}
	switch {
	case m.mode == modeForm && m.form != nil:
		return m.formDialog(w, h)
	case m.mode == modePicker && m.picker != nil:
		return m.picker.dialog(w, h)
	case m.mode == modeSessions && m.sessPick != nil:
		return m.sessPick.dialog(w, h, m.now())
	case m.mode == modeHarness && m.harnPick != nil:
		return m.harnPick.dialog(w, h)
	case m.mode == modeConfirm && m.confirm != nil:
		return m.confirm.dialog(w, h)
	case m.mode == modeRestart && m.restart != nil:
		return m.restart.dialog(w, h, m.spinner())
	case m.mode == modeHelp:
		if m.learn != nil {
			return helpDialog(learnHelpSections, false, w, h)
		}
		if m.res != nil {
			return helpDialog(resHelpSections, false, w, h)
		}
		return helpDialog(m.listHelpSections(), true, w, h)
	case m.mode == modeAsk && m.ask != nil:
		return m.ask.dialog(w, h)
	case m.mode == modeHarnesses:
		return m.harnessesDialog(w, h)
	case m.mode == modeHarnessConfig && m.harnConfig != nil:
		return m.harnessConfigDialog(w, h)
	case m.mode == modeSetup:
		return m.setupDialog(w, h)
	case m.mode == modeRepos && m.reposAsk != nil:
		iw := dialogWidth(76, w)
		return box("Repos dir", m.reposAsk.lines(iw, max(h-2, 1), m.reposIntro(), m.spinner()), iw, primary)
	}
	return nil
}

// dialog is a box to draw centred over the screen.
type dialog struct {
	lines []string // the box, border included
	w     int      // its width
}

// box frames content (inner width iw) as a dialog titled title in colour c.
func box(title string, content []string, iw int, c color.Color) *dialog {
	bs := lipgloss.NewStyle().Foreground(c)
	ts := lipgloss.NewStyle().Foreground(c).Bold(true)
	w := iw + 4
	top := bs.Render("╭─")
	used := 1
	if t := clean(title); t != "" {
		t = trunc(t, max(iw-2, 1))
		top += " " + ts.Render(t) + " "
		used += ansi.StringWidth(t) + 2
	}
	top += bs.Render(strings.Repeat("─", max(w-2-used, 0)) + "╮")
	out := []string{top}
	side := bs.Render("│")
	for _, l := range content {
		out = append(out, side+" "+fit(l, iw)+" "+side)
	}
	out = append(out, bs.Render("╰"+strings.Repeat("─", w-2)+"╯"))
	return &dialog{lines: out, w: w}
}

// composite draws d centred over lines (the screen above the status line,
// width w), the rest dimmed as a backdrop.
func composite(lines []string, d *dialog, w int) []string {
	h := len(lines)
	if d == nil || h == 0 {
		return lines
	}
	bh := len(d.lines)
	if bh > h {
		d.lines = d.lines[:h]
		bh = h
	}
	x := max((w-d.w)/2, 0)
	y := max((h-bh)/2, 0)
	bd := lipgloss.NewStyle().Foreground(faint)
	out := make([]string, h)
	for i, l := range lines {
		plain := fit(ansi.Strip(l), w)
		if i < y || i >= y+bh {
			out[i] = bd.Render(plain)
			continue
		}
		left, right := cutAround(plain, x, x+d.w, w)
		out[i] = bd.Render(left) + trunc(d.lines[i-y], w-x) + bd.Render(right)
	}
	return out
}

// dialogWidth is the inner width of a dialog at most want wide on a
// screen w wide.
func dialogWidth(want, w int) int {
	iw := min(want, w-6)
	if iw < 10 {
		iw = max(w-4, 1)
	}
	return iw
}

func (c *confirmState) dialog(w, h int) *dialog {
	iw := dialogWidth(confirmWrap, w)
	title := "Status"
	switch {
	case c.rm != nil:
		title = "Remove repo"
		if len(c.rm.repos) > 1 {
			title = "Remove repos"
		}
	case c.res != nil:
		title = c.res.title
	}
	return box(title, c.lines(iw, max(h-2, 1)), iw, errColor)
}

// helpSection is a titled group of keys in the key reference.
type helpSection struct {
	title string
	items []helpItem
}

var helpSections = []helpSection{
	{"Tasks", []helpItem{{"n", "new task"}, {"t", "rename (the title)"}, {"1-5", "status: backlog … cancelled"},
		{"d", "done (closes, asks first)"}, {"c", "cancel (closes, asks first)"}, {"a", "add or remove repos (or ro → rw)"},
		{"m", "edit the notes"}, {"p", "open pull requests"}, {"D", "diff in a pager"},
		{"M", "monitor: resources; suspend, free disk, prune"}}},
	{"Learning", []helpItem{{"L", "review learnings"}, {"l", "run atl learn (asks first)"}}},
	{"Sessions", []helpItem{{"enter", "open (attach or pick)"}, {"s", "new session"}, {"r", "resume stopped sessions"},
		{"S", "restart onto a new container (the image as it is now)"}, {"A", "the atelier assistant"}}},
	{"Moving", []helpItem{{"↑/↓ j/k", "move"}, {"pgup/pgdn", "page"}, {"home/end", "first/last task"}, {"/", "filter by slug or title (esc clears)"},
		{"w", "switch workspace"}, {"U", "update atl (when the top bar offers it)"},
		{"q", "quit"}}},
	// Last: a short screen cuts the end, and these are for the first run.
	{"Setup", []helpItem{{"g", "get started: the setup checklist"},
		{"H", "harnesses: add, log in, set up, update"}, {"R", "the repos dir (where your git repos are)"}}},
}

// listHelpSections is helpSections without S (restart onto a new
// container) when the sandbox is off: there is no container.
func (m *Model) listHelpSections() []helpSection {
	if m.setup == nil || m.setup.Sandbox {
		return helpSections
	}
	out := make([]helpSection, len(helpSections))
	for i, s := range helpSections {
		out[i] = helpSection{title: s.title}
		for _, it := range s.items {
			if it.key != "S" {
				out[i].items = append(out[i].items, it)
			}
		}
	}
	return out
}

// helpColumn renders sections at width w, a blank line between them.
func helpColumn(secs []helpSection, w int) []string {
	kw := 0 // the widest key
	for _, s := range secs {
		for _, it := range s.items {
			kw = max(kw, ansi.StringWidth(it.key))
		}
	}
	kw++
	var out []string
	for i, s := range secs {
		if i > 0 {
			out = append(out, "")
		}
		out = append(out, rule(s.title, w))
		for _, it := range s.items {
			out = append(out, trunc(" "+keyStyle.Render(padRight(it.key, kw))+" "+it.desc, w))
		}
	}
	return out
}

// helpDialog lists every key of the task list with what it does: in one
// column, or two when one does not fit the height (h rows).
func helpDialog(secs []helpSection, legend bool, w, h int) *dialog {
	iw := dialogWidth(64, w)
	out := helpColumn(secs, iw)
	if len(out)+4 > h-2 && w >= 80 {
		iw = dialogWidth(96, w)
		cw := (iw - 3) / 2
		ls, rs := balancedSplit(secs, cw)
		left, right := helpColumn(ls, cw), helpColumn(rs, cw)
		out = nil
		for i := 0; i < max(len(left), len(right)); i++ {
			out = append(out, fit(at(left, i), cw)+"   "+at(right, i))
		}
	}
	for _, l := range legends {
		if legend && ansi.StringWidth(l) <= iw {
			out = append(out, "", l)
			break
		}
	}
	if len(out) > h-2 {
		out = out[:max(h-2, 0)]
	}
	return box("Keys", out, iw, primary)
}

// --- the new-task form ---

// formInputWidth is the width of the form's text inputs.
func (m *Model) formInputWidth() int {
	w := dialogWidth(formWidth, m.width) - 17
	if w > 60 {
		w = 60
	}
	if w < 1 {
		w = 1
	}
	return w
}

// formWidth is the widest the new-task dialog's content runs.
const formWidth = 80

func (m *Model) formDialog(w, h int) *dialog {
	iw := dialogWidth(formWidth, w)
	return box("New task", m.formLines(iw, max(h-2, 1)), iw, primary)
}

func (m *Model) formLines(w, h int) []string {
	f := m.form
	var out []string
	add := func(s string) { out = append(out, trunc(s, w)) }
	const indent = "               "
	focusRow := 0
	for i := 0; i < numFields; i++ {
		cursor := "  "
		label := labelStyle.Render(fmt.Sprintf("%-12s", fieldLabels[i]))
		if i == f.focus {
			cursor = keyStyle.Render("▌ ")
			label = keyStyle.Render(fmt.Sprintf("%-12s", fieldLabels[i]))
			focusRow = len(out)
		}
		val := f.fieldView(i)
		for j, v := range strings.Split(val, "\n") {
			if j == 0 {
				add(cursor + " " + label + v)
			} else {
				add(indent + v)
			}
		}
		if i == fieldProject && i == f.focus {
			hint := "no projects configured"
			if len(f.projects) > 0 {
				hint = "projects: " + clean(strings.Join(f.projects, ", "))
			}
			add(dimStyle.Render(indent + hint))
		}
		if i == fieldProject && f.projErr != "" && f.projErrFor == f.project() {
			add(errStyle.Render(indent + clean(f.projErr)))
		}
		if i == fieldRepos && i == f.focus {
			add(dimStyle.Render(indent + "enter or space opens the repo picker"))
		}
		if i == fieldBase {
			for _, l := range strings.Split(ansi.Wrap(baseHint, max(w-len(indent), 10), ""), "\n") {
				add(dimStyle.Render(indent + strings.TrimSpace(l)))
			}
		}
		if i != numFields-1 {
			add("")
		}
	}
	if f.err != "" {
		add("")
		add(errStyle.Render("✗ " + f.err))
	}
	if len(out) > h {
		// keep the focused field visible on very short terminals
		start := focusRow + 2 - h + 1
		if start < 0 {
			start = 0
		}
		if start+h > len(out) {
			start = len(out) - h
		}
		out = out[start : start+h]
	}
	return out
}

// fieldView draws the value of form field i (more than one line for the
// base choice).
func (f *newForm) fieldView(i int) string {
	var val string
	switch i {
	case fieldBacklog:
		val = dimStyle.Render("[ ]")
		if f.backlog {
			val = keyStyle.Render("[x]")
		}
		val += dimStyle.Render(" space / ctrl+b toggles")
	case fieldBase:
		on, off := keyStyle.Render("●"), dimStyle.Render("○")
		auto, prod := on+" auto (dev → develop → default)", off+dimStyle.Render(" production patch (default branch)")
		if f.prodBase {
			auto, prod = off+dimStyle.Render(" auto (dev → develop → default)"), on+" production patch (default branch)"
		}
		val = auto + "\n" + prod
	case fieldRepos:
		switch {
		case len(f.repos) > 0:
			val = styledSummary(f.repos)
		case f.project() != "" && f.project() != f.preProject:
			val = dimStyle.Render("project " + clean(f.project()) + "'s repos")
		default:
			val = dimStyle.Render("none")
		}
		if i == f.focus {
			val += dimStyle.Render("  ⏎ pick")
		}
	default:
		val = f.inputs[i].View()
	}
	return val
}

// listWindow is the range of rows the list shows in h lines.
func (m *Model) listWindow(h int) (off, end int) {
	// The help may have taken or given back a line since the offset was
	// set (see helpLines).
	off = max(min(m.offset, len(m.rows)-h), 0)
	if m.selIdx >= off+h {
		off = m.selIdx - h + 1
	}
	end = min(off+h, len(m.rows))
	return off, max(end, off)
}

// scrollHint says how many rows are above and below the visible ones.
func (m *Model) scrollHint(h int) string {
	if h <= 0 || len(m.rows) == 0 {
		return ""
	}
	off, end := m.listWindow(h)
	var parts []string
	if off > 0 {
		parts = append(parts, "↑ "+strconv.Itoa(off))
	}
	if n := len(m.rows) - end; n > 0 {
		parts = append(parts, "↓ "+strconv.Itoa(n))
	}
	if len(parts) == 0 {
		return ""
	}
	return dimStyle.Render(strings.Join(parts, "  ") + " more")
}

// welcomeLines fill the details pane while there are no tasks at all;
// agents, if not "", says which agents sessions can run.
func welcomeLines(w int, agents string) []string {
	item := func(k, d string) string {
		return trunc(" "+keyStyle.Render(fmt.Sprintf("%-6s", k))+" "+d, w)
	}
	out := []string{
		trunc(titleStyle.Render("Welcome to atelier"), w),
		trunc(dimStyle.Render("A task studio for parallel coding-agent work (Claude Code, Antigravity)."), w),
	}
	if agents != "" {
		out = append(out, trunc(okStyle.Render("✓ ")+agents, w))
	}
	return append(out, "",
		item("n", "create a task: its own worktrees, on branch atl/<slug>"),
		item("enter", "open it: its agent in tmux, one window per session"),
		item("A", "ask the atelier assistant"),
		item("g", "get started: Docker, task image, harnesses, logins"),
		item("?", "every key"),
	)
}

// scrollOffset is the first of n rows to show in h lines, moved from
// offset (the current one) just enough to show row cursor.
func scrollOffset(cursor, offset, n, h int) int {
	if cursor < offset {
		offset = cursor
	}
	if h > 0 && cursor >= offset+h {
		offset = cursor - h + 1
	}
	return max(min(offset, n-h), 0)
}

// balancedSplit is how to share secs between the key reference's two
// columns (width w each): cut in order, or with the last section (Setup,
// last so that one column cut short loses it first) at the end of the
// left one; the arrangement whose taller column is the shortest.
func balancedSplit(secs []helpSection, w int) (left, right []helpSection) {
	half := (len(secs) + 1) / 2
	left, right = secs[:half], secs[half:]
	bestH := -1
	try := func(l, r []helpSection) {
		if h := max(len(helpColumn(l, w)), len(helpColumn(r, w))); bestH < 0 || h < bestH {
			left, right, bestH = l, r, h
		}
	}
	for k := 1; k < len(secs); k++ {
		try(secs[:k], secs[k:])
	}
	if n := len(secs); n > 2 {
		for k := 1; k < n-1; k++ {
			try(append(slices.Clone(secs[:k]), secs[n-1]), secs[k:n-1])
		}
	}
	return left, right
}
