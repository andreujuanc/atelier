package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/resource"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// ReleaseLevel is how much of what a task holds a release gives back,
// without changing the task's status (docs/resources.md).
type ReleaseLevel int

const (
	// ReleaseRuntime ends the sessions (resumable) and stops the task
	// container (closeSessions), then the gate and the running containers
	// the task created (stopSandbox): CPU and memory. The containers are
	// kept, and so is everything else.
	ReleaseRuntime ReleaseLevel = iota + 1
	// ReleaseContainers is ReleaseRuntime, then the containers are
	// removed (docker rm -v, never -f): their disk. The task's volumes go
	// too with ReleaseOpts.Volumes (removeContainers).
	ReleaseContainers
	// ReleaseDocker is a move to backlog's release: the sessions end
	// (resumable) and the task container is removed at once (endSessions),
	// then everything that carries the task's Docker tag, its run dir and
	// its gate log (removeSandbox), then the anonymous volumes its volume
	// ledger knows (removeLedgerVolumes: warnings only).
	ReleaseDocker
)

// check refuses what is not a level.
func (l ReleaseLevel) check() error {
	switch l {
	case ReleaseRuntime, ReleaseContainers, ReleaseDocker:
		return nil
	}
	return fmt.Errorf("invalid release level %d", l)
}

// gateStopWait is how long a release waits for the task's gate to stop.
const gateStopWait = 15 * time.Second

// ReleaseOpts are the options of a release.
type ReleaseOpts struct {
	// Volumes, at ReleaseContainers only, also removes the task's
	// volumes: those that carry its Docker tag, and the anonymous ones its
	// volume ledger knows. A named volume without the tag is never
	// removed.
	Volumes bool
	// EndTmux kills the task's tmux session, with whatever else runs in
	// it, once the sessions are closed.
	EndTmux bool
}

// checkRelease refuses a release of task t at level with o: a level that
// is none, Volumes at another level than ReleaseContainers, and a closed
// task at ReleaseRuntime and ReleaseContainers (only ReleaseDocker
// cleans up after a closed task).
func checkRelease(t *model.Task, level ReleaseLevel, o ReleaseOpts) error {
	if err := level.check(); err != nil {
		return err
	}
	if o.Volumes && level != ReleaseContainers {
		return fmt.Errorf("release level %d: only level %d takes the volumes option", level, ReleaseContainers)
	}
	if level < ReleaseDocker {
		return checkOpen(t, "only an open task can be suspended or have its disk freed")
	}
	return nil
}

// ReleasePlan is what releasing a task's resources at Level does, found by
// PlanRelease without changing anything; Release carries it out. Like
// StatusPlan, it is a plan the TUI's confirm dialog and the CLI's
// confirmPlan take.
type ReleasePlan struct {
	Task  model.Task
	Level ReleaseLevel
	Opts  ReleaseOpts
	// Sessions are the live sessions the release ends, resumable, and
	// Running the names of the task's running containers.
	Sessions []model.Session
	Running  []string
	// Busy is, at ReleaseRuntime and ReleaseContainers, what runs in the
	// task that ending it loses (busyLines), one line each.
	Busy []string
	busy []activity // Busy, with the session of each line
	// Containers are, at ReleaseContainers, the containers removed: the
	// task container and those the task created, each with its writable
	// layer's size measured now (-1: unknown). Volumes are, with
	// Opts.Volumes, the volumes removed, with their sizes of the last disk
	// pass (-1: never measured).
	Containers []resource.Object
	Volumes    []resource.Object
	// Freed is what removing Containers and Volumes frees, as far as their
	// sizes are known.
	Freed int64
	// dockerTag is the task's Docker tag (LabelTask): "" if the task never
	// ran with the sandbox on (onDocker), or, at ReleaseRuntime and
	// ReleaseContainers with the sandbox off, Docker cannot be reached
	// (releasesDocker).
	dockerTag string
	// stop is, below ReleaseDocker, the running containers the task
	// created: those the release stops.
	stop []resource.Object
}

// PlanRelease finds what releasing task t's resources at level does
// (ReleasePlan): its live sessions and, if it may have anything on Docker,
// its running containers. At ReleaseRuntime and ReleaseContainers, which
// refuse a closed task, also what runs that ending the sessions loses
// (busyLines) when something runs; at ReleaseContainers, the containers
// it removes, with their writable layers measured now, and with
// o.Volumes the volumes. It changes nothing.
func (a *App) PlanRelease(ctx context.Context, t *model.Task, level ReleaseLevel, o ReleaseOpts) (*ReleasePlan, error) {
	if err := checkRelease(t, level, o); err != nil {
		return nil, err
	}
	return a.planRelease(ctx, t, level, o, true)
}

// planRelease is PlanRelease once checkRelease has passed; measure: the
// sizes are found too (the containers' measured now, the volumes' of the
// last disk pass). Below ReleaseDocker the containers are found by full
// ID: the task container (sandbox.Agent) and those the task created
// (createdContainers).
func (a *App) planRelease(ctx context.Context, t *model.Task, level ReleaseLevel, o ReleaseOpts, measure bool) (*ReleasePlan, error) {
	p := &ReleasePlan{Task: *t, Level: level, Opts: o}
	var err error
	if p.Sessions, err = a.liveSessions(ctx, t); err != nil {
		return nil, fmt.Errorf("task %s: find its running sessions: %w", t.Slug, err)
	}
	if level == ReleaseDocker {
		if a.onDocker(t) {
			p.dockerTag = a.sandboxID(t)
			if p.Running, err = sandbox.Running(ctx, a.docker(), p.dockerTag); err != nil {
				return nil, fmt.Errorf("task %s: list its containers: %w", t.Slug, err)
			}
		}
		return p, nil
	}
	if a.releasesDocker(ctx, t) {
		p.dockerTag = a.sandboxID(t)
		c, err := a.agentContainer(ctx, t)
		if err != nil {
			return nil, fmt.Errorf("task %s: find its container: %w", t.Slug, err)
		}
		if c != nil && c.Running {
			p.Running = append(p.Running, sandbox.ContainerName(p.dockerTag))
		}
		running, err := a.createdContainers(ctx, t, false)
		if err != nil {
			return nil, fmt.Errorf("task %s: %w", t.Slug, err)
		}
		for _, r := range running {
			p.Running, p.stop = append(p.Running, r.Name), append(p.stop, r)
		}
		if level == ReleaseContainers {
			if p.Containers, err = a.releaseContainers(ctx, t, c); err != nil {
				return nil, fmt.Errorf("task %s: %w", t.Slug, err)
			}
			if o.Volumes {
				if p.Volumes, err = a.taskVolumes(ctx, t); err != nil {
					return nil, fmt.Errorf("task %s: %w", t.Slug, err)
				}
			}
		}
	}
	if len(p.Sessions) > 0 || len(p.Running) > 0 {
		p.busy = a.busyActivity(ctx, t)
		p.Busy = activityLines(p.busy)
	}
	if !measure {
		return p, nil
	}
	a.measureContainers(ctx, p.Containers)
	sizes := a.lastVolumeSizes()
	for i := range p.Volumes {
		if m, ok := sizes[p.Volumes[i].ID]; ok {
			p.Volumes[i].Size, p.Volumes[i].SizeAt = m.Size, m.SizeAt
		}
	}
	for _, obj := range p.removed() {
		if obj.Size > 0 {
			p.Freed += obj.Size
		}
	}
	return p, nil
}

// changes lists what now, as found again (now), p's release would do
// beyond what p says, the user confirmed: a session, a line of what runs
// (Busy), a container or a volume p does not have, or a question where p
// asked none. Empty: now asks nothing p did not. What p has that is gone
// now is no change, nor is what a session p has in the middle of a turn
// runs now: ending that turn, whatever it does next, is what was confirmed.
func (p *ReleasePlan) changes(now *ReleasePlan) []string {
	var out []string
	add := func(s string) {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	for _, s := range now.Sessions {
		if !slices.ContainsFunc(p.Sessions, func(o model.Session) bool { return o.ID == s.ID }) {
			add("session " + sessionName(s) + " runs")
		}
	}
	turns := map[int64]bool{} // the sessions p has in the middle of a turn
	for _, b := range p.busy {
		if b.turn {
			turns[b.session] = true
		}
	}
	for _, b := range now.busy {
		if !turns[b.session] && !slices.Contains(p.Busy, b.line) {
			add(b.line)
		}
	}
	for _, name := range now.Running {
		if !slices.Contains(p.Running, name) {
			add("container " + name + " runs")
		}
	}
	sameID := func(o resource.Object) func(resource.Object) bool {
		return func(x resource.Object) bool { return x.ID == o.ID }
	}
	for _, o := range now.stop {
		if !slices.ContainsFunc(p.stop, sameID(o)) {
			add("container " + o.Name + " runs")
		}
	}
	for _, list := range [][2][]resource.Object{{p.Containers, now.Containers}, {p.Volumes, now.Volumes}} {
		for _, o := range list[1] {
			if !slices.ContainsFunc(list[0], sameID(o)) {
				add(string(o.Kind) + " " + o.Name + " is there")
			}
		}
	}
	if now.Confirm() && !p.Confirm() {
		add("it now asks to be confirmed")
	}
	return out
}

// scope is what the user confirmed with p, which its release acts on
// alone (releaseScope), telling what it does to res.
func (p *ReleasePlan) scope(res *ReleaseResult) *releaseScope {
	s := &releaseScope{stop: map[string]bool{}, remove: map[string]resource.Object{}, res: res}
	for _, o := range p.stop {
		s.stop[o.ID] = true
	}
	for _, o := range p.removed() {
		s.remove[scopeKey(o)] = o
	}
	return s
}

// releaseScope is the objects a release below ReleaseDocker may act on, by
// full ID (a volume by name): the containers it stops, and the containers
// and volumes it removes, as the plan has them (with their sizes). A nil
// *releaseScope allows whatever is found. res, if not nil, is told what
// the release does to the objects it removes.
type releaseScope struct {
	stop   map[string]bool
	remove map[string]resource.Object
	res    *ReleaseResult
}

// scopeKey is object o's key in releaseScope.remove.
func scopeKey(o resource.Object) string { return string(o.Kind) + " " + o.ID }

// stops reports whether s allows stopping container id.
func (s *releaseScope) stops(id string) bool { return s == nil || s.stop[id] }

// removes reports whether s allows removing object o.
func (s *releaseScope) removes(o resource.Object) bool {
	if s == nil {
		return true
	}
	_, ok := s.remove[scopeKey(o)]
	return ok
}

// tellRemoved tells s's result that o was removed, with its size of the
// plan.
func (s *releaseScope) tellRemoved(o resource.Object) {
	if s == nil || s.res == nil {
		return
	}
	if planned, ok := s.remove[scopeKey(o)]; ok {
		o = planned
	}
	s.res.Removed = append(s.res.Removed, o)
	if o.Size >= 0 {
		s.res.Freed += o.Size
	} else {
		s.res.Partial = true
	}
}

// tellKept tells s's result that o was kept, and why (a Kept reason).
func (s *releaseScope) tellKept(o resource.Object, reason string) {
	if s != nil && s.res != nil {
		s.res.Kept = append(s.res.Kept, PruneKept{Object: o, Reason: reason})
	}
}

// failed is err, the release's failure on object o, told to s's result:
// the error returned reads as err does, marked as o's (objectFailure) so
// that the result has it once.
func (s *releaseScope) failed(o resource.Object, err error) error {
	if s == nil || s.res == nil {
		return err
	}
	s.res.Failed = append(s.res.Failed, PruneFailure{Object: &o, Err: err})
	return &objectFailure{err}
}

// objectFailure is a release's failure on one object, which its
// ReleaseResult has already (releaseScope.failed).
type objectFailure struct{ err error }

func (e *objectFailure) Error() string { return e.err.Error() }
func (e *objectFailure) Unwrap() error { return e.err }

// ReleaseResult is what ReleaseReport did of a plan below ReleaseDocker:
// the containers and volumes it removed, with their sizes of the plan, and
// what that freed (Partial: some size was not known, Freed is a lower
// bound); what it kept, and why (KeptInUse, KeptNotPlanned); what failed,
// on an object or else (Object nil, Task the task's slug). What was gone
// already is in none of them. Ended and Stopped count the sessions ended
// and the running containers stopped, as the plan had them.
type ReleaseResult struct {
	Task    model.Task
	Level   ReleaseLevel
	Opts    ReleaseOpts
	Ended   int
	Stopped int
	Removed []resource.Object
	Kept    []PruneKept
	Failed  []PruneFailure
	Freed   int64
	Partial bool
}

// KeptNotPlanned is why a release kept an object: it came after the plan
// the user confirmed.
const KeptNotPlanned = "not in the plan"

// failedTask tells r the failures in err, a release's error, that are not
// an object's (objectFailure): the task's.
func (r *ReleaseResult) failedTask(err error) {
	if err == nil {
		return
	}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range j.Unwrap() {
			r.failedTask(e)
		}
		return
	}
	var of *objectFailure
	if !errors.As(err, &of) {
		r.Failed = append(r.Failed, PruneFailure{Task: r.Task.Slug, Err: err})
	}
}

// Summary is r in a line. A suspend: "suspended shop-checkout: 1 session
// ended (resumable), 3 containers stopped (kept)", and how many failed. A
// free: "freed 1.8G from shop-checkout: 3 containers removed; volumes,
// worktrees, conversations and images kept", then what was kept and what
// failed.
func (r *ReleaseResult) Summary() string {
	slug := r.Task.Slug
	if r.Level == ReleaseRuntime {
		var parts []string
		if r.Ended > 0 {
			parts = append(parts, count(r.Ended, "session")+" ended (resumable)")
		}
		// At this level an object fails only to stop.
		stopped := r.Stopped
		for _, f := range r.Failed {
			if f.Object != nil {
				stopped--
			}
		}
		if stopped > 0 {
			parts = append(parts, count(stopped, "container")+" stopped (kept)")
		}
		if len(r.Failed) > 0 {
			parts = append(parts, fmt.Sprintf("%d failed", len(r.Failed)))
		}
		if len(parts) == 0 {
			parts = append(parts, "nothing ran")
		}
		return "suspended " + slug + ": " + strings.Join(parts, ", ")
	}
	var containers, volumes, inUse int
	for _, o := range r.Removed {
		if o.Kind == resource.KindVolume {
			volumes++
		} else {
			containers++
		}
	}
	for _, k := range r.Kept {
		if k.Reason == KeptInUse {
			inUse++
		}
	}
	var s string
	if containers == 0 && volumes == 0 {
		s = "nothing to free in " + slug + ": nothing removed"
	} else {
		var removed []string
		if containers > 0 {
			removed = append(removed, count(containers, "container"))
		}
		if volumes > 0 {
			removed = append(removed, count(volumes, "volume"))
		}
		s = "freed the disk of " + slug
		if size := sizeText(r.Freed, r.Partial); size != "" {
			s = "freed " + size + " from " + slug
		}
		kept := "worktrees, conversations and images kept"
		if !r.Opts.Volumes {
			kept = "volumes, " + kept
		}
		s += ": " + strings.Join(removed, " and ") + " removed; " + kept
	}
	if inUse > 0 {
		s += "; " + count(inUse, "volume") + " in use, kept"
	}
	if n := len(r.Kept) - inUse; n > 0 {
		s += fmt.Sprintf("; %d made after the plan, kept", n)
	}
	if len(r.Failed) > 0 {
		s += fmt.Sprintf("; %d failed", len(r.Failed))
	}
	return s
}

// removed are the containers and volumes p removes.
func (p *ReleasePlan) removed() []resource.Object {
	return append(append([]resource.Object(nil), p.Containers...), p.Volumes...)
}

// Confirm reports whether the user confirms p before Release: when
// something runs in the task, as a move to backlog, and at
// ReleaseContainers also when something is removed.
func (p *ReleasePlan) Confirm() bool {
	runs := len(p.Sessions) > 0 || len(p.Running) > 0
	if p.Level == ReleaseContainers {
		return runs || len(p.removed()) > 0
	}
	return runs
}

// NeedsForce is false: a release loses no work Release would refuse.
func (p *ReleasePlan) NeedsForce() bool { return false }

// Question is what the user is asked to confirm p.
func (p *ReleasePlan) Question() string {
	switch p.Level {
	case ReleaseRuntime:
		return fmt.Sprintf("Suspend %q?", p.Task.Title)
	case ReleaseContainers:
		return fmt.Sprintf("Free the disk of %q?", p.Task.Title)
	}
	return fmt.Sprintf("Remove what %q has on Docker?", p.Task.Title)
}

// Lines say, short, what p ends and removes, a line each. At
// ReleaseDocker: the sessions; what carries the task's Docker tag. At the
// levels below: the sessions; what is lost of what runs (Busy); the
// running containers stopped; the task's tmux session (Opts.EndTmux); at
// ReleaseContainers, the containers and volumes removed, what that frees
// and what is kept.
func (p *ReleasePlan) Lines() []string {
	var lines []string
	if len(p.Sessions) > 0 {
		lines = append(lines, endLine(p.Sessions, true))
	}
	if p.Level == ReleaseDocker {
		if p.dockerTag != "" {
			lines = append(lines, "remove its Docker containers, volumes, networks and images")
		}
		return lines
	}
	for _, b := range p.Busy {
		lines = append(lines, "lose: "+b)
	}
	if len(p.Running) > 0 {
		line := "stop " + count(len(p.Running), "running container") + ": " + strings.Join(p.Running, ", ")
		if p.Level == ReleaseRuntime {
			line += " (kept)"
		}
		lines = append(lines, line)
	}
	if p.Opts.EndTmux {
		lines = append(lines, "kill its tmux session, with every window in it")
	}
	if p.Level != ReleaseContainers || len(p.removed()) == 0 {
		return lines
	}
	if len(p.Containers) > 0 {
		lines = append(lines, "remove "+count(len(p.Containers), "container")+" and what was installed in them: "+objectNames(p.Containers))
	}
	if len(p.Volumes) > 0 {
		lines = append(lines, "remove "+count(len(p.Volumes), "volume")+" and their data: "+objectNames(p.Volumes))
	}
	if l := p.freedLine(); l != "" {
		lines = append(lines, l)
	}
	if p.Opts.Volumes {
		return append(lines, "keep its networks, worktrees, conversations and images")
	}
	return append(lines, "keep its volumes, networks, worktrees, conversations and images")
}

// freedLine is the line of what p frees: "free 1.8G", "free at least
// 1.2G" when some sizes are unknown, "" when none is known.
func (p *ReleasePlan) freedLine() string {
	for _, o := range p.removed() {
		if o.Size < 0 {
			if p.Freed == 0 {
				return ""
			}
			return "free at least " + resource.Bytes(p.Freed)
		}
	}
	return "free " + resource.Bytes(p.Freed)
}

// objectNames are the names of objs, comma-separated, a volume Docker
// named (anonymous) by its first 12 characters.
func objectNames(objs []resource.Object) string {
	names := make([]string, len(objs))
	for i, o := range objs {
		names[i] = o.Name
		if o.Anonymous && len(o.Name) > 12 {
			names[i] = o.Name[:12]
		}
	}
	return strings.Join(names, ", ")
}

// VolumesOption is the label of the box that, at ReleaseContainers,
// removes the task's volumes too (Option).
const VolumesOption = "Also remove its volumes (their data is lost)"

// Option is the label of the box the TUI's confirm dialog shows with p,
// which may stay unticked: at ReleaseContainers, whether the task's
// volumes go too (Opts.Volumes; ticking it plans again with them). "" at
// the other levels: no box.
func (p *ReleasePlan) Option() string {
	if p.Level == ReleaseContainers {
		return VolumesOption
	}
	return ""
}

// RepoLines are none: a release touches no repo.
func (p *ReleasePlan) RepoLines() []string { return nil }

// Release carries out plan p, which the user has confirmed when
// p.Confirm(), on the task as it is now, under the task's lock and then
// its launch lock (no session starts meanwhile): a task whose status
// changed since the plan is refused, unchanged, as is the assistant (a
// task's resources are the user's to release), and a closed task at
// ReleaseRuntime and ReleaseContainers. It refuses to run in a task
// container. The task's status stays as it is. An error of the release
// itself names the task.
//
// Below ReleaseDocker it acts on no more than the user confirmed: under
// the locks the plan is made again, and one that would end, lose, stop or
// remove anything p does not have, or ask where p did not, is refused
// with nothing done; what p has that is gone since is no matter. The
// release then acts only on the containers and volumes p has (scope). At
// ReleaseDocker, a move to backlog's release, the task is released as it
// is now, as a status change does.
func (a *App) Release(ctx context.Context, p *ReleasePlan) error {
	_, err := a.ReleaseReport(ctx, p)
	return err
}

// refuseRelease refuses a release of task t by whoever may not release a
// task's resources: the assistant (they are the user's to release), and
// atl in a task container.
func (a *App) refuseRelease(t *model.Task) error {
	if a.ForAssistant {
		return fmt.Errorf("task %s: the assistant releases no task's resources; ask the user to", t.Slug)
	}
	return outsideSandbox("release a task's resources")
}

// CheckRelease refuses, changing nothing and running no docker command, a
// release of task t at level with o that Release refuses whatever t holds
// (refuseRelease, checkRelease: a closed task below ReleaseDocker among
// them): a command checks it before what it does for the plan (atl res
// free --volumes measures the sizes first).
func (a *App) CheckRelease(t *model.Task, level ReleaseLevel, o ReleaseOpts) error {
	if err := a.refuseRelease(t); err != nil {
		return err
	}
	return checkRelease(t, level, o)
}

// ReleaseReport is Release, which it carries out, telling what the
// release did (ReleaseResult): below ReleaseDocker, what it removed, kept
// and failed to; at ReleaseDocker nothing but the task. The result is nil
// when nothing was done: the release was refused (a plan the task no
// longer matches among the refusals), or could not start.
func (a *App) ReleaseReport(ctx context.Context, p *ReleasePlan) (*ReleaseResult, error) {
	if err := a.refuseRelease(&p.Task); err != nil {
		return nil, err
	}
	unlock, err := a.lockTask(ctx, p.Task.ID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	unlockLaunches, err := a.lockLaunches(ctx, p.Task.ID)
	if err != nil {
		return nil, err
	}
	defer unlockLaunches()
	t, err := a.Store.GetTask(ctx, p.Task.ID)
	if err != nil {
		return nil, err
	}
	if t.Status != p.Task.Status {
		return nil, fmt.Errorf("task %s is %s now, no longer %s: nothing changed", t.Slug, t.Status, p.Task.Status)
	}
	if err := checkRelease(t, p.Level, p.Opts); err != nil {
		return nil, err
	}
	res := &ReleaseResult{Task: *t, Level: p.Level, Opts: p.Opts, Ended: len(p.Sessions), Stopped: len(p.Running)}
	var scope *releaseScope
	if p.Level < ReleaseDocker {
		now, err := a.planRelease(ctx, t, p.Level, p.Opts, false)
		if err != nil {
			return nil, err
		}
		if changed := p.changes(now); len(changed) > 0 {
			return nil, fmt.Errorf("task %s changed since the plan (%s): nothing was done; run it again", t.Slug, strings.Join(changed, "; "))
		}
		scope = p.scope(res)
	}
	if err := a.releaseIn(ctx, t, p.Level, p.Opts, nil, scope); err != nil {
		res.failedTask(err)
		return res, fmt.Errorf("task %s: %w", t.Slug, err)
	}
	return res, nil
}

// release releases task t's resources at level, its caller holding the
// task's lock and then its launch lock (lockTask, lockLaunches). The
// sessions end first (endSessions): at ReleaseDocker the task container
// is removed at once (docker rm -f), below it is stopped and kept. check,
// if not nil, runs once the sessions are closed, before anything else:
// its error stops the release there, and once it passes the rest runs to
// its end even if ctx is cancelled (a close's checkLosses). Without check,
// ctx holds throughout, as for a move to backlog. Then, at ReleaseDocker,
// what the task has on Docker goes (removeSandbox), with its run dir and
// gate log, and then the anonymous volumes its volume ledger knows
// (removeLedgerVolumes, whose failures are warnings, never the release's
// error); below it, only Docker objects are touched, never a file: the
// gate and the running containers the task created stop (stopSandbox) and,
// at ReleaseContainers, the containers go, and the volumes with
// o.Volumes (removeContainers). Its error is that of the first step that
// failed, but for the containers stopped and removed and the volumes
// removed, which each go on past the others' failures and are joined.
func (a *App) release(ctx context.Context, t *model.Task, level ReleaseLevel, o ReleaseOpts, check func(context.Context) error) error {
	return a.releaseIn(ctx, t, level, o, check, nil)
}

// releaseIn is release acting, below ReleaseDocker, on the containers and
// volumes scope allows only (nil: all those found): one found that it
// does not allow is left as it is, and told.
func (a *App) releaseIn(ctx context.Context, t *model.Task, level ReleaseLevel, o ReleaseOpts, check func(context.Context) error, scope *releaseScope) error {
	if err := checkRelease(t, level, o); err != nil {
		return err
	}
	how := removeContainer
	if level < ReleaseDocker {
		how = stopContainer
	}
	a.progress(ctx, t, "end its sessions")
	if err := a.endSessions(ctx, t, how, o.EndTmux); err != nil {
		return err
	}
	if check != nil {
		if err := check(ctx); err != nil {
			return err
		}
		ctx = context.WithoutCancel(ctx)
	}
	if level == ReleaseDocker {
		docker := a.onDocker(t) // before removeSandbox removes the run dir
		if err := a.removeSandbox(ctx, t); err != nil {
			return err
		}
		if docker {
			a.removeLedgerVolumes(ctx, t)
		}
		return nil
	}
	if !a.releasesDocker(ctx, t) {
		return nil
	}
	if err := a.stopSandbox(ctx, t, scope); err != nil {
		return err
	}
	if level == ReleaseRuntime {
		return nil
	}
	return a.removeContainers(ctx, t, o.Volumes, scope)
}

// removeLedgerVolumes is ReleaseDocker's last step, after removeSandbox
// (docs/resources.md, "Anonymous volumes at level 3"): the anonymous
// volumes task t's volume ledger names that are still there, which
// sandbox.Cleanup does not list (they carry no label), are removed with a
// plain docker volume rm (sandbox.RemoveVolumes: each inspected just
// before, never a named one nor one with a task's label). Nothing it does
// fails the release: a volume in use is kept, and that and every failure
// are warnings. A task whose ledger names no volume makes no docker call.
func (a *App) removeLedgerVolumes(ctx context.Context, t *model.Task) {
	rows, err := a.Store.VolumeLedger(ctx, t.ID)
	if err != nil {
		a.warnf(ctx, "task %s: read its volume ledger: %v; its anonymous volumes are kept", t.Slug, err)
		return
	}
	if len(rows) == 0 {
		return
	}
	names := make([]string, len(rows))
	for i, r := range rows {
		names[i] = r.Name
	}
	a.progress(ctx, t, "remove its anonymous volumes")
	inUse, err := sandbox.RemoveVolumes(ctx, a.docker(), names)
	for _, name := range inUse {
		a.warnf(ctx, "task %s: volume %s: in use, kept", t.Slug, name)
	}
	errs := []error{err}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		errs = j.Unwrap()
	}
	for _, err := range errs {
		if err != nil {
			a.warnf(ctx, "task %s: remove its anonymous volumes: %v", t.Slug, err)
		}
	}
}

// releasesDocker reports whether a release of t below ReleaseDocker has
// anything to do on Docker: the task may have something there (onDocker)
// and, with the sandbox off, Docker answers (a daemon that cannot be
// reached then holds nothing of the task's to release).
func (a *App) releasesDocker(ctx context.Context, t *model.Task) bool {
	if !a.onDocker(t) {
		return false
	}
	if a.Sandbox != nil {
		return true
	}
	_, err := a.checkDocker(ctx)
	return err == nil
}

// stopSandbox stops what task t runs on Docker besides its own container,
// which closeSessions stopped: its gate first (no container of the task
// makes another meanwhile), then each container the task created that
// runs and scope allows (docker stop, by the full ID docker ps gives now).
// One gone already (a --rm container that ended) is told as such; the
// other failures do not stop the others and are joined in the error.
// They are kept, as is every file: the run dir and the gate log stay for
// the next launch.
func (a *App) stopSandbox(ctx context.Context, t *model.Task, scope *releaseScope) error {
	a.progress(ctx, t, "stop its gate and containers")
	if err := sandbox.StopAndWait(a.Paths.RunDir(t.Slug), gateStopWait); err != nil {
		return fmt.Errorf("stop its gate: %w", err)
	}
	running, err := a.createdContainers(ctx, t, false)
	if err != nil {
		return err
	}
	var errs []error
	for _, c := range running {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if !scope.stops(c.ID) {
			a.progress(ctx, t, "container "+c.Name+": not in the plan, left running")
			continue
		}
		_, err := a.docker()(ctx, "stop", c.ID)
		switch {
		case sandbox.IsNoSuch(err):
			a.progress(ctx, t, "container "+c.Name+": already gone")
		case err != nil:
			errs = append(errs, scope.failed(c, fmt.Errorf("stop container %s: %w", c.Name, err)))
		}
	}
	return errors.Join(errs...)
}

// removeContainers removes, once stopSandbox has stopped them, the task
// container and the containers task t created (docker rm -v, never -f:
// their anonymous volumes go with them) and, if volumes, the task's
// volumes (taskVolumes; docker volume rm, never -f), those scope allows
// only: each found now, by full ID or, for a volume, by the name it was
// inspected by just before. Each is removed on its own and a failure does
// not stop the others: one gone already is told as such, a volume Docker
// keeps because a container uses it is told as "in use, kept" (a skip,
// not an error), one scope does not allow is kept and told, and the other
// failures are joined in the error.
func (a *App) removeContainers(ctx context.Context, t *model.Task, volumes bool, scope *releaseScope) error {
	a.progress(ctx, t, "remove its containers")
	c, err := a.agentContainer(ctx, t)
	if err != nil {
		return fmt.Errorf("find its container: %w", err)
	}
	cs, err := a.releaseContainers(ctx, t, c)
	if err != nil {
		return err
	}
	var errs []error
	for _, c := range cs {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if !scope.removes(c) {
			a.progress(ctx, t, "container "+c.Name+": not in the plan, kept")
			scope.tellKept(c, KeptNotPlanned)
			continue
		}
		_, err := a.docker()(ctx, "rm", "-v", c.ID)
		switch {
		case sandbox.IsNoSuch(err):
			a.progress(ctx, t, "container "+c.Name+": already gone")
		case err != nil:
			errs = append(errs, scope.failed(c, fmt.Errorf("remove container %s: %w", c.Name, err)))
		default:
			scope.tellRemoved(c)
		}
	}
	if !volumes {
		return errors.Join(errs...)
	}
	a.progress(ctx, t, "remove its volumes")
	vs, err := a.taskVolumes(ctx, t)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, v := range vs {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if !scope.removes(v) {
			a.progress(ctx, t, "volume "+v.Name+": not in the plan, kept")
			scope.tellKept(v, KeptNotPlanned)
			continue
		}
		_, err := a.docker()(ctx, "volume", "rm", v.ID)
		switch {
		case sandbox.IsNoSuch(err):
			a.progress(ctx, t, "volume "+v.Name+": already gone")
		case sandbox.IsInUse(err):
			a.progress(ctx, t, "volume "+v.Name+": in use, kept")
			scope.tellKept(v, KeptInUse)
		case err != nil:
			errs = append(errs, scope.failed(v, fmt.Errorf("remove volume %s: %w", v.Name, err)))
		default:
			scope.tellRemoved(v)
		}
	}
	return errors.Join(errs...)
}

// releaseContainers are the containers a release at ReleaseContainers
// removes: the task container c (agentContainer: atl's own), if it has
// one, then those the task created (createdContainers).
func (a *App) releaseContainers(ctx context.Context, t *model.Task, c *sandbox.AgentContainer) ([]resource.Object, error) {
	var out []resource.Object
	if c != nil {
		state := "exited"
		if c.Running {
			state = "running"
		}
		out = append(out, resource.Object{Kind: resource.KindContainer, ID: c.ID, Name: sandbox.ContainerName(a.sandboxID(t)),
			TaskID: t.ID, Agent: true, State: state, ImageID: c.Image, Size: -1})
	}
	created, err := a.createdContainers(ctx, t, true)
	if err != nil {
		return nil, err
	}
	return append(out, created...), nil
}

// createdContainers are the containers task t created through its gate
// (those that carry its Docker tag, sandbox.LabelTask), all of them or
// the running ones only, by full ID.
func (a *App) createdContainers(ctx context.Context, t *model.Task, all bool) ([]resource.Object, error) {
	args := []string{"ps"}
	if all {
		args = append(args, "-a")
	}
	args = append(args, "--no-trunc", "--filter", "label="+sandbox.LabelTask+"="+a.sandboxID(t), "--format", "{{.ID}}\t{{.Names}}\t{{.State}}")
	out, err := a.docker()(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("list its containers: %w", err)
	}
	var cs []resource.Object
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 3 || f[0] == "" {
			return nil, fmt.Errorf("list its containers: docker ps: unexpected answer %q", line)
		}
		cs = append(cs, resource.Object{Kind: resource.KindContainer, ID: f[0], Name: f[1], TaskID: t.ID, State: f[2], Size: -1})
	}
	return cs, nil
}

// measureContainers sets the size of each of cs to its writable layer's,
// measured now with one docker inspect --size of these containers only.
// What cannot be measured stays unknown (-1): a size does not keep a plan
// from being made.
func (a *App) measureContainers(ctx context.Context, cs []resource.Object) {
	if len(cs) == 0 {
		return
	}
	args := []string{"container", "inspect", "--size", "--format", "{{.Id}}\t{{.SizeRw}}"}
	for _, c := range cs {
		args = append(args, c.ID)
	}
	out, err := a.docker()(ctx, args...)
	if err != nil {
		return
	}
	at := a.now()
	sizes := map[string]int64{}
	for _, line := range strings.Split(out, "\n") {
		id, size, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if n, err := strconv.ParseInt(size, 10, 64); ok && err == nil && n >= 0 {
			sizes[id] = n
		}
	}
	for i := range cs {
		if n, ok := sizes[cs[i].ID]; ok {
			cs[i].Size, cs[i].SizeAt = n, at
		}
	}
}

// taskVolumes are the volumes of task t a release with ReleaseOpts.Volumes
// removes, by name: those that carry its Docker tag, then the anonymous
// ones (Docker made the name up: resource.AnonymousVolume) its volume
// ledger knows. Each is inspected by name now, and kept only if it is
// still there and still the task's (ownVolume): its tag, or no tag and a
// name Docker made up. A volume that carries another task's tag, or a
// name someone gave it with no tag, is never the task's to remove
// (docs/resources.md, "Attribution model").
func (a *App) taskVolumes(ctx context.Context, t *model.Task) ([]resource.Object, error) {
	id := a.sandboxID(t)
	out, err := a.docker()(ctx, "volume", "ls", "-q", "--filter", "label="+sandbox.LabelTask+"="+id)
	if err != nil {
		return nil, fmt.Errorf("list its volumes: %w", err)
	}
	names := strings.Fields(out)
	rows, err := a.Store.VolumeLedger(ctx, t.ID)
	if err != nil {
		return nil, fmt.Errorf("read its volume ledger: %w", err)
	}
	for _, r := range rows {
		if !slices.Contains(names, r.Name) {
			names = append(names, r.Name)
		}
	}
	var vols []resource.Object
	for _, name := range names {
		out, err := a.docker()(ctx, "volume", "inspect", "--format", "{{json .Labels}}", name)
		if sandbox.IsNoSuch(err) {
			continue // gone
		}
		if err != nil {
			return nil, fmt.Errorf("volume %s: %w", name, err)
		}
		var labels map[string]string
		if err := json.Unmarshal([]byte(out), &labels); err != nil {
			return nil, fmt.Errorf("volume %s: docker volume inspect: unexpected answer", name)
		}
		if !ownVolume(name, labels, id) {
			continue
		}
		_, tagged := labels[sandbox.LabelTask]
		vols = append(vols, resource.Object{Kind: resource.KindVolume, ID: name, Name: name, TaskID: t.ID, Anonymous: !tagged, Size: -1})
	}
	return vols, nil
}

// lastVolumeSizes are the volumes' sizes the last disk pass measured, by
// name: the App's own inventory's (Resources) or the last one a command
// collected (CollectResources), the later of the two. It runs no docker
// call.
func (a *App) lastVolumeSizes() map[string]resource.Object {
	invs := []resource.Inventory{a.scanner().Snapshot()}
	a.res.mu.Lock()
	if a.res.collected != nil {
		invs = append(invs, *a.res.collected)
	}
	a.res.mu.Unlock()
	sizes := map[string]resource.Object{}
	for _, inv := range invs {
		for _, tr := range inv.Tasks {
			for _, o := range tr.Objects {
				if o.Kind == resource.KindVolume && o.Size >= 0 && o.SizeAt.After(sizes[o.ID].SizeAt) {
					sizes[o.ID] = o
				}
			}
		}
	}
	return sizes
}
