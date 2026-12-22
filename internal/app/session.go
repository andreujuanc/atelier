package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/tmux"
)

type attachKey struct{}

// attaching marks ctx as that of a launch the caller attaches a terminal
// to right after (Open, OpenNew, OpenSession): a sandboxed window then
// waits for that client before it starts docker exec (see
// sandbox.WindowArgv), so that the agent starts at the terminal's size.
func attaching(ctx context.Context) context.Context {
	return context.WithValue(ctx, attachKey{}, true)
}

func attachFollows(ctx context.Context) bool {
	v, _ := ctx.Value(attachKey{}).(bool)
	return v
}

// checkLaunchable refuses tasks that are not active or in review (a
// backlog task holds no container) and tasks whose dir is missing, and
// returns the task dir.
func (a *App) checkLaunchable(t *model.Task) (string, error) {
	if err := outsideSandbox("start sessions"); err != nil {
		return "", err
	}
	if !t.Status.Open() || t.Status == model.StatusBacklog {
		return "", fmt.Errorf("task %s is %s; cannot start sessions in it", t.Slug, t.Status)
	}
	dir := a.Paths.TaskDir(t.Slug)
	fi, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("task %s: task dir: %w", t.Slug, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("task %s: task dir %s is not a directory", t.Slug, dir)
	}
	return dir, nil
}

// lockLaunch takes the task's launch lock shared for a launch in t (see
// lockLaunches) and re-reads the task under it, returning it and its dir if
// it is still launchable (checkLaunchable). A task in backlog is moved to
// active first (leaveBacklog). Moving the task to backlog or closing it
// holds the lock exclusive, so no session is launched into a task being
// stopped: its window and container would outlive what it does. The
// caller keeps the lock until its launch is recorded. AddRepos, which
// holds it exclusive, launches without it.
func (a *App) lockLaunch(ctx context.Context, t *model.Task) (*model.Task, string, func(), error) {
	if t.Status == model.StatusBacklog {
		if err := a.leaveBacklog(ctx, t); err != nil {
			return nil, "", nil, err
		}
	}
	if _, err := a.checkLaunchable(t); err != nil {
		return nil, "", nil, err
	}
	unlock, err := a.launchLock(ctx, t.ID, syscall.LOCK_SH)
	if err != nil {
		return nil, "", nil, err
	}
	if t, err = a.Store.GetTask(ctx, t.ID); err != nil {
		unlock()
		return nil, "", nil, err
	}
	dir, err := a.checkLaunchable(t)
	if err != nil {
		unlock()
		return nil, "", nil, err
	}
	return t, dir, unlock, nil
}

// leaveBacklog moves backlog task t to active under its lock (activate);
// t gets the status the task has then.
func (a *App) leaveBacklog(ctx context.Context, t *model.Task) error {
	if err := a.refuseBacklogSession(t); err != nil {
		return err
	}
	unlock, err := a.lockTask(ctx, t.ID)
	if err != nil {
		return err
	}
	defer unlock()
	cur, err := a.Store.GetTask(ctx, t.ID)
	if err != nil {
		return err
	}
	t.Status = cur.Status
	return a.activate(ctx, t)
}

// activate moves task t, if in backlog, to active, as starting or
// resuming a session in it does, and says so. The caller holds the task's
// lock. The assistant's session is refused (refuseBacklogSession).
func (a *App) activate(ctx context.Context, t *model.Task) error {
	if t.Status != model.StatusBacklog {
		return nil
	}
	if err := a.refuseBacklogSession(t); err != nil {
		return err
	}
	if err := a.Store.SetTaskStatus(ctx, t.ID, model.StatusActive); err != nil {
		return err
	}
	t.Status = model.StatusActive
	fmt.Fprintf(a.out(ctx), "task %s moved from backlog to active\n", t.Slug)
	return nil
}

// refuseBacklogSession refuses the assistant a session in task t when it
// is in backlog: that moves the task to active (refuseAssistant).
func (a *App) refuseBacklogSession(t *model.Task) error {
	if t.Status != model.StatusBacklog {
		return nil
	}
	if err := a.refuseAssistant(t, model.StatusActive); err != nil {
		return fmt.Errorf("a session moves its task out of backlog: %w", err)
	}
	return nil
}

// launch refreshes the task dir and starts a window running s's harness
// (sessionHarness) for s in the task's tmux session, returning the window
// id. selected is the harness selectHarness picked for a new session (its
// container, if sandboxed, just ensured, and its harness found there), or
// nil for a resume (resumeID not ""), which, sandboxed, first ensures the
// container and checks that the session's harness is still in it (with the
// sandbox off the window runs it, or fails to, and is then stopped: atl's
// PATH need not be the window's).
func (a *App) launch(ctx context.Context, t *model.Task, s *model.Session, dir, resumeID string, selected *selection) (string, error) {
	h, err := sessionHarness(s)
	if err != nil {
		return "", err
	}
	if h.Name() != harness.Claude && strings.HasPrefix(resumeID, "-") {
		// The id comes from a hook, so from the task: as a separate
		// argument it would be an option (claude's is joined to --resume).
		return "", fmt.Errorf("conversation id %q looks like an option; not resuming it", resumeID)
	}
	tag, err := a.windowTag(ctx, s.ID)
	if err != nil {
		return "", err
	}
	// Its settings as atelier.toml has them now: an edit (atl harness
	// config) applies to the next launch, a resume included.
	settings, err := a.HarnessSettings(h.Name())
	if err != nil {
		return "", err
	}
	if a.Sandbox != nil && selected == nil {
		// A resume: without a Docker daemon, that is what to say first.
		if err := a.checkContainerNeeds(ctx); err != nil {
			return "", fmt.Errorf("sandbox: %w", err)
		}
	}
	var auth map[string]string
	if a.Sandbox != nil && h.Name() == harness.Claude {
		// Before the container starts: without a token nothing is started.
		if auth, err = a.sandboxAuth(ctx); err != nil {
			return "", fmt.Errorf("sandbox: %w", err)
		}
	}
	// The window runs a docker client attached to the agent in the task's
	// container. Should the window die first, what it started there is
	// ended when that is noticed (Recover, resumeClaimed).
	// It names the container by the ID ensureContainer checked to be atl's
	// own: the token goes there.
	var container, version string
	var img *launchImage
	switch {
	case selected != nil:
		container, img, version = selected.container, selected.image, selected.claudeVersion
	case a.Sandbox != nil:
		img = a.newLaunchImage(t)
		if container, err = a.ensureContainer(ctx, t, img); err != nil {
			return "", fmt.Errorf("sandbox: %w", err)
		}
		if version, err = a.checkHarnessAvailable(ctx, t, h, container, img); err != nil {
			return "", err
		}
	default:
		_, version, _ = a.availableHarnesses(ctx, t, "") // no error with the sandbox off
	}
	// After the container: the hooks depend on the Claude Code in it.
	if err := a.prepareTaskDir(ctx, t, h, version); err != nil {
		return "", fmt.Errorf("prepare task dir: %w", err)
	}
	env := a.launchEnv(ctx, t, s, settings.Env)
	ro := a.roPaths(t)
	if h.Name() == harness.Antigravity {
		// agy runs its commands in the first of its workspace dirs in
		// sorted order: the ro repos go by their links in the task dir
		// (syncROLinks), which sort after it.
		ro = a.agyROPaths(t)
	}
	argv := h.Argv(settings, ro, resumeID)
	if h.Name() == harness.Antigravity {
		// agy reports no end of its own: the window does once it exits 0.
		argv = agyEndArgv(a.hookBin(), argv)
	}
	if a.Sandbox != nil {
		if h.Name() == harness.Antigravity {
			if err := a.agyMountMissing(ctx, t, container, img); err != nil {
				return "", err
			}
			// Its config dir is mounted at ~/.gemini (sandboxSpecFor); its
			// credentials, if atl has any, go by name like Claude's token.
			auth = agyAuth()
		}
		// What the harness needs in a container (agy: its login in a
		// file, no self-update).
		for k, v := range h.ContainerEnv() {
			env[k] = v
		}
		// The window gets the token (from atl's own, current,
		// environment, or the stored one) in its own environment only
		// (tmux.WindowSpec.SecretEnv): never on a command line, nor in
		// the tmux server's or session's environment, which other
		// windows (a shell the user opens) inherit.
		// The window starts docker exec so that the agent has the window's
		// size from its first frame on (sandbox.WindowArgv).
		argv = sandbox.WindowArgv(attachFollows(ctx), a.sandboxArgv(container, dir, env, auth, argv))
		env = sandboxWindowEnv(env)
	}
	return a.Tmux.NewWindow(ctx, tmux.WindowSpec{
		Session:   tmux.SessionName(t.Slug),
		Name:      s.Name,
		Dir:       dir,
		Env:       a.windowEnv(env),
		Argv:      argv,
		Tag:       tag,
		SecretEnv: auth,
	})
}

// NewSession creates a session row (state idle) for the task, launches a
// window for it in the task's tmux session and records the window.
//
// The row exists (named after its window) before its window and has an
// empty tmux target until the launch is recorded; Recover leaves such a row
// alone while the task's launch lock is held, so a concurrent Recover cannot
// mark the session stopped mid-launch. The window is
// recorded with a targeted update (SetSessionLaunch) so that a conversation
// id or state written meanwhile by a hook is never clobbered.
//
// The session runs in the harness selectHarness picks, with harnessName
// ("" for none) as the explicit choice, before anything is created: when
// that needs the user's choice the error is a *harness.ChoiceError
// (errors.As), and the caller may call again with the answer.
func (a *App) NewSession(ctx context.Context, ref, harnessName string) (*model.Session, error) {
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return nil, err
	}
	t, dir, unlock, err := a.lockLaunch(ctx, t)
	if err != nil {
		return nil, err
	}
	defer unlock()
	sel, err := a.selectHarness(ctx, t, harnessName)
	if err != nil {
		return nil, err
	}
	now := a.now()
	s := &model.Session{TaskID: t.ID, State: model.StateIdle, CreatedAt: now, LastEventAt: now, Harness: string(sel.harness.Name())}
	if err := a.Store.CreateNamedSession(ctx, s, windowNamer(sel.harness)); err != nil {
		return nil, err
	}
	win, err := a.launch(ctx, t, s, dir, "", sel)
	if err != nil {
		if serr := a.Store.SetSessionState(context.WithoutCancel(ctx), s.ID, model.StateEnded, a.now()); serr != nil {
			err = errors.Join(err, serr)
		}
		if win != "" {
			// The window started (its tag could not be set): what it
			// started in the container goes with the session.
			a.killSessionProcs(ctx, t, s.ID)
		}
		return nil, fmt.Errorf("task %s: launch session %d: %w", t.Slug, s.ID, err)
	}
	// The window is running: record it even if ctx was cancelled meanwhile.
	if err := a.Store.SetSessionLaunch(context.WithoutCancel(ctx), s.ID, win, s.Name); err != nil {
		return nil, fmt.Errorf("task %s: record session %d (window %s): %w", t.Slug, s.ID, win, err)
	}
	return a.Store.GetSession(context.WithoutCancel(ctx), s.ID)
}

// Resume runs Recover, then relaunches every stopped session of the task
// that has a conversation id, in the harness it ran in (`claude --resume`,
// `agy --resume`). Stopped sessions without one cannot be resumed and are
// marked ended. It returns the number of sessions relaunched; failures for
// individual sessions are joined into the error and leave those sessions
// stopped.
//
// Each session is first claimed with Store.ClaimStopped (stopped → idle,
// target cleared); only the winner launches, so concurrent Resumes never
// start two windows for one session, and Recover leaves the claimed row
// alone until SetSessionLaunch records its window. If the launch fails the
// session is simply set back to stopped with a targeted state update
// (SetSessionState; claude id, name and target are untouched), so it stays
// resumable. No window was left running, so nothing else can own the row;
// should a briefly started claude have ended it meanwhile, stopped is still
// correct (the conversation can be resumed).
func (a *App) Resume(ctx context.Context, ref string) (int, error) {
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return 0, err
	}
	if _, err := a.Recover(ctx); err != nil {
		return 0, err
	}
	return a.resumeStopped(ctx, t)
}

// resumeStopped is Resume past its Recover, which the caller has run: it
// ends t's stopped sessions that have no conversation id and claims and
// relaunches the others, returning the number relaunched.
func (a *App) resumeStopped(ctx context.Context, t *model.Task) (int, error) {
	sessions, err := a.Store.ListSessions(ctx, t.ID)
	if err != nil {
		return 0, err
	}
	var stopped []model.Session
	for _, s := range sessions {
		if s.State != model.StateStopped {
			continue
		}
		if s.ClaudeSessionID == "" {
			if err := a.Store.SetSessionState(ctx, s.ID, model.StateEnded, a.now()); err != nil {
				return 0, err
			}
			// Its window is gone (it was stopped): nothing of it may run on.
			a.killSessionProcs(ctx, t, s.ID)
			continue
		}
		stopped = append(stopped, s)
	}
	if len(stopped) == 0 {
		return 0, nil
	}
	t, dir, unlock, err := a.lockLaunch(ctx, t)
	if err != nil {
		return 0, err
	}
	defer unlock()
	n := 0
	var errs []error
	for _, c := range stopped {
		claimed, err := a.Store.ClaimStopped(ctx, c.ID, a.now())
		if err != nil {
			errs = append(errs, fmt.Errorf("task %s: claim session %d: %w", t.Slug, c.ID, err))
			continue
		}
		if !claimed {
			continue // resumed (or ended) by someone else meanwhile
		}
		if _, err := a.resumeClaimed(ctx, t, c.ID, dir, model.StateStopped); err != nil {
			errs = append(errs, fmt.Errorf("task %s: resume session %d: %w", t.Slug, c.ID, err))
			continue
		}
		n++
	}
	return n, errors.Join(errs...)
}

// resumeClaimed resumes (`claude --resume`, `agy --resume`) a session this
// caller has claimed (from state restore: stopped or ended), then kills any
// other window still tagged with the session (e.g. a dead remain-on-exit
// window) and records the new window, returning its id; on a failed launch
// it puts the session back to restore (see Resume).
//
// It never resumes over a running agent: if the session still has a live
// tagged window (its row was ended or stopped while the agent kept running,
// e.g. during /clear), that window is recorded and returned instead, and
// nothing is launched or killed.
func (a *App) resumeClaimed(ctx context.Context, t *model.Task, id int64, dir string, restore model.SessionState) (win string, err error) {
	bg := context.WithoutCancel(ctx)
	s, err := a.Store.GetSession(bg, id)
	if err == nil && s.ClaudeSessionID == "" {
		err = errors.New("no conversation id")
	}
	if err == nil && s.Name == "" {
		s.Name = sessionName(*s)
	}
	var wins sessionWindows
	if err == nil {
		wins, err = a.sessionWindows(bg)
	}
	if live, ok := wins.window(id); ok && err == nil {
		if err := a.Store.AdoptLaunch(bg, id, live, s.Name); err != nil {
			return "", fmt.Errorf("record live window %s: %w", live, err)
		}
		return live, nil
	}
	if err == nil {
		// No live window: whatever of the session still runs in the task's
		// container (its docker exec client died with the window) goes
		// first, so that two agents never share the conversation.
		a.killSessionProcs(ctx, t, id)
		win, err = a.launch(ctx, t, s, dir, s.ClaudeSessionID, nil)
	}
	if err != nil {
		if serr := a.Store.SetSessionState(bg, id, restore, a.now()); serr != nil {
			err = errors.Join(err, serr)
		}
		if win != "" {
			// The window started (its tag could not be set): what it
			// started in the container goes, as in NewSession.
			a.killSessionProcs(ctx, t, id)
		}
		return "", err
	}
	// A crashed claude under remain-on-exit leaves a dead window carrying the
	// session's tag; drop it (and anything else still tagged with this
	// session, which this caller now owns), sparing the new window. This runs
	// after the launch so that, when the dead window was the tmux session's
	// only one, the tmux session survives.
	if kerr := a.killSessionWindows(bg, id, win); kerr != nil {
		a.warnf(ctx, "session %d: kill old windows: %v", id, kerr)
	}
	if err := a.Store.SetSessionLaunch(bg, id, win, s.Name); err != nil {
		return "", fmt.Errorf("record window %s: %w", win, err)
	}
	return win, nil
}

// Open makes sure the task has a live session window — resuming stopped
// sessions, else starting a new session — and returns the command that
// attaches the terminal to the task's tmux session.
//
// It runs Recover first and attaches straight away only if one of the task's
// sessions has a live tagged window: a tmux session holding nothing but dead
// (remain-on-exit) windows does not count, so a crashed agent is relaunched
// rather than attached to. Stopped sessions are resumed as by Resume, without
// a second Recover. A new session gets harnessName as NewSession's
// explicit choice (a *harness.ChoiceError when one is needed); when no new
// session starts, a harnessName given is ignored, with a warning.
func (a *App) Open(ctx context.Context, ref, harnessName string) (*exec.Cmd, error) {
	ctx = attaching(ctx)
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return nil, err
	}
	name := tmux.SessionName(t.Slug)
	if _, err := a.Recover(ctx); err != nil {
		return nil, err
	}
	ignored := func(why string) {
		if harnessName != "" {
			a.warnf(ctx, "--harness ignored: task %s %s (--new starts a new session)", t.Slug, why)
		}
	}
	live, err := a.hasLiveWindow(ctx, t, name)
	if err != nil {
		return nil, err
	}
	if live {
		ignored("has a live session")
		return a.Tmux.AttachCmd(name), nil
	}
	sessions, err := a.Store.ListSessions(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	for _, s := range sessions {
		if s.State == model.StateStopped && s.ClaudeSessionID != "" {
			if _, err := a.resumeStopped(ctx, t); err != nil {
				fmt.Fprintf(a.out(ctx), "warning: %v\n", err)
			}
			break
		}
	}
	if live, err = a.hasLiveWindow(ctx, t, name); err != nil {
		return nil, err
	}
	if live {
		ignored("had stopped sessions, resumed in the harness each ran in")
	} else if _, err := a.NewSession(ctx, t.Slug, harnessName); err != nil {
		return nil, err
	}
	return a.Tmux.AttachCmd(name), nil
}

// hasLiveWindow reports whether the task's tmux session exists and tmux has a
// live (not dead) window tagged with one of the task's sessions.
func (a *App) hasLiveWindow(ctx context.Context, t *model.Task, name string) (bool, error) {
	if !a.Tmux.HasSession(ctx, name) {
		return false, nil
	}
	wins, err := a.sessionWindows(ctx)
	if err != nil {
		return false, err
	}
	if wins.empty() {
		return false, nil
	}
	sessions, err := a.Store.ListSessions(ctx, t.ID)
	if err != nil {
		return false, err
	}
	for _, s := range sessions {
		if _, ok := wins.window(s.ID); ok {
			return true, nil
		}
	}
	return false, nil
}
