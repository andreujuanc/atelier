package resource

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/andreujuanc/atelier/internal/image"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// RawObject is a Docker object as a scan read it, with its labels, before
// attribution (TaskID, Agent and the sizes of Disk unset).
type RawObject struct {
	Object
	Labels map[string]string
}

// Measure is a size measured by a disk pass.
type Measure struct {
	Size    int64
	Partial bool // DirSize could not read all of it: Size is a lower bound
	At      time.Time
}

// Raw is what the scans read, before attribution: Attribute makes an
// Inventory of it, without I/O.
type Raw struct {
	// Objects are the containers, networks, volumes and images that may be
	// the workspace's: those with a label of one of its sandbox IDs, those
	// the ledger or a container's mounts name, and the images the shared
	// names and the containers name. Attribute decides.
	Objects []RawObject
	Stats   map[string]Stats // the running containers', by full ID
	// Worktrees tells, by path, whether a task's worktree was there at the
	// last object scan.
	Worktrees map[string]bool
	// Containers are the writable layers of the last disk pass, by
	// container ID (docker system df may shorten it to 12 digits); Volumes
	// the volumes' sizes, by name; Du the worktrees', by path.
	Containers, Volumes, Du map[string]Measure
	NCPU                    int
	MemTotal                int64
	Sandbox                 bool
	Docker                  error
	// ContainersErr is why the containers may not all be known (one of
	// their listings or inspections failed or could not be read): the
	// markers are then not derived. ImagesErr is why no image is
	// attributed (the reserved names could not be read, so any image may
	// be a shared one).
	ContainersErr, ImagesErr   error
	ObjectsAt, StatsAt, DiskAt time.Time
}

// sharedNames are the images atl runs its own containers from, by
// repository (any tag): its task image (and every workspace's own, which
// sandbox.AtlImage tells), the box image, and the base image, built or
// pulled.
var sharedNames = []string{sandbox.BoxImage, sandbox.BaseImage, image.Repository}

// containerTask returns the sandbox ID container labels map it to, and
// whether it is the task container: atelier.task=<id> for a container a
// task created (whatever its atelier.agent, which it may take over from its
// image), else atelier.agent=<id> (the rule of sandbox.Agent).
func containerTask(labels map[string]string) (id string, agent bool) {
	if id, ok := labels[sandbox.LabelTask]; ok {
		return id, false
	}
	if id := labels[sandbox.LabelAgent]; id != "" {
		return id, true
	}
	return "", false
}

// Attribute attributes raw's objects to tasks, groups the tasks and adds
// them up (docs/resources.md, "Attribution model"):
//
//   - a container, network or volume whose atelier.task label is the
//     sandbox ID of one of tasks is that task's; a container with no
//     atelier.task label, by its atelier.agent label, is its task
//     container. A label of another ID hides the object;
//   - a volume with no atelier.task label that Docker made up for a
//     container (anonymousVolume) is the task's of a container that mounts
//     it, else of a volume ledger row. A named one is no task's: a host
//     container made from a task's image takes over its label and may
//     mount the user's own volumes;
//   - an image with a shared name (sharedNames, the workspace's own task
//     image, reserved, or image.TaskLayerLabel), in its tags or in the ref
//     of a ledger row for its ID, goes to Shared if a container or a
//     ledger row of the workspace uses it, or if reserved names it (the
//     workspace's own names); it is no task's;
//   - an image with an atelier.task label of another ID is no task's,
//     whatever the ledger says;
//   - any other image is the task's whose atelier.task label it carries
//     (Built), and of every task with a ledger row for its ID. A row with
//     a ref only names no image: whatever has that tag now may be
//     another. An image under several tasks is one Object under each;
//     Total counts it once;
//   - no image at all when ImagesErr is set.
//   - a worktree of a task is its own if it was there.
//
// Everything else is left out. A task is in GroupTask when it is active or
// in review (or in the backlog with a live session) and has objects; in
// GroupFinished when it is closed, or in the backlog with no live session,
// and still has Docker objects that carry its labels; otherwise it is not
// shown. The markers (Rest) are derived for GroupTask only, and only when
// every container was known (Docker reached, no ContainersErr): a missing
// one would make a task look suspended or freed.
func Attribute(raw Raw, tasks []Task, images []ImageRow, volumes []VolumeRow, reserved []string) Inventory {
	inv := Inventory{
		Sandbox: raw.Sandbox, Docker: raw.Docker,
		ObjectsAt: raw.ObjectsAt, StatsAt: raw.StatsAt, DiskAt: raw.DiskAt,
	}
	bySandbox := map[string]int{} // sandbox ID → index in tasks
	byTask := map[int64]int{}     // task ID → index in tasks
	for i, t := range tasks {
		if t.SandboxID != "" {
			bySandbox[t.SandboxID] = i
		}
		byTask[t.ID] = i
	}
	objs := make([][]Object, len(tasks))
	labelled := make([]bool, len(tasks)) // has a Docker object that carries its label

	mountedBy := map[string]int{} // volume name → task index, by an attributed container's mounts
	usedImages := map[string]bool{}
	for _, r := range raw.Objects {
		if r.Kind != KindContainer {
			continue
		}
		id, agent := containerTask(r.Labels)
		i, ok := bySandbox[id]
		if !ok {
			continue
		}
		o := r.Object
		o.TaskID, o.Agent = tasks[i].ID, agent
		o.Stats = nil
		if s, ok := raw.Stats[o.ID]; ok && o.State == "running" {
			o.Stats = &s
		}
		o.Size, o.SizeAt = -1, time.Time{}
		if m, ok := containerMeasure(raw.Containers, o.ID); ok {
			o.Size, o.SizeAt = m.Size, m.At
		}
		usedImages[o.ImageID] = true
		for _, v := range o.Mounts {
			if _, ok := mountedBy[v]; !ok {
				mountedBy[v] = i
			}
		}
		objs[i], labelled[i] = append(objs[i], o), true
	}
	ledgered := map[string]int{} // volume name → task index, by the ledger
	for _, v := range volumes {
		if i, ok := byTask[v.TaskID]; ok {
			if _, ok := ledgered[v.Name]; !ok {
				ledgered[v.Name] = i
			}
		}
	}
	for _, r := range raw.Objects {
		switch r.Kind {
		case KindNetwork:
			if i, ok := bySandbox[r.Labels[sandbox.LabelTask]]; ok {
				o := r.Object
				o.TaskID = tasks[i].ID
				objs[i], labelled[i] = append(objs[i], o), true
			}
		case KindVolume:
			o := r.Object
			var i int
			if id, ok := r.Labels[sandbox.LabelTask]; ok {
				if i, ok = bySandbox[id]; !ok {
					continue
				}
				labelled[i], o.Anonymous = true, false
			} else if !anonymousVolume(o.ID, r.Labels) {
				continue // a named volume without the label is no task's, whoever mounts it
			} else if j, ok := mountedBy[o.ID]; ok {
				i, o.Anonymous = j, true
			} else if j, ok := ledgered[o.ID]; ok {
				i, o.Anonymous = j, true
			} else {
				continue
			}
			o.TaskID = tasks[i].ID
			o.Size, o.SizeAt = -1, time.Time{}
			if m, ok := raw.Volumes[o.ID]; ok {
				o.Size, o.SizeAt = m.Size, m.At
			}
			objs[i] = append(objs[i], o)
		}
	}

	seen := map[string]bool{}
	for _, r := range raw.Objects {
		if r.Kind != KindImage || seen[r.ID] || raw.ImagesErr != nil {
			continue
		}
		seen[r.ID] = true
		var uses []ImageRow
		knownAs := slices.Clone(r.Refs) // its tags, and the refs the ledger knew it by
		for _, u := range images {
			if u.ImageID != r.ID {
				continue
			}
			if u.Ref != "" {
				knownAs = append(knownAs, u.Ref)
			}
			if _, ok := byTask[u.TaskID]; ok {
				uses = append(uses, u)
			}
		}
		o := r.Object
		o.Uses = uses
		o.Name = imageName(o.Refs, uses)
		if o.SizeAt.IsZero() && o.Size >= 0 {
			o.SizeAt = raw.ObjectsAt
		}
		if sharedImage(r.Labels, knownAs, reserved) {
			if usedImages[r.ID] || len(uses) > 0 || namedBy(r.Refs, reserved) {
				o.TaskID = 0
				inv.Shared = append(inv.Shared, o)
			}
			continue
		}
		owners := map[int]bool{}
		label, hasLabel := r.Labels[sandbox.LabelTask]
		built, isBuilt := bySandbox[label]
		if hasLabel && !isBuilt {
			continue // another workspace's, or no task's: never ours to remove
		}
		if isBuilt {
			owners[built], labelled[built] = true, true
		}
		for _, u := range uses {
			owners[byTask[u.TaskID]] = true
		}
		for i := range tasks {
			if owners[i] {
				c := o
				c.TaskID, c.Built = tasks[i].ID, isBuilt && i == built
				objs[i] = append(objs[i], c)
			}
		}
	}

	for i, t := range tasks {
		for _, p := range t.Worktrees {
			if !raw.Worktrees[p] {
				continue
			}
			o := Object{Kind: KindWorktree, ID: p, Name: filepath.Base(p), TaskID: t.ID, Size: -1}
			if m, ok := raw.Du[p]; ok {
				o.Size, o.Partial, o.SizeAt = m.Size, m.Partial, m.At
			}
			objs[i] = append(objs[i], o)
		}
	}

	var finished []TaskResources
	for i, t := range tasks {
		tr := TaskResources{Task: t, Objects: objs[i]}
		sortObjects(tr.Objects)
		tr.Summary = summarize(tr.Objects)
		switch {
		case open(t) && len(objs[i]) > 0:
			tr.Group = GroupTask
			if raw.Docker == nil && raw.ContainersErr == nil && !raw.ObjectsAt.IsZero() {
				tr.Rest = rest(t, tr.Summary)
			}
			inv.Tasks = append(inv.Tasks, tr)
		case !open(t) && labelled[i]:
			tr.Group = GroupFinished
			finished = append(finished, tr)
		}
	}
	inv.Tasks = append(inv.Tasks, finished...)
	sortObjects(inv.Shared)
	inv.Total = total(inv, raw)
	return inv
}

// open reports whether t's resources are shown as an open task's: active,
// in review, or in the backlog with a live session (a backlog task with
// none is finished as far as its resources go: its status change removed
// them, or should have).
func open(t Task) bool {
	switch t.Status {
	case model.StatusActive, model.StatusReview:
		return true
	case model.StatusBacklog:
		return t.Live > 0
	}
	return false
}

// rest derives the marker of open task t from its summary.
func rest(t Task, s Summary) Rest {
	switch {
	case t.Live > 0:
		return RestNone
	case s.Containers > 0 && s.Running == 0:
		return RestSuspended
	case s.Containers == 0 && t.Ran:
		return RestFreed
	}
	return RestNone
}

// containerMeasure finds the writable layer of the container of full ID
// id in m, by its ID or the 12-digit prefix docker system df shows.
func containerMeasure(m map[string]Measure, id string) (Measure, bool) {
	if v, ok := m[id]; ok {
		return v, true
	}
	if len(id) > 12 {
		v, ok := m[id[:12]]
		return v, ok
	}
	return Measure{}, false
}

// sharedImage reports whether an image with labels, known as refs (its
// tags, and the refs ledger rows for its ID name: an old copy of a shared
// image has lost its tag), is one atl runs its own containers from: it
// has image.TaskLayerLabel, or a ref in a repository of sharedNames, of a
// workspace's own task image (sandbox.AtlImage, which takes
// sandbox.DefaultImage too), or one of reserved.
func sharedImage(labels map[string]string, refs, reserved []string) bool {
	if labels[image.TaskLayerLabel] == "1" {
		return true
	}
	for _, ref := range refs {
		repo := strings.ToLower(strings.TrimPrefix(familiar(repository(ref)), "library/"))
		if sandbox.AtlImage(repo) || slices.ContainsFunc(sharedNames, func(n string) bool { return sandbox.SameImage(repo, n) }) {
			return true
		}
	}
	return namedBy(refs, reserved)
}

// namedBy reports whether one of refs is one of names, as dockerd reads
// them (sandbox.SameImage).
func namedBy(refs, names []string) bool {
	for _, ref := range refs {
		for _, n := range names {
			if n = strings.TrimSpace(n); n != "" && sandbox.SameImage(ref, n) {
				return true
			}
		}
	}
	return false
}

// imageName is the name an image is shown by: its first tag; with none,
// "<untagged>", and the ref a ledger row knew it by ("<untagged> (was
// postgres:16)"): its tag moved since.
func imageName(refs []string, uses []ImageRow) string {
	if len(refs) > 0 {
		return refs[0]
	}
	for _, u := range uses {
		if u.Ref != "" {
			return "<untagged> (was " + familiar(u.Ref) + ")"
		}
	}
	return "<untagged>"
}

// kindOrder is the order of the kinds in a task's objects.
var kindOrder = map[Kind]int{KindContainer: 0, KindNetwork: 1, KindVolume: 2, KindImage: 3, KindWorktree: 4}

// sortObjects sorts objs by kind, the task container first, then by
// name and ID.
func sortObjects(objs []Object) {
	slices.SortStableFunc(objs, func(a, b Object) int {
		if c := cmp.Compare(kindOrder[a.Kind], kindOrder[b.Kind]); c != 0 {
			return c
		}
		if a.Agent != b.Agent {
			if a.Agent {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
}

// size adds sizes up: -1 once one of them is unknown.
type size struct {
	n       int64
	unknown bool
}

func (s *size) add(n int64) {
	if n < 0 {
		s.unknown = true
	} else {
		s.n += n
	}
}

func (s size) value() int64 {
	if s.unknown {
		return -1
	}
	return s.n
}

// summarize adds up a task's objects.
func summarize(objs []Object) Summary {
	var s Summary
	var vols, disk, free size
	for _, o := range objs {
		measured := false
		switch o.Kind {
		case KindContainer:
			s.Containers++
			if o.State == "running" {
				s.Running++
			}
			if o.Stats != nil {
				s.CPU += o.Stats.CPU
				s.Mem += o.Stats.Mem
			}
			free.add(o.Size)
			measured = true
		case KindVolume:
			s.Volumes++
			vols.add(o.Size)
			measured = true
		case KindImage:
			s.Images++
		case KindWorktree:
			disk.add(o.Size)
			measured = true
		}
		if measured && o.SizeAt.After(s.SizeAt) {
			s.SizeAt = o.SizeAt
		}
	}
	s.VolumeBytes, s.Disk, s.Freeable = vols.value(), disk.value(), free.value()
	return s
}

// total adds up the workspace: each object once (an image under several
// tasks, or Shared, by its ID).
func total(inv Inventory, raw Raw) Total {
	t := Total{Tasks: len(inv.Tasks), NCPU: raw.NCPU, MemTotal: raw.MemTotal}
	seen := map[Kind]map[string]bool{}
	add := func(o Object) {
		if seen[o.Kind] == nil {
			seen[o.Kind] = map[string]bool{}
		}
		if seen[o.Kind][o.ID] {
			return
		}
		seen[o.Kind][o.ID] = true
		if o.Kind == KindContainer {
			t.Containers++
			if o.State == "running" {
				t.Running++
			}
			if o.Stats != nil {
				t.CPU += o.Stats.CPU
				t.Mem += o.Stats.Mem
			}
		}
		if o.Kind == KindNetwork {
			return // no size of its own
		}
		if o.Size < 0 {
			t.Partial = true
		} else {
			t.Disk += o.Size
		}
	}
	for _, tr := range inv.Tasks {
		for _, o := range tr.Objects {
			add(o)
		}
	}
	for _, o := range inv.Shared {
		add(o)
	}
	return t
}

// Open reports whether t's resources are an open task's (GroupTask), not a
// finished one's: active, in review, or in the backlog with a live session.
func (t Task) Open() bool { return open(t) }
