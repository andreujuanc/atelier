package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/resource"
	"github.com/andreujuanc/atelier/internal/store"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// forceGrace is how long a forced quit waits for cancelled operations.
const forceGrace = 5 * time.Second

// ErrSwitchWorkspace is returned by RunContext when the user left the TUI
// for the workspace selector (w), every operation having ended.
var ErrSwitchWorkspace = errors.New("switch workspace")

// Run starts the TUI on the terminal with the alternate screen.
func Run(a *app.App) error { return RunContext(context.Background(), a) }

// RunContext is Run with a context that stops the TUI when cancelled.
//
// Operations run with their own context, derived from ctx, which is only
// cancelled once they have returned — or on a forced quit (second ctrl+c),
// after which they get forceGrace to wind down. App.Out is restored only
// when no operation can still write to it.
func RunContext(parent context.Context, a *app.App) error {
	// A child on the terminal (D, l, attach) gets the SIGINT of its ctrl+c,
	// and so does atl: the TUI must not stop then (signalGuard).
	// SIGHUP is its terminal closing, which a restart does to the TUI run in a
	// pane of the task's own tmux session: it stops the TUI like SIGTERM, but
	// the operations get forceGrace to end before they are cancelled.
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	ctx, cancelRun, execing := signalGuard(parent, sigs)
	defer cancelRun()
	opsCtx, cancelOps := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelOps()
	context.AfterFunc(ctx, func() {
		if execing.hup.Err() == nil {
			cancelOps()
		}
	})
	tr := &tracker{}
	// The picker asks for the harness of every new session when several
	// are ready, the default preselected (App.AskHarness).
	a.AskHarness = true
	m := New(opsCtx, &trackedBackend{Backend: NewBackend(a), tr: tr})
	m.execing = execing
	if a.Workspace != nil && a.Workspace.Workspace != nil {
		m.workspace = a.Workspace.Name
		ws := a.Workspace
		// The Harnesses screen's d (App.SetDefaultHarness, as atl harness
		// default); name "" removes the setting (no default). Then the
		// preference as the workspace's settings give it: this atl's next
		// new sessions use it too, and so do the atl commands run in the
		// windows it creates; but the user's $ATL_HARNESS stays, and wins.
		// SetSetting may run in this tea.Cmd's goroutine: it is safe for
		// concurrent use, and leaves ws.Settings, which others read, as it
		// is.
		m.saveHarness = func(name string) error {
			env, err := a.SetDefaultHarness(name)
			if err != nil || env {
				return err
			}
			return ws.SetSetting(harness.EnvVar, name)
		}
		// What atelier.toml says after the screen ran atl harness add or
		// default in a child atl (which may set the default), unless the
		// user's $ATL_HARNESS wins.
		m.syncDefault = func() error {
			if _, env := a.HarnessEnvOverride(); env {
				return nil
			}
			c, err := workspace.ReadConfig(ws.Dir)
			if err != nil || c.Harness == os.Getenv(harness.EnvVar) {
				return err
			}
			return ws.SetSetting(harness.EnvVar, c.Harness)
		}
		// R: the repos dir, saved in atelier.toml; atl restarts on it.
		m.validateRepos = func(path string) (string, []string, error) { return workspace.ValidateReposDir(ws.Dir, path) }
		m.saveRepos = func(abs string) error { return workspace.SetRepos(ws.Dir, abs) }
		m.reposFile = filepath.Join(ws.Dir, workspace.File)
		m.reposEnv = workspace.UserEnv(workspace.ReposVar) != ""
	}
	m.home, _ = os.UserHomeDir()
	m.updater = NewUpdater()
	bin, err := os.Executable()
	if err != nil || bin == "" {
		bin = a.AtlBin
	}
	m.diffCmd = func(slug string) *exec.Cmd {
		c := exec.Command(bin, "diff", slug)
		if os.Getenv("LESS") == "" {
			// No -F: a short diff must not flash by and return to the TUI.
			c.Env = append(os.Environ(), "LESS=R")
		}
		return c
	}
	m.learnCmd = func() *exec.Cmd { return exec.Command(bin, "learn") }
	m.atlCmd = func(args ...string) *exec.Cmd { return exec.Command(bin, args...) }
	p := tea.NewProgram(m, tea.WithContext(ctx))

	// Progress and warnings from the app would corrupt the screen: route
	// them, in order, to the status line instead, and those of a status
	// change to its task's panel (sendOut). Once the program has stopped
	// they go to the previous writer.
	old := a.Out
	fallback := old
	if fallback == nil {
		fallback = io.Discard
	}
	send, flush, stop := orderedSend(p.Send, fallback)
	a.Out = &lineWriter{send: func(s string) { send(warnMsg(s), s) }}
	m.sendOut, m.flushOut = send, flush

	_, err = p.Run()
	stop()
	force := m.Forced() || errors.Is(err, tea.ErrInterrupted) || errors.Is(err, tea.ErrProgramKilled)
	if execing.hup.Err() != nil {
		tr.wait(forceGrace)
	}
	if shutdown(ctx, cancelOps, tr, force, forceGrace) {
		a.Out = old
	}
	if errors.Is(err, tea.ErrProgramKilled) && ctx.Err() != nil {
		return nil
	}
	if err == nil && m.SwitchRequested() && ctx.Err() == nil {
		return ErrSwitchWorkspace
	}
	if err == nil && m.RestartRequested() && ctx.Err() == nil {
		return ErrRestart
	}
	return err
}

// orderedSend returns send, which hands messages to deliver one at a time
// and in order from a single goroutine, flush, which returns once every
// message sent before it has been delivered (or stop was called), and
// stop. Each message comes with its text, line: the lines of the messages
// still queued when stop is called, and of those sent after it, are
// written to fallback instead, in order, and send then never blocks;
// deliver must return once the consumer is gone (tea.Program.Send does
// after the program stops).
func orderedSend(deliver func(tea.Msg), fallback io.Writer) (send func(msg tea.Msg, line string), flush func(), stop func()) {
	type item struct {
		msg     tea.Msg
		line    string
		barrier chan struct{} // non-nil: a flush marker, closed when reached
	}
	const maxQueued = 64 // send waits while this many items are queued
	var (
		mu      sync.Mutex // guards queue and stopped; held while writing to fallback
		changed = sync.NewCond(&mu)
		queue   []item
		stopped bool
	)
	// put queues it, unless stop was called; with mu held.
	put := func(it item) bool {
		for len(queue) >= maxQueued && !stopped {
			changed.Wait()
		}
		if stopped {
			return false
		}
		queue = append(queue, it)
		changed.Broadcast()
		return true
	}
	go func() {
		for {
			mu.Lock()
			for len(queue) == 0 && !stopped {
				changed.Wait()
			}
			if stopped {
				mu.Unlock()
				return
			}
			it := queue[0]
			queue = queue[1:]
			changed.Broadcast()
			mu.Unlock()
			if it.barrier != nil {
				close(it.barrier)
			} else {
				deliver(it.msg)
			}
		}
	}()
	send = func(msg tea.Msg, line string) {
		mu.Lock()
		defer mu.Unlock()
		if !put(item{msg: msg, line: line}) {
			fmt.Fprintln(fallback, line)
		}
	}
	flush = func() {
		b := make(chan struct{})
		mu.Lock()
		queued := put(item{barrier: b})
		mu.Unlock()
		if queued {
			<-b // closed when reached, or by stop
		}
	}
	stop = func() {
		mu.Lock()
		defer mu.Unlock()
		if stopped {
			return
		}
		stopped = true
		for _, it := range queue {
			if it.barrier != nil {
				close(it.barrier)
			} else {
				fmt.Fprintln(fallback, it.line)
			}
		}
		queue = nil
		changed.Broadcast()
	}
	return send, flush, stop
}

// lineWriter calls send for each complete non-empty line written, in
// order (send is called with the writer's lock held).
type lineWriter struct {
	mu   sync.Mutex
	buf  []byte
	send func(string)
}

var _ io.Writer = (*lineWriter)(nil)

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		line := string(bytes.TrimSpace(w.buf[:i]))
		w.buf = w.buf[i+1:]
		if line != "" {
			w.send(line)
		}
	}
	return len(p), nil
}

// shutdown closes tr and waits for the tracked backend calls. Unless force,
// their context stays live until they all return (or parent is
// cancelled); then cancel is called and they get up to grace more. It
// reports whether every call returned.
func shutdown(parent context.Context, cancel context.CancelFunc, tr *tracker, force bool, grace time.Duration) bool {
	tr.close()
	done := make(chan struct{})
	go func() {
		tr.wg.Wait()
		close(done)
	}()
	if !force {
		select {
		case <-done:
		case <-parent.Done():
		}
	}
	cancel()
	select {
	case <-done:
		return true
	case <-time.After(grace):
		return false
	}
}

// errStopped is returned by backend calls started after the TUI stopped.
var errStopped = errors.New("tui stopped")

// tracker counts backend calls in flight; after close no new call starts,
// so waiting on wg is race-free.
type tracker struct {
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

func (t *tracker) begin() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.wg.Add(1)
	return true
}

func (t *tracker) end() { t.wg.Done() }

// wait closes t and waits for its calls, up to limit.
func (t *tracker) wait(limit time.Duration) {
	t.close()
	done := make(chan struct{})
	go func() {
		t.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(limit):
	}
}

// stopped reports whether the tracker was closed.
func (t *tracker) stopped() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

func (t *tracker) close() {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
}

// trackedBackend records every call (they may write to App.Out) in tr.
type trackedBackend struct {
	Backend
	tr *tracker
}

// call runs f as a tracked call: shutdown waits for it, and once the TUI
// stopped it is refused with errStopped (f does not run).
func (b *trackedBackend) call(f func() error) error {
	if !b.tr.begin() {
		return errStopped
	}
	defer b.tr.end()
	return f()
}

// tracked is b.call for a call with a result: the zero value when refused.
func tracked[T any](b *trackedBackend, f func() (T, error)) (T, error) {
	var r T
	err := b.call(func() (err error) {
		r, err = f()
		return err
	})
	return r, err
}

func (b *trackedBackend) List(ctx context.Context) ([]app.TaskView, error) {
	return tracked(b, func() ([]app.TaskView, error) { return b.Backend.List(ctx) })
}

func (b *trackedBackend) Get(ctx context.Context, ref string) (*app.TaskView, error) {
	return tracked(b, func() (*app.TaskView, error) { return b.Backend.Get(ctx, ref) })
}

func (b *trackedBackend) Peek(ctx context.Context, ref string) (*app.TaskView, error) {
	return tracked(b, func() (*app.TaskView, error) { return b.Backend.Peek(ctx, ref) })
}

func (b *trackedBackend) NewTask(ctx context.Context, o app.NewTaskOpts) (*model.Task, error) {
	return tracked(b, func() (*model.Task, error) { return b.Backend.NewTask(ctx, o) })
}

func (b *trackedBackend) OpenOrChoose(ctx context.Context, ref, harness string) (cmd *exec.Cmd, choices []app.SessionChoice, err error) {
	err = b.call(func() (err error) {
		cmd, choices, err = b.Backend.OpenOrChoose(ctx, ref, harness)
		return err
	})
	return cmd, choices, err
}

func (b *trackedBackend) OpenSession(ctx context.Context, ref string, sessionID int64) (*exec.Cmd, error) {
	return tracked(b, func() (*exec.Cmd, error) { return b.Backend.OpenSession(ctx, ref, sessionID) })
}

func (b *trackedBackend) OpenNew(ctx context.Context, ref, harness string) (*exec.Cmd, error) {
	return tracked(b, func() (*exec.Cmd, error) { return b.Backend.OpenNew(ctx, ref, harness) })
}

func (b *trackedBackend) NewSession(ctx context.Context, ref, harness string) (*model.Session, error) {
	return tracked(b, func() (*model.Session, error) { return b.Backend.NewSession(ctx, ref, harness) })
}

func (b *trackedBackend) Resume(ctx context.Context, ref string) (int, error) {
	return tracked(b, func() (int, error) { return b.Backend.Resume(ctx, ref) })
}

func (b *trackedBackend) PlanStatus(ctx context.Context, ref string, to model.Status) (*app.StatusPlan, error) {
	return tracked(b, func() (*app.StatusPlan, error) { return b.Backend.PlanStatus(ctx, ref, to) })
}

func (b *trackedBackend) ChangeStatus(ctx context.Context, p *app.StatusPlan, force bool, out io.Writer) error {
	return b.call(func() error { return b.Backend.ChangeStatus(ctx, p, force, out) })
}

func (b *trackedBackend) PlanRelease(ctx context.Context, ref string, level app.ReleaseLevel, o app.ReleaseOpts) (*app.ReleasePlan, error) {
	return tracked(b, func() (*app.ReleasePlan, error) { return b.Backend.PlanRelease(ctx, ref, level, o) })
}

// Release writes its steps and changes the task's containers: it is
// tracked as a status change is.
func (b *trackedBackend) Release(ctx context.Context, p *app.ReleasePlan, out io.Writer) error {
	return b.call(func() error { return b.Backend.Release(ctx, p, out) })
}

func (b *trackedBackend) PlanResource(ctx context.Context, op app.ResourceOp, objs []resource.Object) (*app.ResourcePlan, error) {
	return tracked(b, func() (*app.ResourcePlan, error) { return b.Backend.PlanResource(ctx, op, objs) })
}

func (b *trackedBackend) ResourceAction(ctx context.Context, p *app.ResourcePlan) (string, error) {
	return tracked(b, func() (string, error) { return b.Backend.ResourceAction(ctx, p) })
}

func (b *trackedBackend) PlanPrune(ctx context.Context) (*app.PrunePlan, error) {
	return tracked(b, func() (*app.PrunePlan, error) { return b.Backend.PlanPrune(ctx) })
}

// Prune releases finished tasks as their status change would (and may
// tell its steps on App.Out): it is tracked as a status change is.
func (b *trackedBackend) Prune(ctx context.Context, p *app.PrunePlan) (*app.PruneResult, error) {
	return tracked(b, func() (*app.PruneResult, error) { return b.Backend.Prune(ctx, p) })
}

func (b *trackedBackend) ResourceLogs(ctx context.Context, ref string, follow bool, tail int) ([]string, error) {
	return tracked(b, func() ([]string, error) { return b.Backend.ResourceLogs(ctx, ref, follow, tail) })
}

func (b *trackedBackend) ResourceShell(ctx context.Context, ref string, root bool) ([]string, error) {
	return tracked(b, func() ([]string, error) { return b.Backend.ResourceShell(ctx, ref, root) })
}

func (b *trackedBackend) PR(ctx context.Context, ref string) ([]app.PRResult, error) {
	return tracked(b, func() ([]app.PRResult, error) { return b.Backend.PR(ctx, ref) })
}

func (b *trackedBackend) Recover(ctx context.Context) (int, error) {
	return tracked(b, func() (int, error) { return b.Backend.Recover(ctx) })
}

func (b *trackedBackend) LockWorktrees(ctx context.Context) error {
	return b.call(func() error { return b.Backend.LockWorktrees(ctx) })
}

func (b *trackedBackend) ProjectNames() ([]string, error) {
	return tracked(b, func() ([]string, error) { return b.Backend.ProjectNames() })
}

func (b *trackedBackend) ProjectRepos(name string) ([]app.RepoArg, error) {
	return tracked(b, func() ([]app.RepoArg, error) { return b.Backend.ProjectRepos(name) })
}

func (b *trackedBackend) AvailableRepos(ctx context.Context) ([]string, error) {
	return tracked(b, func() ([]string, error) { return b.Backend.AvailableRepos(ctx) })
}

func (b *trackedBackend) AddRepos(ctx context.Context, ref string, repos []app.RepoArg, o app.AddOpts) (*app.AddResult, error) {
	return tracked(b, func() (*app.AddResult, error) { return b.Backend.AddRepos(ctx, ref, repos, o) })
}

func (b *trackedBackend) Assistant(ctx context.Context) (*exec.Cmd, error) {
	return tracked(b, func() (*exec.Cmd, error) { return b.Backend.Assistant(ctx) })
}

func (b *trackedBackend) GetNotes(ctx context.Context, ref string) (string, error) {
	return tracked(b, func() (string, error) { return b.Backend.GetNotes(ctx, ref) })
}

func (b *trackedBackend) SetNotes(ctx context.Context, ref, text, base string) (string, error) {
	return tracked(b, func() (string, error) { return b.Backend.SetNotes(ctx, ref, text, base) })
}

func (b *trackedBackend) AddCheck(ctx context.Context, ref string, repos []app.RepoArg) ([]string, error) {
	return tracked(b, func() ([]string, error) { return b.Backend.AddCheck(ctx, ref, repos) })
}

func (b *trackedBackend) PlanRemove(ctx context.Context, ref string, names []string, adding int) (*app.RemovePlan, error) {
	return tracked(b, func() (*app.RemovePlan, error) { return b.Backend.PlanRemove(ctx, ref, names, adding) })
}

func (b *trackedBackend) RemoveRepos(ctx context.Context, p *app.RemovePlan, o app.RemoveOpts) (*app.RemoveResult, error) {
	return tracked(b, func() (*app.RemoveResult, error) { return b.Backend.RemoveRepos(ctx, p, o) })
}

func (b *trackedBackend) RemoveCheck(ctx context.Context, ref string, names []string) ([]string, error) {
	return tracked(b, func() ([]string, error) { return b.Backend.RemoveCheck(ctx, ref, names) })
}

func (b *trackedBackend) RestartTask(ctx context.Context, ref string, force bool) (app.RestartResult, error) {
	return tracked(b, func() (app.RestartResult, error) { return b.Backend.RestartTask(ctx, ref, force) })
}

func (b *trackedBackend) RestartCheck(ctx context.Context, ref string) ([]string, error) {
	return tracked(b, func() ([]string, error) { return b.Backend.RestartCheck(ctx, ref) })
}

func (b *trackedBackend) Rename(ctx context.Context, ref, title string) (*model.Task, error) {
	return tracked(b, func() (*model.Task, error) { return b.Backend.Rename(ctx, ref, title) })
}

func (b *trackedBackend) Learnings(ctx context.Context) ([]app.LearningView, error) {
	return tracked(b, func() ([]app.LearningView, error) { return b.Backend.Learnings(ctx) })
}

func (b *trackedBackend) Learning(ctx context.Context, id int64) (l app.LearningView, occ []store.LearningOccurrence, err error) {
	err = b.call(func() (err error) {
		l, occ, err = b.Backend.Learning(ctx, id)
		return err
	})
	return l, occ, err
}

func (b *trackedBackend) ProposedLearnings(ctx context.Context) (int, error) {
	return tracked(b, func() (int, error) { return b.Backend.ProposedLearnings(ctx) })
}

func (b *trackedBackend) DecideLearning(ctx context.Context, id int64, accept bool) error {
	return b.call(func() error { return b.Backend.DecideLearning(ctx, id, accept) })
}

func (b *trackedBackend) EditLearning(ctx context.Context, id int64, text string) (string, error) {
	return tracked(b, func() (string, error) { return b.Backend.EditLearning(ctx, id, text) })
}

func (b *trackedBackend) DeleteLearning(ctx context.Context, id int64) (int, error) {
	return tracked(b, func() (int, error) { return b.Backend.DeleteLearning(ctx, id) })
}

// SetHarnessSettings writes atelier.toml (and may say so on App.Out): it
// is tracked like every call that changes something.
func (b *trackedBackend) SetHarnessSettings(ctx context.Context, n harness.Name, s harness.Settings) error {
	return b.call(func() error { return b.Backend.SetHarnessSettings(ctx, n, s) })
}

// DirtyTasks only reads (it never writes to App.Out) and may take up to
// dirtyTimeout: it is refused once the TUI stopped but not waited for, so
// a quit never hangs on it (shutdown cancels its context).
func (b *trackedBackend) DirtyTasks(ctx context.Context) (map[int64]bool, error) {
	if b.tr.stopped() {
		return nil, errStopped
	}
	return b.Backend.DirtyTasks(ctx)
}

// SetupStatus only reads (docker, files) and may take its timeouts: like
// DirtyTasks it is refused once the TUI stopped but not waited for.
func (b *trackedBackend) SetupStatus(ctx context.Context) (app.SetupStatus, error) {
	if b.tr.stopped() {
		return app.SetupStatus{}, errStopped
	}
	return b.Backend.SetupStatus(ctx)
}

// HarnessReport only reads (docker, files) with timeouts: like
// SetupStatus it is refused once the TUI stopped but not waited for.
func (b *trackedBackend) HarnessReport(ctx context.Context, versions bool) (app.HarnessReport, error) {
	if b.tr.stopped() {
		return app.HarnessReport{}, errStopped
	}
	return b.Backend.HarnessReport(ctx, versions)
}

// Resources reads docker and the store with its own timeouts, and writes
// only the resource log and, through the ledger seeding it may start in
// the background (App.SeedLedger), the store's ledgers; never App.Out.
// Like DirtyTasks it is refused once the TUI stopped but not waited for:
// shutdown cancels its context, and App.Close cancels a seeding it
// started and waits for it.
func (b *trackedBackend) Resources(ctx context.Context, part resource.Part) (resource.Inventory, error) {
	if b.tr.stopped() {
		return resource.Inventory{}, errStopped
	}
	return b.Backend.Resources(ctx, part)
}

// execQuiet is how long after a child on the terminal ends a SIGINT (or
// the cancellation of atl's signal context) is still taken for its
// ctrl+c: the signal reaches atl as it reaches the child, but atl may read
// it only after the child has exited. The terminal is back in raw mode by
// then, so a ctrl+c typed now is a key, not a signal: only a kill -INT
// from elsewhere is ignored in that window.
const execQuiet = 500 * time.Millisecond

// execState tracks the children run on the terminal (atl diff, atl learn,
// an attach) for signalGuard: a SIGINT and the cancellation of atl's
// signal context during one, or read just after it, are its ctrl+c (the
// terminal is in cooked mode then, so it reaches atl too) and do not stop
// the TUI. A nil *execState watches nothing.
type execState struct {
	mu     sync.Mutex
	active bool
	quiet  time.Time // until when signals read are still the last child's
	spent  bool      // the parent context was cancelled by a child's ctrl+c
	sigs   <-chan os.Signal
	parent context.Context
	cancel context.CancelFunc
	now    func() time.Time
	hup    context.Context // cancelled (hangup) by a SIGHUP; nil: not watched
	hangup context.CancelFunc
}

// stop stops the TUI for signal s.
func (e *execState) stop(s os.Signal) {
	if s == syscall.SIGHUP && e.hangup != nil {
		e.hangup()
	}
	e.cancel()
}

// run is c.Run(), a SIGHUP passed on to c: where atl leads the terminal's
// session only atl gets it, and the TUI would wait for a child that never
// reads the terminal (docker logs --follow) for ever.
func (e *execState) run(c *exec.Cmd) error {
	if err := c.Start(); err != nil {
		return err
	}
	if e != nil && e.hup != nil {
		defer context.AfterFunc(e.hup, func() { _ = c.Process.Signal(syscall.SIGHUP) })()
	}
	return c.Wait()
}

// start marks a child on the terminal (before the terminal is released).
func (e *execState) start() {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.active = true
}

// end marks the child gone (once the terminal is back). The signals
// already waiting are its own (a SIGTERM or SIGHUP still stops the TUI), as is the
// parent's cancellation if it happened; those read within execQuiet from
// now too.
func (e *execState) end() {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for drained := false; !drained; {
		select {
		case s := <-e.sigs:
			if s != os.Interrupt {
				e.stop(s)
			}
		default:
			drained = true
		}
	}
	if e.parent.Err() != nil {
		e.spent = true
	}
	e.active = false
	e.quiet = e.now().Add(execQuiet)
}

// fromChild reports whether a signal (or the parent's cancellation) read at
// at is a child's ctrl+c.
func (e *execState) fromChild(at time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.active || at.Before(e.quiet)
}

// signalGuard returns the context the TUI runs in, cancelled when parent
// is or on a SIGINT, SIGTERM or SIGHUP read from sigs, except for a child's
// ctrl+c (execState), and the execState that tells it the children. Outside
// a child, nothing changes: in the TUI ctrl+c is a key, not a signal.
func signalGuard(parent context.Context, sigs <-chan os.Signal) (context.Context, context.CancelFunc, *execState) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	e := &execState{sigs: sigs, parent: parent, cancel: cancel, now: time.Now}
	e.hup, e.hangup = context.WithCancel(context.Background())
	go func() {
		done := parent.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case s := <-sigs:
				if s != os.Interrupt || !e.fromChild(e.now()) {
					e.stop(s)
					return
				}
			case <-done:
				at := e.now()
				e.mu.Lock()
				spent := e.spent
				e.mu.Unlock()
				if !spent && !e.fromChild(at) {
					cancel()
					return
				}
				done = nil // a child's ctrl+c: sigs says if more comes
			}
		}
	}()
	return ctx, cancel, e
}

// guardedExec is tea.Exec(c, fn) with the child marked in execing
// (signalGuard) for all the time the terminal is handed over (execGuard).
func guardedExec(execing *execState, c tea.ExecCommand, fn tea.ExecCallback) tea.Cmd {
	switch x := c.(type) {
	case cmdExec:
		x.execing = execing
		c = x
	case *learnExec:
		x.execing = execing
	}
	start, done := execGuard(execing, fn)
	execCmd := tea.Exec(c, done)
	return func() tea.Msg {
		start()
		return execCmd()
	}
}

// execGuard returns start, which marks the child, and done, fn ending it
// first. guardedExec calls start before Bubble Tea releases the terminal,
// and Bubble Tea calls done once it has it back, also when the exec could
// not start. Execs are serialised by the event loop: one state is enough.
// A nil execing is not watched.
func execGuard(execing *execState, fn tea.ExecCallback) (start func(), done tea.ExecCallback) {
	start = execing.start
	done = func(err error) tea.Msg {
		execing.end()
		return fn(err)
	}
	return start, done
}

// cmdExec is an *exec.Cmd as a tea.ExecCommand (as tea.ExecProcess wraps
// it): the terminal's streams for those the command does not set.
type cmdExec struct {
	*exec.Cmd
	execing *execState
}

func (c cmdExec) Run() error { return c.execing.run(c.Cmd) }

func (c cmdExec) SetStdin(r io.Reader) {
	if c.Stdin == nil {
		c.Stdin = r
	}
}

func (c cmdExec) SetStdout(w io.Writer) {
	if c.Stdout == nil {
		c.Stdout = w
	}
}

func (c cmdExec) SetStderr(w io.Writer) {
	if c.Stderr == nil {
		c.Stderr = w
	}
}
