package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/image"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/resource"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/store"
)

// resObj is a Docker object of a resDocker.
type resObj struct {
	id      string
	labels  map[string]string
	refs    []string // image
	running bool     // container
	line    string   // its docker inspect --format '{{json .}}' line
}

// resDocker is a docker CLI with canned objects for the inventory and the
// ledger seeding: it answers their ls, inspect, stats, system df, info and
// version calls as docker does, and logs every argv.
type resDocker struct {
	mu                                    sync.Mutex
	calls                                 [][]string
	containers, networks, volumes, images []resObj
	down                                  bool             // every call fails as with the daemon gone
	broken                                map[string]error // an inspect naming this ID or name fails with it
	fail                                  map[string]error // a command (resCmd) fails with it
	statsGone                             map[string]bool  // docker stats says these containers are gone
	// hang: a call naming this ID or name does not return before its
	// context ends; hanging, if not nil, is closed when one starts.
	hang    map[string]bool
	hanging chan struct{}
}

// set changes d under its lock.
func (d *resDocker) set(f func(d *resDocker)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f(d)
}

func (d *resDocker) setDown(down bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.down = down
}

// breakInspect makes every inspect naming id fail, as docker failing on
// that one object, from now on.
func (d *resDocker) breakInspect(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.broken = map[string]error{id: errors.New("docker image inspect: Error response from daemon: unexpected EOF")}
}

func (d *resDocker) ncalls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.calls)
}

// allCalls returns every argv so far.
func (d *resDocker) allCalls() [][]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.calls)
}

// resCmd names the docker command of args: "ps", "image inspect", ...
func resCmd(args []string) string {
	switch args[0] {
	case "container", "network", "volume", "image", "system":
		if len(args) > 1 {
			return args[0] + " " + args[1]
		}
	}
	return args[0]
}

func (d *resDocker) run(ctx context.Context, args ...string) (string, error) {
	d.mu.Lock()
	d.calls = append(d.calls, slices.Clone(args))
	hangs := slices.ContainsFunc(args, func(a string) bool { return d.hang[a] })
	if hangs && d.hanging != nil {
		close(d.hanging)
		d.hanging = nil
	}
	d.mu.Unlock()
	if hangs {
		<-ctx.Done()
		return "", errors.New("docker " + args[0] + ": signal: killed")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.down {
		return "", errDockerDown
	}
	if err := d.fail[resCmd(args)]; err != nil {
		return "", err
	}
	format, rest := "", []string(nil)
	if i := slices.Index(args, "--format"); i >= 0 && i+1 < len(args) {
		format, rest = args[i+1], args[i+2:]
	}
	label := ""
	if i := slices.Index(args, "--filter"); i >= 0 {
		label = strings.TrimPrefix(args[i+1], "label=")
	}
	listLabelled := func(objs []resObj) string {
		var ls []string
		for _, o := range objs {
			if v, ok := o.labels[label]; ok {
				ls = append(ls, o.id+"\t"+v)
			}
		}
		return strings.Join(ls, "\n")
	}
	inspect := func(kind string, objs []resObj) (string, error) {
		var ls []string
		for _, id := range rest {
			if err := d.broken[id]; err != nil {
				return "", err
			}
			i := slices.IndexFunc(objs, func(o resObj) bool { return o.id == id })
			if i < 0 {
				return "", errors.New("docker " + args[0] + ": Error: No such " + kind + ": " + id)
			}
			switch format {
			case "{{json .}}":
				ls = append(ls, objs[i].line)
			case "{{json .Labels}}", "{{json .Config.Labels}}":
				ls = append(ls, resJSON(objs[i].labels))
			default:
				return "", errors.New("docker: unexpected format " + format)
			}
		}
		return strings.Join(ls, "\n"), nil
	}
	switch resCmd(args) {
	case "ps":
		return listLabelled(d.containers), nil
	case "container inspect":
		return inspect("container", d.containers)
	case "network ls":
		return listLabelled(d.networks), nil
	case "network inspect":
		return inspect("network", d.networks)
	case "volume ls":
		var ls []string
		for _, v := range d.volumes {
			ls = append(ls, v.id+"\t"+v.labels[sandbox.LabelTask])
		}
		return strings.Join(ls, "\n"), nil
	case "volume inspect":
		return inspect("volume", d.volumes)
	case "image ls":
		var ls []string
		for _, i := range d.images {
			if label != "" {
				if _, ok := i.labels[label]; ok {
					ls = append(ls, i.id)
				}
				continue
			}
			if len(i.refs) == 0 {
				ls = append(ls, i.id+"\t<none>:<none>")
			}
			for _, r := range i.refs {
				ls = append(ls, i.id+"\t"+r)
			}
		}
		return strings.Join(ls, "\n"), nil
	case "image inspect":
		return inspect("image", d.images)
	case "stats":
		var ls []string
		for _, id := range rest {
			if d.statsGone[id] {
				return "", errors.New("docker stats: Error response from daemon: No such container: " + id)
			}
			ls = append(ls, `{"ID":"`+id+`","Container":"`+id+`","CPUPerc":"3.00%","MemUsage":"256MiB / 15GiB","PIDs":"7"}`)
		}
		return strings.Join(ls, "\n"), nil
	case "system df":
		var cs, vs []string
		for _, c := range d.containers {
			cs = append(cs, `{"ID":"`+c.id[:12]+`","Size":"20MB"}`)
		}
		for _, v := range d.volumes {
			vs = append(vs, `{"Name":"`+v.id+`","Size":"1MB"}`)
		}
		return `{"Containers":[` + strings.Join(cs, ",") + `],"Images":[],"Volumes":[` + strings.Join(vs, ",") + `],"BuildCache":[]}`, nil
	case "info":
		return "8 17179869184", nil
	case "version":
		return "29.0.0", nil
	}
	return "", errors.New("docker " + args[0] + ": unknown command")
}

func resJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// resID is a full ID made of p repeated.
func resID(p string) string { return strings.Repeat(p, 64/len(p)+1)[:64] }

// resCreated is when every fake container was created.
var resCreated = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func resContainer(id, name, imageID, ref string, running bool, labels map[string]string, mounts ...string) resObj {
	ms := []map[string]string{{"Type": "bind", "Source": "/home/x", "Destination": "/x"}}
	for _, m := range mounts {
		ms = append(ms, map[string]string{"Type": "volume", "Name": m, "Destination": "/data"})
	}
	state := "exited"
	if running {
		state = "running"
	}
	return resObj{id: id, labels: labels, running: running, line: resJSON(map[string]any{
		"Id": id, "Name": "/" + name, "Image": imageID, "Created": resCreated.Format(time.RFC3339Nano),
		"State":  map[string]any{"Status": state, "Running": running},
		"Config": map[string]any{"Image": ref, "Labels": labels},
		"Mounts": ms,
	})}
}

func resVolume(name string, labels map[string]string) resObj {
	return resObj{id: name, labels: labels, line: resJSON(map[string]any{"Name": name, "CreatedAt": "2026-12-01T10:00:00Z", "Labels": labels})}
}

func resImage(id string, labels map[string]string, refs ...string) resObj {
	return resObj{id: id, labels: labels, refs: refs, line: resJSON(map[string]any{
		"Id": id, "RepoTags": refs, "Created": "2026-11-01T10:00:00Z", "Size": 100e6, "Config": map[string]any{"Labels": labels},
	})}
}

// The fixture's objects.
var (
	resCAgent     = resID("a1") // alpha's task container
	resCDB        = resID("a2") // a container alpha created
	resCBeta      = resID("b1") // closed beta's leftover, from another task's image
	resCBeta2     = resID("b2") // beta's, from an image gone since
	resCBeta3     = resID("b3") // beta's, from its own built image, made by ID
	resCBeta4     = resID("b4") // beta's, from an image docker fails to inspect
	resCShop      = resID("a4") // alpha's, from the project's image
	resCBetaAgent = resID("b5") // beta's task container, from an image no rule shares
	resCOther     = resID("0f") // another workspace's
	resITask      = "sha256:" + resID("1a")
	resIPG        = "sha256:" + resID("2b")
	resIRedis     = "sha256:" + resID("3c")
	resIShop      = "sha256:" + resID("4d")
	resIFor       = "sha256:" + resID("5e")
	resIBuilt     = "sha256:" + resID("6f")
	resIGone      = "sha256:" + resID("70")
	resIBroken    = "sha256:" + resID("81")
	resIPlain     = "sha256:" + resID("92")
	resVAnon      = resID("9a") // anonymous, docker before 23
	resVAnon2     = "anon-new"  // anonymous, docker 23 and later
)

// resFixture is an App on a temp store with three tasks and a resDocker
// with their objects and others: alpha (active, a live session, a rw
// worktree, a task container and a db container with volumes, a pulled
// image in the ledger), beta (done, leftover containers) and gamma
// (active, nothing).
type resFixture struct {
	app                *App
	d                  *resDocker
	alpha, beta, gamma *model.Task
	alphaID, betaID    string // sandbox IDs
	closed             bool   // the test closed app
}

func newResFixture(t *testing.T) *resFixture {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "atelier.db"))
	if err != nil {
		t.Fatal(err)
	}
	d := &resDocker{}
	a := &App{
		Paths:  config.Paths{Tasks: filepath.Join(root, "tasks"), DB: filepath.Join(root, "atelier.db"), StateDir: filepath.Join(root, "state"), ConfigDir: filepath.Join(root, "cfg")},
		Store:  st,
		Docker: d.run,
		Now:    func() time.Time { return time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC) },
	}
	f := &resFixture{app: a, d: d}
	t.Cleanup(func() {
		if !f.closed {
			a.Close()
		}
	})
	for _, p := range []struct {
		task   **model.Task
		slug   string
		status model.Status
	}{{&f.alpha, "alpha", model.StatusActive}, {&f.beta, "beta", model.StatusDone}, {&f.gamma, "gamma", model.StatusActive}} {
		task := &model.Task{Slug: p.slug, Title: p.slug, Status: p.status, Branch: "atl/" + p.slug,
			Repos: []model.TaskRepo{{Name: "api", Mode: model.ModeRW}, {Name: "docs", Mode: model.ModeRO}}}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		*p.task = task
	}
	if err := st.CreateSession(ctx, &model.Session{TaskID: f.alpha.ID, State: model.StateIdle}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(a.Paths.WorktreePath("alpha", "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A project whose image the workspace's containers run from.
	if err := os.MkdirAll(filepath.Dir(a.Paths.ProjectFile("shop")), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.Paths.ProjectFile("shop"), []byte("image = \"shop-img\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.alphaID, f.betaID = a.sandboxID(f.alpha), a.sandboxID(f.beta)
	agent := func(id string) map[string]string { return map[string]string{sandbox.LabelAgent: id} }
	task := func(id string) map[string]string { return map[string]string{sandbox.LabelTask: id} }
	d.containers = []resObj{
		resContainer(resCAgent, sandbox.ContainerName(f.alphaID), resITask, "atelier-task", true, agent(f.alphaID)),
		resContainer(resCDB, "atl_alpha-db-1", resIPG, "postgres:16", true, task(f.alphaID),
			resVAnon, resVAnon2, "atl_alpha_pgdata", "mydata", "otherdata", "gonevol"),
		resContainer(resCBeta, "beta-x", resIFor, "atl_ffffff-app", false, task(f.betaID)),
		resContainer(resCBeta2, "beta-y", resIGone, "nginx:1", false, task(f.betaID)),
		resContainer(resCBeta3, "beta-z", resIBuilt, strings.TrimPrefix(resIBuilt, "sha256:")[:12], false, task(f.betaID)),
		resContainer(resCBeta4, "beta-w", resIBroken, "busybox", false, task(f.betaID)),
		resContainer(resCOther, "other", resIRedis, "redis:7", true, task("other-ffffff"), resVAnon),
		resContainer(resCShop, "atl_alpha-shop-1", resIShop, "shop-img", false, task(f.alphaID)),
		resContainer(resCBetaAgent, sandbox.ContainerName(f.betaID), resIPlain, "debian:12", false, agent(f.betaID)),
	}
	d.volumes = []resObj{
		resVolume(resVAnon, nil),
		resVolume(resVAnon2, map[string]string{"com.docker.volume.anonymous": ""}),
		resVolume("atl_alpha_pgdata", task(f.alphaID)),
		resVolume("mydata", nil),                     // a named volume: the user's
		resVolume("otherdata", task("other-ffffff")), // another workspace's
	}
	d.images = []resObj{
		resImage(resITask, map[string]string{image.TaskLayerLabel: "1"}, "atelier-task:latest"),
		resImage(resIPG, nil, "postgres:16"),
		resImage(resIRedis, nil, "redis:7"),
		resImage(resIShop, nil, "shop-img:latest"),
		resImage(resIFor, task("other-ffffff"), "atl_ffffff-app:latest"),
		resImage(resIBuilt, task(f.betaID)),
		resImage(resIBroken, nil, "busybox:latest"),
		resImage(resIPlain, nil, "debian:12"),
	}
	// alpha pulled redis, its gate saw.
	if err := st.RecordImage(ctx, store.ImageUse{TaskID: f.alpha.ID, ImageID: resIRedis, Ref: "docker.io/library/redis:7", Kind: store.LedgerPulled}); err != nil {
		t.Fatal(err)
	}
	return f
}

// group returns the TaskResources of task id in inv.
func resGroup(inv resource.Inventory, id int64) (resource.TaskResources, bool) {
	for _, tr := range inv.Tasks {
		if tr.Task.ID == id {
			return tr, true
		}
	}
	return resource.TaskResources{}, false
}

// resIDs are the IDs of objs of kind.
func resIDs(objs []resource.Object, kind resource.Kind) []string {
	var ids []string
	for _, o := range objs {
		if o.Kind == kind {
			ids = append(ids, o.ID)
		}
	}
	slices.Sort(ids)
	return ids
}

// TestResources: the App's inventory is the workspace's tasks from the
// store (all statuses, sandbox IDs, sessions, rw worktrees), the ledgers
// and the reserved names, read through App.Docker: alpha's objects and its
// ledger-pulled image, closed beta's leftovers as finished, the task image
// and a project's image Shared, nothing of another workspace. The host is
// read once; the disk part measures; a part that is none is refused.
func TestResources(t *testing.T) {
	f := newResFixture(t)
	ctx := context.Background()
	inv, err := f.app.Resources(ctx, resource.PartObjects)
	if err != nil {
		t.Fatal(err)
	}
	if inv.Sandbox != (f.app.Sandbox != nil) || inv.Docker != nil || inv.Total.NCPU != 8 || inv.Total.MemTotal != 17179869184 {
		t.Errorf("sandbox %v, docker %v, host %d CPUs %d bytes", inv.Sandbox, inv.Docker, inv.Total.NCPU, inv.Total.MemTotal)
	}
	alpha, ok := resGroup(inv, f.alpha.ID)
	if !ok || alpha.Group != resource.GroupTask || alpha.Rest != resource.RestNone || alpha.Task.Live != 1 || !alpha.Task.Ran ||
		alpha.Task.SandboxID != f.alphaID || alpha.Task.Slug != "alpha" || alpha.Task.Status != model.StatusActive {
		t.Fatalf("alpha: %+v", alpha)
	}
	if got := resIDs(alpha.Objects, resource.KindContainer); !slices.Equal(got, sorted([]string{resCAgent, resCDB, resCShop})) {
		t.Errorf("alpha's containers %q", got)
	}
	if got, want := resIDs(alpha.Objects, resource.KindVolume), []string{resVAnon, "anon-new", "atl_alpha_pgdata"}; !slices.Equal(got, sorted(want)) {
		t.Errorf("alpha's volumes %q, want %q", got, want)
	}
	if got := resIDs(alpha.Objects, resource.KindImage); !slices.Equal(got, []string{resIRedis}) {
		t.Errorf("alpha's images %q", got)
	}
	for _, o := range alpha.Objects {
		if o.Kind == resource.KindImage && (len(o.Uses) != 1 || o.Uses[0].Kind != store.LedgerPulled || o.Uses[0].Ref != "docker.io/library/redis:7") {
			t.Errorf("alpha's image's uses %+v", o.Uses)
		}
	}
	if got := resIDs(alpha.Objects, resource.KindWorktree); !slices.Equal(got, []string{f.app.Paths.WorktreePath("alpha", "api")}) {
		t.Errorf("alpha's worktrees %q", got)
	}
	beta, ok := resGroup(inv, f.beta.ID)
	if !ok || beta.Group != resource.GroupFinished || beta.Task.Ran {
		t.Fatalf("beta: %+v", beta)
	}
	if got := resIDs(beta.Objects, resource.KindContainer); !slices.Equal(got, sorted([]string{resCBeta, resCBeta2, resCBeta3, resCBeta4, resCBetaAgent})) {
		t.Errorf("beta's containers %q", got)
	}
	if _, ok := resGroup(inv, f.gamma.ID); ok {
		t.Errorf("gamma, with nothing, is shown")
	}
	if got := resIDs(inv.Shared, resource.KindImage); !slices.Equal(got, sorted([]string{resITask, resIShop})) {
		t.Errorf("shared %q", got)
	}
	for _, tr := range inv.Tasks {
		for _, o := range tr.Objects {
			if o.ID == resCOther || o.ID == "otherdata" || o.ID == "mydata" || o.ID == resIFor {
				t.Errorf("%s %s of no task of the workspace is %s's", o.Kind, o.ID, tr.Task.Slug)
			}
		}
	}

	// Again: the host is not read again.
	if _, err := f.app.Resources(ctx, resource.PartObjects); err != nil {
		t.Fatal(err)
	}
	info := 0
	for _, c := range f.d.allCalls() {
		if c[0] == "info" {
			info++
		}
	}
	if info != 1 {
		t.Errorf("docker info ran %d times", info)
	}

	inv, err = f.app.Resources(ctx, resource.PartDisk)
	if err != nil {
		t.Fatal(err)
	}
	if inv.DiskAt.IsZero() {
		t.Errorf("no disk pass")
	}
	alpha, _ = resGroup(inv, f.alpha.ID)
	if alpha.Summary.VolumeBytes != 3e6 || alpha.Summary.Freeable != 60e6 || alpha.Summary.Disk < 0 {
		t.Errorf("alpha's sizes %+v", alpha.Summary)
	}
	if _, err := f.app.Resources(ctx, "everything"); err == nil {
		t.Errorf("a part that is none: no error")
	}
}

func sorted(s []string) []string {
	s = slices.Clone(s)
	slices.Sort(s)
	return s
}

// TestCollectResources: a command's inventory is the App's, with the disk
// pass when asked; it leaves the App's own (the TUI's) alone.
func TestCollectResources(t *testing.T) {
	f := newResFixture(t)
	ctx := context.Background()
	inv, err := f.app.CollectResources(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := resGroup(inv, f.alpha.ID); !ok || inv.Total.NCPU != 8 || !inv.DiskAt.IsZero() {
		t.Errorf("collect: %+v", inv)
	}
	if inv, err = f.app.CollectResources(ctx, true); err != nil || inv.DiskAt.IsZero() {
		t.Errorf("collect with disk: %v, disk at %v", err, inv.DiskAt)
	}
	if snap := f.app.scanner().Snapshot(); !snap.ObjectsAt.IsZero() {
		t.Errorf("collect scanned the App's own inventory")
	}
	// Docker down: what can be shown, and docker's error.
	f.d.setDown(true)
	inv, err = f.app.CollectResources(ctx, false)
	if err == nil || inv.Docker == nil {
		t.Errorf("docker down: %v, %v", err, inv.Docker)
	}
	if alpha, ok := resGroup(inv, f.alpha.ID); !ok || len(alpha.Objects) != 1 || alpha.Objects[0].Kind != resource.KindWorktree {
		t.Errorf("docker down: alpha %+v", alpha)
	}
}

// imageRows and volumeRows are the store's ledgers, by task.
func (f *resFixture) ledgers(t *testing.T) ([]store.ImageUse, []store.VolumeUse) {
	t.Helper()
	ctx := context.Background()
	images, err := f.app.Store.ImageLedger(ctx)
	if err != nil {
		t.Fatal(err)
	}
	volumes, err := f.app.Store.VolumeLedger(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	return images, volumes
}

func (f *resFixture) seeded(t *testing.T) bool {
	t.Helper()
	ok, err := f.app.Store.LedgerSeeded(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// TestSeedLedger: the seeding records, for each of the workspace's
// containers, its image by ID as used (with the ref it was made from,
// normalised; none when made by ID) and the volumes the inventory would
// give its task, seeded, at the container's creation. It records no image
// of a task container (alpha's runs a Shared one, beta's one no rule
// shares), no Shared image or reserved one (alpha's shop container), no
// image with another task's label, no named volume without the task's
// label, nothing of another workspace and no row by ref only. What is gone or
// cannot be read is skipped with a line in the log, and the rest goes on;
// then the ledgers are marked seeded, and seeding again does nothing.
func TestSeedLedger(t *testing.T) {
	f := newResFixture(t)
	ctx := context.Background()
	// The command's inventory, then an image docker fails to inspect.
	if _, err := f.app.CollectResources(ctx, false); err != nil {
		t.Fatal(err)
	}
	f.d.breakInspect(resIBroken)
	if err := f.app.SeedLedger(ctx); err != nil {
		t.Fatal(err)
	}
	if !f.seeded(t) {
		t.Fatal("not marked seeded")
	}
	images, volumes := f.ledgers(t)
	type img struct {
		task       int64
		id, ref    string
		kind       string
		seeded, at bool
	}
	var gotImages []img
	for _, u := range images {
		gotImages = append(gotImages, img{u.TaskID, u.ImageID, u.Ref, u.Kind, u.Seeded, u.At.Equal(resCreated)})
	}
	wantImages := []img{
		{f.alpha.ID, resIRedis, "docker.io/library/redis:7", store.LedgerPulled, false, false}, // the gate's, as it was
		{f.alpha.ID, resIPG, "docker.io/library/postgres:16", store.LedgerUsed, true, true},
		{f.beta.ID, resIBuilt, "", store.LedgerUsed, true, true},
	}
	key := func(a, b img) int { return strings.Compare(a.id+a.kind, b.id+b.kind) }
	slices.SortFunc(gotImages, key)
	slices.SortFunc(wantImages, key)
	if !slices.Equal(gotImages, wantImages) {
		t.Errorf("image ledger\n got %+v\nwant %+v", gotImages, wantImages)
	}
	for _, u := range images {
		if u.ImageID == "" {
			t.Errorf("a row by ref only: %+v", u)
		}
	}
	type vol struct {
		task             int64
		name, container  string
		seeded, atCreate bool
	}
	var gotVolumes []vol
	for _, u := range volumes {
		gotVolumes = append(gotVolumes, vol{u.TaskID, u.Name, u.ContainerID, u.Seeded, u.At.Equal(resCreated)})
	}
	wantVolumes := []vol{
		{f.alpha.ID, resVAnon, resCDB, true, true},
		{f.alpha.ID, "anon-new", resCDB, true, true},
		{f.alpha.ID, "atl_alpha_pgdata", resCDB, true, true},
	}
	vkey := func(a, b vol) int { return strings.Compare(a.name, b.name) }
	slices.SortFunc(gotVolumes, vkey)
	slices.SortFunc(wantVolumes, vkey)
	if !slices.Equal(gotVolumes, wantVolumes) {
		t.Errorf("volume ledger\n got %+v\nwant %+v", gotVolumes, wantVolumes)
	}

	log, err := os.ReadFile(f.app.Paths.ResourceLog())
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(log)), "\n") {
		if strings.Contains(l, "seeding") {
			lines = append(lines, l)
		}
	}
	for _, want := range []string{
		"task beta: container " + resCBeta2[:12] + ": image " + resIGone + ": gone; skipped",
		"task beta: container " + resCBeta4[:12] + ": image " + resIBroken + ": cannot be read: ",
		"task alpha: container " + resCDB[:12] + ": volume gonevol: gone; skipped",
	} {
		if !slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, want) }) {
			t.Errorf("no log line with %q in\n%s", want, log)
		}
	}
	if len(lines) != 3 {
		t.Errorf("%d seeding lines, want 3:\n%s", len(lines), log)
	}

	// Done: no docker call, nothing recorded.
	n := f.d.ncalls()
	if err := f.app.SeedLedger(ctx); err != nil || f.d.ncalls() != n {
		t.Errorf("seeding again: %v, %d docker calls", err, f.d.ncalls()-n)
	}
	// Nor in another App on the same workspace.
	b := &App{Paths: f.app.Paths, Store: f.app.Store, Docker: f.d.run}
	if err := b.SeedLedger(ctx); err != nil || f.d.ncalls() != n {
		t.Errorf("seeding again, another App: %v, %d docker calls", err, f.d.ncalls()-n)
	}
}

// TestSeedLedgerDockerDown: with docker unreachable, before the seeding
// or while it runs, nothing is marked seeded and the next try seeds. A
// command's inventory read without an error is what it seeds from.
func TestSeedLedgerDockerDown(t *testing.T) {
	f := newResFixture(t)
	ctx := context.Background()
	f.d.setDown(true)
	if err := f.app.SeedLedger(ctx); err == nil {
		t.Errorf("docker down: no error")
	}
	if f.seeded(t) {
		t.Fatal("docker down: marked seeded")
	}
	if _, volumes := f.ledgers(t); len(volumes) != 0 {
		t.Errorf("docker down: volumes %+v", volumes)
	}

	// The inventory is read, then docker goes: the seeding stops at its
	// first lookup.
	f.d.setDown(false)
	if _, err := f.app.CollectResources(ctx, false); err != nil {
		t.Fatal(err)
	}
	f.d.setDown(true)
	if err := f.app.SeedLedger(ctx); err == nil {
		t.Errorf("docker gone after the inventory: no error")
	}
	if f.seeded(t) {
		t.Fatal("docker gone after the inventory: marked seeded")
	}
	f.d.setDown(false)
	n := f.d.ncalls()
	if err := f.app.SeedLedger(ctx); err != nil {
		t.Fatal(err)
	}
	if !f.seeded(t) {
		t.Fatal("not marked seeded")
	}
	for _, c := range f.d.allCalls()[n:] {
		if c[0] == "ps" {
			t.Errorf("seeding listed the containers again, with the command's inventory: %q", c)
		}
	}
	if _, volumes := f.ledgers(t); len(volumes) != 3 {
		t.Errorf("volumes %+v", volumes)
	}
}

// TestSeedLedgerScanError: a scan that could not read everything (here an
// image docker fails to inspect) seeds nothing: some containers may be
// missing from it. A clean scan seeds.
func TestSeedLedgerScanError(t *testing.T) {
	f := newResFixture(t)
	ctx := context.Background()
	f.d.breakInspect(resIBroken)
	if err := f.app.SeedLedger(ctx); err == nil {
		t.Errorf("a scan with an error: no error")
	}
	if _, err := f.app.Resources(ctx, resource.PartObjects); err == nil {
		t.Errorf("a scan with an error: no error")
	}
	f.app.res.seedWG.Wait()
	if f.seeded(t) {
		t.Fatal("a scan with an error: marked seeded")
	}
	if images, volumes := f.ledgers(t); len(images) != 1 || len(volumes) != 0 {
		t.Errorf("a scan with an error: %+v, %+v", images, volumes)
	}
	f.d.breakInspect("")
	if err := f.app.SeedLedger(ctx); err != nil || !f.seeded(t) {
		t.Errorf("a clean scan: %v, seeded %v", err, f.seeded(t))
	}
}

// TestResourcesSeeds: the TUI's object scan seeds the ledgers in the
// background, once it reads docker without an error; with docker down it
// starts nothing.
func TestResourcesSeeds(t *testing.T) {
	f := newResFixture(t)
	ctx := context.Background()
	f.d.setDown(true)
	if _, err := f.app.Resources(ctx, resource.PartObjects); err == nil {
		t.Errorf("docker down: no error")
	}
	f.app.res.seedWG.Wait()
	if f.seeded(t) {
		t.Fatal("docker down: marked seeded")
	}
	f.d.setDown(false)
	if _, err := f.app.Resources(ctx, resource.PartObjects); err != nil {
		t.Fatal(err)
	}
	f.app.res.seedWG.Wait()
	if !f.seeded(t) {
		t.Fatal("not seeded")
	}
	if images, _ := f.ledgers(t); len(images) != 4 {
		t.Errorf("images %+v", images)
	}
	// Seeded: a scan starts no seeding.
	n := f.d.ncalls()
	if _, err := f.app.Resources(ctx, resource.PartObjects); err != nil {
		t.Fatal(err)
	}
	f.app.res.seedWG.Wait()
	for _, c := range f.d.allCalls()[n:] {
		if c[0] == "version" || (resCmd(c) == "image inspect" && !strings.HasPrefix(c[3], "{{json .}}")) {
			t.Errorf("seeded, a scan seeds: %q", c)
		}
	}
}

// TestResolveResource: a ref names an object of the inventory, by name, ID
// prefix or image ref, of a kind if given; one of another workspace, or
// none, is not found, and a name two kinds share is ambiguous.
func TestResolveResource(t *testing.T) {
	f := newResFixture(t)
	ctx := context.Background()
	f.d.containers = append(f.d.containers, resContainer(resID("a3"), "pgdata", resIPG, "postgres:16", false, map[string]string{sandbox.LabelTask: f.alphaID}))
	f.d.networks = append(f.d.networks, resObj{id: resID("c4"), labels: map[string]string{sandbox.LabelTask: f.alphaID}, line: resJSON(map[string]any{"Id": resID("c4"), "Name": "pgdata", "Labels": map[string]string{sandbox.LabelTask: f.alphaID}})})
	for _, c := range []struct {
		ref  string
		kind resource.Kind
		id   string
	}{
		{"atl_alpha-db-1", "", resCDB},
		{resCDB[:12], "", resCDB},
		{"redis:7", "", resIRedis},
		{"docker.io/library/redis:7", resource.KindImage, resIRedis},
		{"shop-img", "", resIShop},
		{"pgdata", resource.KindNetwork, resID("c4")},
		{"pgdata", resource.KindContainer, resID("a3")},
	} {
		o, err := f.app.ResolveResource(ctx, c.ref, c.kind)
		if err != nil || o.ID != c.id {
			t.Errorf("%q (%s): %s, %v; want %s", c.ref, c.kind, o.ID, err, c.id)
		}
	}
	for _, ref := range []string{"other", resCOther, "mydata", "otherdata", "nope", "atl_alpha-db-1x"} {
		if o, err := f.app.ResolveResource(ctx, ref, ""); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%q: %+v, %v; want not found", ref, o, err)
		}
	}
	if _, err := f.app.ResolveResource(ctx, "atl_alpha-db-1", resource.KindVolume); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a container as a volume: %v", err)
	}
	if _, err := f.app.ResolveResource(ctx, "pgdata", ""); !errors.Is(err, store.ErrAmbiguous) || !strings.Contains(err.Error(), "name its kind") {
		t.Errorf("a name two kinds share: %v", err)
	}
	f.d.setDown(true)
	if _, err := f.app.ResolveResource(ctx, "atl_alpha-db-1", ""); err == nil || errors.Is(err, store.ErrNotFound) {
		t.Errorf("docker down: %v", err)
	}
}

// TestReservedImages: a task gate reserves the images it started with, the
// workspace's sandbox.image and every project's image, read again on each
// call; a project file it cannot read makes it refuse.
func TestReservedImages(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "atelier.toml"), []byte("[sandbox]\nimage = \"ws-img\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := config.Paths{Workspace: ws, ConfigDir: filepath.Join(root, "cfg")}
	reserved := ReservedImages(p, "start-task", "start-box")
	got, err := reserved()
	if err != nil || !slices.Equal(got, []string{"start-task", "start-box", "ws-img"}) {
		t.Fatalf("reserved = %q, %v", got, err)
	}
	pf := p.ProjectFile("shop")
	if err := os.MkdirAll(filepath.Dir(pf), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pf, []byte("image = \"shop-img\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err = reserved(); err != nil || !slices.Contains(got, "shop-img") {
		t.Fatalf("reserved after a project = %q, %v", got, err)
	}
	if err := os.WriteFile(pf, []byte("image = [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err = reserved(); err == nil {
		t.Fatalf("reserved with a broken project file = %q, no error", got)
	}
}

// TestResourcesOnlyRead: nothing here changes Docker: every docker command
// the inventory, the seeding and the lookups run, failures included, is
// one that lists, inspects or samples: a stats call retried without a
// container gone since, docker gone in the middle of a seeding, a seeding
// call that times out.
func TestResourcesOnlyRead(t *testing.T) {
	f := newResFixture(t)
	ctx := context.Background()
	f.d.set(func(d *resDocker) { d.statsGone = map[string]bool{resCAgent: true} })
	_, _ = f.app.Resources(ctx, resource.PartObjects)
	_, _ = f.app.Resources(ctx, resource.PartDisk)
	f.app.res.seedWG.Wait()
	_, _ = f.app.CollectResources(ctx, true)
	_, _ = f.app.ResolveResource(ctx, "redis:7", "")
	_, _ = f.app.ResolveResource(ctx, "nope", "")
	retried := false
	for i, c := range f.d.allCalls() {
		if i > 0 && c[0] == "stats" && f.d.allCalls()[i-1][0] == "stats" && !slices.Contains(c, resCAgent) {
			retried = true
		}
	}
	if !retried {
		t.Errorf("no stats retry: the test does not cover it")
	}

	g := newResFixture(t) // an object docker fails to inspect
	_, _ = g.app.CollectResources(ctx, false)
	g.d.breakInspect(resIBroken)
	_ = g.app.SeedLedger(ctx)
	g2 := newResFixture(t) // docker down
	g2.d.setDown(true)
	_ = g2.app.SeedLedger(ctx)
	_, _ = g2.app.Resources(ctx, resource.PartObjects)
	_, _ = g2.app.Resources(ctx, resource.PartDisk)
	g3 := newResFixture(t) // docker gone in the middle of the seeding
	_, _ = g3.app.CollectResources(ctx, false)
	g3.d.setDown(true)
	if err := g3.app.SeedLedger(ctx); err == nil {
		t.Errorf("docker gone during the seeding: no error")
	}
	g4 := newResFixture(t) // a seeding call times out
	setSeedTimeouts(t, 10*time.Millisecond, time.Minute)
	_, _ = g4.app.CollectResources(ctx, false)
	g4.d.set(func(d *resDocker) { d.hang = map[string]bool{"gonevol": true} })
	if err := g4.app.SeedLedger(ctx); err == nil {
		t.Errorf("a seeding call timed out: no error")
	}

	reads := map[string]bool{
		"ps": true, "stats": true, "info": true, "version": true,
		"container inspect": true, "network ls": true, "network inspect": true, "volume ls": true, "volume inspect": true,
		"image ls": true, "image inspect": true, "system df": true,
	}
	seen := map[string]bool{}
	for _, d := range []*resDocker{f.d, g.d, g2.d, g3.d, g4.d} {
		for _, c := range d.allCalls() {
			seen[resCmd(c)] = true
			if !reads[resCmd(c)] {
				t.Errorf("docker %q changes Docker", c)
			}
		}
	}
	for _, k := range []string{"ps", "container inspect", "volume inspect", "image inspect", "stats", "system df", "info", "version"} {
		if !seen[k] {
			t.Errorf("never ran docker %s: the test does not cover it", k)
		}
	}
}

// setSeedTimeouts sets the seeding's time limits for the test.
func setSeedTimeouts(t *testing.T, call, background time.Duration) {
	t.Helper()
	oldCall, oldBackground := seedCallTimeout, seedTimeout
	seedCallTimeout, seedTimeout = call, background
	t.Cleanup(func() { seedCallTimeout, seedTimeout = oldCall, oldBackground })
}

// TestSeedLedgerTimeout: a seeding call that times out leaves the seeding
// unfinished, not the object skipped: nothing is marked seeded, a line
// says so, and the next try, docker answering, seeds.
func TestSeedLedgerTimeout(t *testing.T) {
	f := newResFixture(t)
	ctx := context.Background()
	setSeedTimeouts(t, 10*time.Millisecond, time.Minute)
	if _, err := f.app.CollectResources(ctx, false); err != nil {
		t.Fatal(err)
	}
	f.d.set(func(d *resDocker) { d.hang = map[string]bool{"gonevol": true} })
	if err := f.app.SeedLedger(ctx); err == nil || !strings.Contains(err.Error(), "not read in time") {
		t.Errorf("a call timed out: %v", err)
	}
	if f.seeded(t) {
		t.Fatal("a call timed out: marked seeded")
	}
	log, _ := os.ReadFile(f.app.Paths.ResourceLog())
	if !strings.Contains(string(log), "seeding the ledgers: not finished, tried again later") || strings.Contains(string(log), "gonevol: gone") {
		t.Errorf("log:\n%s", log)
	}
	f.d.set(func(d *resDocker) { d.hang = nil })
	if err := f.app.SeedLedger(ctx); err != nil || !f.seeded(t) {
		t.Errorf("tried again: %v, seeded %v", err, f.seeded(t))
	}
}

// TestSeedingBounded: a background seeding ends by itself after
// seedTimeout, unfinished; Close cancels one and waits for it, and no
// seeding starts after it.
func TestSeedingBounded(t *testing.T) {
	ctx := context.Background()
	f := newResFixture(t)
	setSeedTimeouts(t, time.Minute, 20*time.Millisecond)
	f.d.set(func(d *resDocker) { d.hang = map[string]bool{"gonevol": true} })
	if _, err := f.app.Resources(ctx, resource.PartObjects); err != nil {
		t.Fatal(err)
	}
	f.app.res.seedWG.Wait() // ends with its time limit, not the call's
	if f.seeded(t) {
		t.Fatal("a seeding cut short: marked seeded")
	}

	g := newResFixture(t)
	setSeedTimeouts(t, time.Minute, time.Minute)
	hanging := make(chan struct{})
	g.d.set(func(d *resDocker) { d.hang, d.hanging = map[string]bool{"gonevol": true}, hanging })
	if _, err := g.app.Resources(ctx, resource.PartObjects); err != nil {
		t.Fatal(err)
	}
	<-hanging // the seeding waits on docker
	g.closed = true
	if err := g.app.Close(); err != nil {
		t.Fatal(err)
	}
	if g.app.res.seeding.Load() {
		t.Fatal("Close returned with the seeding running")
	}
	st, err := store.Open(g.app.Paths.DB)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if ok, err := st.LedgerSeeded(ctx); err != nil || ok {
		t.Errorf("cancelled seeding: seeded %v, %v", ok, err)
	}
	// Closed: a scan starts no seeding.
	g.d.set(func(d *resDocker) { d.hang = nil })
	g.app.seedInBackground(resource.Inventory{})
	if g.app.res.seeding.Load() {
		t.Errorf("a seeding started after Close")
	}
}

// TestResourceLog: errors that persist while the TUI scans, one or
// several, make a line each in the resource log; once a scan reads
// everything, an error coming back is written again.
func TestResourceLog(t *testing.T) {
	f := newResFixture(t)
	ctx := context.Background()
	if _, err := f.app.Resources(ctx, resource.PartObjects); err != nil {
		t.Fatal(err)
	}
	f.app.res.seedWG.Wait()
	count := func(s string) int {
		log, _ := os.ReadFile(f.app.Paths.ResourceLog())
		return strings.Count(string(log), s)
	}
	fail := func(on bool) {
		f.d.set(func(d *resDocker) {
			d.fail = nil
			if on {
				d.fail = map[string]error{
					"network ls": errors.New("docker network: Error response from daemon: boom"),
					"volume ls":  errors.New("docker volume: Error response from daemon: bang"),
				}
			}
		})
	}
	fail(true)
	for range 5 {
		if _, err := f.app.Resources(ctx, resource.PartObjects); err == nil {
			t.Fatal("no error")
		}
	}
	if n, m := count("boom"), count("bang"); n != 1 || m != 1 {
		t.Errorf("5 scans with 2 errors: %d and %d lines", n, m)
	}
	fail(false)
	if _, err := f.app.Resources(ctx, resource.PartObjects); err != nil {
		t.Fatal(err)
	}
	fail(true)
	for range 3 {
		_, _ = f.app.Resources(ctx, resource.PartObjects)
	}
	if n, m := count("boom"), count("bang"); n != 2 || m != 2 {
		t.Errorf("the errors back after a clean scan: %d and %d lines", n, m)
	}
}

// TestResourcesHost: the host is read after the first object scan that
// reaches docker. A docker info that fails, docker answering, is not
// tried again at every scan, and does not keep the seeding from running;
// with docker down (or hung) it is not tried at all: the next scan that
// reaches docker reads it.
func TestResourcesHost(t *testing.T) {
	f := newResFixture(t)
	ctx := context.Background()
	infos := func() int {
		n := 0
		for _, c := range f.d.allCalls() {
			if c[0] == "info" {
				n++
			}
		}
		return n
	}
	f.d.setDown(true)
	_, _ = f.app.Resources(ctx, resource.PartObjects)
	if infos() != 0 {
		t.Errorf("docker info ran %d times with docker down, want 0", infos())
	}
	f.d.setDown(false)
	f.d.set(func(d *resDocker) { d.fail = map[string]error{"info": errors.New("docker info: permission denied")} })
	if _, err := f.app.Resources(ctx, resource.PartObjects); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("info failing: %v", err)
	}
	if infos() != 1 {
		t.Errorf("docker info ran %d times, want 1: docker down does not hold it back", infos())
	}
	f.app.res.seedWG.Wait()
	if !f.seeded(t) {
		t.Errorf("docker info failing kept the seeding from running")
	}
	for range 3 {
		if _, err := f.app.Resources(ctx, resource.PartObjects); err != nil {
			t.Errorf("info not tried: %v", err)
		}
	}
	if infos() != 1 {
		t.Errorf("docker info ran %d times after it failed, want 1", infos())
	}
	// A while after: tried again.
	later := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC).Add(hostRetry + time.Second)
	f.app.Now = func() time.Time { return later }
	f.d.set(func(d *resDocker) { d.fail = nil })
	inv, err := f.app.Resources(ctx, resource.PartObjects)
	if err != nil || infos() != 2 || inv.Total.NCPU != 8 {
		t.Errorf("a while after: %v, %d infos, %d CPUs", err, infos(), inv.Total.NCPU)
	}
}
