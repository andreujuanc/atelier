package tui

import (
	"errors"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/andreujuanc/atelier/internal/app"
)

// restartPoll is how often the restart dialog checks again whether things
// still run in the task.
const restartPoll = 2 * time.Second

// restartState is the dialog a call that restarts a task's sessions opens
// while things run in the task (app.BusyError): an `a` run whose adds need
// it (app.AddRepos), its removals (rmReq: app.RemoveRepos), or S, the
// restart itself (plain: app.RestartTask). Nothing has changed yet. Every
// restartPoll it checks again (app.AddCheck, app.RemoveCheck,
// app.RestartCheck: they change nothing); once nothing runs, it makes the
// call again, which restarts the sessions (and refuses again if something
// started meanwhile). Ticking the box and enter forces the restart, which
// ends what runs; esc gives up, with nothing changed. While the call runs,
// keys wait.
type restartState struct {
	id      int64
	slug    string
	repos   []app.RepoArg
	running []string // what runs, as the last check found it
	ticked  bool     // the "Force restart" box
	// unticked: enter was pressed with the box unticked (shows a hint).
	unticked bool
	checking bool // a check of this dialog runs
	adding   bool // the call of this dialog runs
	force    bool // confirmed: the forced call runs, or follows the check in flight
	seq      int  // of the tick or check it waits for (restartSeq)
	// rm: a removal (app.RemoveRepos, app.RemoveCheck) rather than an add;
	// discard: it discards uncommitted changes (as confirmed); then: the
	// removal that follows the add.
	rm      *rmReq
	discard bool
	then    *rmReq
	// plain: the restart of the task itself (S), no repo changes.
	plain bool
}

// kind is what dialog r's call does: "add", "remove" or "restart".
func (r *restartState) kind() string {
	switch {
	case r.plain:
		return "restart"
	case r.rm != nil:
		return "remove"
	}
	return "add"
}

// restartDoneMsg ends a RestartTask call of S (force: forced) on task id.
type restartDoneMsg struct {
	id    int64
	slug  string
	force bool
	res   app.RestartResult
	err   error
}

// restartRun runs RestartTask on task id (S, or its dialog).
func (m *Model) restartRun(id int64, slug string, force bool) tea.Cmd {
	m.busy[id] = "restart " + slug
	be, ctx, flush := m.be, m.ctx, m.flushOut
	return func() tea.Msg {
		res, err := be.RestartTask(ctx, slug, force)
		if flush != nil {
			flush() // RestartTask's output lines land before this result
		}
		return restartDoneMsg{id: id, slug: slug, force: force, res: res, err: err}
	}
}

// restartDone reports S's restart: waits in the restart dialog while
// things run in the task, else says how it went.
func (m *Model) restartDone(msg restartDoneMsg) tea.Cmd {
	delete(m.busy, msg.id)
	r := m.dialogFor(msg.id)
	if r != nil && (!r.adding || r.kind() != "restart") {
		r = nil // not this dialog's call
	}
	if cmd, ok := m.restartBusy(r, msg.err, msg.force, "restart of "+msg.slug, func(running []string) *restartState {
		return &restartState{id: msg.id, slug: msg.slug, running: running, plain: true}
	}); ok {
		return cmd
	}
	if r != nil {
		m.closeRestart()
	}
	switch res := msg.res; {
	case msg.err != nil:
		m.setErr(fmt.Errorf("restart: %w", msg.err))
	case res.Resumed > 0:
		m.setOK(fmt.Sprintf("restarted %s: resumed %d session(s) in a new container", msg.slug, res.Resumed))
	case res.Removed:
		m.setOK("restarted " + msg.slug + ": removed its container; its next session starts in a new one")
	default:
		m.setStatus("restart: " + msg.slug + " has no container nor live session; nothing to restart")
	}
	return m.reload()
}

// restartBusy handles the refusal (*app.BusyError) of a call that restarts
// a task's sessions, unless the call was forced, and reports whether err
// was one: the open dialog r whose call it was (nil: none) waits again
// (or, confirmed meanwhile, forces it); else, when the TUI can take over,
// the dialog fresh returns opens (given what runs); otherwise the status
// line says what was not done (what).
func (m *Model) restartBusy(r *restartState, err error, forced bool, what string, fresh func(running []string) *restartState) (tea.Cmd, bool) {
	var busy *app.BusyError
	if forced || !errors.As(err, &busy) {
		return nil, false
	}
	switch {
	case r != nil: // something started since the check: wait again
		r.adding, r.running = false, busy.Running
		if r.force {
			return m.dialogAdd(r), true
		}
		return m.restartTick(r), true
	case !m.canTakeOver():
		m.setStatusErr(firstLine(what+" not done: "+busy.Error()), true)
		return nil, true
	}
	m.restart = fresh(busy.Running)
	m.mode = modeRestart
	return m.restartTick(m.restart), true
}

// addDoneMsg ends an AddRepos call of an `a` run (force: forced; then:
// the removal to run after it).
type addDoneMsg struct {
	id    int64
	slug  string
	repos []app.RepoArg
	force bool
	then  *rmReq
	res   *app.AddResult
	err   error
}

// restartTickMsg asks the restart dialog of task id to check again.
type restartTickMsg struct {
	id  int64
	seq int
}

// restartCheckMsg ends an AddCheck of the restart dialog of task id.
type restartCheckMsg struct {
	id      int64
	seq     int
	running []string
	err     error
}

// addRun runs AddRepos for repos on task id; removal then follows it.
func (m *Model) addRun(id int64, slug string, repos []app.RepoArg, force bool, then *rmReq) tea.Cmd {
	m.busy[id] = "add " + summary(repos) + " to " + slug
	be, ctx, flush := m.be, m.ctx, m.flushOut
	return func() tea.Msg {
		res, err := be.AddRepos(ctx, slug, repos, app.AddOpts{Force: force})
		if flush != nil {
			flush() // AddRepos' output lines land before this result
		}
		return addDoneMsg{id: id, slug: slug, repos: repos, force: force, then: then, res: res, err: err}
	}
}

// dialogAdd runs dialog r's call: AddRepos, RemoveRepos for a removal,
// RestartTask for a plain restart.
func (m *Model) dialogAdd(r *restartState) tea.Cmd {
	r.adding = true
	switch r.kind() {
	case "remove":
		return m.rmRun(*r.rm, r.discard, r.force)
	case "restart":
		return m.restartRun(r.id, r.slug, r.force)
	}
	return m.addRun(r.id, r.slug, r.repos, r.force, r.then)
}

// restartTick schedules the next check of dialog r.
func (m *Model) restartTick(r *restartState) tea.Cmd {
	m.restartSeq++
	r.seq = m.restartSeq
	return m.after(restartPoll, restartTickMsg{id: r.id, seq: r.seq})
}

// closeRestart closes the restart dialog.
func (m *Model) closeRestart() {
	m.restart = nil
	if m.mode == modeRestart {
		m.mode = modeNormal
	}
}

// dialogFor returns the open restart dialog if it is task id's.
func (m *Model) dialogFor(id int64) *restartState {
	if r := m.restart; r != nil && r.id == id {
		return r
	}
	return nil
}

func (m *Model) addDone(msg addDoneMsg) tea.Cmd {
	delete(m.busy, msg.id)
	r := m.dialogFor(msg.id)
	if r != nil && (!r.adding || r.kind() != "add") {
		r = nil // not this dialog's call
	}
	if cmd, ok := m.restartBusy(r, msg.err, msg.force, "add to "+msg.slug, func(running []string) *restartState {
		return &restartState{id: msg.id, slug: msg.slug, repos: msg.repos, running: running, then: msg.then}
	}); ok {
		return cmd
	}
	if r != nil {
		m.closeRestart()
	}
	var added []app.RepoArg
	var failed []string
	restarted := 0
	if msg.res != nil {
		added, restarted = msg.res.Added, msg.res.Restarted
		for _, f := range msg.res.Failed {
			failed = append(failed, firstLine(f.Error()))
		}
	}
	if msg.then != nil && msg.err == nil && len(failed) == 0 {
		return m.addedThen(*msg.then, added, restarted) // now the removals
	}
	text := addSummary(msg.slug, added, failed, restarted)
	if msg.then != nil {
		// A failed add stops the removals: they were meant together.
		if msg.err != nil {
			text = strings.TrimPrefix(text+"; add: "+msg.err.Error(), "; ")
		}
		m.setStatusErr(firstLine(text)+"; nothing removed", true)
		return m.reload()
	}
	switch {
	case msg.err != nil && text != "":
		m.setStatusErr(strings.TrimSpace(text+"; "+msg.err.Error()), true)
	case msg.err != nil:
		m.setErr(fmt.Errorf("add: %w", msg.err))
	case len(failed) > 0:
		m.setStatusErr(firstLine(text), true)
	default:
		m.setOK(firstLine(text))
	}
	return m.reload()
}

// addSummary is the status text after an `a` run.
func addSummary(slug string, added []app.RepoArg, failed []string, restarted int) string {
	var parts []string
	if len(added) > 0 {
		parts = append(parts, "added "+summary(added)+" to "+slug)
	}
	if len(failed) > 0 {
		parts = append(parts, "failed: "+strings.Join(failed, "; "))
	}
	if restarted > 0 {
		parts = append(parts, fmt.Sprintf("restarted %d session(s)", restarted))
	}
	return strings.Join(parts, "; ")
}

func (m *Model) restartTicked(msg restartTickMsg) tea.Cmd {
	r := m.dialogFor(msg.id)
	if r == nil || r.seq != msg.seq || r.checking || r.adding || r.force {
		return nil
	}
	if m.quitRequested {
		m.closeRestart()
		return nil
	}
	r.checking = true
	be, ctx, id, seq, slug, repos, kind := m.be, m.ctx, r.id, r.seq, r.slug, r.repos, r.kind()
	return func() tea.Msg {
		var running []string
		var err error
		switch kind {
		case "remove":
			running, err = be.RemoveCheck(ctx, slug, repoNames(repos))
		case "restart":
			running, err = be.RestartCheck(ctx, slug)
		default:
			running, err = be.AddCheck(ctx, slug, repos)
		}
		return restartCheckMsg{id: id, seq: seq, running: running, err: err}
	}
}

func (m *Model) restartChecked(msg restartCheckMsg) tea.Cmd {
	r := m.dialogFor(msg.id)
	if r == nil || r.seq != msg.seq || !r.checking {
		return nil // given up on (esc), or not this dialog's
	}
	r.checking = false
	switch {
	case r.force:
		return m.dialogAdd(r)
	case msg.err != nil:
		r.running = []string{"cannot tell what runs: " + firstLine(msg.err.Error())}
	case len(msg.running) > 0:
		r.running = msg.running
	case m.quitRequested:
		m.closeRestart()
		return nil
	default:
		return m.dialogAdd(r) // idle: add, restarting
	}
	return m.restartTick(r)
}

// restartKey handles a key in the restart dialog: space ticks the box,
// enter forces the restart once it is ticked, esc and n give up (nothing
// changes: a check in flight only reads). While the add runs, keys wait.
func (m *Model) restartKey(key string) tea.Cmd {
	r := m.restart
	if r == nil {
		m.mode = modeNormal
		return nil
	}
	if r.force || r.adding {
		return nil // the add and restart run: wait for them
	}
	switch key {
	case "esc", "n", "N":
		m.closeRestart()
		switch r.kind() {
		case "remove":
			m.setStatus(r.rm.aborted())
		case "restart":
			m.setStatus("restart of " + r.slug + " cancelled; nothing changed")
		default:
			m.setStatus("add to " + r.slug + " cancelled; nothing changed")
		}
		return nil
	case "space":
		r.ticked, r.unticked = !r.ticked, false
		return nil
	case "enter":
		if !r.ticked {
			r.unticked = true
			return nil
		}
		r.force = true
		if r.checking {
			return nil // sent when the check in flight returns
		}
		return m.dialogAdd(r)
	}
	return nil
}

// restartWrap is the widest the restart dialog's text runs.
const restartWrap = 72

// lines renders the restart dialog's text (width w, height h); spin is the
// spinner's frame.
func (r *restartState) lines(w, h int, spin string) []string {
	if w <= 0 || h <= 0 {
		return nil
	}
	wrap := func(s string, st lipgloss.Style) []string { return wrapText(s, min(w, restartWrap), w, st) }
	head := wrap("Cannot add "+clean(summary(r.repos))+" to "+clean(r.slug)+" yet", titleStyle)
	whyText := "Running sessions cannot see a repo added under them, so adding it restarts them: " +
		"they are closed and the same conversations resumed. Things are running in the task now:"
	busyText, waitText := " Restarting the sessions and adding…", " Waiting: added, with the restart, as soon as nothing runs."
	switch r.kind() {
	case "remove":
		head = wrap("Cannot remove "+clean(summary(r.repos))+" from "+clean(r.slug)+" yet", titleStyle)
		whyText = "Running sessions would go on seeing a repo removed under them, so removing it restarts them: " +
			"they are closed and the same conversations resumed. Things are running in the task now:"
		busyText, waitText = " Restarting the sessions and removing…", " Waiting: removed, with the restart, as soon as nothing runs."
	case "restart":
		head = wrap("Cannot restart "+clean(r.slug)+" yet", titleStyle)
		whyText = "Restarting replaces the task's container with one made from its image as it is now: " +
			"its sessions are closed and the same conversations resumed. Things are running in the task now:"
		busyText, waitText = " Restarting the task…", " Waiting: restarted as soon as nothing runs."
	}
	why := wrap(whyText, lipgloss.NewStyle())
	items := make([][]string, len(r.running))
	for i, s := range r.running {
		items[i] = wrap("• "+clean(s), markStyle)
	}
	// listOf is the first n items, and how many more there are.
	listOf := func(n int) []string {
		var l []string
		for _, it := range items[:n] {
			l = append(l, it...)
		}
		if n < len(items) {
			l = append(l, dimStyle.Render(trunc(fmt.Sprintf("… and %d more", len(items)-n), w)))
		}
		return l
	}
	var wait, last []string
	if r.force || r.adding {
		wait = wrap(spin+busyText, markStyle)
	} else {
		wait = wrap(spin+waitText, dimStyle)
		last = []string{trunc(checkbox(r.ticked, "Force restart (ends what runs)"), w)}
		if r.unticked {
			last = append(last, wrap("Tick the box with space to force the restart.", markStyle)...)
		}
	}
	join := func(sep bool, list []string) []string {
		var out []string
		for i, b := range [][]string{head, why, list, wait, last} {
			if len(b) == 0 {
				continue
			}
			if sep && i > 0 && i != 2 {
				out = append(out, "")
			}
			out = append(out, b...)
		}
		return out
	}
	n := len(items)
	out := join(true, listOf(n))
	if len(out) > h {
		out = join(false, listOf(n))
	}
	// Too tall: the list gives way first (its first item kept), then the top.
	for len(out) > h && n > 1 {
		n--
		out = join(false, listOf(n))
	}
	if len(out) > h {
		out = out[len(out)-h:] // keep the box visible on very short terminals
	}
	return out
}

func (r *restartState) dialog(w, h int, spin string) *dialog {
	iw := dialogWidth(restartWrap, w)
	title := "Restart needed"
	if r.plain {
		title = "Restart task"
	}
	return box(title, r.lines(iw, max(h-2, 1), spin), iw, errColor)
}

// askRestart asks before S restarts task id (one shift from s, and it
// ends what the container has that its image has not); yes runs
// RestartTask, which waits in the restart dialog while things run.
func (m *Model) askRestart(id int64, slug string) tea.Cmd {
	if m.setup != nil && !m.setup.Sandbox {
		m.setStatus("the sandbox is off ($ATL_SANDBOX=off): sessions run without a task container; there is none to restart")
		return nil
	}
	m.ask = &askState{
		title: "Restart task",
		text: []string{"Restart " + clean(slug) + "? Its live sessions are closed and the same conversations resumed in a new container, " +
			"made from the task image as it is now.",
			"What was installed in its container is lost. While things run in the task it waits for them (or forces, if you say so)."},
		yesKey: "restart", cancel: "restart of " + slug + " cancelled; nothing changed", danger: true, back: modeNormal,
		yes: func() tea.Cmd {
			if m.refuseBusy(id) {
				return nil
			}
			return m.restartRun(id, slug, false)
		},
	}
	m.mode = modeAsk
	return nil
}
