package tui

import (
	"context"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/textutil"
)

// The Harnesses screen (H): every supported harness with its status in
// the workspace (app.HarnessReport: the states atl harness ls shows), its
// installed version, its login and whether it is the default; the
// workspace's image; the tasks still on an older image. Its keys set the
// harnesses up: add and remove run atl harness add/rm here, on the
// terminal (their checks, questions, rebuild and restart offer are the
// CLI's own), log in runs atl harness login, update atl harness update,
// build atl image build (which applies [harnesses.*] as edited); c edits
// the harness's settings in a form (harnessconfig.go), d sets or unsets
// the default (harness in atelier.toml) and S restarts the stale tasks.
// It replaces the keys that once chose the default (H), built the image
// (I) and logged in (T).

// harnessesScreen is the open Harnesses screen (modeHarnesses).
type harnessesScreen struct {
	// report is the last HarnessReport (nil until the first arrives);
	// versions: it has the installed versions (asked second: one probe
	// container per harness).
	report   *app.HarnessReport
	versions bool
	err      string // why the last report failed ("" it did not)
	loading  bool   // a report of seq is in flight
	seq      int    // of the last refresh: older answers are dropped
	// ctx is the last refresh's, cancel ends it: a new refresh, or
	// closing the screen, stops the probe containers of the one before.
	ctx    context.Context
	cancel context.CancelFunc
	cursor int  // the row: an index into harness.All()
	back   mode // the mode esc returns to
}

// harnessReportMsg is a HarnessReport of refresh seq (versions: with the
// installed versions).
type harnessReportMsg struct {
	seq      int
	versions bool
	r        app.HarnessReport
	err      error
}

// openHarnesses opens the Harnesses screen (H) and asks for its report;
// back is the mode esc returns to.
func (m *Model) openHarnesses(back mode) tea.Cmd {
	if m.quitRequested {
		m.setStatus(m.quitText(m.opsRunning()))
		return nil
	}
	// Asked for: the setup need not offer it any more (offerImage).
	m.imageOffered = true
	if m.harnesses == nil {
		m.harnesses = &harnessesScreen{}
	}
	m.harnesses.back = back
	m.mode = modeHarnesses
	return m.refreshHarnesses()
}

// refreshHarnesses asks for the open screen's report again: a quick one,
// then (harnessReported) the one with the versions, which the rows keep
// meanwhile from the last.
func (m *Model) refreshHarnesses() tea.Cmd {
	s := m.harnesses
	if s == nil || m.mode != modeHarnesses {
		return nil
	}
	s.stop()
	s.ctx, s.cancel = context.WithCancel(m.ctx)
	s.seq++
	s.loading = true
	return m.harnessReportCmd(s.ctx, s.seq, false)
}

// stop cancels the report in flight, if any, and drops its answer.
func (s *harnessesScreen) stop() {
	s.done()
	s.seq++
	s.loading = false
}

// done releases the last refresh's context.
func (s *harnessesScreen) done() {
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
}

func (m *Model) harnessReportCmd(ctx context.Context, seq int, versions bool) tea.Cmd {
	be := m.be
	return func() tea.Msg {
		r, err := be.HarnessReport(ctx, versions)
		return harnessReportMsg{seq: seq, versions: versions, r: r, err: err}
	}
}

// harnessReported applies a report: the quick one asks for the versions.
func (m *Model) harnessReported(msg harnessReportMsg) tea.Cmd {
	s := m.harnesses
	if s == nil || msg.seq != s.seq {
		return nil
	}
	if msg.err != nil {
		s.done()
		s.loading, s.err = false, msg.err.Error()
		return nil
	}
	s.err = ""
	r := msg.r
	if !msg.versions && s.report != nil && s.report.ImageID == r.ImageID {
		// The versions a moment ago, until the new ones arrive: of the
		// same image only (after an update they are the old ones).
		for i, h := range r.Harnesses {
			if old := s.report.Info(h.Name); h.Installed && old.Installed {
				r.Harnesses[i].Version = old.Version
			}
		}
	}
	s.report, s.versions = &r, msg.versions
	if msg.versions || !r.Present {
		s.done()
		s.loading = false
		return nil
	}
	return m.harnessReportCmd(s.ctx, msg.seq, true)
}

// harnessRow is the harness on the screen's row i.
func harnessRow(i int) harness.Name {
	all := harness.All()
	return all[max(min(i, len(all)-1), 0)].Name()
}

// harnessesKey handles a key on the Harnesses screen.
func (m *Model) harnessesKey(key string) tea.Cmd {
	s := m.harnesses
	if s == nil {
		m.mode = modeNormal
		return nil
	}
	switch key {
	case "esc", "q", "H":
		s.stop()
		m.mode = s.back
		return nil
	case "up", "k", "ctrl+p", "shift+tab":
		s.cursor = max(s.cursor-1, 0)
		return nil
	case "down", "j", "ctrl+n", "tab":
		s.cursor = min(s.cursor+1, len(harness.All())-1)
		return nil
	case "home":
		s.cursor = 0
		return nil
	case "end":
		s.cursor = len(harness.All()) - 1
		return nil
	case "r":
		return m.refreshHarnesses()
	}
	if m.quitRequested {
		m.setStatus(m.quitText(m.opsRunning()))
		return nil
	}
	n := harnessRow(s.cursor)
	switch key {
	case "a":
		return m.harnessEdit("harness", "add", string(n))
	case "x":
		return m.harnessEdit("harness", "rm", string(n))
	case "b":
		return m.harnessEdit("image", "build")
	case "l":
		return m.execHarness("harness", "login", string(n))
	case "c":
		return m.openHarnessConfig(n)
	case "u":
		return m.harnessEdit("harness", "update")
	case "d":
		return m.toggleDefault(n)
	case "S":
		return m.restartStale()
	}
	return nil
}

// harnessEdit runs atl args (harness add/rm/update, image build: they change the
// workspace's image) on the terminal, unless the app refuses what only
// the workspace's own image allows (App.CheckManagedImage: the sandbox
// off, a custom image, no workspace), which the status line says.
func (m *Model) harnessEdit(args ...string) tea.Cmd {
	if err := m.be.CheckManagedImage(); err != nil {
		m.setStatusErr("atl "+strings.Join(args, " ")+": "+err.Error(), true)
		return nil
	}
	return m.execHarness(args...)
}

// execHarness runs atl args here, on the terminal (they may ask, build an
// image, log in), then waits for enter so that their output can be read;
// harnessExecDone reports them, back on the screen.
func (m *Model) execHarness(args ...string) tea.Cmd {
	m.harnessRun = "atl " + strings.Join(args, " ")
	return m.execSetup("harness", m.harnessRun, m.atlCmd(args...))
}

// harnessExecDone reports what execHarness ran, takes the default it may
// have set (atl harness add offers to), and asks for the setup and the
// screen's report again.
func (m *Model) harnessExecDone(msg execDoneMsg) tea.Cmd {
	what := m.harnessRun
	if msg.err != nil {
		text := what + ": " + msg.err.Error()
		if msg.stderr != nil {
			if s := textutil.LastLine(msg.stderr.String()); s != "" {
				text = what + ": " + strings.TrimPrefix(s, "atl: ")
			}
		}
		m.setStatusErr(text, true)
	} else {
		m.setOK(what + " finished")
	}
	if m.syncDefault != nil {
		if err := m.syncDefault(); err != nil {
			m.setStatusErr("read the default harness: "+err.Error(), true)
		}
	}
	m.markStale(app.SetupImage, app.SetupHarness, app.SetupToken, app.SetupAgyAuth)
	return tea.Batch(m.refreshSetup(), m.refreshHarnesses(), m.reload())
}

// toggleDefault makes n the workspace's default harness (harness in
// atelier.toml), or, when it is already, removes the default.
func (m *Model) toggleDefault(n harness.Name) tea.Cmd {
	if m.saveHarness == nil {
		m.setStatus("no workspace is active: set $" + harness.EnvVar + " to claude or antigravity to choose the default harness")
		return nil
	}
	name := string(n)
	if r := m.harnesses.report; r != nil && r.Default == n && r.DefaultFrom != "$"+harness.EnvVar {
		name = ""
	}
	save := m.saveHarness
	return func() tea.Msg { return harnessSetMsg{name: name, err: save(name)} }
}

// restartStale restarts the tasks the report says are on an older image
// (S): one goes through S's own question and dialog (it waits while
// things run there, or forces; cancelled, it is back on the screen);
// several, after a question, through atl restart --stale on the
// terminal, which restarts the idle ones and names the busy ones.
func (m *Model) restartStale() tea.Cmd {
	r := m.harnesses.report
	switch {
	case r == nil:
		m.setStatus("not known yet which tasks are on an older image")
		return nil
	case !r.Sandbox:
		m.setStatus("the sandbox is off ($ATL_SANDBOX=off): sessions run without a task container; there is none to restart")
		return nil
	case len(r.Stale) == 0:
		m.setStatus("no task is on an older image: nothing to restart")
		return nil
	case len(r.Stale) == 1:
		for _, t := range m.tasks {
			if t.Task.Slug == r.Stale[0] {
				if m.refuseBusy(t.Task.ID) {
					return nil
				}
				cmd := m.askRestart(t.Task.ID, t.Task.Slug)
				if m.mode == modeAsk { // asked (not refused: the sandbox is off)
					// Cancelled, back on the screen; yes closes it (its
					// refresh with it) for the restart dialog, which
					// opens over the task list.
					m.ask.back = modeHarnesses
					yes := m.ask.yes
					m.ask.yes = func() tea.Cmd {
						m.harnesses.stop()
						m.mode = modeNormal
						return yes()
					}
				}
				return cmd
			}
		}
	}
	stale := strings.Join(r.Stale, ", ")
	m.ask = &askState{
		title: "Restart tasks",
		text: []string{"Restart " + clean(stale) + " onto the current image? Their live sessions are closed and the same conversations resumed in new containers; what was installed in the old ones is lost.",
			"It runs atl restart --stale here, on the terminal: tasks where things run are not restarted but listed, with the command to run later (or S on the task waits for them)."},
		yesKey: "restart", cancel: "nothing restarted", danger: true, back: modeHarnesses,
		yes: func() tea.Cmd { return m.execHarness("restart", "--stale") },
	}
	m.mode = modeAsk
	return nil
}

// harnessesDialog is the Harnesses screen, a box over the screen (w×h
// above the status line).
func (m *Model) harnessesDialog(w, h int) *dialog {
	iw := dialogWidth(80, w)
	s := m.harnesses
	var out []string
	add := func(l string) { out = append(out, trunc(l, iw)) }
	var r *app.HarnessReport
	if s != nil {
		r = s.report
	}
	switch {
	case r == nil && s != nil && s.err != "":
		add(errStyle.Render("✗ " + clean(s.err)))
	case r == nil:
		add(dimStyle.Render(m.spinner() + " checking…"))
	default:
		add(harnessImageLine(r))
	}
	add("")
	nameW := 0
	for _, h := range harness.All() {
		nameW = max(nameW, len(harness.Label(h.Name())))
	}
	for i, h := range harness.All() {
		n := h.Name()
		var info app.HarnessInfo
		if r != nil {
			info = r.Info(n)
		}
		segs := []seg{{padRight(harness.Label(n), nameW) + "  ", keyStyle}}
		switch {
		case r == nil:
			segs = append(segs, seg{"…", dimStyle})
		case info.State == app.HarnessReady:
			segs = append(segs, seg{string(info.State), okStyle})
		default:
			segs = append(segs, seg{string(info.State), warnStyle})
		}
		if info.Default {
			segs = append(segs, seg{"  default", markStyle})
		}
		sel := s != nil && i == s.cursor
		out = append(out, rowText(sel, iw, segs...))
		if r != nil {
			out = append(out, trunc("    "+dimStyle.Render(harnessDetail(info, s.versions)), iw))
		}
	}
	add("")
	if r != nil {
		switch {
		case r.Default == "":
			add(dimStyle.Render("no default: new sessions ask when several are ready (d sets one)"))
		case r.DefaultFrom == "$"+harness.EnvVar:
			add(warnStyle.Render("!") + dimStyle.Render(" default "+string(r.Default)+": $"+harness.EnvVar+" in your environment overrides atelier.toml"))
		default:
			add(dimStyle.Render("default " + string(r.Default) + " (atelier.toml): preselected for new sessions"))
		}
		for _, h := range r.Harnesses {
			if h.Warning != "" {
				add(warnStyle.Render("!") + dimStyle.Render(" "+clean(h.Warning)))
			}
		}
		if len(r.Stale) > 0 {
			add(warnStyle.Render("!") + " " + strconv.Itoa(len(r.Stale)) + " task(s) on an older image: " + clean(strings.Join(r.Stale, ", ")) +
				"  " + keyStyle.Render("S") + descStyle.Render(" restarts them"))
		}
		if r.Err != "" && s.err == "" {
			add(errStyle.Render("✗ " + clean(r.Err)))
		}
	}
	if s != nil && r != nil && s.err != "" {
		add(errStyle.Render("✗ " + clean(s.err)))
	}
	keys := helpRows(harnessKeys(r), iw, 2)
	out = append(append(out, ""), keys...)
	if hh := max(h-2, 1); len(out) > hh {
		// Keep the keys; cut what is above them.
		k := len(keys) + 1
		out = append(out[:max(hh-k, 0)], out[len(out)-k:]...)
		if len(out) > hh {
			out = out[len(out)-hh:]
		}
	}
	title := "Harnesses"
	if m.workspace != "" {
		title += " — " + clean(m.workspace)
	}
	if s != nil && s.loading && r != nil {
		title += " " + m.spinner()
	}
	return box(title, out, iw, primary)
}

// harnessKeys are the Harnesses screen's keys for report r (nil: not
// known yet): with the sandbox off there is no image to change, nor a
// container to restart. At 80 columns they take two lines, in the box
// and in the help (helpRows): the harness's own keys first
// (TestHarnessesScreen).
func harnessKeys(r *app.HarnessReport) []helpItem {
	if r != nil && !r.Sandbox {
		return []helpItem{{"l", "login"}, {"c", "config"}, {"d", "default"}, {"r", "refresh"}, {"esc", "back"}}
	}
	return []helpItem{{"a", "add"}, {"x", "rm"}, {"l", "login"}, {"c", "config"}, {"d", "default"}, {"u", "update"},
		{"b", "build"}, {"S", "restart"}, {"r", "refresh"}, {"esc", "back"}}
}

// helpRows lays items out in rows of at most w cells, at a two-space gap,
// as many on each row as fit (at least one), in at most n rows: the last
// takes the rest, truncated.
func helpRows(items []helpItem, w, n int) []string {
	var out []string
	for len(items) > 0 {
		k := 1
		for k < len(items) && ansi.StringWidth(helpPlain(items[:k+1])) <= w {
			k++
		}
		if len(out) == n-1 {
			k = len(items)
		}
		out = append(out, helpStyled(items[:k], w))
		items = items[k:]
	}
	return out
}

// harnessImageLine says which image the workspace's sessions run in.
func harnessImageLine(r *app.HarnessReport) string {
	img := clean(r.Image)
	switch {
	case !r.Sandbox:
		return dimStyle.Render("sandbox off ($ATL_SANDBOX=off): sessions run the harnesses on PATH, with your own logins")
	case r.Image == "":
		return dimStyle.Render("image: not known")
	case r.Legacy:
		return "image " + titleStyle.Render(img) + dimStyle.Render(" (shared legacy image; ") + keyStyle.Render("b") +
			dimStyle.Render(" moves it to "+clean(r.Own)+")")
	case r.Custom:
		return "image " + titleStyle.Render(img) + dimStyle.Render(" (user-managed: [sandbox] image; atl does not build it)")
	case !r.Present:
		return "image " + titleStyle.Render(img) + dimStyle.Render(" (not built: ") + keyStyle.Render("b") + dimStyle.Render(" builds it)")
	}
	return "image " + titleStyle.Render(img) + dimStyle.Render(" (the workspace's own)")
}

// harnessDetail is the second line of a harness's row: its version (once
// asked, versions) and how it logs in.
func harnessDetail(i app.HarnessInfo, versions bool) string {
	v := clean(i.Version)
	switch {
	case !i.Installed:
		v = "-"
	case v == "" && !versions:
		v = "…"
	case v == "":
		v = "?"
	}
	login := clean(i.Login)
	if login == "" {
		login = "no"
	}
	return "version " + v + " · login " + login
}
