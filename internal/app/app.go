// Package app is atelier's service layer. The CLI and the TUI call only this
// package; it ties together the store, git, tmux and file generation.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/gen"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/hook"
	"github.com/andreujuanc/atelier/internal/image"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/nofollow"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/store"
	"github.com/andreujuanc/atelier/internal/tmux"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// App holds everything a command needs.
type App struct {
	Paths  config.Paths
	Store  *store.Store
	Tmux   *tmux.Client
	Out    io.Writer        // progress/warnings (but a call's WithOut)
	Now    func() time.Time // nil → time.Now
	AtlBin string           // the host's atl: hook commands next to atl, gates
	// ContainerBin is the atl binary task and assistant containers get
	// (sandbox.InstallBin): AtlBin on a Linux host, its Linux companion on
	// another (sandbox.ContainerBin); "" → AtlBin.
	ContainerBin string

	// Sandbox, if not nil, runs every task's Claude sessions in the task's
	// own Docker container (the default; nil with $ATL_SANDBOX=off, and in a
	// task container; see package sandbox).
	Sandbox *sandbox.Config
	Docker  sandbox.Runner // nil → the docker CLI
	// DockerStream runs docker with its output streamed to out (atl image
	// build); nil → image.StreamDocker.
	DockerStream func(ctx context.Context, stdin io.Reader, out io.Writer, args ...string) error
	// ImageUser is who BuildImage builds the task image for; nil →
	// image.CurrentUser.
	ImageUser func() (image.User, error)
	// StartGate starts a task's gate if none runs; nil → sandbox.Start.
	StartGate func(atlBin, slug string, taskID int64, runDir, logPath string, roMounts []string) error
	// StartAssistantGate starts the assistant's gate if none runs; nil →
	// sandbox.StartAssistant.
	StartAssistantGate func(atlBin, workspace, runDir, logPath string) error
	// CheckBin checks that ContainerBin can run in a task container; nil →
	// sandbox.CheckStaticBin on a Linux host, else sandbox.CheckCompanion
	// against AtlBin.
	CheckBin func(path string) error
	// LookPath finds a harness binary on PATH with the sandbox off (which
	// harnesses are available); nil → exec.LookPath.
	LookPath func(file string) (string, error)
	// AskHarness: the caller asks the user which harness a new session
	// runs (the TUI's picker, the CLI on a terminal), so several ready
	// harnesses are a *harness.ChoiceError even with a default set, which
	// the caller preselects (harness.Options.Ask). Off, the default is
	// used: there is nobody to ask.
	AskHarness bool
	// ForAssistant: the assistant runs this command (its gate passes atl
	// --for-assistant; with the sandbox off it runs atl itself), and the
	// assistant changes no task's status: `atl status` is refused, a session
	// in a backlog task is refused rather than moving it to active, and atl
	// pr leaves the status as it is.
	ForAssistant bool

	// Workspace is the workspace the CLI applied (nil when none was, as
	// in a task container); WorkspaceErr why none could be (doctor reports
	// it and checks only the tools).
	Workspace    *workspace.Applied
	WorkspaceErr error

	// composeWarned holds the projects whose COMPOSE_PROJECT_NAME a
	// sandboxed launch overrode, and said so (see composeEnv).
	composeWarned sync.Map
	// agyImages holds, by image ID, whether a task image has agy (see
	// imageHasAgy).
	agyImages sync.Map
	// tagToken caches the store's instance token, which tags the tmux
	// windows of this workspace's sessions (see windowTag); tagMu guards it.
	tagMu    sync.Mutex
	tagToken string
	// res is the TUI's inventory of the tasks' resources and the ledger
	// seeding's state (see Resources).
	res resourceState
}

// New resolves paths from the environment, opens the store and returns an
// App writing progress to out (io.Discard if nil).
func New(out io.Writer) (*App, error) {
	if out == nil {
		out = io.Discard
	}
	paths, err := config.Resolve()
	if err != nil {
		return nil, err
	}
	if err := hook.CheckEnvContext(); err != nil {
		return nil, err
	}
	bin, err := atlBinary()
	if err != nil {
		return nil, err
	}
	sb, err := sandbox.FromEnv()
	if err != nil {
		return nil, err
	}
	if sb != nil {
		if sb.Mounts, err = sandbox.ROMounts(paths); err != nil {
			return nil, err
		}
	}
	st, err := store.Open(paths.DB)
	if err != nil {
		return nil, err
	}
	return &App{Paths: paths, Store: st, Tmux: NewTmux(paths, out), Out: out, Now: time.Now,
		AtlBin: bin, ContainerBin: sandbox.ContainerBin(bin), Sandbox: sb}, nil
}

// atlBinary is the host's atl, which hooks next to atl and gates run (and,
// on a Linux host, task containers get): $ATL_BIN, else the running one.
func atlBinary() (string, error) {
	if bin := os.Getenv("ATL_BIN"); bin != "" {
		return bin, nil
	}
	bin, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate atl binary (set $ATL_BIN): %w", err)
	}
	return bin, nil
}

// NewTmux returns the client for atl's tmux server ($ATL_TMUX_SOCKET), which
// starts it with the config atl generates (Paths.TmuxConf, see
// tmux.Client.UseConfig). When that file cannot be written a warning goes
// to out and the server starts with tmux's own config.
func NewTmux(paths config.Paths, out io.Writer) *tmux.Client {
	c := tmux.New()
	if err := c.UseConfig(paths.TmuxConf(), paths.UserTmuxConf()); err != nil && out != nil {
		fmt.Fprintf(out, "warning: %v\n", err)
	}
	return c
}

// Close closes the store, once a background seeding of the ledgers is
// cancelled and has ended (stopSeeding).
func (a *App) Close() error {
	a.stopSeeding()
	if a.Store == nil {
		return nil
	}
	return a.Store.Close()
}

type outKey struct{}

// WithOut returns ctx with w taking, in place of App.Out, the progress and
// warnings of the calls made with it (out): the TUI gives a status change
// (ChangeStatus) its own, to show them with the task.
func WithOut(ctx context.Context, w io.Writer) context.Context {
	return context.WithValue(ctx, outKey{}, w)
}

// out is where a call made with ctx tells its progress and warnings: the
// writer WithOut put in ctx, else App.Out (io.Discard if nil).
func (a *App) out(ctx context.Context) io.Writer {
	if w, ok := ctx.Value(outKey{}).(io.Writer); ok {
		return w
	}
	if a.Out == nil {
		return io.Discard
	}
	return a.Out
}

func (a *App) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// prepareTaskDir refreshes generated files in the task dir before a window
// of harness h is launched. For Claude: .claude/settings.json is always
// rewritten (keeping the atl path current, with the hooks claudeVersion
// has: gen.WriteSettings) and CLAUDE.md is written only if missing. For
// Antigravity: .agents/hooks.json likewise (gen.WriteAgyHooks), its config
// dir seeded (seedAgyDir), and AGENTS.md, with CLAUDE.md's contents, only
// if missing.
func (a *App) prepareTaskDir(ctx context.Context, t *model.Task, h harness.Harness, claudeVersion string) error {
	dir := a.Paths.TaskDir(t.Slug)
	switch h.Name() {
	case harness.Claude:
		if err := gen.WriteSettings(dir, a.hookBin(), claudeVersion); err != nil {
			return err
		}
	case harness.Antigravity:
		if err := a.prepareAgy(ctx, t); err != nil {
			return err
		}
		if err := a.syncROLinks(t); err != nil {
			return fmt.Errorf("links to the ro repos: %w", err)
		}
	}
	d, err := nofollow.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	name := h.InstructionsFile()
	if _, err := d.Lstat(name); errors.Is(err, os.ErrNotExist) {
		return gen.WriteInstructions(dir, name, *t, a.repoInfos(t))
	} else if err != nil {
		return err
	}
	return nil
}

// launchEnv is the environment passed to a session's window: the project's
// env (if the task has a project that still loads; otherwise a warning goes
// to a.Out), then harnessEnv over it (env in the [harnesses.<name>] table
// of the session's harness, which may set none of atl's own variables:
// harness.CheckSettings), overridden by ATL_TASK, ATL_SESSION, ATL_LAUNCH (s.LaunchSeq),
// ATL_PORT_OFFSET and
// ATL_TASK_DIR; with the sandbox on, also by COMPOSE_PROJECT_NAME (see
// composeEnv).
func (a *App) launchEnv(ctx context.Context, t *model.Task, s *model.Session, harnessEnv map[string]string) map[string]string {
	env := map[string]string{}
	pr, err := a.taskProject(t)
	if err != nil {
		// err already names the project: `project "x": ...`.
		a.warnf(ctx, "%v; launching without project env", err)
	}
	if pr != nil {
		for k, v := range pr.Env {
			env[k] = v
		}
	}
	maps.Copy(env, harnessEnv)
	if a.Sandbox != nil {
		a.composeEnv(ctx, t, env)
	}
	env["ATL_TASK"] = t.Slug
	env["ATL_SESSION"] = strconv.FormatInt(s.ID, 10)
	env["ATL_LAUNCH"] = strconv.FormatInt(s.LaunchSeq, 10)
	env["ATL_PORT_OFFSET"] = strconv.Itoa(t.PortOffset)
	env["ATL_TASK_DIR"] = a.Paths.TaskDir(t.Slug)
	return env
}

// roPaths returns the canonical paths of the task's ro repos, in repo order.
func (a *App) roPaths(t *model.Task) []string {
	var out []string
	for _, r := range t.Repos {
		if r.Mode == model.ModeRO {
			out = append(out, a.Paths.RepoPath(r.Name))
		}
	}
	return out
}

// windowEnv is env, the -e of a tmux window atl creates, with the
// workspace's variables (workspace.WindowEnv) when atl runs in one: a
// window inherits the tmux server's environment from when the server
// started, which need not be this workspace's or current. env wins.
func (a *App) windowEnv(env map[string]string) map[string]string {
	if a.Workspace == nil {
		return env
	}
	out := workspace.WindowEnv()
	for k, v := range env {
		out[k] = v
	}
	return out
}
