package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/image"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/tui"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// workspaceCmd is `atl workspace list|new|open`. None of them needs a
// selected workspace.
func (c *cli) workspaceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "workspace",
		Short: "List, create (or adopt) and open workspaces under $" + workspace.RootVar,
		Args:  args(cobra.NoArgs),
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.AddCommand(c.workspaceListCmd(), c.workspaceNewCmd(), c.workspaceOpenCmd())
	return cmd
}

type jsonWorkspace struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Adopted bool   `json:"adopted"` // false: no atelier.toml
	Current bool   `json:"current"`
}

func (c *cli) workspaceListCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list [--json]",
		Short: "Workspaces under $" + workspace.RootVar + ": name and path (* the current one; directories without atelier.toml marked not adopted)",
		Args:  args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			root, err := workspace.Root()
			if err != nil {
				return err
			}
			entries, err := workspace.List(root)
			if err != nil {
				return err
			}
			current := ""
			if sel, err := workspace.Select(c.wsFlag); err == nil && sel != nil {
				current = filepath.Clean(sel.Dir)
			}
			out := make([]jsonWorkspace, 0, len(entries))
			for _, e := range entries {
				out = append(out, jsonWorkspace{Name: e.Name, Path: e.Dir, Adopted: e.Workspace, Current: filepath.Clean(e.Dir) == current})
			}
			if asJSON {
				return c.printJSON(out)
			}
			if len(out) == 0 {
				fmt.Fprintf(c.stderr, "atl: no workspaces in %s: create one with `atl workspace new <name>`\n", root)
				return nil
			}
			tw := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
			for _, w := range out {
				mark := " "
				if w.Current {
					mark = "*"
				}
				fmt.Fprintf(tw, "%s %s\t%s", mark, w.Name, w.Path)
				if !w.Adopted {
					fmt.Fprint(tw, "\tnot adopted (no "+workspace.File+")")
				}
				fmt.Fprintln(tw)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "JSON output")
	return cmd
}

func (c *cli) workspaceNewCmd() *cobra.Command {
	var cfg workspace.Config
	var mounts []string
	var imageFlag, agentsFlag string
	cmd := &cobra.Command{
		Use: "new <name> [--repos DIR] [--mount PATH]... [--image IMAGE] [--agents LIST] [--harness NAME]",
		Short: "Create workspace <name> (atelier.toml, tasks/ data/ config/ state/), or adopt the directory if it has no atelier.toml " +
			"(taking the box's settings from its .devcontainer/devcontainer.json); settings not given are taken from $ATL_REPOS, " +
			"$ATL_SANDBOX_MOUNTS, $ATL_SANDBOX_IMAGE, $ATL_SANDBOX_CONTEXT, $ATL_SANDBOX_REGISTRIES and $ATL_CONTEXT; then it prints the next steps " +
			"(build the task image with the agents, the Claude Code token, open it). The repos dir has no default: without --repos (or one of those) " +
			"it asks for it on a terminal, else refuses. On a terminal without --agents or --harness it asks which agents and which default",
		Args: args(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, a []string) error {
			name := a[0]
			if err := workspace.CheckName(name); err != nil {
				return usageError{err}
			}
			root, err := workspace.Root()
			if err != nil {
				return err
			}
			var ms []string
			for _, m := range mounts {
				if m = strings.TrimSpace(m); m == "" {
					return usagef("--mount: empty path")
				}
				ms = append(ms, m)
			}
			cfg.Repos = strings.TrimSpace(cfg.Repos)
			cfg.Harness = strings.TrimSpace(cfg.Harness)
			var agents []harness.Name
			if agentsFlag != "" {
				if agents, err = image.ParseAgents(agentsFlag); err != nil {
					return usageError{fmt.Errorf("--agents: %w", err)}
				}
			}
			if cfg.Harness != "" {
				h, err := harness.Get(cfg.Harness)
				if err != nil {
					return usageError{fmt.Errorf("--harness: %w", err)}
				}
				switch {
				case agents == nil:
					agents = []harness.Name{h.Name()}
				case !slices.Contains(agents, h.Name()):
					return usagef("--harness %s is not one of --agents %s", h.Name(), app.HarnessList(agents))
				}
			}
			cfg.Sandbox = &workspace.SandboxConfig{Image: strings.TrimSpace(imageFlag), Mounts: ms}
			// What refuses the workspace is said before any question, but
			// for the repos dir, which has no default: on a terminal it is
			// asked for (first).
			in := bufio.NewReader(cmd.InOrStdin())
			p, err := workspace.Prepare(root, name, cfg)
			if re := (*workspace.ReposError)(nil); errors.As(err, &re) && re.NotSet && promptable(cmd.InOrStdin(), c.stderr) {
				dir := filepath.Join(root, name)
				if cfg.Repos, err = askReposDir(cmd.Context(), in, c.stderr, name, func(path string) (string, []string, error) {
					return workspace.ValidateReposDir(dir, path)
				}); err != nil {
					return err
				}
				p, err = workspace.Prepare(root, name, cfg)
			}
			if err != nil {
				return err
			}
			sb, sbErr := sandbox.FromEnv()
			st := stepsFor{name: name, hostOnly: sbErr == nil && sb == nil, image: sandbox.DefaultImage}
			if sbc := p.Config.Sandbox; sbc != nil && sbc.Image != "" {
				st.image = sbc.Image
			}
			if !st.hostOnly {
				// What the image has now: the default, and what building
				// the shared one must keep.
				if info, err := imageAgents(cmd.Context(), st.image); err == nil {
					st.inImage, st.custom = info.Agents, info.Custom
				}
			}
			if agents == nil && promptable(cmd.InOrStdin(), c.stderr) {
				var def harness.Name
				if agents, def, err = askNewWorkspace(cmd.Context(), in, c.stderr, st); err != nil {
					return err
				}
				if def != "" {
					cfg.Harness = string(def)
					if p, err = workspace.Prepare(root, name, cfg); err != nil {
						return err
					}
				}
			}
			p.Agents = agents // enabled: [harnesses.<name>] (nil: none chosen)
			if err := p.Write(); err != nil {
				return err
			}
			for _, l := range planLines(p) {
				fmt.Fprintf(c.stderr, "atl: %s\n", l)
			}
			fmt.Fprintf(c.stdout, "%s\t%s\n", name, p.Dir)
			st.agents = agents
			fmt.Fprint(c.stderr, nextSteps(st))
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&cfg.Repos, "repos", "", "the directory that holds your git repos, which must have at least one (no default: else ATL_REPOS of the adopted directory's .devcontainer/devcontainer.json, "+
		"else $ATL_REPOS, else asked on a terminal; needed to adopt a box's workspace, one with a database, when neither has it)")
	f.StringArrayVar(&mounts, "mount", nil, "a host path every task gets read-only (repeatable; default: from .devcontainer/devcontainer.json, else $ATL_SANDBOX_MOUNTS)")
	f.StringVar(&imageFlag, "image", "", "the task container image (default: from .devcontainer/devcontainer.json, else $ATL_SANDBOX_IMAGE, else atelier-task)")
	f.StringVar(&agentsFlag, "agents", "", "the agent CLIs (harnesses) the workspace enables: claude, antigravity or claude,antigravity (all), a "+
		"[harnesses.<name>] table each in its atelier.toml (default: the --harness one, else asked on a terminal, else none: its first image build "+
		"takes those the shared image has, else claude)")
	f.StringVar(&cfg.Harness, "harness", "", "the agent CLI new sessions run in: claude or antigravity (default: none set; the one installed, asking when both are)")
	return cmd
}

// planLines is what `atl workspace new` says about p: each setting written
// with where it came from, the values skipped, warnings and notes.
func planLines(p *workspace.Plan) []string {
	var out []string
	for _, s := range p.Settings {
		out = append(out, s.String())
	}
	for _, s := range p.Skipped {
		out = append(out, "skipped "+s)
	}
	for _, w := range p.Warnings {
		out = append(out, "warning: "+w)
	}
	for _, n := range p.Notes {
		out = append(out, "note: "+n)
	}
	return out
}

func (c *cli) workspaceOpenCmd() *cobra.Command {
	var preselect string
	cmd := &cobra.Command{
		Use: "open [<name>]",
		Short: "The TUI in workspace <name> (same as atl --workspace <name>); without a name, the workspace selector " +
			"(whatever $" + workspace.Var + " and the current directory say)",
		Args: args(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, a []string) error {
			terminal := isTerminal(os.Stdin) && isTerminal(c.stdout)
			if len(a) == 0 && c.wsFlag == "" {
				if !terminal {
					return fmt.Errorf("atl workspace open without a name shows the workspace selector, which needs a terminal; name the workspace: atl workspace open <name>")
				}
				return c.selectWorkspace(cmd.Context(), preselect)
			}
			if len(a) == 1 {
				if c.wsFlag != "" && c.wsFlag != a[0] {
					return usagef("both --workspace %s and workspace %s given", c.wsFlag, a[0])
				}
				c.wsFlag = a[0]
			}
			if err := c.applyWorkspace(); err != nil {
				return err
			}
			if !terminal {
				return fmt.Errorf("atl workspace open needs a terminal")
			}
			return c.runTUI(cmd.Context())
		},
	}
	// What the TUI's switch key (w) passes: the workspace it leaves.
	cmd.Flags().StringVar(&preselect, "preselect", "", "the workspace the selector starts on")
	_ = cmd.Flags().MarkHidden("preselect")
	return cmd
}

// execProcess replaces this process with another program; tests replace it.
var execProcess = syscall.Exec

// reexec replaces this process with atl args in atl's environment as it
// was before a workspace was applied (workspace.OriginalEnv), so that
// nothing of this workspace leaks into the next one. It returns only on
// failure.
func (c *cli) reexec(args ...string) error {
	bin, err := atlBin()
	if err != nil {
		return err
	}
	if c.app != nil {
		c.app.Close()
		c.app = nil
	}
	if err := execProcess(bin, append([]string{bin}, args...), workspace.OriginalEnv()); err != nil {
		return fmt.Errorf("run %s %s: %w", bin, strings.Join(args, " "), err)
	}
	return nil
}

// runTUI runs the task TUI in the selected workspace, recording it as the
// last one opened (the selector preselects it). When the user leaves it
// for the selector (w), atl re-executes itself as `atl workspace open`.
func (c *cli) runTUI(ctx context.Context) error {
	if err := c.applyWorkspace(); err != nil {
		return err
	}
	// Before the App reads $ATL_REPOS: the repos prompt may set it.
	if ok, err := c.askRepos(ctx); err != nil || !ok {
		return err
	}
	ap, err := c.openApp()
	if err != nil {
		return err
	}
	current := ""
	if root, err := workspace.Root(); err == nil && c.ws != nil && c.ws.Workspace != nil && filepath.Dir(c.ws.Dir) == root {
		current = c.ws.Name
		_ = workspace.SaveLast(root, current) // only a convenience
	}
	err = tui.RunContext(ctx, ap)
	if errors.Is(err, tui.ErrRestart) {
		// Updated from the TUI (U): the same TUI again, on the new binary
		// (os.Executable names the replaced file's path, which now holds
		// it).
		if c.ws != nil && c.ws.Workspace != nil {
			return c.reexec("--workspace", c.ws.Dir)
		}
		return c.reexec()
	}
	if !errors.Is(err, tui.ErrSwitchWorkspace) {
		return err
	}
	args := []string{"workspace", "open"}
	if current != "" {
		args = append(args, "--preselect", current)
	}
	return c.reexec(args...)
}

// runReposPrompt is tui.RunReposPrompt; tests replace it.
var runReposPrompt = tui.RunReposPrompt

// askRepos makes sure the workspace has a usable repos dir before the TUI
// starts: while it has none (workspace.CheckRepos) the repos prompt shows
// alone until one is typed, checked and saved as repos in its atelier.toml
// (and set for this atl and what it starts). It reports false when the
// user left the prompt (nothing saved, atl quits).
func (c *cli) askRepos(ctx context.Context) (bool, error) {
	ws := c.ws
	if ws == nil || ws.Workspace == nil {
		return true, nil
	}
	reason := workspace.CheckRepos(ws.Dir)
	if reason == nil {
		return true, nil
	}
	home, _ := os.UserHomeDir()
	abs, err := runReposPrompt(ctx, tui.ReposPrompt{
		Workspace: ws.Name,
		Home:      home,
		File:      filepath.Join(ws.Dir, workspace.File),
		Reason:    reason.Error(),
		Validate:  func(path string) (string, []string, error) { return workspace.ValidateReposDir(ws.Dir, path) },
		Save: func(abs string) error {
			if err := workspace.SetRepos(ws.Dir, abs); err != nil {
				return err
			}
			// As if atelier.toml had it at the start: this atl and the
			// windows it creates take it.
			return ws.SetSetting(workspace.ReposVar, abs)
		},
	})
	if err != nil || abs == "" {
		return false, err
	}
	return true, nil
}

// selectWorkspace shows the workspace selector (on preselect, else the
// last workspace opened) and re-executes atl as `atl -w <name>` in the one
// chosen; nothing when the user quits.
func (c *cli) selectWorkspace(ctx context.Context, preselect string) error {
	root, err := workspace.Root()
	if err != nil {
		return err
	}
	if preselect == "" {
		preselect = workspace.Last(root)
	}
	home, _ := os.UserHomeDir()
	sel := tui.WorkspaceSelector{
		Root:      root,
		Home:      home,
		Preselect: preselect,
		Load:      func(context.Context) ([]workspace.Entry, error) { return workspace.List(root) },
		// The same as `atl workspace new <name> [--repos DIR] [--harness NAME]`.
		Prepare: func(name string, cfg workspace.Config) (*workspace.Plan, error) {
			return workspace.Prepare(root, name, cfg)
		},
		Create: func(p *workspace.Plan) error { return p.Write() },
		BuildCmd: func(name, list string) *exec.Cmd {
			bin, err := atlBin()
			if err != nil {
				bin = "atl"
			}
			c := exec.Command(bin, "-w", name, "image", "build", "--agents", list, "--yes")
			c.Env = workspace.OriginalEnv()
			return c
		},
		ImageAgents: func(ctx context.Context, tag string) (app.ImageInfo, error) { return app.ImageAgents(ctx, tag) },
	}
	if sb, err := sandbox.FromEnv(); err == nil && sb == nil {
		// =off: sessions run the agent CLIs on PATH, no task
		// image to offer.
		sel.BuildCmd, sel.ImageAgents, sel.HostOnly = nil, nil, true
	}
	name, err := tui.RunWorkspaces(ctx, sel)
	if err != nil || name == "" {
		return err
	}
	return c.openChosen(name)
}

// openChosen re-executes atl in workspace name (the selector's choice).
func (c *cli) openChosen(name string) error { return c.reexec("--workspace", name) }

// imageAgents is app.ImageAgents; tests replace it.
var imageAgents = app.ImageAgents

// promptable reports whether `atl workspace new` may ask its questions:
// it reads a terminal and writes them to one. Tests replace it.
var promptable = func(in io.Reader, w io.Writer) bool { return isTerminal(in) && isTerminal(w) }

// stepsFor is what `atl workspace new` knows of the workspace it makes,
// for its questions and its next steps.
type stepsFor struct {
	name string
	// agents are those chosen (--agents, the --harness one, the answer);
	// nil none.
	agents []harness.Name
	// hostOnly: the sandbox is off ($ATL_SANDBOX=off): sessions run the
	// agent CLIs on PATH, there is no image to build nor token to store.
	hostOnly bool
	// image is the task image it starts on: its [sandbox] image, else the
	// shared sandbox.DefaultImage until its own (workspace.Image) is
	// built; inImage the agents image has now (nil: not built, or not
	// known), preselected, and what the first build of its own installs
	// when no agent is chosen; custom: built, but not by atl.
	image   string
	inImage []harness.Name
	custom  bool
}

// shared reports whether the workspace has no [sandbox] image: it starts
// on the shared image until its own is built.
func (s stepsFor) shared() bool { return s.image == sandbox.DefaultImage }

// imageText names the task image for a sentence.
func (s stepsFor) imageText() string {
	if s.shared() {
		return "its own task image " + workspace.NewImage(s.name) + " (once built; until then the shared " + s.image + ")"
	}
	return "its task image " + s.image + " ([sandbox] image)"
}

// askNewWorkspace asks, on w, which agents workspace s.name gets
// (image.AskAgents: those of its task image, preselecting those the image
// has; with the sandbox off, those the user will run on this machine)
// and, when several, which one new sessions run ("": ask each time), reading
// numbered answers from in (an empty answer takes the default, a bad one
// asks again). Once ctx is done (Ctrl-C) or in ends, it returns an error
// and nothing is created.
func askNewWorkspace(ctx context.Context, in io.Reader, w io.Writer, s stepsFor) (agents []harness.Name, def harness.Name, err error) {
	notCreated := func(err error) error { return fmt.Errorf("workspace %s not created: %w", s.name, err) }
	r := bufio.NewReader(in)
	ask := func(question string, options []string, dflt int) (int, error) {
		fmt.Fprintln(w, question)
		for i, o := range options {
			fmt.Fprintf(w, "  %d. %s\n", i+1, o)
		}
		for {
			fmt.Fprintf(w, "Choice [1-%d, default %d]: ", len(options), dflt)
			line, rerr := readLine(ctx, r)
			if ctx.Err() != nil {
				fmt.Fprintln(w)
				return 0, ctx.Err()
			}
			answer := strings.TrimSpace(line)
			if answer == "" && rerr == nil {
				return dflt, nil
			}
			if i, aerr := strconv.Atoi(answer); aerr == nil && i >= 1 && i <= len(options) {
				return i, nil
			}
			if rerr != nil {
				fmt.Fprintln(w)
				return 0, notCreated(errors.New("no answer"))
			}
			fmt.Fprintf(w, "%q is not one of them.\n", answer)
		}
	}
	if s.hostOnly {
		choices := image.AgentChoices()
		labels := make([]string, len(choices))
		for i, c := range choices {
			labels[i] = c.Label
		}
		n, err := ask("Which agents will you use in workspace "+s.name+"? (install them on this machine: the sandbox is off, sessions run the agent CLIs on PATH)",
			labels, 1)
		if err != nil {
			return nil, "", err
		}
		agents = choices[n-1].Harnesses
	} else {
		fmt.Fprintf(w, "Workspace %s: task sessions run in containers made from %s.\n", s.name, s.imageText())
		if len(s.inImage) > 0 {
			fmt.Fprintf(w, "%s has %s now.\n", s.image, strings.Join(products(s.inImage), " and "))
		}
		if agents, err = image.AskAgents(ctx, r, w, s.inImage); err != nil {
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			return nil, "", notCreated(err)
		}
	}
	if len(agents) < 2 {
		return agents, "", nil
	}
	options := make([]string, len(agents), len(agents)+1)
	for i, a := range agents {
		options[i] = harness.Label(a)
	}
	n, err := ask("Default harness, preselected when a new session asks which (harness in atelier.toml):", append(options, "no default"), len(agents)+1)
	if err != nil {
		return nil, "", err
	}
	if n <= len(agents) {
		def = agents[n-1]
	}
	return agents, def, nil
}

// askReposDir asks on w for the repos dir of new workspace name (it has
// no default), reading answers from r, until validate
// (workspace.ValidateReposDir) takes one: a refusal says why and asks
// again. It returns the absolute path. Once ctx is done (Ctrl-C) or r
// ends, it returns an error and nothing is created.
func askReposDir(ctx context.Context, r *bufio.Reader, w io.Writer, name string, validate func(string) (string, []string, error)) (string, error) {
	fmt.Fprintf(w, "Workspace %s: where are your git repos? Give the directory that holds them, each repo a subdirectory of it "+
		"(there is no default; it is saved as repos in the workspace's %s).\n", name, workspace.File)
	for {
		fmt.Fprint(w, "Repos dir: ")
		line, rerr := readLine(ctx, r)
		if ctx.Err() != nil {
			fmt.Fprintln(w)
			return "", ctx.Err()
		}
		answer := strings.TrimSpace(line)
		if answer == "" {
			if rerr != nil {
				fmt.Fprintln(w)
				return "", fmt.Errorf("workspace %s not created: no repos dir given (pass --repos DIR)", name)
			}
			fmt.Fprintln(w, "A repos dir is needed (Ctrl-C cancels).")
			continue
		}
		abs, found, err := validate(answer)
		if err != nil {
			if rerr != nil {
				fmt.Fprintln(w)
				return "", fmt.Errorf("workspace %s not created: %w", name, err)
			}
			fmt.Fprintln(w, err.Error())
			continue
		}
		fmt.Fprintf(w, "Found %d git repo(s) in %s: %s\n", len(found), abs, strings.Join(found, ", "))
		return abs, nil
	}
}

// nextSteps is what `atl workspace new` prints after creating workspace
// s.name: the commands that set it up for its agents and open it, each
// with why. Its own image is built with the harnesses enabled (the agents
// chosen, written as tables) or, with none chosen, those the shared image
// it starts on has (its first build moves them); a custom image is not
// atl's to build. With
// the sandbox off sessions run the agent CLIs on PATH: there is no image
// to build nor token to store.
func nextSteps(s stepsFor) string {
	type step struct{ cmd, why string }
	var steps []step
	agents := s.agents
	if agents == nil {
		agents = s.inImage
	}
	if len(agents) == 0 {
		agents = []harness.Name{harness.Claude}
	}
	if s.hostOnly {
		steps = append(steps, step{"install " + strings.Join(binaries(agents), " and ") + " on PATH and log in",
			"the sandbox is off ($ATL_SANDBOX=off): sessions run here"})
	} else {
		switch {
		case s.custom:
			steps = append(steps, step{"custom image " + s.image + ": atl doesn't build it; it needs " + strings.Join(binaries(agents), " and "), ""})
		case s.shared():
			why := "its own task image " + workspace.NewImage(s.name) + ", with " + app.HarnessList(agents)
			if s.agents == nil && len(s.inImage) == 0 {
				why += " (atl harness add antigravity for Antigravity too)"
			}
			steps = append(steps, step{"atl -w " + s.name + " image build", why})
		default:
			steps = append(steps, step{"atl -w " + s.name + " image build --agents " + app.HarnessList(agents), "the task image ([sandbox] image): what task sessions run in"})
		}
		if slices.Contains(agents, harness.Claude) {
			steps = append(steps, step{"atl -w " + s.name + " harness login claude", "Claude Code's login for task sessions (once)"})
		}
		if slices.Contains(agents, harness.Antigravity) {
			steps = append(steps, step{"atl -w " + s.name + " harness login antigravity", "Antigravity's Google login for task sessions (once)"})
		}
	}
	steps = append(steps, step{"atl -w " + s.name, "the TUI; g shows what is left to set up"})
	w := 0
	for _, s := range steps {
		if s.why != "" {
			w = max(w, len(s.cmd))
		}
	}
	var b strings.Builder
	b.WriteString("\nNext steps:\n")
	for i, s := range steps {
		if s.why == "" {
			fmt.Fprintf(&b, "  %d. %s\n", i+1, s.cmd)
		} else {
			fmt.Fprintf(&b, "  %d. %-*s  # %s\n", i+1, w, s.cmd, s.why)
		}
	}
	return b.String()
}

// products are the product names of names: Claude Code, Antigravity.
func products(names []harness.Name) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = harness.Product(n)
	}
	return out
}

// binaries are the commands of names: claude, agy.
func binaries(names []harness.Name) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		if h, err := harness.Get(string(n)); err == nil {
			out = append(out, h.Binary())
		}
	}
	return out
}
