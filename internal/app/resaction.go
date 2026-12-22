package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"

	"github.com/andreujuanc/atelier/internal/image"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/resource"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/store"
)

// The actions on single objects of the workspace's inventory
// (docs/resources.md, "CLI" and "Safety rules"): stop and start a
// container a task created, and remove containers, networks, volumes and
// images. Only objects of the inventory are acted on, each checked again
// by its full ID (docker inspect) right before; nothing is ever forced
// (no -f): Docker keeps what is in use, which is told as "in use, kept".

// ResourceOp is an action on objects of the inventory.
type ResourceOp string

// The actions.
const (
	ResourceStop  ResourceOp = "stop"
	ResourceStart ResourceOp = "start"
	ResourceRm    ResourceOp = "rm"
)

// ResourcePlan is what an action on objects of the inventory does, found
// by PlanResource without changing anything; ResourceAction carries it
// out. Like StatusPlan, it is a plan the TUI's confirm dialog and the
// CLI's confirmPlan take: rm is confirmed, stop and start are not.
type ResourcePlan struct {
	Op ResourceOp
	// Objects are the objects acted on, as the inventory has them, each
	// once: containers, then networks, volumes and images.
	Objects []resource.Object
	// Untag has, by image ID, what rm removes of each image: the tags the
	// workspace's tasks tie to it (imageTargets), or its ID when it has
	// none. Docker deletes an image with its last tag.
	Untag map[string][]string
	// tasks are the tasks of Objects, by ID.
	tasks map[int64]resource.Task
}

// PlanResource finds what op does to objs, objects of the workspace's
// inventory (ResolveResource), as a scan made now has them: each must
// still be there, in the same role. It refuses a shared image whatever
// op, and a worktree and the task container (atl suspend, atl res free
// and atl restart take it) for rm; stop and start take only a container
// a task created, and start only one of a task that is not finished (resource.Task.Open:
// active, review, or backlog with a live session). An image rm finds
// no tag of the workspace's in is refused too. It changes nothing.
func (a *App) PlanResource(ctx context.Context, op ResourceOp, objs []resource.Object) (*ResourcePlan, error) {
	switch op {
	case ResourceStop, ResourceStart, ResourceRm:
	default:
		return nil, fmt.Errorf("no resource action %q", op)
	}
	if err := outsideSandbox(string(op) + " a task's Docker objects"); err != nil {
		return nil, err
	}
	if len(objs) == 0 {
		return nil, errors.New("no object named")
	}
	inv, _, err := a.scanNow(ctx)
	if err != nil {
		return nil, err
	}
	p := &ResourcePlan{Op: op, Untag: map[string][]string{}, tasks: map[int64]resource.Task{}}
	seen := map[string]bool{}
	for _, o := range objs {
		if key := string(o.Kind) + " " + o.ID; seen[key] {
			continue
		} else {
			seen[key] = true
		}
		l, ok := locate(inv, o.Kind, o.ID)
		if !ok {
			return nil, fmt.Errorf("no %s %q among the resources of this workspace's tasks (gone, or not the workspace's): %w",
				o.Kind, o.Name, store.ErrNotFound)
		}
		if err := a.checkOp(op, l); err != nil {
			return nil, err
		}
		if op == ResourceRm && o.Kind == resource.KindImage {
			targets := imageTargets(inv, o.ID, false)
			if len(targets) == 0 {
				return nil, fmt.Errorf("image %s: none of its tags (%s) is one this workspace's tasks pulled or built: it is not removed here",
					l.obj.Name, strings.Join(l.obj.Refs, ", "))
			}
			p.Untag[o.ID] = targets
		}
		p.Objects = append(p.Objects, l.obj)
		p.tasks[l.task.ID] = l.task
	}
	sortByKind(p.Objects)
	return p, nil
}

// located is an object of an inventory, with its task (the zero Task for a
// shared image).
type located struct {
	obj    resource.Object
	task   resource.Task
	shared bool
}

// locate finds the object of kind and full ID id in inv: under its first
// task, or among the shared images.
func locate(inv resource.Inventory, kind resource.Kind, id string) (located, bool) {
	for _, tr := range inv.Tasks {
		for _, o := range tr.Objects {
			if o.Kind == kind && o.ID == id {
				return located{obj: o, task: tr.Task}, true
			}
		}
	}
	for _, o := range inv.Shared {
		if o.Kind == kind && o.ID == id {
			return located{obj: o, shared: true}, true
		}
	}
	return located{}, false
}

// checkOp refuses op on l (see PlanResource).
func (a *App) checkOp(op ResourceOp, l located) error {
	o := l.obj
	if l.shared {
		return fmt.Errorf("image %s is a shared image (atl runs its own containers from it): it is not stopped, started or removed here", o.Name)
	}
	if o.Kind == resource.KindContainer && o.Agent {
		atl, slug := a.AtlCommand(), l.task.Slug
		return fmt.Errorf("container %s is task %s's own container: use %s suspend %s, %s res free %s or %s restart %s",
			o.Name, slug, atl, slug, atl, slug, atl, slug)
	}
	switch op {
	case ResourceStop, ResourceStart:
		if o.Kind != resource.KindContainer {
			return fmt.Errorf("%s %s: only a container is stopped or started", o.Kind, o.Name)
		}
		if op == ResourceStart && !l.task.Open() {
			return finishedStart(o.Name, l.task, a.AtlCommand())
		}
	case ResourceRm:
		if o.Kind == resource.KindWorktree {
			return fmt.Errorf("worktree %s of task %s is not removed here: use %s status %s (done or cancelled deletes its worktrees) or %s repo rm %s <repo>",
				o.Name, l.task.Slug, a.AtlCommand(), l.task.Slug, a.AtlCommand(), l.task.Slug)
		}
	}
	return nil
}

// finishedStart is the refusal to start container name of finished task t
// (closed, or in the backlog with no live session: resource.Task.Open).
func finishedStart(name string, t resource.Task, atl string) error {
	return fmt.Errorf("container %s: task %s is finished (%s, no live session), and its containers are not started again (%s res prune removes them)",
		name, t.Slug, t.Status, atl)
}

// kindRank is the order objects are acted on in: containers first, so
// that what they used is free when the rest goes.
var kindRank = map[resource.Kind]int{resource.KindContainer: 0, resource.KindNetwork: 1, resource.KindVolume: 2, resource.KindImage: 3, resource.KindWorktree: 4}

func sortByKind(objs []resource.Object) {
	slices.SortStableFunc(objs, func(a, b resource.Object) int { return cmp.Compare(kindRank[a.Kind], kindRank[b.Kind]) })
}

// scanNow is a scan of the workspace's objects made now (not the App's own
// inventory, which it leaves alone): the inventory, what it could not
// read (incomplete), and docker's error when it cannot be reached.
func (a *App) scanNow(ctx context.Context) (inv resource.Inventory, incomplete, err error) {
	s := resource.NewScanner(a.resourceConfig())
	incomplete = s.Objects(ctx)
	inv = s.Snapshot()
	if inv.Docker != nil {
		return inv, nil, fmt.Errorf("docker cannot be reached: %w", inv.Docker)
	}
	return inv, incomplete, nil
}

// imageTargets is what removing image id of inv takes off it, as
// sandbox.Cleanup takes a task's built images (builtImages): each of its
// tags a ledger row of the workspace's tasks names for this image, and,
// on an image a task built (its label), each tag in that task's
// namespace (sandbox.BuildRepo); its ID when it has no tag at all. Any
// other tag is left: a host image built on a task's image carries the
// task's label too, and a tag the user gave is the user's. Nil when inv
// has no task's image id (a shared image is no task's).
//
// For a prune, a ledger row counts only if a task pulled the image: one a
// task only ran was on the daemon before (the gate has no other way to get
// one than a pull or a build), so it may be the user's own build, which
// nothing brings back. Nil then for an image no task pulled or built.
func imageTargets(inv resource.Inventory, id string, prune bool) []string {
	var refs []string
	ours := map[string]bool{}
	found := false
	counts := func(u resource.ImageRow) bool { return !prune || u.Kind == store.LedgerPulled }
	for _, tr := range inv.Tasks {
		for _, o := range tr.Objects {
			if o.Kind != resource.KindImage || o.ID != id {
				continue
			}
			refs = o.Refs
			found = found || o.Built || slices.ContainsFunc(o.Uses, counts)
			if o.Built {
				for _, r := range builtTargets(o, tr.Task.SandboxID) {
					ours[r] = true
				}
			}
			for _, r := range o.Refs {
				for _, u := range o.Uses {
					if counts(u) && u.Ref != "" && sandbox.SameImage(r, u.Ref) {
						ours[r] = true
					}
				}
			}
		}
	}
	if !found {
		return nil
	}
	if len(refs) == 0 {
		return []string{id}
	}
	var out []string
	for _, r := range refs {
		if ours[r] {
			out = append(out, r)
		}
	}
	return out
}

// builtTargets is what sandbox.Cleanup (builtImages) removes of image o,
// which the task of sandbox ID sid built (its label): each tag in the
// task's namespace (sandbox.BuildRepo), or the image's ID when it has no
// tag at all. Its other tags are left: a host image built on the task's
// carries its label too.
func builtTargets(o resource.Object, sid string) []string {
	if len(o.Refs) == 0 {
		return []string{o.ID}
	}
	var out []string
	for _, r := range o.Refs {
		if sandbox.BuildRepo(sandbox.ComposeProject(sid), repository(r)) {
			out = append(out, r)
		}
	}
	return out
}

// repository is ref (repository:tag) without its tag.
func repository(ref string) string {
	if i := strings.LastIndexByte(ref, ':'); i > strings.LastIndexByte(ref, '/') {
		return ref[:i]
	}
	return ref
}

// Confirm reports whether the user confirms p first: rm only.
func (p *ResourcePlan) Confirm() bool { return p.Op == ResourceRm }

// NeedsForce is false: nothing here is forced.
func (p *ResourcePlan) NeedsForce() bool { return false }

// RepoLines are none: no repo is touched.
func (p *ResourcePlan) RepoLines() []string { return nil }

// Question is what the user is asked to confirm p.
func (p *ResourcePlan) Question() string {
	if len(p.Objects) == 1 {
		o := p.Objects[0]
		return fmt.Sprintf("%s %s %s?", opVerb(p.Op), o.Kind, displayName(o))
	}
	return fmt.Sprintf("%s these %d objects?", opVerb(p.Op), len(p.Objects))
}

func opVerb(op ResourceOp) string {
	switch op {
	case ResourceStop:
		return "Stop"
	case ResourceStart:
		return "Start"
	}
	return "Remove"
}

// Lines say what p does to each object, a line each, and at rm what Docker
// keeps.
func (p *ResourcePlan) Lines() []string {
	var lines []string
	for _, o := range p.Objects {
		of := ""
		if t, ok := p.tasks[o.TaskID]; ok && t.Slug != "" {
			of = " (task " + t.Slug + ")"
		}
		name := displayName(o)
		switch {
		case p.Op == ResourceStop:
			lines = append(lines, "stop container "+name+of+" (kept)")
		case p.Op == ResourceStart:
			lines = append(lines, "start container "+name+of)
		case o.Kind == resource.KindContainer && o.State == "running":
			lines = append(lines, "stop and remove container "+name+of+", with what was installed in it and its anonymous volumes")
		case o.Kind == resource.KindContainer:
			lines = append(lines, "remove container "+name+of+", with what was installed in it and its anonymous volumes")
		case o.Kind == resource.KindNetwork:
			lines = append(lines, "remove network "+name+of+", its task container disconnected first")
		case o.Kind == resource.KindVolume:
			lines = append(lines, "remove volume "+name+of+" and its data")
		case o.Kind == resource.KindImage:
			targets := p.Untag[o.ID]
			if len(targets) == 1 && targets[0] == o.ID {
				lines = append(lines, "remove image "+name+" ("+shortObjectID(o)+")"+of)
				continue
			}
			line := "untag image " + name + of + ": " + strings.Join(targets, ", ") + "; Docker removes it with its last tag"
			var kept []string
			for _, r := range o.Refs {
				if !slices.Contains(targets, r) {
					kept = append(kept, r)
				}
			}
			if len(kept) > 0 {
				line += " (it keeps " + strings.Join(kept, ", ") + ")"
			}
			lines = append(lines, line)
		}
	}
	if p.Op == ResourceRm {
		lines = append(lines, "nothing is forced: Docker keeps what a container uses")
	}
	return lines
}

// displayName is o's name as a plan or a result shows it: a volume Docker
// named by its first 12 characters.
func displayName(o resource.Object) string {
	if o.Kind == resource.KindVolume && o.Anonymous && len(o.Name) > 12 {
		return o.Name[:12]
	}
	return o.Name
}

// resourceChanges lists what, in inv (a scan made now), p's action would
// do beyond what the user confirmed: an object now in another role
// (another task's, the task container, a shared image), a container p
// removes that runs now when it did not, an image with a tag of the
// workspace's p would not remove; and, for an image rm, one the
// workspace's tasks no longer tie a tag of p to (staleImage). Another
// object p has that is not in inv is left to the check by full ID (gone,
// or no longer the workspace's).
func (a *App) resourceChanges(ctx context.Context, p *ResourcePlan, inv resource.Inventory) ([]string, error) {
	var out []string
	for _, o := range p.Objects {
		name := string(o.Kind) + " " + displayName(o)
		if p.Op == ResourceRm && o.Kind == resource.KindImage {
			stale, err := a.staleImage(ctx, inv, o, p.Untag[o.ID], false)
			if err != nil {
				return nil, err
			}
			out = append(out, stale...)
			continue
		}
		l, ok := locate(inv, o.Kind, o.ID)
		if !ok {
			continue
		}
		switch {
		case l.shared:
			out = append(out, name+" is a shared image now")
		case l.obj.TaskID != o.TaskID:
			out = append(out, name+" is task "+l.task.Slug+"'s now")
		case l.obj.Agent != o.Agent:
			out = append(out, name+" is a task container now")
		case p.Op == ResourceRm && o.Kind == resource.KindContainer && o.State != "running" && l.obj.State == "running":
			out = append(out, name+" runs")
		}
	}
	return out, nil
}

// staleImage lists how image o, which a plan removes refs of (its tags,
// or its ID), no longer holds in inv, a scan made now: the image is no
// task's of the workspace now (shared, reserved, another's label, its
// ledger rows gone: not in inv, or not under a task) though it is still
// on the daemon; one of refs is no longer the workspace's to remove (its
// ledger row gone, or not on the image); the workspace has a tag on it
// refs does not have. An image gone from the daemon is no change: its
// removal tells it as already gone. prune: as in imageTargets.
func (a *App) staleImage(ctx context.Context, inv resource.Inventory, o resource.Object, refs []string, prune bool) ([]string, error) {
	name := "image " + displayName(o)
	l, ok := locate(inv, resource.KindImage, o.ID)
	switch {
	case ok && l.shared:
		return []string{name + " is a shared image now"}, nil
	case !ok:
		_, err := a.inspectObject(ctx, o)
		if sandbox.IsNoSuch(err) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		return []string{name + " is no longer the workspace's"}, nil
	}
	now := imageTargets(inv, o.ID, prune)
	var out []string
	for _, r := range refs {
		if !slices.Contains(now, r) {
			out = append(out, name+": "+r+" is no longer the workspace's to remove")
		}
	}
	for _, r := range now {
		if !slices.Contains(refs, r) {
			out = append(out, name+" has tag "+r)
		}
	}
	return out, nil
}

// ResourceAction carries out plan p, which the user has confirmed when
// p.Confirm(). It refuses the assistant and to run in a task container. A
// scan made now must find no change p does not have (resourceChanges):
// else nothing is done. Then each object of p, in turn, is inspected by
// its full ID and acted on only if it is still the same task's in the same
// role (sandbox labels; a volume as ownVolume; an image not shared, and
// with no other workspace's label): stop and start (the task's gate
// started first when the sandbox is on and its run dir is there); rm
// stops a running container first, then docker rm -v; a network has the
// task container disconnected first, then docker network rm; docker volume
// rm; an image loses only p.Untag's tags (or its ID), each still on it.
// Never -f. Docker's in-use refusal is told as "in use, kept" and one gone
// as "already gone": neither is an error. It returns a line per object;
// the errors, joined, are those of objects whose action failed or was
// refused, the others going on.
func (a *App) ResourceAction(ctx context.Context, p *ResourcePlan) (string, error) {
	if a.ForAssistant {
		return "", errors.New("the assistant does not stop, start or remove a task's Docker objects; ask the user to")
	}
	if err := outsideSandbox(string(p.Op) + " a task's Docker objects"); err != nil {
		return "", err
	}
	inv, _, err := a.scanNow(ctx)
	if err != nil {
		return "", err
	}
	changed, err := a.resourceChanges(ctx, p, inv)
	if err != nil {
		return "", err
	}
	if len(changed) > 0 {
		return "", fmt.Errorf("changed since the plan (%s): nothing was done; run it again", strings.Join(changed, "; "))
	}
	var lines []string
	var errs []error
	for _, o := range p.Objects {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		got, err := a.act(ctx, p, inv, o)
		lines = append(lines, got...)
		if err != nil {
			errs = append(errs, err)
		}
	}
	return strings.Join(lines, "\n"), errors.Join(errs...)
}

// act carries out p's action on o, inv being the scan made now.
func (a *App) act(ctx context.Context, p *ResourcePlan, inv resource.Inventory, o resource.Object) ([]string, error) {
	name := string(o.Kind) + " " + displayName(o)
	st, err := a.inspectObject(ctx, o)
	if sandbox.IsNoSuch(err) {
		return []string{name + ": already gone"}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if err := a.stillOurs(ctx, p.tasks[o.TaskID], o, st); err != nil {
		return nil, err
	}
	run := a.docker()
	gone := func(err error) bool { return sandbox.IsNoSuch(err) }
	switch o.Kind {
	case resource.KindContainer:
		switch p.Op {
		case ResourceStop:
			if !st.State.Running {
				return []string{name + ": not running"}, nil
			}
			if _, err := run(ctx, "stop", o.ID); gone(err) {
				return []string{name + ": already gone"}, nil
			} else if err != nil {
				return nil, fmt.Errorf("stop %s: %w", name, err)
			}
			return []string{"stopped " + name}, nil
		case ResourceStart:
			if st.State.Running {
				return []string{name + ": already running"}, nil
			}
			return a.startContainer(ctx, o, name)
		}
		verb := "removed "
		if st.State.Running {
			if _, err := run(ctx, "stop", o.ID); gone(err) {
				return []string{name + ": already gone"}, nil
			} else if err != nil {
				return nil, fmt.Errorf("stop %s: %w", name, err)
			}
			verb = "stopped and removed "
		}
		if _, err := run(ctx, "rm", "-v", o.ID); gone(err) {
			return []string{name + ": already gone"}, nil
		} else if err != nil {
			return nil, fmt.Errorf("remove %s: %w", name, err)
		}
		return []string{verb + name}, nil
	case resource.KindNetwork:
		if agent := agentOf(inv, o.TaskID); agent != "" {
			if _, connected := st.Containers[agent]; connected {
				if _, err := run(ctx, "network", "disconnect", o.ID, agent); err != nil && !gone(err) {
					return nil, fmt.Errorf("%s: disconnect the task container: %w", name, err)
				}
			}
		}
		_, err := run(ctx, "network", "rm", o.ID)
		return removedLine(name, err)
	case resource.KindVolume:
		_, err := run(ctx, "volume", "rm", o.ID)
		return removedLine(name, err)
	case resource.KindImage:
		outs, err := a.untag(ctx, o, p.Untag[o.ID], st)
		return untagLines(o, outs), err
	}
	return nil, fmt.Errorf("%s: no action on a %s", name, o.Kind)
}

// removedLine tells of a docker rm of the object name: removed, already
// gone, in use and kept (a skip, not an error), or its error.
func removedLine(name string, err error) ([]string, error) {
	switch {
	case err == nil:
		return []string{"removed " + name}, nil
	case sandbox.IsNoSuch(err):
		return []string{name + ": already gone"}, nil
	case sandbox.IsInUse(err):
		return []string{name + ": in use, kept"}, nil
	}
	return nil, fmt.Errorf("remove %s: %w", name, err)
}

// untagResult is what became of a ref untag removes from an image.
type untagResult int

const (
	untagDeleted     untagResult = iota // removed, and Docker deleted the image with it
	untagUntagged                       // removed; the image keeps other tags
	untagInUse                          // Docker refused: a container uses the image
	untagGone                           // the tag was no longer on the image, or the image was gone
	untagTaggedSince                    // the ref is the ID of an image that has a tag since: kept
)

// untagOutcome is what became of ref.
type untagOutcome struct {
	ref    string
	result untagResult
}

// untag removes refs of image o, st being what docker inspect told of it
// just now: each tag only if the image still has it, its ID only if it
// still has no tag. Docker deletes the image with its last tag. Between
// the inspect and docker image rm <tag> the tag may move to another image
// (a pull or a build elsewhere), and docker image rm would then untag that
// one: Docker has no removal of a tag only from a given image, and the
// window is that of one call.
func (a *App) untag(ctx context.Context, o resource.Object, refs []string, st objectState) ([]untagOutcome, error) {
	var outs []untagOutcome
	var errs []error
	for _, r := range refs {
		if r == o.ID {
			if len(st.RepoTags) > 0 {
				outs = append(outs, untagOutcome{r, untagTaggedSince})
				continue
			}
		} else if !slices.ContainsFunc(st.RepoTags, func(t string) bool { return t == r || sandbox.SameImage(t, r) }) {
			outs = append(outs, untagOutcome{r, untagGone})
			continue
		}
		out, err := a.docker()(ctx, "image", "rm", r)
		switch {
		case err == nil && strings.Contains(out, "Deleted:"):
			outs = append(outs, untagOutcome{r, untagDeleted})
		case err == nil:
			outs = append(outs, untagOutcome{r, untagUntagged})
		case sandbox.IsNoSuch(err):
			outs = append(outs, untagOutcome{r, untagGone})
		case sandbox.IsInUse(err):
			outs = append(outs, untagOutcome{r, untagInUse})
		default:
			errs = append(errs, fmt.Errorf("remove image %s (%s): %w", o.Name, r, err))
		}
	}
	return outs, errors.Join(errs...)
}

// untagLines tell what became of each ref of image o (untag), a line each.
func untagLines(o resource.Object, outs []untagOutcome) []string {
	name := "image " + o.Name
	var lines []string
	for _, u := range outs {
		switch u.result {
		case untagDeleted:
			lines = append(lines, "removed "+name+" ("+u.ref+")")
		case untagUntagged:
			lines = append(lines, "untagged "+u.ref)
		case untagInUse:
			lines = append(lines, name+": in use, kept")
		case untagGone:
			lines = append(lines, name+": "+u.ref+" already gone")
		case untagTaggedSince:
			lines = append(lines, name+": tagged since, kept")
		}
	}
	return lines
}

// startContainer starts container o of an open task, the task's gate
// first when the sandbox is on and the task's run dir is there (a
// container the task created may use the gate's socket), under the task's
// launch lock, held as a launch holds it: no release runs meanwhile.
func (a *App) startContainer(ctx context.Context, o resource.Object, name string) ([]string, error) {
	unlock, err := a.launchLock(ctx, o.TaskID, syscall.LOCK_SH)
	if err != nil {
		return nil, err
	}
	defer unlock()
	t, err := a.Store.GetTask(ctx, o.TaskID)
	if err != nil {
		return nil, err
	}
	live, err := a.liveCount(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	if rt := (resource.Task{Slug: t.Slug, Status: t.Status, Live: live}); !rt.Open() {
		return nil, finishedStart(name, rt, a.AtlCommand())
	}
	if runDir := a.Paths.RunDir(t.Slug); a.Sandbox != nil && fileExists(runDir) {
		startGate := a.StartGate
		if startGate == nil {
			startGate = sandbox.Start
		}
		if err := startGate(a.AtlBin, t.Slug, t.ID, runDir, a.gateLog(t), a.Sandbox.Mounts); err != nil {
			return nil, fmt.Errorf("%s: start the task's gate: %w", name, err)
		}
	}
	if _, err := a.docker()(ctx, "start", o.ID); sandbox.IsNoSuch(err) {
		return []string{name + ": already gone"}, nil
	} else if err != nil {
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	return []string{"started " + name}, nil
}

// liveCount is how many sessions of task id are in a live state in the
// database, as the inventory counts them (resource.Task.Live).
func (a *App) liveCount(ctx context.Context, id int64) (int, error) {
	sessions, err := a.Store.ListSessions(ctx, id)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, s := range sessions {
		if s.State.Live() {
			n++
		}
	}
	return n, nil
}

// agentOf is the full ID of the task container of task id in inv, "" if
// it has none.
func agentOf(inv resource.Inventory, id int64) string {
	for _, tr := range inv.Tasks {
		if tr.Task.ID != id {
			continue
		}
		for _, o := range tr.Objects {
			if o.Kind == resource.KindContainer && o.Agent {
				return o.ID
			}
		}
	}
	return ""
}

// objectState is what docker inspect tells of an object right before an
// action on it.
type objectState struct {
	ID    string `json:"Id"`
	Name  string `json:"Name"`
	State struct {
		Running bool `json:"Running"`
	} `json:"State"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	Labels     map[string]string          `json:"Labels"`
	RepoTags   []string                   `json:"RepoTags"`
	Containers map[string]json.RawMessage `json:"Containers"`
}

// labels are the object's labels: a container's and an image's are in
// its config.
func (s objectState) labels(kind resource.Kind) map[string]string {
	if kind == resource.KindContainer || kind == resource.KindImage {
		return s.Config.Labels
	}
	return s.Labels
}

// inspectObject runs docker inspect of o by its full ID (a volume by its
// name): docker's "No such" error when it is gone.
func (a *App) inspectObject(ctx context.Context, o resource.Object) (objectState, error) {
	var st objectState
	out, err := a.docker()(ctx, string(o.Kind), "inspect", "--format", "{{json .}}", o.ID)
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &st); err != nil {
		return st, fmt.Errorf("docker %s inspect: unexpected answer", o.Kind)
	}
	got := st.ID
	if o.Kind == resource.KindVolume {
		got = st.Name
	}
	if got != o.ID {
		return st, fmt.Errorf("docker %s inspect %s: it answered for %s", o.Kind, o.ID, got)
	}
	return st, nil
}

// stillOurs checks, from what docker inspect told of o just now (st), that
// o is still task t's in the role the inventory gave it: a container with
// t's atelier.task label (one a task created; the task container is never
// acted on here), a network with it, a volume as a release takes it
// (ownVolume: t's label, or none and a name Docker made up), an image with
// no shared layer label and no label of a sandbox ID other than the
// workspace's tasks'. Otherwise it is refused, as left alone.
func (a *App) stillOurs(ctx context.Context, t resource.Task, o resource.Object, st objectState) error {
	name := string(o.Kind) + " " + displayName(o)
	labels := st.labels(o.Kind)
	refuse := func(why string) error {
		return fmt.Errorf("%s %s: left as it is", name, why)
	}
	switch o.Kind {
	case resource.KindContainer, resource.KindNetwork:
		if v, ok := labels[sandbox.LabelTask]; !ok || t.SandboxID == "" || v != t.SandboxID {
			return refuse("is no longer task " + t.Slug + "'s")
		}
	case resource.KindVolume:
		if t.SandboxID == "" || !ownVolume(o.ID, labels, t.SandboxID) {
			return refuse("is no longer task " + t.Slug + "'s")
		}
	case resource.KindImage:
		if labels[image.TaskLayerLabel] == "1" {
			return refuse("is a shared image")
		}
		if v, ok := labels[sandbox.LabelTask]; ok {
			sids, err := a.sandboxIDs(ctx)
			if err != nil {
				return err
			}
			if !sids[v] {
				return refuse("carries another task's label")
			}
		}
	default:
		return refuse("is not a Docker object")
	}
	return nil
}

// sandboxIDs are the sandbox IDs of every task of the workspace.
func (a *App) sandboxIDs(ctx context.Context) (map[string]bool, error) {
	tasks, err := a.Store.ListTasks(ctx)
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for i := range tasks {
		ids[a.sandboxID(&tasks[i])] = true
	}
	return ids, nil
}

// openStatus reports whether a task of status s is one whose objects prune
// never touches (active, review).
func openStatus(s model.Status) bool { return s == model.StatusActive || s == model.StatusReview }
