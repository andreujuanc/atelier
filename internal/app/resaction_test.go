package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/resource"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/store"
	"github.com/andreujuanc/atelier/internal/tmux"
)

// actDocker is a resDocker that also carries out, on its objects, what
// changes Docker (stop, start, rm, volume rm, network rm and disconnect,
// image rm) as dockerd does, never forced unless told -f: a volume or an
// image a container uses is refused. It answers the listings and the
// inspect a release at ReleaseDocker runs (sandbox.Agent, sandbox.Cleanup)
// too. Every argv is logged in the resDocker's calls.
type actDocker struct {
	*resDocker
	inUse map[string]bool // networks with active endpoints
}

func (f *actDocker) run(ctx context.Context, args ...string) (string, error) {
	f.mu.Lock()
	out, err, done := f.change(args)
	if done {
		f.calls = append(f.calls, slices.Clone(args))
	}
	f.mu.Unlock()
	if done {
		return out, err
	}
	return f.resDocker.run(ctx, args...)
}

// lineOf is the JSON of an object's inspect line.
func lineOf(o resObj) map[string]any {
	var m map[string]any
	if err := json.Unmarshal([]byte(o.line), &m); err != nil {
		panic(err)
	}
	return m
}

// mountsOf are the names of the volumes container c mounts.
func mountsOf(c resObj) []string {
	var names []string
	ms, _ := lineOf(c)["Mounts"].([]any)
	for _, m := range ms {
		if mm := m.(map[string]any); mm["Type"] == "volume" {
			names = append(names, mm["Name"].(string))
		}
	}
	return names
}

func setRunning(c *resObj, running bool) {
	m := lineOf(*c)
	state := "exited"
	if running {
		state = "running"
	}
	m["State"] = map[string]any{"Status": state, "Running": running}
	c.running, c.line = running, resJSON(m)
}

// filterValue is the value of a --filter label=K=V of args: K, V.
func filterValue(args []string) (string, string) {
	i := slices.Index(args, "--filter")
	if i < 0 {
		return "", ""
	}
	k, v, _ := strings.Cut(strings.TrimPrefix(args[i+1], "label="), "=")
	return k, v
}

// change carries out args on f's objects, if they change Docker or are a
// release's listing: done. f is locked.
func (f *actDocker) change(args []string) (out string, err error, done bool) {
	noSuch := func(kind, ref string) error {
		return errors.New("docker: Error response from daemon: No such " + kind + ": " + ref)
	}
	container := func(id string) int { return slices.IndexFunc(f.containers, func(c resObj) bool { return c.id == id }) }
	used := func(imageID string) string {
		for _, c := range f.containers {
			if lineOf(c)["Image"] == imageID {
				return c.id
			}
		}
		return ""
	}
	mounted := func(name string) bool {
		return slices.ContainsFunc(f.containers, func(c resObj) bool { return slices.Contains(mountsOf(c), name) })
	}
	k, v := filterValue(args)
	switch {
	case args[0] == "stop" || args[0] == "start":
		i := container(args[1])
		if i < 0 {
			return "", noSuch("container", args[1]), true
		}
		setRunning(&f.containers[i], args[0] == "start")
		return args[1], nil, true
	case args[0] == "rm":
		force, vols := slices.Contains(args, "-f"), slices.Contains(args, "-v")
		for _, id := range args[1:] {
			if strings.HasPrefix(id, "-") {
				continue
			}
			i := container(id)
			if i < 0 {
				return "", noSuch("container", id), true
			}
			c := f.containers[i]
			if c.running && !force {
				return "", errors.New("docker rm: Error response from daemon: cannot remove container " + id + ": container is running: stop the container before removing or force remove"), true
			}
			f.containers = slices.Delete(f.containers, i, i+1)
			if vols {
				for _, m := range mountsOf(c) {
					j := slices.IndexFunc(f.volumes, func(v resObj) bool { return v.id == m })
					if j >= 0 && resource.AnonymousVolume(m, f.volumes[j].labels) && !mounted(m) {
						f.volumes = slices.Delete(f.volumes, j, j+1)
					}
				}
			}
		}
		return "", nil, true
	case args[0] == "inspect" && slices.Contains(args, "--type"): // sandbox.Agent
		name := args[len(args)-1]
		for _, c := range f.containers {
			if lineOf(c)["Name"] == "/"+name {
				return fmt.Sprintf("%s %v %s %s", c.id, c.running, lineOf(c)["Image"], resJSON(c.labels)), nil, true
			}
		}
		return "", noSuch("container", name), true
	case args[0] == "ps" && slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "ancestor=") }):
		return "", nil, true
	case args[0] == "ps" && v != "":
		// ps -aq (sandbox.Cleanup): every one's ID; ps --format
		// {{.Names}} (sandbox.Running): the running ones' names.
		all := slices.Contains(args, "-aq")
		var ids []string
		for _, c := range f.containers {
			switch {
			case c.labels[k] != v:
			case all:
				ids = append(ids, c.id)
			case c.running:
				ids = append(ids, strings.TrimPrefix(lineOf(c)["Name"].(string), "/"))
			}
		}
		return strings.Join(ids, "\n"), nil, true
	case args[0] == "container" && args[1] == "inspect" && slices.Contains(args, "--size"):
		var lines []string
		for _, id := range args[5:] {
			if container(id) >= 0 {
				lines = append(lines, id+"\t1000000")
			}
		}
		return strings.Join(lines, "\n"), nil, true
	case (args[0] == "network" || args[0] == "volume") && args[1] == "ls" && v != "":
		objs := f.networks
		if args[0] == "volume" {
			objs = f.volumes
		}
		var ids []string
		for _, o := range objs {
			if o.labels[k] == v {
				ids = append(ids, o.id)
			}
		}
		return strings.Join(ids, "\n"), nil, true
	case args[0] == "image" && args[1] == "ls" && v != "":
		var lines []string
		for _, i := range f.images {
			if i.labels[k] != v {
				continue
			}
			if len(i.refs) == 0 {
				lines = append(lines, i.id+" <none>:<none>")
			}
			for _, r := range i.refs {
				lines = append(lines, i.id+" "+r)
			}
		}
		return strings.Join(lines, "\n"), nil, true
	case args[0] == "volume" && args[1] == "rm":
		for _, name := range args[2:] {
			if name == "-f" {
				continue
			}
			j := slices.IndexFunc(f.volumes, func(v resObj) bool { return v.id == name })
			if j < 0 {
				return "", errors.New("docker volume: Error response from daemon: get " + name + ": no such volume"), true
			}
			if mounted(name) {
				return "", errors.New("docker volume: Error response from daemon: remove " + name + ": volume is in use - [" + resCDB + "]"), true
			}
			f.volumes = slices.Delete(f.volumes, j, j+1)
		}
		return "", nil, true
	case args[0] == "network" && args[1] == "disconnect":
		return "", nil, true
	case args[0] == "network" && args[1] == "rm":
		for _, id := range args[2:] {
			j := slices.IndexFunc(f.networks, func(n resObj) bool { return n.id == id })
			if j < 0 {
				return "", noSuch("network", id), true
			}
			if f.inUse[id] {
				return "", errors.New("docker network: Error response from daemon: error while removing network: network n id " + id + " has active endpoints"), true
			}
			f.networks = slices.Delete(f.networks, j, j+1)
		}
		return "", nil, true
	case args[0] == "image" && args[1] == "rm":
		ref := args[2]
		for j := range f.images {
			img := &f.images[j]
			if img.id == ref {
				if len(img.refs) > 0 {
					return "", errors.New("docker image: Error response from daemon: conflict: unable to delete " + ref + " (must be forced) - image is referenced in multiple repositories"), true
				}
				if c := used(img.id); c != "" {
					return "", errors.New("docker image: Error response from daemon: conflict: unable to delete " + ref + " (must be forced) - image is being used by stopped container " + c), true
				}
				f.images = slices.Delete(f.images, j, j+1)
				return "Deleted: " + ref, nil, true
			}
			k := slices.IndexFunc(img.refs, func(r string) bool { return r == ref || sandbox.SameImage(r, ref) })
			if k < 0 {
				continue
			}
			if c := used(img.id); c != "" && len(img.refs) == 1 {
				return "", errors.New("docker image: Error response from daemon: conflict: unable to remove repository reference \"" + ref + "\" (must force) - container " + c + " is using its referenced image " + img.id), true
			}
			out := "Untagged: " + img.refs[k]
			if len(img.refs) == 1 {
				f.images = slices.Delete(f.images, j, j+1)
				return out + "\nDeleted: " + img.id, nil, true
			}
			*img = resImage(img.id, img.labels, slices.Delete(slices.Clone(img.refs), k, k+1)...)
			return out, nil, true
		}
		return "", noSuch("image", ref), true
	}
	return "", nil, false
}

// resINode is an image alpha pulled that no container runs; resIEta one
// built on the host on one of eta's (its label, no tag of eta's);
// resVAgent an anonymous volume of beta's task container.
var (
	resINode  = "sha256:" + resID("ab")
	resIEta   = "sha256:" + resID("e0")
	resVAgent = resID("be")
)

// changing are the docker commands of calls that change Docker.
func changing(calls [][]string) [][]string {
	var out [][]string
	for _, c := range calls {
		switch cmd := resCmd(c); {
		case cmd == "stop", cmd == "start", cmd == "rm", cmd == "volume rm", cmd == "network rm", cmd == "image rm",
			c[0] == "network" && c[1] == "disconnect":
			out = append(out, c)
		}
	}
	return out
}

// newActFixture is newResFixture with an actDocker.
func newActFixture(t *testing.T) (*resFixture, *actDocker) {
	t.Helper()
	f := newResFixture(t)
	d := &actDocker{resDocker: f.d, inUse: map[string]bool{}}
	f.app.Docker = d.run
	return f, d
}

// mark is how many calls d has made: changingSince(d, mark) are those
// that change Docker made after.
func changingSince(d *actDocker, mark int) [][]string {
	return changing(d.allCalls()[mark:])
}

func argv(args ...string) []string { return args }

// noForce fails t for any argv of calls with -f, but the release's own
// (rm -f of containers and volume rm -f by sandbox.Cleanup, as a status
// change runs them) when allowRelease.
func noForce(t *testing.T, calls [][]string, allowRelease bool) {
	t.Helper()
	for _, c := range calls {
		if !slices.Contains(c, "-f") && !slices.Contains(c, "--force") {
			continue
		}
		if allowRelease && (c[0] == "rm" || (c[0] == "volume" && c[1] == "rm")) {
			continue
		}
		t.Errorf("docker %q is forced", c)
	}
}

// TestResourceStopStart: stop and start a container a task created, by
// its full ID, after an inspect of it, with no question; a container that
// is gone is told as such, and one already in the state is left. The
// task container, any other kind and a shared image are refused, and a
// closed task's container is not started; start starts the task's gate
// first when the sandbox is on. Never -f.
func TestResourceStopStart(t *testing.T) {
	f, d := newActFixture(t)
	ctx := context.Background()
	plan := func(op ResourceOp, ref string, kind resource.Kind) (*ResourcePlan, error) {
		t.Helper()
		o, err := f.app.ResolveResource(ctx, ref, kind)
		if err != nil {
			t.Fatalf("resolve %s: %v", ref, err)
		}
		return f.app.PlanResource(ctx, op, []resource.Object{o})
	}
	act := func(op ResourceOp, ref string, want string, wantCalls ...[]string) {
		t.Helper()
		p, err := plan(op, ref, "")
		if err != nil {
			t.Fatalf("%s %s: %v", op, ref, err)
		}
		if p.Confirm() {
			t.Errorf("%s asks to be confirmed", op)
		}
		mark := d.ncalls()
		out, err := f.app.ResourceAction(ctx, p)
		if err != nil || out != want {
			t.Errorf("%s %s: %q, %v; want %q", op, ref, out, err, want)
		}
		if got := changingSince(d, mark); !slices.EqualFunc(got, wantCalls, slices.Equal) {
			t.Errorf("%s %s ran %q; want %q", op, ref, got, wantCalls)
		}
		var inspected bool
		for _, c := range d.allCalls()[mark:] {
			if slices.Equal(c, argv("container", "inspect", "--format", "{{json .}}", resCDB)) {
				inspected = true
			}
		}
		if !inspected {
			t.Errorf("%s %s: no inspect of its full ID", op, ref)
		}
	}
	act(ResourceStop, "atl_alpha-db-1", "stopped container atl_alpha-db-1", argv("stop", resCDB))
	act(ResourceStop, resCDB[:12], "container atl_alpha-db-1: not running")
	act(ResourceStart, "atl_alpha-db-1", "started container atl_alpha-db-1", argv("start", resCDB))
	act(ResourceStart, "atl_alpha-db-1", "container atl_alpha-db-1: already running")

	// With the sandbox on, the task's gate is started first, if its run dir
	// is there.
	var gates []string
	f.app.Sandbox = &sandbox.Config{Image: "atelier-task"}
	f.app.StartGate = func(_, slug string, _ int64, runDir, _ string, _ []string) error {
		gates = append(gates, slug+" "+runDir)
		return nil
	}
	act(ResourceStop, "atl_alpha-db-1", "stopped container atl_alpha-db-1", argv("stop", resCDB))
	act(ResourceStart, "atl_alpha-db-1", "started container atl_alpha-db-1", argv("start", resCDB))
	if len(gates) != 0 {
		t.Errorf("a gate started without a run dir: %q", gates)
	}
	runDir := f.app.Paths.RunDir("alpha")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	act(ResourceStop, "atl_alpha-db-1", "stopped container atl_alpha-db-1", argv("stop", resCDB))
	act(ResourceStart, "atl_alpha-db-1", "started container atl_alpha-db-1", argv("start", resCDB))
	if !slices.Equal(gates, []string{"alpha " + runDir}) {
		t.Errorf("gates started %q", gates)
	}
	f.app.Sandbox = nil

	// Gone between the plan and the action.
	p, err := plan(ResourceStop, "atl_alpha-db-1", "")
	if err != nil {
		t.Fatal(err)
	}
	d.set(func(d *resDocker) {
		d.containers = slices.DeleteFunc(d.containers, func(c resObj) bool { return c.id == resCDB })
	})
	mark := d.ncalls()
	if out, err := f.app.ResourceAction(ctx, p); err != nil || out != "container atl_alpha-db-1: already gone" {
		t.Errorf("stop of a container gone: %q, %v", out, err)
	}
	if got := changingSince(d, mark); len(got) != 0 {
		t.Errorf("stop of a container gone ran %q", got)
	}

	// Refused: the task container, a volume, a shared image, a finished
	// task's container (start): closed, or in the backlog with no live
	// session.
	delta := &model.Task{Slug: "delta", Title: "delta", Status: model.StatusBacklog, Branch: "atl/delta"}
	if err := f.app.Store.CreateTask(ctx, delta); err != nil {
		t.Fatal(err)
	}
	d.set(func(d *resDocker) {
		d.containers = append(d.containers, resContainer(resID("d1"), "delta-web-1", resIPG, "postgres:16", false,
			map[string]string{sandbox.LabelTask: f.app.sandboxID(delta)}))
	})
	mark = d.ncalls()
	for _, c := range []struct {
		op   ResourceOp
		ref  string
		kind resource.Kind
		want string
	}{
		{ResourceStop, sandbox.ContainerName(f.alphaID), "", "use atl suspend alpha, atl res free alpha or atl restart alpha"},
		{ResourceStart, sandbox.ContainerName(f.alphaID), "", "use atl suspend alpha"},
		{ResourceStop, "atl_alpha_pgdata", "", "only a container is stopped or started"},
		{ResourceStart, "atelier-task", "", "shared image"},
		{ResourceStop, "shop-img", "", "shared image"},
		{ResourceStart, "beta-x", "", "task beta is finished (done, no live session)"},
		{ResourceStart, "delta-web-1", "", "task delta is finished (backlog, no live session)"},
	} {
		if _, err := plan(c.op, c.ref, c.kind); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %s: %v; want %q", c.op, c.ref, err, c.want)
		}
	}
	// What is not the workspace's is never found, nor planned.
	for _, ref := range []string{"other", resCOther, "otherdata", "mydata", "atl_ffffff-app"} {
		if _, err := f.app.ResolveResource(ctx, ref, ""); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s resolves: %v", ref, err)
		}
	}
	if _, err := f.app.PlanResource(ctx, ResourceStop, []resource.Object{{Kind: resource.KindContainer, ID: resCOther, Name: "other"}}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("another workspace's container planned: %v", err)
	}
	// Finished between the plan and the action: checked again under the
	// task's launch lock.
	p, err = plan(ResourceStart, "atl_alpha-shop-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.app.Store.SetTaskStatus(ctx, f.alpha.ID, model.StatusDone); err != nil {
		t.Fatal(err)
	}
	if out, err := f.app.ResourceAction(ctx, p); err == nil || !strings.Contains(err.Error(), "task alpha is finished (done") || out != "" {
		t.Errorf("start once the task is done: %q, %v", out, err)
	}
	if got := changingSince(d, mark); len(got) != 0 {
		t.Errorf("refusals ran %q", got)
	}
	noForce(t, d.allCalls(), false)
}

// TestResourceRm: rm asks first, then removes each object by its full ID
// (a volume by name) after an inspect of it: a running container is
// stopped, then rm -v; a network has the task container disconnected
// first; a volume or an image in use is kept ("in use, kept"), not an
// error; an image loses only the tags the ledger or its task's namespace
// tie to the workspace (or its ID when it has none). A shared image, a
// worktree, the task container, an image with no tag of the workspace's,
// and what is not the workspace's are refused. Never -f.
func TestResourceRm(t *testing.T) {
	f, d := newActFixture(t)
	ctx := context.Background()
	ns := sandbox.ComposeProject(f.betaID)
	agentNet, idle := resID("c5"), resID("c6")
	pgOther := "sha256:" + resID("d7")
	hostImg, taggedBuilt := "sha256:"+resID("e8"), "sha256:"+resID("f9")
	alphaTask := map[string]string{sandbox.LabelTask: f.alphaID}
	betaTask := map[string]string{sandbox.LabelTask: f.betaID}
	d.set(func(d *resDocker) {
		d.networks = []resObj{
			{id: agentNet, labels: alphaTask, line: resJSON(map[string]any{"Id": agentNet, "Name": "atl_alpha_default", "Labels": alphaTask,
				"Containers": map[string]any{resCAgent: map[string]any{}, resCDB: map[string]any{}}})},
			{id: idle, labels: alphaTask, line: resJSON(map[string]any{"Id": idle, "Name": "atl_alpha_idle", "Labels": alphaTask})},
		}
		d.images = append(d.images,
			resImage(pgOther, nil, "postgres:15", "mypg:1"),               // alpha pulled postgres:15; mypg:1 is the user's
			resImage(resINode, nil, "node:20"),                            // alpha pulled it; no container uses it
			resImage(hostImg, betaTask, "myhost:1"),                       // built on beta's image on the host
			resImage(taggedBuilt, betaTask, ns+"-app:latest", "myhost:2"), // beta built it; the host tagged it too
		)
	})
	for _, u := range []store.ImageUse{
		{TaskID: f.alpha.ID, ImageID: pgOther, Ref: "docker.io/library/postgres:15", Kind: store.LedgerPulled},
		{TaskID: f.alpha.ID, ImageID: resINode, Ref: "docker.io/library/node:20", Kind: store.LedgerPulled},
		{TaskID: f.alpha.ID, ImageID: resIPG, Ref: "docker.io/library/postgres:16", Kind: store.LedgerUsed},
	} {
		if err := f.app.Store.RecordImage(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	plan := func(kind resource.Kind, refs ...string) (*ResourcePlan, error) {
		t.Helper()
		var objs []resource.Object
		for _, ref := range refs {
			o, err := f.app.ResolveResource(ctx, ref, kind)
			if err != nil {
				return nil, err
			}
			objs = append(objs, o)
		}
		return f.app.PlanResource(ctx, ResourceRm, objs)
	}
	rm := func(refs []string, wantOut string, wantCalls ...[]string) *ResourcePlan {
		t.Helper()
		p, err := plan("", refs...)
		if err != nil {
			t.Fatalf("rm %q: %v", refs, err)
		}
		if !p.Confirm() || p.NeedsForce() {
			t.Errorf("rm %q: confirm %v, force %v", refs, p.Confirm(), p.NeedsForce())
		}
		mark := d.ncalls()
		out, err := f.app.ResourceAction(ctx, p)
		if err != nil || out != wantOut {
			t.Errorf("rm %q: %q, %v; want %q", refs, out, err, wantOut)
		}
		if got := changingSince(d, mark); !slices.EqualFunc(got, wantCalls, slices.Equal) {
			t.Errorf("rm %q ran %q; want %q", refs, got, wantCalls)
		}
		return p
	}

	// A volume a container uses: kept.
	rm([]string{"atl_alpha_pgdata"}, "volume atl_alpha_pgdata: in use, kept", argv("volume", "rm", "atl_alpha_pgdata"))
	// An image a container uses: kept; postgres:16 is alpha's by the ledger.
	rm([]string{"postgres:16"}, "image postgres:16: in use, kept", argv("image", "rm", "postgres:16"))
	// A container that runs, then the volume it used, in one plan: the
	// container goes first.
	p := rm([]string{"atl_alpha_pgdata", "atl_alpha-db-1"},
		"stopped and removed container atl_alpha-db-1\nremoved volume atl_alpha_pgdata",
		argv("stop", resCDB), argv("rm", "-v", resCDB), argv("volume", "rm", "atl_alpha_pgdata"))
	if lines := strings.Join(p.Lines(), "\n"); !strings.Contains(lines, "stop and remove container atl_alpha-db-1 (task alpha)") ||
		!strings.Contains(lines, "remove volume atl_alpha_pgdata (task alpha) and its data") || p.Question() != "Remove these 2 objects?" {
		t.Errorf("plan:\n%s\n%s", lines, p.Question())
	}
	// A stopped container: rm -v only.
	rm([]string{"atl_alpha-shop-1"}, "removed container atl_alpha-shop-1", argv("rm", "-v", resCShop))
	// A network: the task container disconnected first.
	rm([]string{"atl_alpha_default"}, "removed network atl_alpha_default",
		argv("network", "disconnect", agentNet, resCAgent), argv("network", "rm", agentNet))
	d.set(func(*resDocker) { d.inUse[idle] = true })
	rm([]string{"atl_alpha_idle"}, "network atl_alpha_idle: in use, kept", argv("network", "rm", idle))
	// Images: only the workspace's tags.
	p = rm([]string{"postgres:15"}, "untagged postgres:15", argv("image", "rm", "postgres:15"))
	if lines := strings.Join(p.Lines(), "\n"); !strings.Contains(lines, "untag image postgres:15 (task alpha): postgres:15; Docker removes it with its last tag (it keeps mypg:1)") {
		t.Errorf("plan of postgres:15:\n%s", lines)
	}
	rm([]string{"node:20"}, "removed image node:20 (node:20)", argv("image", "rm", "node:20"))
	// Another workspace's container runs redis:7.
	rm([]string{"redis:7"}, "image redis:7: in use, kept", argv("image", "rm", "redis:7"))
	rm([]string{taggedBuilt}, "untagged "+ns+"-app:latest", argv("image", "rm", ns+"-app:latest"))
	// beta's built image with no tag: by ID; beta's container uses it.
	rm([]string{resIBuilt}, "image <untagged>: in use, kept", argv("image", "rm", resIBuilt))

	// Refused, with nothing run.
	mark := d.ncalls()
	for ref, want := range map[string]string{
		sandbox.ContainerName(f.alphaID): "use atl suspend alpha",
		"atelier-task":                   "shared image",
		"shop-img":                       "shared image",
		"api":                            "use atl status alpha",
		hostImg:                          "none of its tags (myhost:1)",
		"mypg:1":                         "none of its tags",
	} {
		if _, err := plan("", ref); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("rm %s: %v; want %q", ref, err, want)
		}
	}
	for _, ref := range []string{"other", "otherdata", "mydata", resIFor} {
		if _, err := plan("", ref); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("rm %s: %v; want not found", ref, err)
		}
	}
	if got := changingSince(d, mark); len(got) != 0 {
		t.Errorf("refusals ran %q", got)
	}

	// Gone between the plan and the action: already gone.
	p, err := plan("", "beta-y")
	if err != nil {
		t.Fatal(err)
	}
	d.set(func(d *resDocker) {
		d.containers = slices.DeleteFunc(d.containers, func(c resObj) bool { return c.id == resCBeta2 })
	})
	if out, err := f.app.ResourceAction(ctx, p); err != nil || out != "container beta-y: already gone" {
		t.Errorf("rm of a container gone: %q, %v", out, err)
	}
	noForce(t, d.allCalls(), false)
}

// TestResourceRmStale: an action whose plan no longer holds is refused
// with nothing done (a container that runs now, a tag of the
// workspace's the plan did not have); an object that is another task's
// by its full ID now is refused, the others going on.
func TestResourceRmStale(t *testing.T) {
	f, d := newActFixture(t)
	ctx := context.Background()
	resolve := func(ref string) resource.Object {
		t.Helper()
		o, err := f.app.ResolveResource(ctx, ref, "")
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	p, err := f.app.PlanResource(ctx, ResourceRm, []resource.Object{resolve("atl_alpha-shop-1"), resolve("redis:7")})
	if err != nil {
		t.Fatal(err)
	}
	mark := d.ncalls()
	d.set(func(d *resDocker) {
		i := slices.IndexFunc(d.containers, func(c resObj) bool { return c.id == resCShop })
		setRunning(&d.containers[i], true)
	})
	if _, err := f.app.ResourceAction(ctx, p); err == nil || !strings.Contains(err.Error(), "container atl_alpha-shop-1 runs") ||
		!strings.Contains(err.Error(), "nothing was done") {
		t.Errorf("a container that runs since: %v", err)
	}
	d.set(func(d *resDocker) {
		i := slices.IndexFunc(d.containers, func(c resObj) bool { return c.id == resCShop })
		setRunning(&d.containers[i], false)
		i = slices.IndexFunc(d.images, func(o resObj) bool { return o.id == resIRedis })
		d.images[i] = resImage(resIRedis, nil, "redis:7", "redis:7.2")
	})
	if err := f.app.Store.RecordImage(ctx, store.ImageUse{TaskID: f.alpha.ID, ImageID: resIRedis, Ref: "docker.io/library/redis:7.2", Kind: store.LedgerPulled}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.ResourceAction(ctx, p); err == nil || !strings.Contains(err.Error(), "image redis:7 has tag redis:7.2") {
		t.Errorf("a tag of the workspace's since: %v", err)
	}
	if got := changingSince(d, mark); len(got) != 0 {
		t.Errorf("a stale plan ran %q", got)
	}

	// A volume that carries another task's label now: refused by its
	// check, the container still removed.
	p, err = f.app.PlanResource(ctx, ResourceRm, []resource.Object{resolve("atl_alpha_pgdata"), resolve("atl_alpha-shop-1")})
	if err != nil {
		t.Fatal(err)
	}
	d.set(func(d *resDocker) {
		i := slices.IndexFunc(d.volumes, func(v resObj) bool { return v.id == "atl_alpha_pgdata" })
		d.volumes[i] = resVolume("atl_alpha_pgdata", map[string]string{sandbox.LabelTask: "other-ffffff"})
	})
	mark = d.ncalls()
	out, err := f.app.ResourceAction(ctx, p)
	if err == nil || !strings.Contains(err.Error(), "volume atl_alpha_pgdata is no longer task alpha's: left as it is") ||
		out != "removed container atl_alpha-shop-1" {
		t.Errorf("a volume relabelled: %q, %v", out, err)
	}
	if got := changingSince(d, mark); !slices.EqualFunc(got, [][]string{argv("rm", "-v", resCShop)}, slices.Equal) {
		t.Errorf("ran %q", got)
	}
	noForce(t, d.allCalls(), false)
}

// staleImageCases change, after a plan that removes node:20 (alpha
// pulled it; no container runs it) and redis:7, what makes the plan no
// longer hold for an image, and say what the refusal tells: the image is
// another workspace's now (hidden), a shared one (a project's image), or
// its tag is no longer one the ledger ties to it.
var staleImageCases = []struct {
	name   string
	change func(t *testing.T, f *resFixture, d *actDocker)
	want   string
}{
	{"hidden", func(t *testing.T, f *resFixture, d *actDocker) {
		d.set(func(d *resDocker) {
			i := slices.IndexFunc(d.images, func(o resObj) bool { return o.id == resINode })
			d.images[i] = resImage(resINode, map[string]string{sandbox.LabelTask: "other-ffffff"}, "node:20")
		})
	}, "image node:20 is no longer the workspace's"},
	{"shared", func(t *testing.T, f *resFixture, d *actDocker) {
		if err := os.WriteFile(f.app.Paths.ProjectFile("cache"), []byte("image = \"redis:7\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}, "image redis:7 is a shared image now"},
	{"retagged", func(t *testing.T, f *resFixture, d *actDocker) {
		d.set(func(d *resDocker) {
			i := slices.IndexFunc(d.images, func(o resObj) bool { return o.id == resINode })
			d.images[i] = resImage(resINode, nil, "node:21")
		})
	}, "image node:20: node:20 is no longer the workspace's to remove"},
}

// addNode gives f the image node:20, which alpha pulled and no container
// runs.
func addNode(t *testing.T, f *resFixture, d *actDocker) {
	t.Helper()
	d.set(func(d *resDocker) { d.images = append(d.images, resImage(resINode, nil, "node:20")) })
	if err := f.app.Store.RecordImage(context.Background(), store.ImageUse{TaskID: f.alpha.ID, ImageID: resINode,
		Ref: "docker.io/library/node:20", Kind: store.LedgerPulled}); err != nil {
		t.Fatal(err)
	}
}

// TestResourceRmStaleImage: an image rm whose image is no longer the
// workspace's as the plan had it is refused with nothing done; one gone
// from the daemon is told as already gone.
func TestResourceRmStaleImage(t *testing.T) {
	ctx := context.Background()
	plan := func(f *resFixture) *ResourcePlan {
		t.Helper()
		var objs []resource.Object
		for _, ref := range []string{"node:20", "redis:7"} {
			o, err := f.app.ResolveResource(ctx, ref, resource.KindImage)
			if err != nil {
				t.Fatal(err)
			}
			objs = append(objs, o)
		}
		p, err := f.app.PlanResource(ctx, ResourceRm, objs)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, c := range staleImageCases {
		f, d := newActFixture(t)
		addNode(t, f, d)
		p := plan(f)
		c.change(t, f, d)
		mark := d.ncalls()
		if _, err := f.app.ResourceAction(ctx, p); err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "nothing was done") {
			t.Errorf("%s: %v; want %q", c.name, err, c.want)
		}
		if got := changingSince(d, mark); len(got) != 0 {
			t.Errorf("%s: ran %q", c.name, got)
		}
	}
	f, d := newActFixture(t)
	addNode(t, f, d)
	p := plan(f)
	d.set(func(d *resDocker) {
		d.images = slices.DeleteFunc(d.images, func(o resObj) bool { return o.id == resINode })
	})
	if out, err := f.app.ResourceAction(ctx, p); err != nil || !strings.HasPrefix(out, "image node:20: already gone\n") {
		t.Errorf("an image gone: %q, %v", out, err)
	}
}

// newPruneFixture is newActFixture with the sandbox on and a tmux server
// of its own, and more tasks: delta (backlog, no session) with a
// container, a volume and a network; eps (done) with a live session, and
// zeta (backlog) whose gate runs, each with a container; eta (done) with
// only an image built on one of its own on the host. beta's task container
// mounts an anonymous volume. alpha also pulled postgres:16, which its
// running container runs, and node:20, which no container runs. beta,
// delta and alpha have a run dir and a gate log.
func newPruneFixture(t *testing.T) (*resFixture, *actDocker, map[string]*model.Task) {
	t.Helper()
	f, d := newActFixture(t)
	ctx := context.Background()
	t.Setenv("TMUX", "")
	sock := fmt.Sprintf("atlprune-%d-%d", os.Getpid(), sockSeq.Add(1))
	t.Cleanup(func() { _ = exec.Command("tmux", "-L", sock, "kill-server").Run() })
	f.app.Tmux = &tmux.Client{Socket: sock}
	f.app.Sandbox = &sandbox.Config{Image: "atelier-task"}
	tasks := map[string]*model.Task{"alpha": f.alpha, "beta": f.beta, "gamma": f.gamma}
	for _, p := range []struct {
		slug   string
		status model.Status
	}{{"delta", model.StatusBacklog}, {"eps", model.StatusDone}, {"zeta", model.StatusBacklog}} {
		task := &model.Task{Slug: p.slug, Title: p.slug, Status: p.status, Branch: "atl/" + p.slug}
		if err := f.app.Store.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		tasks[p.slug] = task
		id := f.app.sandboxID(task)
		labels := map[string]string{sandbox.LabelTask: id}
		d.set(func(d *resDocker) {
			d.containers = append(d.containers, resContainer(resID(fmt.Sprintf("%x", len(d.containers)+0xd0)), p.slug+"-web-1", resIPG, "postgres:16", false, labels))
		})
	}
	if err := f.app.Store.CreateSession(ctx, &model.Session{TaskID: tasks["eps"].ID, State: model.StateIdle}); err != nil {
		t.Fatal(err)
	}
	// eta (done) has only an image built on the host on one of its own:
	// it carries eta's label, with no tag in eta's namespace.
	eta := &model.Task{Slug: "eta", Title: "eta", Status: model.StatusDone, Branch: "atl/eta"}
	if err := f.app.Store.CreateTask(ctx, eta); err != nil {
		t.Fatal(err)
	}
	tasks["eta"] = eta
	deltaID := f.app.sandboxID(tasks["delta"])
	delta := map[string]string{sandbox.LabelTask: deltaID}
	d.set(func(d *resDocker) {
		d.images = append(d.images, resImage(resIEta, map[string]string{sandbox.LabelTask: f.app.sandboxID(eta)}, "myhost:3"))
		// beta's task container mounts an anonymous volume: its rm -f
		// keeps it.
		i := slices.IndexFunc(d.containers, func(c resObj) bool { return c.id == resCBetaAgent })
		d.containers[i] = resContainer(resCBetaAgent, sandbox.ContainerName(f.betaID), resIPlain, "debian:12", false,
			map[string]string{sandbox.LabelAgent: f.betaID}, resVAgent)
		d.volumes = append(d.volumes, resVolume(resVAgent, nil))
		d.volumes = append(d.volumes, resVolume("atl_delta_data", delta))
		d.networks = append(d.networks, resObj{id: resID("ce"), labels: delta, line: resJSON(map[string]any{"Id": resID("ce"), "Name": "atl_delta_default", "Labels": delta})})
		d.images = append(d.images, resImage(resINode, nil, "node:20"))
	})
	for _, u := range []store.ImageUse{
		{TaskID: f.alpha.ID, ImageID: resIPG, Ref: "docker.io/library/postgres:16", Kind: store.LedgerPulled},
		{TaskID: f.alpha.ID, ImageID: resINode, Ref: "docker.io/library/node:20", Kind: store.LedgerPulled},
	} {
		if err := f.app.Store.RecordImage(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	for _, slug := range []string{"alpha", "beta", "delta"} {
		task := tasks[slug]
		if err := os.MkdirAll(f.app.Paths.RunDir(slug), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.app.Paths.RunDir(slug), "task"), []byte(slug+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(f.app.Paths.StateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.app.gateLog(task), []byte("log\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// zeta's gate answers on its socket.
	runDir := f.app.Paths.RunDir("zeta")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", sandbox.SocketPath(runDir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	return f, d, tasks
}

// TestPrune: a prune releases at ReleaseDocker each finished task with
// Docker objects (beta, done; delta, in the backlog with no session), its
// status unchanged, and removes its run dir and gate log; it skips a
// finished task with a live session (eps) or a running gate (zeta), and
// never touches an open task's containers, networks or volumes (alpha).
// Then each image of the workspace's tasks loses its workspace tags by a
// plain docker image rm: one a container uses is kept, not an error;
// shared images, another workspace's and the user's tags are never tried.
// The plan changes nothing (--dry-run); a plan that no longer holds is
// refused with nothing done.
func TestPrune(t *testing.T) {
	f, d, tasks := newPruneFixture(t)
	ctx := context.Background()
	mark := d.ncalls()
	p, err := f.app.PlanPrune(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := changingSince(d, mark); len(got) != 0 {
		t.Errorf("the plan ran %q", got)
	}
	var planned []string
	for _, pt := range p.Tasks {
		planned = append(planned, pt.Task.Slug)
	}
	if !slices.Equal(sorted(planned), []string{"beta", "delta"}) || !p.Confirm() || p.NeedsForce() {
		t.Fatalf("planned tasks %q, confirm %v", planned, p.Confirm())
	}
	var skipped []string
	for _, s := range p.Skipped {
		skipped = append(skipped, s.Task.Slug+": "+s.Reason)
	}
	if !slices.Equal(sorted(skipped), []string{"eps: it has 1 live session", "zeta: its gate runs"}) {
		t.Errorf("skipped %q", skipped)
	}
	var images []string
	for _, i := range p.Images {
		images = append(images, strings.Join(i.Refs, ","))
	}
	if !slices.Equal(sorted(images), sorted([]string{"node:20", "postgres:16", "redis:7", resIBuilt})) {
		t.Errorf("images %q", images)
	}
	// eta's release would remove nothing: it is no candidate. beta's task
	// container's anonymous volume stays with its rm -f.
	for _, pt := range p.Tasks {
		if slices.ContainsFunc(pt.Objects, func(o resource.Object) bool { return o.ID == resVAgent }) {
			t.Errorf("%s: the task container's anonymous volume is planned", pt.Task.Slug)
		}
	}
	lines := strings.Join(p.Lines(), "\n")
	if strings.Contains(lines, "task eta") {
		t.Errorf("eta, with nothing its release removes, in the plan:\n%s", lines)
	}
	for _, want := range []string{
		"task beta (done), what it has on Docker removed as its status change would (4.8M):\n" +
			"  remove containers: " + sandbox.ContainerName(f.betaID) + " (exited), beta-w (exited), beta-x (exited), beta-y (exited), beta-z (exited)\n" +
			"  remove its built images: 6f6f6f6f6f6f\n" +
			"  remove its run dir and gate log\n" +
			"  kill its tmux session, with every window in it\n",
		"task delta (backlog), what it has on Docker removed as its status change would (at least 977K):\n" +
			"  remove containers: delta-web-1 (exited)\n" +
			"  remove networks: atl_delta_default\n" +
			"  remove volumes: atl_delta_data\n" +
			"  remove its run dir and gate log\n" +
			"  kill its tmux session, with every window in it\n",
		"skip task eps (done): it has 1 live session",
		"skip task zeta (backlog): its gate runs",
		"remove the workspace's images no container uses (Docker keeps the others), of 4 images: <untagged> (6f6f6f6f6f6f); node:20; postgres:16; redis:7",
	} {
		if !strings.Contains(lines, want) {
			t.Errorf("no %q in the plan:\n%s", want, lines)
		}
	}

	// Stale: delta has a container the plan does not.
	d.set(func(d *resDocker) {
		d.containers = append(d.containers, resContainer(resID("dd"), "delta-new", resIPG, "postgres:16", false,
			map[string]string{sandbox.LabelTask: f.app.sandboxID(tasks["delta"])}))
	})
	mark = d.ncalls()
	if _, err := f.app.Prune(ctx, p); err == nil || !strings.Contains(err.Error(), "task delta has container delta-new") ||
		!strings.Contains(err.Error(), "nothing was done") {
		t.Errorf("stale prune: %v", err)
	}
	if got := changingSince(d, mark); len(got) != 0 {
		t.Errorf("a stale prune ran %q", got)
	}
	d.set(func(d *resDocker) {
		d.containers = slices.DeleteFunc(d.containers, func(c resObj) bool { return c.id == resID("dd") })
	})

	alphaObjects := map[string]bool{resCAgent: true, resCDB: true, resCShop: true, resVAnon: true, resVAnon2: true, "atl_alpha_pgdata": true}
	mark = d.ncalls()
	res, err := f.app.Prune(ctx, p)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	calls := d.allCalls()[mark:]
	for _, c := range changing(calls) {
		for _, a := range c {
			if alphaObjects[a] {
				t.Errorf("an open task's object touched: %q", c)
			}
		}
		if resCmd(c) == "image rm" && !slices.Contains([]string{"node:20", "postgres:16", "redis:7", resIBuilt}, c[2]) {
			t.Errorf("not the workspace's image tried: %q", c)
		}
	}
	var tried [][]string
	for _, c := range changing(calls) {
		if resCmd(c) == "image rm" {
			tried = append(tried, c)
		}
	}
	// beta's built image goes with beta's release (sandbox.Cleanup); then
	// the image step tries the ledger's refs.
	want := [][]string{argv("image", "rm", resIBuilt), argv("image", "rm", "node:20"), argv("image", "rm", "postgres:16"), argv("image", "rm", "redis:7")}
	if !slices.EqualFunc(tried, want, slices.Equal) {
		t.Errorf("image rm %q; want %q", tried, want)
	}
	noForce(t, calls, true)

	var pruned []string
	for _, pt := range res.Tasks {
		pruned = append(pruned, pt.Task.Slug)
	}
	if !slices.Equal(sorted(pruned), []string{"beta", "delta"}) || len(res.Failed) != 0 || len(res.Skipped) != 0 {
		t.Errorf("pruned %q, failed %+v, skipped %+v", pruned, res.Failed, res.Skipped)
	}
	if len(res.Kept) != 2 || res.Kept[0].Object.ID != resIPG || res.Kept[1].Object.ID != resIRedis || res.Kept[0].Reason != KeptInUse || res.Kept[1].Reason != KeptInUse {
		t.Errorf("kept %+v", res.Kept)
	}
	if got := res.Summary(); got != "pruned 2 tasks (at least 5.7M), removed 2 images, 2 in use kept" {
		t.Errorf("summary %q", got)
	}
	inv, err := f.app.CollectResources(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"beta", "delta"} {
		if tr, ok := resGroup(inv, tasks[slug].ID); ok {
			t.Errorf("%s still has %+v", slug, tr.Objects)
		}
		if exists(f.app.Paths.RunDir(slug)) || exists(f.app.gateLog(tasks[slug])) {
			t.Errorf("%s's run dir or gate log is left", slug)
		}
	}
	for _, slug := range []string{"eps", "zeta"} {
		if tr, ok := resGroup(inv, tasks[slug].ID); !ok || len(tr.Objects) != 1 {
			t.Errorf("skipped %s: %+v", slug, tr)
		}
	}
	d.set(func(d *resDocker) {
		if !slices.ContainsFunc(d.volumes, func(v resObj) bool { return v.id == resVAgent }) {
			t.Errorf("the task container's anonymous volume is gone")
		}
	})
	alpha, _ := resGroup(inv, f.alpha.ID)
	if got := resIDs(alpha.Objects, resource.KindContainer); !slices.Equal(got, sorted([]string{resCAgent, resCDB, resCShop})) {
		t.Errorf("alpha's containers %q", got)
	}
	if !exists(f.app.Paths.RunDir("alpha")) || !exists(f.app.gateLog(f.alpha)) {
		t.Errorf("alpha's run dir or gate log is gone")
	}
	for slug, want := range map[string]model.Status{"beta": model.StatusDone, "delta": model.StatusBacklog} {
		got, err := f.app.Store.GetTask(ctx, tasks[slug].ID)
		if err != nil || got.Status != want {
			t.Errorf("%s: %v, %v", slug, got.Status, err)
		}
	}

	// No finished task left to prune; the images in use are tried again.
	if p, err = f.app.PlanPrune(ctx); err != nil || len(p.Tasks) != 0 || len(p.Images) != 2 {
		t.Errorf("a second prune: %+v, %v", p, err)
	}
}

// TestPruneRunning: a finished task with a running container (here one
// the user ran on the host from an image built on beta's, which carries
// beta's label) is skipped, its containers left: at the plan, and when
// one runs only once the plan is made, under the task's locks.
func TestPruneRunning(t *testing.T) {
	ctx := context.Background()
	f, d, _ := newPruneFixture(t)
	hostImg := "sha256:" + resID("e8")
	betaLabel := map[string]string{sandbox.LabelTask: f.betaID}
	d.set(func(d *resDocker) {
		d.images = append(d.images, resImage(hostImg, betaLabel, "myhost:1"))
		d.containers = append(d.containers, resContainer(resID("e9"), "host-app", hostImg, "myhost:1", true, betaLabel))
	})
	p, err := f.app.PlanPrune(ctx)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(p.Skipped, func(s PruneSkip) bool { return s.Task.ID == f.beta.ID })
	if i < 0 || p.Skipped[i].Reason != "running container host-app carries its Docker tag; stop or remove it first" ||
		slices.ContainsFunc(p.Tasks, func(pt PruneTask) bool { return pt.Task.ID == f.beta.ID }) {
		t.Fatalf("beta with a running container: skipped %+v", p.Skipped)
	}
	mark := d.ncalls()
	if _, err := f.app.Prune(ctx, p); err != nil {
		t.Fatal(err)
	}
	// Its containers, that is: the image step still tries its built image
	// by a plain docker image rm, which Docker refuses while beta-z uses it.
	betaObjects := map[string]bool{resID("e9"): true, resCBeta: true, resCBeta2: true, resCBeta3: true, resCBeta4: true, resCBetaAgent: true}
	for _, c := range changingSince(d, mark) {
		for _, a := range c {
			if betaObjects[a] {
				t.Errorf("beta's object touched: %q", c)
			}
		}
	}

	// It runs only once the plan is made.
	f, d, _ = newPruneFixture(t)
	if p, err = f.app.PlanPrune(ctx); err != nil || !slices.ContainsFunc(p.Tasks, func(pt PruneTask) bool { return pt.Task.ID == f.beta.ID }) {
		t.Fatalf("plan: %+v, %v", p, err)
	}
	d.set(func(d *resDocker) {
		i := slices.IndexFunc(d.containers, func(c resObj) bool { return c.id == resCBeta })
		setRunning(&d.containers[i], true)
	})
	mark = d.ncalls()
	res, err := f.app.Prune(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(res.Skipped, func(s PruneSkip) bool { return s.Task.ID == f.beta.ID }); i < 0 ||
		res.Skipped[i].Reason != "running container beta-x carries its Docker tag; stop or remove it first" {
		t.Errorf("skipped %+v", res.Skipped)
	}
	for _, c := range changingSince(d, mark) {
		for _, a := range c {
			if betaObjects[a] {
				t.Errorf("beta's object touched: %q", c)
			}
		}
	}
}

// TestPruneLedgerVolumes: a finished task's release in a prune ends, as a
// status change's does, with the anonymous volumes its volume ledger
// knows: the plan lists those (delta's), and the prune removes them with a
// plain docker volume rm. Never a named volume without the task's tag
// (mydata) nor another's tagged one (otherdata), though the ledger names
// them; one another task's container uses is refused by Docker and kept,
// a warning, and the prune goes on. A ledgered anonymous volume alone does
// not make a finished task one to prune (eta).
func TestPruneLedgerVolumes(t *testing.T) {
	ctx := context.Background()
	f, d, tasks := newPruneFixture(t)
	var out strings.Builder
	f.app.Out = &out
	deltaAnon, etaAnon := resID("d1"), resID("e1")
	anon := map[string]string{"com.docker.volume.anonymous": ""}
	d.set(func(d *resDocker) {
		d.volumes = append(d.volumes, resVolume(deltaAnon, anon), resVolume(etaAnon, anon))
	})
	at := time.Unix(1000, 0)
	for i, u := range []store.VolumeUse{
		{TaskID: tasks["delta"].ID, Name: deltaAnon},
		{TaskID: tasks["delta"].ID, Name: "mydata"},
		{TaskID: tasks["delta"].ID, Name: "otherdata"},
		{TaskID: tasks["delta"].ID, Name: resVAnon}, // alpha's db container mounts it
		{TaskID: tasks["eta"].ID, Name: etaAnon},
	} {
		u.At = at.Add(time.Duration(i) * time.Second)
		if err := f.app.Store.RecordVolume(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	p, err := f.app.PlanPrune(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var planned []string
	for _, pt := range p.Tasks {
		planned = append(planned, pt.Task.Slug)
		if pt.Task.Slug == "delta" {
			if got := resIDs(pt.Objects, resource.KindVolume); !slices.Equal(got, sorted([]string{"atl_delta_data", deltaAnon})) {
				t.Errorf("delta's planned volumes %q", got)
			}
		}
	}
	if !slices.Equal(sorted(planned), []string{"beta", "delta"}) {
		t.Errorf("planned tasks %q", planned)
	}
	if lines := strings.Join(p.Lines(), "\n"); !strings.Contains(lines, "  remove volumes: atl_delta_data, "+deltaAnon[:12]+"\n") &&
		!strings.Contains(lines, "  remove volumes: "+deltaAnon[:12]+", atl_delta_data\n") {
		t.Errorf("delta's volumes not in the plan:\n%s", lines)
	}

	mark := d.ncalls()
	res, err := f.app.Prune(ctx, p)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if len(res.Failed) != 0 || !slices.ContainsFunc(res.Tasks, func(pt PrunedTask) bool { return pt.Task.ID == tasks["delta"].ID }) ||
		!slices.ContainsFunc(res.Removed, func(o resource.Object) bool { return o.ID == deltaAnon }) {
		t.Errorf("tasks %+v, removed %+v, failed %+v", res.Tasks, res.Removed, res.Failed)
	}
	var volRm [][]string
	for _, c := range changingSince(d, mark) {
		if resCmd(c) == "volume rm" && !slices.Contains(c, "-f") {
			volRm = append(volRm, c)
		}
		for _, name := range []string{"mydata", "otherdata", etaAnon} {
			if slices.Contains(c, name) {
				t.Errorf("%s touched: %q", name, c)
			}
		}
		if slices.Contains(c, deltaAnon) && slices.Contains(c, "-f") {
			t.Errorf("forced: %q", c)
		}
	}
	if want := [][]string{argv("volume", "rm", deltaAnon), argv("volume", "rm", resVAnon)}; !slices.EqualFunc(volRm, want, slices.Equal) {
		t.Errorf("plain volume rm %q; want %q", volRm, want)
	}
	if want := "warning: task delta: volume " + resVAnon + ": in use, kept\n"; !strings.Contains(out.String(), want) {
		t.Errorf("no %q in:\n%s", want, out.String())
	}
	d.set(func(d *resDocker) {
		for _, name := range []string{"mydata", "otherdata", resVAnon, etaAnon} {
			if !slices.ContainsFunc(d.volumes, func(v resObj) bool { return v.id == name }) {
				t.Errorf("volume %s removed", name)
			}
		}
		if slices.ContainsFunc(d.volumes, func(v resObj) bool { return v.id == deltaAnon }) {
			t.Errorf("delta's anonymous volume left")
		}
	})
}

// TestPrunePartialView: a prune is neither planned nor run on a scan that
// could not list everything.
func TestPrunePartialView(t *testing.T) {
	ctx := context.Background()
	f, d, _ := newPruneFixture(t)
	p, err := f.app.PlanPrune(ctx)
	if err != nil {
		t.Fatal(err)
	}
	d.set(func(d *resDocker) {
		d.fail = map[string]error{"network ls": errors.New("docker network ls: unexpected EOF")}
	})
	mark := d.ncalls()
	if p, err := f.app.PlanPrune(ctx); p != nil || err == nil || !strings.Contains(err.Error(), "partial view") {
		t.Errorf("plan: %v", err)
	}
	if res, err := f.app.Prune(ctx, p); res != nil || err == nil || !strings.Contains(err.Error(), "partial view") {
		t.Errorf("prune: %v", err)
	}
	if got := changingSince(d, mark); len(got) != 0 {
		t.Errorf("ran %q", got)
	}
}

// TestPruneStaleImage: a prune whose plan has an image that is no longer
// the workspace's as the plan had it is refused with nothing done.
func TestPruneStaleImage(t *testing.T) {
	ctx := context.Background()
	for _, c := range staleImageCases {
		f, d, _ := newPruneFixture(t)
		p, err := f.app.PlanPrune(ctx)
		if err != nil {
			t.Fatal(err)
		}
		c.change(t, f, d)
		mark := d.ncalls()
		if _, err := f.app.Prune(ctx, p); err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "nothing was done") {
			t.Errorf("%s: %v; want %q", c.name, err, c.want)
		}
		if got := changingSince(d, mark); len(got) != 0 {
			t.Errorf("%s: ran %q", c.name, got)
		}
	}
}

// TestPruneUsedImages: a prune leaves an image a task only ran, tagged
// (myapp:dev, the user's build) or not (an older one), and of an image a
// task pulled takes only the tag it pulled it by, not one it ran it by.
// atl res rm still takes an image a task only ran.
func TestPruneUsedImages(t *testing.T) {
	ctx := context.Background()
	f, d, _ := newPruneFixture(t)
	dev, old, both := "sha256:"+resID("aa"), "sha256:"+resID("a7"), "sha256:"+resID("a9")
	d.set(func(d *resDocker) {
		d.images = append(d.images, resImage(dev, nil, "myapp:dev"), resImage(old, nil), resImage(both, nil, "nginx:1", "mynginx:dev"))
	})
	for _, u := range []store.ImageUse{
		{TaskID: f.alpha.ID, ImageID: dev, Ref: "docker.io/library/myapp:dev", Kind: store.LedgerUsed},
		{TaskID: f.alpha.ID, ImageID: old, Ref: "docker.io/library/myapp:dev", Kind: store.LedgerUsed},
		{TaskID: f.alpha.ID, ImageID: both, Ref: "docker.io/library/nginx:1", Kind: store.LedgerPulled},
		{TaskID: f.alpha.ID, ImageID: both, Ref: "docker.io/library/mynginx:dev", Kind: store.LedgerUsed},
	} {
		if err := f.app.Store.RecordImage(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	p, err := f.app.PlanPrune(ctx)
	if err != nil {
		t.Fatal(err)
	}
	planned := map[string][]string{}
	for _, i := range p.Images {
		planned[i.Image.ID] = i.Refs
	}
	if planned[dev] != nil || planned[old] != nil || !slices.Equal(planned[both], []string{"nginx:1"}) {
		t.Errorf("planned: used %q, used and untagged %q, pulled %q", planned[dev], planned[old], planned[both])
	}
	mark := d.ncalls()
	if _, err := f.app.Prune(ctx, p); err != nil {
		t.Fatal(err)
	}
	var tried []string
	for _, c := range changingSince(d, mark) {
		if resCmd(c) == "image rm" {
			tried = append(tried, c[2])
		}
	}
	if !slices.Contains(tried, "nginx:1") || slices.ContainsFunc([]string{"myapp:dev", old, "mynginx:dev"}, func(r string) bool { return slices.Contains(tried, r) }) {
		t.Errorf("image rm %q", tried)
	}

	var objs []resource.Object
	for _, ref := range []string{"myapp:dev", old} {
		o, err := f.app.ResolveResource(ctx, ref, resource.KindImage)
		if err != nil {
			t.Fatal(err)
		}
		objs = append(objs, o)
	}
	rp, err := f.app.PlanResource(ctx, ResourceRm, objs)
	if err != nil {
		t.Fatal(err)
	}
	mark = d.ncalls()
	if _, err := f.app.ResourceAction(ctx, rp); err != nil {
		t.Fatal(err)
	}
	if got := changingSince(d, mark); !slices.EqualFunc(got, [][]string{argv("image", "rm", "myapp:dev"), argv("image", "rm", old)}, slices.Equal) {
		t.Errorf("rm ran %q", got)
	}
}

// TestPruneImageKept: what the image step tells of an image it kept
// without Docker refusing, when it changed after the plan was checked
// again: tagged since (its ID was planned), or its planned tag gone (kept
// for other tags, or with none left); nothing is removed then.
func TestPruneImageKept(t *testing.T) {
	ctx := context.Background()
	f, d := newActFixture(t)
	addNode(t, f, d)
	inv, _, err := f.app.scanNow(ctx)
	if err != nil {
		t.Fatal(err)
	}
	l, ok := locate(inv, resource.KindImage, resINode)
	if !ok {
		t.Fatal("node:20 is not the workspace's")
	}
	retag := func(refs ...string) {
		d.set(func(d *resDocker) {
			i := slices.IndexFunc(d.images, func(o resObj) bool { return o.id == resINode })
			d.images[i] = resImage(resINode, nil, refs...)
		})
	}
	mark := d.ncalls()
	for _, c := range []struct {
		refs []string // the image's tags now
		plan string   // what the plan removes
		want string
	}{
		{[]string{"node:20"}, resINode, KeptTaggedSince},
		{[]string{"node:21"}, "node:20", KeptOtherTags},
		{nil, "node:20", KeptTagGone},
	} {
		retag(c.refs...)
		if kept, err := f.app.pruneImage(ctx, PruneImage{Image: l.obj, Refs: []string{c.plan}}); err != nil || kept != c.want {
			t.Errorf("tags %q, plan %s: %q, %v; want %q", c.refs, c.plan, kept, err, c.want)
		}
	}
	if got := changingSince(d, mark); len(got) != 0 {
		t.Errorf("ran %q", got)
	}
	r := &PruneResult{Kept: []PruneKept{{Reason: KeptInUse}, {Reason: KeptTaggedSince}, {Reason: KeptTagGone}}}
	if got := r.Summary(); got != "1 in use kept, 1 tagged since, kept, 1 kept, the workspace's tags gone from it" {
		t.Errorf("summary %q", got)
	}
}

// TestPruneAssistant: a prune and a per-object action are refused for the
// assistant, with nothing done.
func TestPruneAssistant(t *testing.T) {
	f, d := newActFixture(t)
	ctx := context.Background()
	p, err := f.app.PlanPrune(ctx)
	if err != nil {
		t.Fatal(err)
	}
	o, err := f.app.ResolveResource(ctx, "atl_alpha-db-1", "")
	if err != nil {
		t.Fatal(err)
	}
	rp, err := f.app.PlanResource(ctx, ResourceStop, []resource.Object{o})
	if err != nil {
		t.Fatal(err)
	}
	f.app.ForAssistant = true
	mark := d.ncalls()
	if _, err := f.app.Prune(ctx, p); err == nil || !strings.Contains(err.Error(), "the assistant") {
		t.Errorf("prune for the assistant: %v", err)
	}
	if _, err := f.app.ResourceAction(ctx, rp); err == nil || !strings.Contains(err.Error(), "the assistant") {
		t.Errorf("stop for the assistant: %v", err)
	}
	if d.ncalls() != mark {
		t.Errorf("docker ran for the assistant")
	}
}
