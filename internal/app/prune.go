package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/resource"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// Prune (docs/resources.md, "Prune") cleans up what finished tasks left
// on Docker, then tries to remove the workspace's images: first, each
// finished task (closed, or in the backlog with no live session) that
// still has Docker objects is released at ReleaseDocker, as its status
// change would have, with no status change: sandbox.Cleanup, unchanged,
// removes its containers (rm -f -v, the task container rm -f), networks,
// labelled volumes (volume rm -f) and built images, then its run dir and
// gate log go (the next launch makes both again), and then the anonymous
// volumes its volume ledger knows (plain volume rm). These are the only
// forced removals; a task with a container that runs is left alone, since
// a container made on the host from an image built on a task's one carries
// the task's label too. Then each image of the workspace's tasks loses the
// tags they tie to it (imageTargets) with a plain docker image rm, which
// Docker refuses for an image a container uses: kept, not an error. Open
// tasks' containers, networks and volumes are never touched, nor any file
// but a pruned task's run dir and gate log.

// PrunePlan is what a prune does, found by PlanPrune without changing
// anything; Prune carries it out. Like StatusPlan, it is a plan the TUI's
// confirm dialog and the CLI's confirmPlan take.
type PrunePlan struct {
	// Tasks are the finished tasks released, with what that removes.
	Tasks []PruneTask
	// Skipped are the finished tasks with something to remove left as
	// they are, and why.
	Skipped []PruneSkip
	// Images are the images of the workspace's tasks tried, with the tags
	// removed of each (or its ID when it has none).
	Images []PruneImage
}

// PruneTask is a finished task a prune releases at ReleaseDocker.
type PruneTask struct {
	Task model.Task
	// Objects are what its release removes, as sandbox.Cleanup does: its
	// containers (the task container and those it created), networks, the
	// volumes with its label, and the anonymous volumes a container it
	// created mounts (rm -v; the task container's rm -f keeps its own);
	// then the anonymous ones its volume ledger knows (removeLedgerVolumes).
	Objects []resource.Object
	// Built are the tags (or IDs) of the images it built that its release
	// removes (builtTargets, as sandbox.Cleanup's builtImages).
	Built []string
	// Files are its run dir and gate log, those that are there.
	Files []string
	// Size is what Objects take, as far as known; Partial: some size is
	// not known, Size is a lower bound.
	Size    int64
	Partial bool
}

// PruneSkip is a task a prune leaves, and why.
type PruneSkip struct {
	Task   model.Task
	Reason string
}

// PruneImage is an image a prune tries to remove: Refs are the tags it
// removes, or the image's ID when it has none.
type PruneImage struct {
	Image resource.Object
	Refs  []string
}

// PruneResult is what a prune did.
type PruneResult struct {
	// Tasks are the tasks released, each with what its removed objects
	// took (Partial: some size was not known).
	Tasks []PrunedTask
	// Removed are the objects gone after the prune: the tasks' objects
	// and the images.
	Removed []resource.Object
	// Kept are the images still there after the prune, and why (the
	// Kept reasons).
	Kept    []PruneKept
	Skipped []PruneSkip
	Failed  []PruneFailure
	// Freed is what Removed took, as far as known; Partial: some size was
	// not known, Freed is a lower bound.
	Freed   int64
	Partial bool
}

// PrunedTask is a task a prune released.
type PrunedTask struct {
	Task    model.Task
	Freed   int64
	Partial bool
}

// PruneKept is an image the prune kept, and why.
type PruneKept struct {
	Object resource.Object
	Reason string
}

// PruneFailure is a task whose release failed, or an object a prune
// failed to remove (Object nil for a task).
type PruneFailure struct {
	Task   string
	Object *resource.Object
	Err    error
}

// The reasons of PruneKept.
const (
	KeptInUse       = "in use"       // Docker refused: a container uses it
	KeptOtherTags   = "other tags"   // it lost the workspace's tags, and keeps others
	KeptTaggedSince = "tagged since" // it had no tag at the plan, and has one now
	KeptTagGone     = "tag gone"     // the workspace's tags were no longer on it
)

// PlanPrune finds what a prune does now (PrunePlan): from a scan of the
// workspace's objects made now, which must have read everything (a prune
// is not planned on a partial view), the finished tasks
// (resource.GroupFinished) whose release would remove something
// (pruneCandidate), and the images the workspace's tasks pulled or built,
// with a tag of theirs (imageTargets). A finished task with a running
// container, a live session or a gate that runs is skipped, as is one with
// the sandbox off and no run dir (its release would not touch Docker). The
// containers' writable layers are measured now, the volumes' sizes are the
// last disk pass's. It changes nothing.
func (a *App) PlanPrune(ctx context.Context) (*PrunePlan, error) {
	if err := outsideSandbox("prune the tasks' resources"); err != nil {
		return nil, err
	}
	p, _, err := a.planPrune(ctx, true)
	return p, err
}

// planPrune is PlanPrune, with the inventory it was made from; measure:
// the sizes are found too.
func (a *App) planPrune(ctx context.Context, measure bool) (*PrunePlan, resource.Inventory, error) {
	inv, incomplete, err := a.scanNow(ctx)
	if err != nil {
		return nil, inv, err
	}
	if incomplete != nil {
		return nil, inv, fmt.Errorf("the resources could not all be read, and nothing is pruned on a partial view: %w", incomplete)
	}
	p := &PrunePlan{}
	sizes := map[string]resource.Object{}
	if measure {
		sizes = a.lastVolumeSizes()
	}
	for _, tr := range inv.Tasks {
		if tr.Group != resource.GroupFinished {
			continue
		}
		rows, err := a.Store.VolumeLedger(ctx, tr.Task.ID)
		if err != nil {
			return nil, inv, err
		}
		ledgered := map[string]bool{}
		for _, r := range rows {
			ledgered[r.Name] = true
		}
		pt, cleans := pruneCandidate(tr, ledgered)
		if !cleans {
			continue // its release would remove nothing on Docker
		}
		t, err := a.Store.GetTask(ctx, tr.Task.ID)
		if err != nil {
			return nil, inv, err
		}
		if openStatus(t.Status) {
			continue // never an active or review task's
		}
		pt.Task = *t
		var running []string
		for _, o := range pt.Objects {
			if o.Kind == resource.KindContainer && o.State == "running" {
				running = append(running, o.Name)
			}
		}
		why := runningReason(running)
		if why == "" {
			if why, err = a.pruneBusy(ctx, t); err != nil {
				return nil, inv, err
			}
		}
		if why != "" {
			p.Skipped = append(p.Skipped, PruneSkip{Task: *t, Reason: why})
			continue
		}
		for _, f := range []string{a.Paths.RunDir(t.Slug), a.gateLog(t)} {
			if fileExists(f) {
				pt.Files = append(pt.Files, f)
			}
		}
		if measure {
			var cs []resource.Object
			for _, o := range pt.Objects {
				if o.Kind == resource.KindContainer {
					cs = append(cs, o)
				}
			}
			a.measureContainers(ctx, cs)
			sized := map[string]int64{}
			for _, c := range cs {
				sized[c.ID] = c.Size
			}
			for i, o := range pt.Objects {
				switch o.Kind {
				case resource.KindContainer:
					pt.Objects[i].Size = sized[o.ID]
				case resource.KindVolume:
					if m, ok := sizes[o.ID]; ok && o.Size < 0 {
						pt.Objects[i].Size, pt.Objects[i].SizeAt = m.Size, m.SizeAt
					}
				}
			}
		}
		pt.Size, pt.Partial = sumSizes(pt.Objects)
		p.Tasks = append(p.Tasks, pt)
	}
	seen := map[string]bool{}
	for _, tr := range inv.Tasks {
		for _, o := range tr.Objects {
			if o.Kind != resource.KindImage || seen[o.ID] {
				continue
			}
			seen[o.ID] = true
			if refs := imageTargets(inv, o.ID, true); len(refs) > 0 {
				p.Images = append(p.Images, PruneImage{Image: o, Refs: refs})
			}
		}
	}
	slices.SortStableFunc(p.Images, func(x, y PruneImage) int { return strings.Compare(x.Image.Name, y.Image.Name) })
	return p, inv, nil
}

// pruneCandidate is what releasing finished task tr.Task at ReleaseDocker
// removes of its objects: by the rules of sandbox.Cleanup, every
// container (the task container rm -f, those it created rm -f -v), every
// network and labelled volume, the anonymous volumes a container it
// created mounts (rm -v takes them; the task container's are kept), and
// the tags of its built images in its namespace, or their IDs when
// untagged (builtTargets); then the anonymous volumes ledgered names
// (its volume ledger), which removeLedgerVolumes tries after Cleanup.
// Not its images pulled or used (the image step tries those). cleans
// reports whether Cleanup removes anything: only then is the task
// pruned, a ledgered volume alone does not make it one to prune.
func pruneCandidate(tr resource.TaskResources, ledgered map[string]bool) (pt PruneTask, cleans bool) {
	createdMounts := map[string]bool{}
	for _, o := range tr.Objects {
		if o.Kind == resource.KindContainer && !o.Agent {
			for _, m := range o.Mounts {
				createdMounts[m] = true
			}
		}
	}
	for _, o := range tr.Objects {
		switch o.Kind {
		case resource.KindContainer, resource.KindNetwork:
			pt.Objects, cleans = append(pt.Objects, o), true
		case resource.KindVolume:
			switch {
			case !o.Anonymous || createdMounts[o.ID]:
				pt.Objects, cleans = append(pt.Objects, o), true
			case ledgered[o.ID]:
				pt.Objects = append(pt.Objects, o)
			}
		case resource.KindImage:
			if o.Built {
				pt.Built = append(pt.Built, builtTargets(o, tr.Task.SandboxID)...)
			}
		}
	}
	return pt, cleans || len(pt.Built) > 0
}

// runningReason is why a prune leaves a finished task whose containers
// names run, "" when none does.
func runningReason(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return "running container " + names[0] + " carries its Docker tag; stop or remove it first"
	}
	return "running containers " + strings.Join(names, ", ") + " carry its Docker tag; stop or remove them first"
}

// pruneBusy is why a prune leaves finished task t alone, "" if it does
// not: a session of it is live, its gate runs (something may still use
// it), or the sandbox is off and it has no run dir, so that its release
// would not touch Docker (onDocker).
func (a *App) pruneBusy(ctx context.Context, t *model.Task) (string, error) {
	live, err := a.liveCount(ctx, t.ID)
	if err != nil {
		return "", err
	}
	runDir := a.Paths.RunDir(t.Slug)
	switch {
	case live > 0:
		return "it has " + count(live, "live session"), nil
	case sandbox.Alive(runDir):
		return "its gate runs", nil
	case !a.onDocker(t):
		return "the sandbox is off and it has no run dir: atl does not remove what it has on Docker", nil
	}
	return "", nil
}

// sumSizes adds up the sizes of objs that have one (networks have none):
// partial when one is not known.
func sumSizes(objs []resource.Object) (n int64, partial bool) {
	for _, o := range objs {
		switch {
		case o.Kind == resource.KindNetwork:
		case o.Size < 0:
			partial = true
		default:
			n += o.Size
		}
	}
	return n, partial
}

// Confirm reports whether p does anything: then the user confirms it.
func (p *PrunePlan) Confirm() bool { return len(p.Tasks) > 0 || len(p.Images) > 0 }

// NeedsForce is false: the user is asked nothing more.
func (p *PrunePlan) NeedsForce() bool { return false }

// RepoLines are none: a prune touches no repo.
func (p *PrunePlan) RepoLines() []string { return nil }

// Question is what the user is asked to confirm p.
func (p *PrunePlan) Question() string {
	return "Prune what finished tasks left on Docker, and the images no container uses?"
}

// Lines say what p removes: for each task, a line, then one per kind with
// each container (and its state), network, volume and built image, its
// run dir and gate log, and its tmux session killed; what it skips; the
// images tried; and what it keeps.
func (p *PrunePlan) Lines() []string {
	var lines []string
	for _, pt := range p.Tasks {
		line := fmt.Sprintf("task %s (%s), what it has on Docker removed as its status change would", pt.Task.Slug, pt.Task.Status)
		if s := sizeText(pt.Size, pt.Partial); s != "" {
			line += " (" + s + ")"
		}
		lines = append(lines, line+":")
		byKind := map[resource.Kind][]string{}
		for _, o := range pt.Objects {
			name := displayName(o)
			if o.Kind == resource.KindContainer {
				name += " (" + cmpOr(o.State, "state unknown") + ")"
			}
			byKind[o.Kind] = append(byKind[o.Kind], name)
		}
		for _, k := range []resource.Kind{resource.KindContainer, resource.KindNetwork, resource.KindVolume} {
			if names := byKind[k]; len(names) > 0 {
				lines = append(lines, "  remove "+string(k)+"s: "+strings.Join(names, ", "))
			}
		}
		if len(pt.Built) > 0 {
			lines = append(lines, "  remove its built images: "+strings.Join(shortRefs(pt.Built), ", "))
		}
		if len(pt.Files) > 0 {
			lines = append(lines, "  remove its run dir and gate log")
		}
		lines = append(lines, "  kill its tmux session, with every window in it")
	}
	for _, s := range p.Skipped {
		lines = append(lines, fmt.Sprintf("skip task %s (%s): %s", s.Task.Slug, s.Task.Status, s.Reason))
	}
	if len(p.Images) > 0 {
		var names []string
		for _, i := range p.Images {
			if len(i.Refs) == 1 && i.Refs[0] == i.Image.ID {
				names = append(names, i.Image.Name+" ("+shortObjectID(i.Image)+")")
			} else {
				names = append(names, strings.Join(i.Refs, ", "))
			}
		}
		lines = append(lines, "remove the workspace's images no container uses (Docker keeps the others), of "+
			count(len(p.Images), "image")+": "+strings.Join(names, "; "))
	}
	if p.Confirm() {
		lines = append(lines, "keep open tasks' containers, networks and volumes, and every worktree and conversation")
	}
	return lines
}

// cmpOr is s, or else when s is "".
func cmpOr(s, or string) string {
	if s == "" {
		return or
	}
	return s
}

// shortRefs are refs with each image ID among them cut to docker's 12
// digits.
func shortRefs(refs []string) []string {
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = r
		if id, ok := strings.CutPrefix(r, "sha256:"); ok && len(id) > 12 {
			out[i] = id[:12]
		}
	}
	return out
}

// sizeText is a size n: "1.2G", "at least 1.2G" when partial, "" when
// nothing of it is known.
func sizeText(n int64, partial bool) string {
	switch {
	case partial && n == 0:
		return ""
	case partial:
		return "at least " + resource.Bytes(n)
	}
	return resource.Bytes(n)
}

// pruneChanges lists what, found again now (now, from inv), a prune would
// do beyond what p, the plan the user confirmed, says: a task to release
// that p does not have, an object or a built image of one that p does not
// list, an image or a tag p would not remove; and an image of p that the
// workspace's tasks no longer tie its refs to (staleImage). What p has
// that is gone or skipped now is no change.
func (a *App) pruneChanges(ctx context.Context, p, now *PrunePlan, inv resource.Inventory) ([]string, error) {
	var out []string
	add := func(s string) {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	for _, nt := range now.Tasks {
		i := slices.IndexFunc(p.Tasks, func(pt PruneTask) bool { return pt.Task.ID == nt.Task.ID })
		if i < 0 {
			add("task " + nt.Task.Slug + " has something to prune")
			continue
		}
		for _, o := range nt.Objects {
			if !slices.ContainsFunc(p.Tasks[i].Objects, func(x resource.Object) bool { return x.Kind == o.Kind && x.ID == o.ID }) {
				add("task " + nt.Task.Slug + " has " + string(o.Kind) + " " + displayName(o))
			}
		}
		for _, r := range nt.Built {
			if !slices.Contains(p.Tasks[i].Built, r) {
				add("task " + nt.Task.Slug + " has built image " + r)
			}
		}
	}
	for _, ni := range now.Images {
		i := slices.IndexFunc(p.Images, func(pi PruneImage) bool { return pi.Image.ID == ni.Image.ID })
		if i < 0 {
			add("image " + ni.Image.Name + " is there")
			continue
		}
		for _, r := range ni.Refs {
			if !slices.Contains(p.Images[i].Refs, r) {
				add("image " + ni.Image.Name + " has tag " + r)
			}
		}
	}
	for _, pi := range p.Images {
		stale, err := a.staleImage(ctx, inv, pi.Image, pi.Refs, true)
		if err != nil {
			return nil, err
		}
		for _, s := range stale {
			add(s)
		}
	}
	return out, nil
}

// Prune carries out plan p, which the user has confirmed when p.Confirm().
// It refuses the assistant and to run in a task container. The plan is
// made again first: one that would prune anything p does not have, or an
// image p has that is no longer the workspace's (pruneChanges), is
// refused, with nothing done. Then each task of p, under its lock and then
// its launch lock, is checked again (the same status, no running
// container, not busy: pruneBusy) and released at ReleaseDocker with
// EndTmux, its status unchanged; a task that fails is listed as failed
// and the prune goes on. Then each image of p loses p's tags (or its ID)
// still on it, by a plain docker image rm, after the check by full ID (not
// shared, no other workspace's label); Docker's in-use refusal is kept,
// not an error. What p listed is inspected at the end: what is gone is
// Removed, an image still there is Kept with why. Its error joins the
// failures, the result being returned with it.
func (a *App) Prune(ctx context.Context, p *PrunePlan) (*PruneResult, error) {
	if a.ForAssistant {
		return nil, errors.New("the assistant does not prune the tasks' resources; ask the user to")
	}
	if err := outsideSandbox("prune the tasks' resources"); err != nil {
		return nil, err
	}
	now, inv, err := a.planPrune(ctx, false)
	if err != nil {
		return nil, err
	}
	changed, err := a.pruneChanges(ctx, p, now, inv)
	if err != nil {
		return nil, err
	}
	if len(changed) > 0 {
		return nil, fmt.Errorf("changed since the plan (%s): nothing was done; run it again", strings.Join(changed, "; "))
	}
	res := &PruneResult{}
	var errs []error
	fail := func(task string, o *resource.Object, err error) {
		res.Failed = append(res.Failed, PruneFailure{Task: task, Object: o, Err: err})
		errs = append(errs, err)
	}
	removed := map[string]bool{}
	gone := func(o resource.Object) bool {
		key := string(o.Kind) + " " + o.ID
		if removed[key] {
			return true
		}
		if _, err := a.inspectObject(ctx, o); !sandbox.IsNoSuch(err) {
			return false
		}
		removed[key] = true
		res.Removed = append(res.Removed, o)
		if o.Size < 0 {
			res.Partial = true
		} else {
			res.Freed += o.Size
		}
		return true
	}
	for _, pt := range p.Tasks {
		if err := ctx.Err(); err != nil {
			return res, errors.Join(append(errs, err)...)
		}
		skip, err := a.pruneTask(ctx, pt)
		switch {
		case skip != "":
			res.Skipped = append(res.Skipped, PruneSkip{Task: pt.Task, Reason: skip})
			continue
		case err != nil:
			fail(pt.Task.Slug, nil, fmt.Errorf("task %s: %w", pt.Task.Slug, err))
		}
		done := PrunedTask{Task: pt.Task}
		for _, o := range pt.Objects {
			if gone(o) {
				if o.Size < 0 && o.Kind != resource.KindNetwork {
					done.Partial = true
				} else if o.Size > 0 {
					done.Freed += o.Size
				}
			}
		}
		if err == nil {
			res.Tasks = append(res.Tasks, done)
		}
	}
	for _, pi := range p.Images {
		if err := ctx.Err(); err != nil {
			return res, errors.Join(append(errs, err)...)
		}
		o := pi.Image
		kept, err := a.pruneImage(ctx, pi)
		if err != nil {
			fail("", &o, err)
		}
		if !gone(o) && kept != "" {
			res.Kept = append(res.Kept, PruneKept{Object: o, Reason: kept})
		}
	}
	return res, errors.Join(errs...)
}

// pruneTask releases finished task pt.Task at ReleaseDocker, with EndTmux,
// under its lock and then its launch lock, unless it changed since the
// plan (another status), a container of it runs now (sandbox.Running: a
// release would remove it at once) or it is busy now (pruneBusy): then
// skip says why.
func (a *App) pruneTask(ctx context.Context, pt PruneTask) (skip string, err error) {
	unlock, err := a.lockTask(ctx, pt.Task.ID)
	if err != nil {
		return "", err
	}
	defer unlock()
	unlockLaunches, err := a.lockLaunches(ctx, pt.Task.ID)
	if err != nil {
		return "", err
	}
	defer unlockLaunches()
	t, err := a.Store.GetTask(ctx, pt.Task.ID)
	if err != nil {
		return "", err
	}
	if t.Status != pt.Task.Status || openStatus(t.Status) {
		return "it is " + string(t.Status) + " now", nil
	}
	if why, err := a.pruneBusy(ctx, t); err != nil || why != "" {
		return why, err
	}
	running, err := sandbox.Running(ctx, a.docker(), a.sandboxID(t))
	if err != nil {
		return "", fmt.Errorf("list its running containers: %w", err)
	}
	if why := runningReason(running); why != "" {
		return why, nil
	}
	return "", a.release(ctx, t, ReleaseDocker, ReleaseOpts{EndTmux: true}, nil)
}

// pruneImage removes the tags pi.Refs (or the ID) of image pi.Image that
// it still has, once docker inspect of its ID (now) shows it is still the
// workspace's (stillOurs: no shared layer label, no label of another
// sandbox ID than the workspace's tasks'). kept is why the image may still
// be there (a Kept reason), "" when nothing tells.
func (a *App) pruneImage(ctx context.Context, pi PruneImage) (kept string, err error) {
	o := pi.Image
	st, err := a.inspectObject(ctx, o)
	if sandbox.IsNoSuch(err) {
		return "", nil // gone: the release of the task that built it removed it
	}
	if err != nil {
		return "", fmt.Errorf("image %s: %w", o.Name, err)
	}
	if err := a.stillOurs(ctx, resource.Task{}, o, st); err != nil {
		return "", err
	}
	outs, err := a.untag(ctx, o, pi.Refs, st)
	has := map[untagResult]bool{}
	for _, u := range outs {
		has[u.result] = true
	}
	switch {
	case has[untagInUse]:
		kept = KeptInUse
	case has[untagTaggedSince]:
		kept = KeptTaggedSince
	case has[untagUntagged]:
		kept = KeptOtherTags
	case has[untagGone] && len(st.RepoTags) > 0:
		kept = KeptOtherTags
	case has[untagGone]:
		kept = KeptTagGone
	}
	return kept, err
}

// keptText tells of n images kept for reason, in a result's summary.
var keptText = map[string]string{
	KeptInUse:       "%d in use kept",
	KeptOtherTags:   "%d untagged, kept for other tags",
	KeptTaggedSince: "%d tagged since, kept",
	KeptTagGone:     "%d kept, the workspace's tags gone from it",
}

// Summary is r in a line: "pruned 2 tasks (3.4G), removed 5 images, 3 in
// use kept", with the images kept for other reasons, and what was skipped
// and failed.
func (r *PruneResult) Summary() string {
	var parts []string
	if len(r.Tasks) > 0 {
		var n int64
		partial := false
		for _, t := range r.Tasks {
			n += t.Freed
			partial = partial || t.Partial
		}
		s := "pruned " + count(len(r.Tasks), "task")
		if size := sizeText(n, partial); size != "" {
			s += " (" + size + ")"
		}
		parts = append(parts, s)
	}
	images := 0
	for _, o := range r.Removed {
		if o.Kind == resource.KindImage {
			images++
		}
	}
	if images > 0 {
		parts = append(parts, "removed "+count(images, "image"))
	}
	kept := map[string]int{}
	for _, k := range r.Kept {
		kept[k.Reason]++
	}
	for _, reason := range []string{KeptInUse, KeptOtherTags, KeptTaggedSince, KeptTagGone} {
		if kept[reason] > 0 {
			parts = append(parts, fmt.Sprintf(keptText[reason], kept[reason]))
		}
	}
	if len(r.Skipped) > 0 {
		parts = append(parts, fmt.Sprintf("%d skipped", len(r.Skipped)))
	}
	if len(r.Failed) > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", len(r.Failed)))
	}
	if len(parts) == 0 {
		return "nothing pruned"
	}
	return strings.Join(parts, ", ")
}
