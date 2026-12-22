package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/tmux"
)

// errRestartNeeded is addRepoLocked's refusal while the task has sessions
// that would not see the change (see addNeedsRestart). Its caller,
// AddRepos, restarts those sessions first (restartTask), so it only keeps
// a repo from changing under them should that ever fail to hold.
var errRestartNeeded = errors.New("they must be restarted first")

// BusyError is a task restart's refusal (restartTask: RestartTask,
// AddRepos, RemoveRepos) while things run in the task (see taskActivity).
// Nothing was changed.
type BusyError struct {
	Slug    string
	Running []string // one line each: what runs
	// Verb is what was refused: "add" ("" too) or "remove" a repo, or
	// "restart" the task itself.
	Verb string
}

func (e *BusyError) Error() string {
	running := strings.Join(e.Running, "; ")
	verb := e.Verb
	switch verb {
	case "restart":
		return fmt.Sprintf("cannot restart task %s now: things are running in it: %s", e.Slug, running)
	case "":
		verb = "add"
	}
	return fmt.Sprintf("cannot restart task %s's sessions to %s the repo: things are running in it: %s", e.Slug, verb, running)
}

// ErrNoContainers is RestartTask's and StaleTasks' refusal with the
// sandbox off.
var ErrNoContainers = errors.New("the sandbox is off ($ATL_SANDBOX=off): sessions run without a task container, so there is none to restart")

// RestartResult is what RestartTask did.
type RestartResult struct {
	// Removed: the task had a container, which was removed (its next
	// launch, or the first resume, makes a new one).
	Removed bool
	Resumed int // sessions resumed in the new container
}

// RestartTask restarts the open task ref onto a new container, made from
// the image its image name has now and its current spec: what `atl
// restart` and the TUI's S do for a container that predates a rebuilt
// image (sandbox.AgentContainer.OnOldImage) or another change, which
// otherwise waits until nothing runs in the task. Under the task's locks,
// as AddRepos: the Docker daemon is checked first (one that does not
// answer is its error, not something running); then, unless force, a
// task where things run is refused with a *BusyError, changing nothing
// (it never waits: the TUI checks again with RestartCheck); then
// restartTask closes its live sessions, removes the container and resumes
// the same conversations, each in its own harness, in a new one. A task
// with no live session only loses its container: its next session makes
// the new one. A container that is current is replaced all the same; a
// task with neither container nor live session is left as it is. With
// the sandbox off there is no container: refused.
func (a *App) RestartTask(ctx context.Context, ref string, force bool) (RestartResult, error) {
	var res RestartResult
	if err := outsideSandbox("restart a task"); err != nil {
		return res, err
	}
	if a.Sandbox == nil {
		return res, ErrNoContainers
	}
	if _, err := a.checkDocker(ctx); err != nil {
		return res, err
	}
	// A launch under way would use the container being removed: it ends
	// first, and none starts until the restart is done (see lockLaunches).
	t, unlock, err := a.lockOpenTask(ctx, ref, "only open tasks have a container to restart")
	if err != nil {
		return res, err
	}
	defer unlock()
	c, err := a.agentContainer(ctx, t)
	if err != nil {
		return res, fmt.Errorf("task %s: %w", t.Slug, err)
	}
	n, ran, err := a.restartTask(ctx, t, force, "restart", nil)
	res.Removed, res.Resumed = ran && c != nil, n
	if res.Removed {
		a.CleanImages(ctx) // the old container may have held the last use of an old image
	}
	if err == nil && n == 0 {
		if res.Removed {
			fmt.Fprintf(a.out(ctx), "removed the container of %s (no live session); its next session starts in a new one\n", t.Slug)
		} else {
			fmt.Fprintf(a.out(ctx), "%s has no container nor live session: nothing to restart\n", t.Slug)
		}
	}
	return res, err
}

// RestartCheck is what a RestartTask of ref without force would find
// running in the task (busyLines), changing nothing: empty when it would
// go on.
func (a *App) RestartCheck(ctx context.Context, ref string) ([]string, error) {
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return nil, err
	}
	return a.busyLines(ctx, t), nil
}

// StaleTasks returns the open tasks whose container was made from an
// older image than the one its image name (taskImage) has now
// (sandbox.AgentContainer.OlderThan): `atl restart --stale`. A task with
// no container, or one not atl's (sandbox.Agent), is not stale; nor is
// one whose container only predates another change of its spec (its
// repos, mounts, environment), which the next session start, or
// RestartTask by name, takes care of. The tasks' containers are asked
// for all at once (sandbox.Agents), each project's image, and each
// image's ID, once. What docker could not answer for a task (or an image)
// is in the error, joined, next to the tasks found stale; when it could
// not list or inspect the containers at all, that error alone. With the
// sandbox off: refused, as RestartTask.
func (a *App) StaleTasks(ctx context.Context) ([]model.Task, error) {
	if a.Sandbox == nil {
		return nil, ErrNoContainers
	}
	if _, err := a.checkDocker(ctx); err != nil {
		return nil, err
	}
	tasks, err := a.Store.ListTasks(ctx, model.StatusBacklog, model.StatusActive, model.StatusReview)
	if err != nil {
		return nil, err
	}
	sids := make([]string, len(tasks))
	for i := range tasks {
		sids[i] = a.sandboxID(&tasks[i])
	}
	found, bad, err := sandbox.Agents(ctx, a.docker(), sids)
	if err != nil {
		return nil, fmt.Errorf("task containers: %s", cleanLine(err.Error()))
	}
	images := map[string]string{} // project → its tasks' image
	ids := map[string]string{}    // image → its ID ("": not on the daemon, or docker failed)
	var stale []model.Task
	var errs []error
	for i, t := range tasks {
		c, ok := found[sids[i]]
		if !ok {
			if err := bad[sids[i]]; err != nil && !errors.Is(err, sandbox.ErrNotAgent) {
				errs = append(errs, fmt.Errorf("task %s: %s", t.Slug, cleanLine(err.Error())))
			}
			continue // none, or not atl's: nothing atl would restart
		}
		image, ok := images[t.Project]
		if !ok {
			var ierr error
			if image, _, ierr = a.taskImage(ctx, &t); ierr != nil { // warns once per project
				errs = append(errs, ierr)
			}
			images[t.Project] = image
		}
		id, ok := ids[image]
		if !ok {
			if id, err = sandbox.ImageID(ctx, a.docker(), image); err != nil {
				if !sandbox.IsNoSuch(err) {
					errs = append(errs, fmt.Errorf("image %s: %s", image, cleanLine(err.Error())))
				}
				id = ""
			}
			ids[image] = id
		}
		if c.OlderThan(id) {
			stale = append(stale, t)
		}
	}
	return stale, errors.Join(errs...)
}

// restartTask restarts the sessions of the open task t, under its task
// and launch locks, around change (nil: none), which runs with the
// sessions closed and the container gone: unless force, a task where
// things run (busyLines) is refused with a *BusyError (verb names what
// was refused) before anything changes, as is the assistant on a task in
// backlog (refuseBacklogSession); then stopSessions closes the live
// sessions and removes the container (which ends whatever runs in it),
// change runs, and resumeSessions resumes the same conversations, each in
// the harness it was started in, in a new container (made by the first
// resume, as any launch makes it). Once the sessions are closed the rest
// runs to its end even if ctx is cancelled (an interrupt must not leave
// them closed), and they are resumed whatever change did.
//
// It returns how many sessions it resumed and whether change ran: an
// error before that (the refusal, a failed stop) changed nothing, one
// after is the resume's.
func (a *App) restartTask(ctx context.Context, t *model.Task, force bool, verb string, change func(context.Context)) (int, bool, error) {
	if err := a.refuseBacklogSession(t); err != nil {
		return 0, false, err
	}
	if !force {
		if running := a.busyLines(ctx, t); len(running) > 0 {
			return 0, false, &BusyError{Slug: t.Slug, Running: running, Verb: verb}
		}
	}
	stopped, err := a.stopSessions(ctx, t)
	if err != nil {
		return 0, false, err
	}
	// The sessions are down: nothing may cut the rest short.
	ctx = context.WithoutCancel(ctx)
	if change != nil {
		change(ctx)
	}
	if len(stopped) == 0 {
		return 0, true, nil
	}
	n, err := a.resumeSessions(ctx, t, stopped)
	if err != nil {
		return n, true, fmt.Errorf("task %s: resume its sessions (r resumes them, or atl resume): %w", t.Slug, err)
	}
	fmt.Fprintf(a.out(ctx), "restarted %d session(s) of %s\n", n, t.Slug)
	return n, true, nil
}

// busyLines is taskActivity for a restart's refusal: not knowing what
// runs is a line too (only a forced restart goes on).
func (a *App) busyLines(ctx context.Context, t *model.Task) []string {
	return activityLines(a.busyActivity(ctx, t))
}

// busyActivity is busyLines, each line with its session.
func (a *App) busyActivity(ctx context.Context, t *model.Task) []activity {
	running, err := a.activity(ctx, t)
	if err != nil {
		return []activity{{line: "cannot tell what runs in it: " + cleanLine(err.Error())}}
	}
	return running
}

// AddOpts are the options of AddRepos.
type AddOpts struct {
	NoFetch bool // do not fetch origin before branching (rw)
	// Force restarts the task's sessions even while things run in it,
	// which ends them.
	Force bool
}

// AddResult is what AddRepos did.
type AddResult struct {
	Task   *model.Task // the task, re-read after the last add that worked
	Added  []RepoArg
	Failed []error // one per repo that was not added, naming it
	// Restarted is how many sessions were resumed in a new container.
	Restarted int
}

// AddRepos adds repos to the open task ref (see addRepoLocked), one after the
// other, under the task's lock. A repo never reaches a session that runs
// already when the session runs in the task's container (which cannot get
// a new mount) nor, for ro, at all (Claude gets it with --add-dir at
// launch): then the task's sessions are restarted around the adds
// (restartTask). Their windows are closed and the container removed
// (which ends whatever runs in it), the repos added, and the same
// conversations resumed, in a new container that has the repos.
//
// What can fail on its own comes first, while the sessions still run: for
// each repo, what an unfinished (killed) add of it left is removed
// (undoKilledAdd), then the repo is checked (checkAdd) and, for rw unless
// o.NoFetch, fetched; a repo that fails is in the result's Failed and is
// not added, and when none is left nothing is restarted. Then, unless
// o.Force, a task where things run (busyLines) is refused with a
// *BusyError, before the sessions or the task's repos change.
// Once the sessions are closed, the rest runs to its end even if ctx is
// cancelled (an interrupt must not leave them closed), and they are
// resumed even if every add failed.
//
// The error is for what keeps the whole call from running (or the resume
// failing); repos that could not be added are in the result's Failed.
func (a *App) AddRepos(ctx context.Context, ref string, repos []RepoArg, o AddOpts) (*AddResult, error) {
	if err := outsideSandbox("add a repo"); err != nil {
		return nil, err
	}
	if len(repos) == 0 {
		return nil, errors.New("no repo to add")
	}
	var wants []model.TaskRepo
	for _, r := range repos {
		name, mode, err := validRepoArg(r.Name, r.Mode)
		if err != nil {
			return nil, err
		}
		wants = append(wants, model.TaskRepo{Name: name, Mode: mode})
	}
	// A launch under way has read the task's repos: it ends first, and
	// none starts until the repo is in (see lockLaunches).
	t, unlock, err := a.lockOpenTask(ctx, ref, "repos can only be added to open tasks")
	if err != nil {
		return nil, err
	}
	defer unlock()

	// Check every repo before restarting anything. addRepoLocked checks
	// each again (cheap git calls, no fetch): the restart may take a while.
	res := &AddResult{Task: t}
	var ok []model.TaskRepo
	seen := map[string]bool{}
	for _, w := range wants {
		err := func() error {
			if seen[w.Name] {
				return errors.New("given twice")
			}
			seen[w.Name] = true
			if err := a.undoKilledAdd(ctx, t, w.Name, w.Mode); err != nil {
				return err
			}
			if _, err := a.checkAdd(ctx, t, w.Name, w.Mode); err != nil {
				return err
			}
			if w.Mode == model.ModeRW {
				// The add (addRepoLocked) starts from this base, and
				// warns of a local one.
				if err := a.taskBase(ctx, &w, t.Base, !o.NoFetch, false); err != nil {
					return err
				}
				if err := checkBranchFree(ctx, w.Name, a.Paths.RepoPath(w.Name), t.Branch); err != nil {
					return err
				}
			}
			return nil
		}()
		if err != nil {
			res.Failed = append(res.Failed, fmt.Errorf("%s: %w", w.Name, err))
			continue
		}
		ok = append(ok, w)
	}
	if len(ok) == 0 {
		return res, nil
	}
	var args []RepoArg
	for _, w := range ok {
		args = append(args, RepoArg{Name: w.Name, Mode: w.Mode})
	}
	need, err := a.addNeedsRestart(ctx, t, args)
	if err != nil {
		return nil, err
	}
	add := func(ctx context.Context) {
		for _, w := range ok {
			nt, err := a.addRepoLocked(ctx, t.ID, w)
			if err != nil {
				res.Failed = append(res.Failed, fmt.Errorf("%s: %w", w.Name, err))
				continue
			}
			res.Task = nt
			res.Added = append(res.Added, RepoArg{Name: w.Name, Mode: w.Mode})
		}
	}
	if !need {
		add(ctx)
		return res, nil
	}
	n, added, err := a.restartTask(ctx, t, o.Force, "add", add)
	if err != nil && !added {
		return nil, err
	}
	res.Restarted = n
	return res, err
}

// AddCheck is what an AddRepos of repos on task ref without force would
// find running in the task (see taskActivity), changing nothing: empty
// when it would go on (nothing runs, or no restart is needed). Not knowing
// what runs is a line too.
func (a *App) AddCheck(ctx context.Context, ref string, repos []RepoArg) ([]string, error) {
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return nil, err
	}
	need, err := a.addNeedsRestart(ctx, t, repos)
	if err != nil || !need {
		return nil, err
	}
	return a.busyLines(ctx, t), nil
}

// addNeedsRestart reports whether adding repos to t needs its sessions
// restarted: it has live sessions (a live window) and they run in the
// task's container (the sandbox is on, or such a container exists: the
// sandbox was switched off meanwhile), or one of the repos is ro.
func (a *App) addNeedsRestart(ctx context.Context, t *model.Task, repos []RepoArg) (bool, error) {
	live, err := a.hasLiveWindow(ctx, t, tmux.SessionName(t.Slug))
	if err != nil {
		return false, fmt.Errorf("task %s: find its running sessions: %w", t.Slug, err)
	}
	if !live {
		return false, nil
	}
	for _, r := range repos {
		if r.Mode == model.ModeRO {
			return true, nil
		}
	}
	if a.Sandbox != nil {
		return true, nil
	}
	c, err := a.agentContainer(ctx, t)
	return err == nil && c != nil, nil
}

// agentContainer returns the task's container, nil if there is none. With
// the sandbox off a daemon that cannot be reached means none.
func (a *App) agentContainer(ctx context.Context, t *model.Task) (*sandbox.AgentContainer, error) {
	c, err := sandbox.Agent(ctx, a.docker(), a.sandboxID(t))
	switch {
	case err == nil:
		return &c, nil
	case sandbox.IsNoSuch(err):
		return nil, nil
	case a.Sandbox == nil && !errors.Is(err, sandbox.ErrNotAgent):
		return nil, nil
	}
	return nil, err
}

// liveSessions returns the sessions of t that have a live tagged window.
func (a *App) liveSessions(ctx context.Context, t *model.Task) ([]model.Session, error) {
	wins, err := a.sessionWindows(ctx)
	if err != nil {
		return nil, err
	}
	sessions, err := a.Store.ListSessions(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	var live []model.Session
	for _, s := range sessions {
		if _, ok := wins.window(s.ID); ok {
			live = append(live, s)
		}
	}
	return live, nil
}

// taskActivity says, one line each, what runs in t that a restart of its
// sessions would end or lose: a live session in the middle of a turn
// (Claude works or waits for a permission answer), an idle one whose
// Claude still has background work in flight (a background subagent,
// shell, monitor, ...: as its last Stop hook reported it), one that has not
// reported its conversation id yet (it could not be resumed), and what runs in
// the task's container besides idle sessions (sandbox.ParseActivity:
// commands of Claude's Bash tool, in the foreground or the background,
// processes they left running, shells of a docker exec). A live session
// whose Claude is not found in the container is a line too: then what it
// runs cannot be told. Empty: nothing.
//
// Not seen: with the sandbox off, what an idle session left running on
// this machine (its background shells are, from its Stop hook); and the
// background work of a Claude Code too old to report it.
func (a *App) taskActivity(ctx context.Context, t *model.Task) ([]string, error) {
	acts, err := a.activity(ctx, t)
	if err != nil {
		return nil, err
	}
	return activityLines(acts), nil
}

// activity is a line of taskActivity, with the id of the session it is
// about (0: none). turn: the line says that session is in the middle of a
// turn.
type activity struct {
	session int64
	turn    bool
	line    string
}

// activityLines is the lines of acts.
func activityLines(acts []activity) []string {
	var out []string
	for _, x := range acts {
		out = append(out, x.line)
	}
	return out
}

// activity is taskActivity, each line with its session.
func (a *App) activity(ctx context.Context, t *model.Task) ([]activity, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	live, err := a.liveSessions(ctx, t)
	if err != nil {
		return nil, err
	}
	var out []activity
	names := map[int64]string{}
	for _, s := range live {
		name := sessionName(s)
		names[s.ID] = name
		switch {
		case s.State == model.StateRunning:
			out = append(out, activity{s.ID, true, "session " + name + ": the agent is working"})
		case s.State == model.StateWaiting:
			out = append(out, activity{s.ID, true, "session " + name + ": the agent waits for a permission answer"})
		case s.ClaudeSessionID == "":
			out = append(out, activity{s.ID, false, "session " + name + ": has not reported its conversation yet, so it could not be resumed"})
		}
		if s.State == model.StateIdle {
			for _, b := range strings.Split(s.Background, "\n") {
				if b == "" {
					continue
				}
				out = append(out, activity{s.ID, false, "session " + name + " works in the background: " + firstChars(cleanLine(b), 80)})
			}
		}
	}
	c, err := a.agentContainer(ctx, t)
	if err != nil {
		return nil, err
	}
	if c == nil || !c.Running {
		return out, nil
	}
	ps, err := a.docker()(ctx, sandbox.ActivityArgs(c.ID)...)
	if err != nil {
		if noContainer(err) {
			return out, nil
		}
		return nil, fmt.Errorf("list the processes of its container: %w", err)
	}
	procs, roots := sandbox.ParseActivity(ps)
	if a.Sandbox != nil {
		for _, s := range live {
			if !roots[s.ID] {
				out = append(out, activity{s.ID, false, "session " + names[s.ID] + ": its agent is not found in the container, so what it runs cannot be told"})
			}
		}
	}
	for _, p := range procs {
		cmd := firstChars(cleanLine(p.Command), 80)
		switch name, ok := names[p.Session]; {
		case ok:
			out = append(out, activity{p.Session, false, "session " + name + " runs " + cmd})
		case p.Session != 0:
			out = append(out, activity{p.Session, false, fmt.Sprintf("session %d (closed) left %s", p.Session, cmd)})
		default:
			out = append(out, activity{0, false, fmt.Sprintf("process %d: %s", p.PID, cmd)})
		}
	}
	return out, nil
}

// containerClose is how closeSessions closes the task's container.
type containerClose int

const (
	// removeContainer: docker rm -f, as a restart and a release at
	// ReleaseDocker do (stopSessions).
	removeContainer containerClose = iota
	// stopContainer: docker stop of a running container, which is kept,
	// as a release at ReleaseRuntime or ReleaseContainers does.
	stopContainer
)

// stopSessions closes the live sessions of t for a restart, a move to
// backlog or a close, and returns their ids: closeSessions, the task's
// container removed (docker rm -f).
func (a *App) stopSessions(ctx context.Context, t *model.Task) ([]int64, error) {
	return a.closeSessions(ctx, t, removeContainer)
}

// closeSessions closes the live sessions of t for a restart or a release,
// and returns their ids: the task's container is closed first, as how
// says, if the task may have one (onDocker) and has it. Either way what
// runs in it ends: docker rm -f ends it at once, and docker stop ends the
// container's init and with it every process in it, each docker exec'd
// agent included. No Claude in there gets to report its end, which would
// make the session ended rather than stopped. Then the sessions' windows
// are killed and the sessions marked stopped. A container that has the
// task container's name but is not atl's own (sandbox.Agent) stops it
// all, before anything is closed. On a failure what was closed is resumed
// and the error says so.
func (a *App) closeSessions(ctx context.Context, t *model.Task, how containerClose) ([]int64, error) {
	live, err := a.liveSessions(ctx, t)
	if err != nil {
		return nil, fmt.Errorf("task %s: find its running sessions: %w", t.Slug, err)
	}
	var c *sandbox.AgentContainer
	if a.onDocker(t) {
		c, err = a.agentContainer(ctx, t)
	}
	verb := "remove"
	if how == stopContainer {
		verb = "stop"
	}
	if err == nil && c != nil {
		switch {
		case how == removeContainer:
			_, err = a.docker()(ctx, "rm", "-f", c.ID)
		case c.Running:
			_, err = a.docker()(ctx, "stop", c.ID)
		}
		if sandbox.IsNoSuch(err) {
			err = nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("task %s: %s its container: %w", t.Slug, verb, err)
	}
	bg := context.WithoutCancel(ctx)
	var ids []int64
	var errs []error
	for _, s := range live {
		ids = append(ids, s.ID)
		if err := a.killSessionWindows(bg, s.ID, ""); err != nil {
			errs = append(errs, fmt.Errorf("close the window of session %d: %w", s.ID, err))
		}
		if err := a.Store.SetSessionState(bg, s.ID, model.StateStopped, a.now()); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		// Whatever was closed comes back: the caller adds nothing.
		if _, rerr := a.resumeSessions(bg, t, ids); rerr != nil {
			errs = append(errs, rerr)
		}
		return nil, fmt.Errorf("task %s: close its sessions: %w", t.Slug, errors.Join(errs...))
	}
	return ids, nil
}

// resumeSessions resumes (claude --resume) the sessions ids of t that
// stopSessions closed, as Resume does, its caller holding the task's lock;
// a task in backlog moves to active (activate). Each is claimed first
// (claimForResume), so nothing else resumes it too, from the state it has
// now: stopped; ended, if its Claude reported its end meanwhile; or a live
// state a hook wrote after stopSessions' stopped (it is set back to
// stopped first). A session that has a live window again is left alone
// (resumeClaimed never resumes over one). Sessions without a Claude id
// cannot be resumed: they are marked ended, with a warning. It returns how
// many it resumed.
func (a *App) resumeSessions(ctx context.Context, t *model.Task, ids []int64) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	nt, err := a.Store.GetTask(ctx, t.ID)
	if err != nil {
		return 0, err
	}
	t = nt
	if err := a.activate(ctx, t); err != nil {
		return 0, err
	}
	dir, err := a.checkLaunchable(t)
	if err != nil {
		return 0, err
	}
	wins, err := a.sessionWindows(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, id := range ids {
		if _, ok := wins.window(id); ok {
			continue // running again: someone resumed it
		}
		from, claimed, err := a.claimForResume(ctx, t, id)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !claimed {
			continue
		}
		if _, err := a.resumeClaimed(ctx, t, id, dir, from); err != nil {
			errs = append(errs, fmt.Errorf("resume session %d: %w", id, err))
			continue
		}
		n++
	}
	return n, errors.Join(errs...)
}

// resumeClaimTries is how many times claimForResume tries to claim a
// session whose row keeps moving under it.
const resumeClaimTries = 3

// claimForResume claims session id of t for resumeSessions (see there),
// returning the state it claimed it from. A session without a Claude id is
// ended instead, with a warning, and not claimed. A hook of the session's
// Claude may move its row between the read and the claim (a SessionEnd
// ending it, a prompt setting it running): the claim is then tried again
// from the state the row has now, and a row that keeps moving is an
// error, never a session silently left closed.
func (a *App) claimForResume(ctx context.Context, t *model.Task, id int64) (model.SessionState, bool, error) {
	for range resumeClaimTries {
		s, err := a.Store.GetSession(ctx, id)
		if err != nil {
			return "", false, fmt.Errorf("session %d: %w", id, err)
		}
		from := s.State
		if from.Live() {
			changed, err := a.Store.SetStateIf(ctx, id, from, model.StateStopped, a.now())
			if err != nil {
				return "", false, fmt.Errorf("session %d: %w", id, err)
			}
			if !changed {
				continue // moved since the read
			}
			from = model.StateStopped
		}
		if s.ClaudeSessionID == "" {
			err := a.Store.SetSessionState(ctx, id, model.StateEnded, a.now())
			a.warnf(ctx, "session %s of %s had not reported its conversation: ended, not resumed", sessionName(*s), t.Slug)
			return "", false, err
		}
		claimed, err := a.Store.ClaimFrom(ctx, id, from, a.now())
		if err != nil {
			return "", false, fmt.Errorf("claim session %d: %w", id, err)
		}
		if claimed {
			return from, true, nil
		}
		// Moved since the read, or since it was set back to stopped.
	}
	return "", false, fmt.Errorf("session %d: its state kept changing; not resumed", id)
}
