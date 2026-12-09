package tui

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/andreujuanc/atelier/internal/app"
)

// The repos prompt: where the user's git repos are (the workspace's repos
// dir, which has no default). `atl` shows it alone, before the TUI, while
// the workspace has none or the one it has is not usable (RunReposPrompt);
// R in the TUI (the setup checklist's "Repos dir") shows it to change it.
// The input starts empty; enter checks what was typed (Validate, in the
// background: it must exist and hold at least one git repo) and, once the
// check says yes, saves it (Save), or says why not and asks again. Save
// runs only when the answer arrives with the prompt still open, so
// leaving during the check (esc, ctrl+c) saves nothing.

// reposShowFor is how long the prompt shows the repos found before atl
// goes on.
const reposShowFor = 1500 * time.Millisecond

// ReposPrompt is what the repos prompt works with.
type ReposPrompt struct {
	Workspace string // its name, for the title
	Home      string // the home directory, shown as "~" ("": none)
	// File is the atelier.toml the answer is saved in, for the text.
	File string
	// Reason is why it asks: the check's refusal ("" none).
	Reason string
	// Validate checks a typed path (workspace.ValidateReposDir): its
	// absolute form and the repos found in it, or why it is not usable.
	Validate func(path string) (string, []string, error)
	// Save saves the absolute path as the workspace's repos dir.
	Save func(abs string) error
}

type (
	// reposCheckedMsg is Validate's answer to the check ask started.
	reposCheckedMsg struct {
		ask   *reposAsk
		abs   string
		found []string
		err   error
	}
	// reposShownMsg ends the display of the repos found.
	reposShownMsg struct{}
)

// reposAsk is the prompt's state, shared by RunReposPrompt and R.
type reposAsk struct {
	p        ReposPrompt
	input    textinput.Model
	checking bool
	err      string   // the last refusal
	abs      string   // saved ("" not yet)
	found    []string // the repos found in abs
}

func newReposAsk(p ReposPrompt) *reposAsk {
	in := textinput.New()
	in.Prompt = "repos dir> "
	in.Placeholder = "" // no default: the user types it
	styleInput(&in)
	in.Focus()
	return &reposAsk{p: p, input: in}
}

// key handles a key press while nothing is saved yet: enter starts a
// check (the returned command), esc is cancel (leave); the rest goes to
// the input.
func (r *reposAsk) key(msg tea.KeyPressMsg) (cmd tea.Cmd, cancel bool) {
	switch msg.String() {
	case "esc":
		r.leave()
		return nil, true
	case "enter":
		if r.checking {
			return nil, false
		}
		typed := strings.TrimSpace(r.input.Value())
		if typed == "" {
			r.err = "type the directory that holds your git repos (esc to leave)"
			return nil, false
		}
		r.checking, r.err = true, ""
		validate := r.p.Validate
		return func() tea.Msg {
			abs, found, err := validate(typed)
			return reposCheckedMsg{ask: r, abs: abs, found: found, err: err}
		}, false
	}
	if r.checking {
		return nil, false
	}
	r.err = ""
	r.input, cmd = r.input.Update(msg)
	return cmd, false
}

// paste inserts pasted text into the input.
func (r *reposAsk) paste(msg tea.PasteMsg) tea.Cmd {
	if r.checking || r.abs != "" {
		return nil
	}
	r.err = ""
	var cmd tea.Cmd
	r.input, cmd = r.input.Update(msg)
	return cmd
}

// leave drops the check under way, if any: its answer, when it comes, is
// ignored and nothing is saved.
func (r *reposAsk) leave() { r.checking = false }

// checked applies a check's answer, saving the path when it is usable; it
// reports whether the path was saved. The answer of a check this prompt
// did not start, or left, is ignored.
func (r *reposAsk) checked(msg reposCheckedMsg) bool {
	if msg.ask != r || !r.checking {
		return false
	}
	r.checking = false
	if msg.err != nil {
		r.err = msg.err.Error()
		return false
	}
	if r.p.Save != nil {
		if err := r.p.Save(msg.abs); err != nil {
			r.err = "not saved: " + err.Error()
			return false
		}
	}
	r.abs, r.found = msg.abs, msg.found
	r.input.Blur()
	return true
}

// abbrevHome shows p with the home directory h as "~".
func abbrevHome(h, p string) string {
	if h == "" || h == "/" {
		return p
	}
	if p == h {
		return "~"
	}
	if rest, ok := strings.CutPrefix(p, h+"/"); ok {
		return "~/" + rest
	}
	return p
}

// foundText says what was found in the saved dir: "3 git repos: a, b, c".
func (r *reposAsk) foundText() string {
	n := len(r.found)
	s := strconv.Itoa(n) + " git repo"
	if n != 1 {
		s += "s"
	}
	const show = 8
	names := r.found
	if len(names) > show {
		names = names[:show]
	}
	s += ": " + strings.Join(names, ", ")
	if n > show {
		s += ", …"
	}
	return s
}

// lines renders the prompt in w cells, at most h lines; intro is said
// after the question (what is there now, for R).
func (r *reposAsk) lines(w, h int, intro []string, spin string) []string {
	r.input.SetWidth(max(w-ansi.StringWidth(r.input.Prompt)-1, 1))
	var out []string
	add := func(s string, st lipgloss.Style) { out = append(out, wrapText(s, w, w, st)...) }
	if r.abs != "" {
		out = append(out, trunc(okStyle.Render("✓ ")+titleStyle.Render("Repos dir: "+clean(abbrevHome(r.p.Home, r.abs))), w))
		add(clean(r.foundText()), lipgloss.NewStyle())
		where := "atelier.toml"
		if r.p.File != "" {
			where = abbrevHome(r.p.Home, r.p.File)
		}
		add("Saved as repos in "+clean(where)+".", dimStyle)
		return cut(out, h)
	}
	out = append(out, trunc(titleStyle.Render("Where are your git repos?"), w))
	add("The directory that holds them, each repo a subdirectory of it (<dir>/<repo>/.git). "+
		"Task worktrees are made from them. There is no default.", dimStyle)
	for _, s := range intro {
		add(s, dimStyle)
	}
	if r.p.Reason != "" && r.err == "" && !r.checking {
		out = append(out, "")
		add("! "+clean(r.p.Reason), warnStyle)
	}
	out = append(out, "", r.input.View())
	switch {
	case r.checking:
		out = append(out, trunc(dimStyle.Render(spin+" checking…"), w))
	case r.err != "":
		out = append(out, wrapText("✗ "+clean(r.err), w, w, errStyle)...)
	}
	out = append(out, "", trunc(keyStyle.Render("enter")+descStyle.Render(" check and save   ")+keyStyle.Render("esc")+descStyle.Render(" leave"), w))
	return cut(out, h)
}

// cut keeps the first h of lines (at least none).
func cut(lines []string, h int) []string {
	if len(lines) > h {
		return lines[:max(h, 0)]
	}
	return lines
}

// --- alone, before the TUI ---

// RunReposPrompt shows the repos prompt alone on the terminal until a
// usable repos dir is typed and saved, and returns it (absolute); ""
// when the user left (esc, ctrl+c), nothing saved, even during a check.
func RunReposPrompt(ctx context.Context, p ReposPrompt) (string, error) {
	m := newReposPromptModel(p)
	_, err := tea.NewProgram(m, tea.WithContext(ctx)).Run()
	if errors.Is(err, tea.ErrProgramKilled) && ctx.Err() != nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return m.ask.abs, nil
}

// reposPromptModel is RunReposPrompt's model.
type reposPromptModel struct {
	ask           *reposAsk
	width, height int
	spinFrame     int
	after         func(d time.Duration, msg tea.Msg) tea.Cmd
}

func newReposPromptModel(p ReposPrompt) *reposPromptModel {
	return &reposPromptModel{ask: newReposAsk(p), width: 80, height: 24,
		after: func(d time.Duration, msg tea.Msg) tea.Cmd { return tea.Tick(d, func(time.Time) tea.Msg { return msg }) }}
}

func (m *reposPromptModel) Init() tea.Cmd { return tea.RequestBackgroundColor }

func (m *reposPromptModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case tea.BackgroundColorMsg:
		if msg.IsDark() != isDark {
			applyTheme(msg.IsDark())
			styleInput(&m.ask.input)
		}
	case tea.PasteMsg:
		return m, m.ask.paste(msg)
	case tea.KeyPressMsg:
		if msg.String() == "ctrl+c" {
			m.ask.leave() // a check under way saves nothing
			return m, tea.Quit
		}
		if m.ask.abs != "" {
			return m, tea.Quit // any key: go on now
		}
		cmd, cancel := m.ask.key(msg)
		if cancel {
			return m, tea.Quit
		}
		if m.ask.checking {
			cmd = tea.Batch(cmd, m.after(100*time.Millisecond, spinTickMsg{}))
		}
		return m, cmd
	case spinTickMsg:
		if m.ask.checking {
			m.spinFrame++
			return m, m.after(100*time.Millisecond, spinTickMsg{})
		}
	case reposCheckedMsg:
		if m.ask.checked(msg) {
			return m, m.after(reposShowFor, reposShownMsg{})
		}
	case reposShownMsg:
		return m, tea.Quit
	}
	return m, nil
}

// View implements tea.Model.
func (m *reposPromptModel) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	return v
}

func (m *reposPromptModel) render() string {
	w, h := m.width, m.height
	if w <= 0 || h <= 0 {
		return ""
	}
	head := brandStyle.Render(" atelier ")
	if ws := m.ask.p.Workspace; ws != "" {
		head += " " + titleStyle.Render(clean(ws))
	}
	lines := []string{trunc(head, w), ""}
	iw := max(min(w-4, 76), 1)
	spin := spinFrames[m.spinFrame%len(spinFrames)]
	for _, l := range m.ask.lines(iw, max(h-2, 1), nil, spin) {
		lines = append(lines, "  "+l)
	}
	return strings.Join(cut(lines, h), "\n")
}

// --- R, in the TUI ---

// askRepos opens the repos prompt (R) to change the workspace's repos dir;
// once one is saved atl restarts to use it (restartDue), as after an
// update.
func (m *Model) askRepos(back mode) tea.Cmd {
	if m.saveRepos == nil || m.validateRepos == nil {
		m.setStatus("no workspace is active: set $ATL_REPOS to the directory that holds your git repos")
		return nil
	}
	p := ReposPrompt{Workspace: m.workspace, Home: m.home, File: m.reposFile, Validate: m.validateRepos, Save: m.saveRepos}
	m.reposAsk, m.reposBack, m.mode = newReposAsk(p), back, modeRepos
	return nil
}

// reposIntro is what R says of the repos dir in effect.
func (m *Model) reposIntro() []string {
	var out []string
	if it := m.setupItem(app.SetupRepos); it != nil && it.Text != "" {
		out = append(out, "Now: "+it.Text+".")
	}
	if m.reposEnv {
		out = append(out, "$ATL_REPOS is set in your environment and overrides repos in atelier.toml: change or unset it there too.")
	}
	return out
}

// reposKey handles a key in the repos prompt (modeRepos).
func (m *Model) reposKey(msg tea.KeyPressMsg) tea.Cmd {
	r := m.reposAsk
	if r == nil {
		m.mode = modeNormal
		return nil
	}
	cmd, cancel := r.key(msg)
	if cancel {
		m.reposAsk, m.mode = nil, m.reposBack
		m.setStatus("repos dir unchanged")
	}
	return cmd
}

// reposChecked applies the check of R's answer: saved, atl restarts on it
// once nothing runs (unless $ATL_REPOS overrides it).
func (m *Model) reposChecked(msg reposCheckedMsg) tea.Cmd {
	r := m.reposAsk
	if r == nil || !r.checked(msg) {
		return nil
	}
	m.reposAsk, m.mode = nil, m.reposBack
	text := "repos dir: " + abbrevHome(r.p.Home, r.abs) + " (" + r.foundText() + "), saved in atelier.toml"
	if m.reposEnv {
		m.setStatusErr(text+"; but $ATL_REPOS in your environment overrides it: change or unset it", true)
		return m.refreshSetup()
	}
	m.reposChanged, m.mode = true, modeNormal // restartDue waits for normal mode
	m.setOK(text + ": restarting atl on it once nothing runs")
	return nil
}
