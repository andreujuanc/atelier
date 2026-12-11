package resource

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/image"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// The objects of the fixture. api-aaaaaa, shop-bbbbbb, ... are this
// workspace's sandbox IDs; api-ffffff is another workspace's task of the
// same slug.
var (
	cAPI    = hexID("c1") // api's task container
	cDB     = hexID("c2") // api's compose db, with both labels
	cShop   = hexID("c3") // shop's task container, stopped
	cOld    = hexID("c4") // a container old (done) left
	cOther  = hexID("c5") // another workspace's
	cAssist = hexID("c6") // the assistant's
	cMixed  = hexID("c7") // atelier.agent of api, atelier.task of another workspace
	nAPI    = hexID("a1")
	nOther  = hexID("a2")
	nIdle   = hexID("a3")
	vAnon1  = hexID("d1") // mounted by cDB
	vAnon2  = hexID("d2") // in shop's volume ledger, its container gone
	iTask   = "sha256:" + hexID("e1")
	iPG     = "sha256:" + hexID("e2")
	iOldPG  = "sha256:" + hexID("e3")
	iBuilt  = "sha256:" + hexID("e4")
	iFor    = "sha256:" + hexID("e5")
	iBase   = "sha256:" + hexID("e6")
	iRedis  = "sha256:" + hexID("e7")
	iProj   = "sha256:" + hexID("e8")
	iNginx  = "sha256:" + hexID("e9")
)

const gib = 1 << 30

func task(id string) map[string]string  { return map[string]string{sandbox.LabelTask: id} }
func agent(id string) map[string]string { return map[string]string{sandbox.LabelAgent: id} }

type fixture struct {
	d     *fakeDocker
	c     Config
	tasks []Task
	dirs  map[string]string // worktree by slug
	du    *duLog
}

// duLog is a Config.Du that counts 1000 bytes per worktree and logs them.
type duLog struct {
	mu    sync.Mutex
	paths []string
}

func (l *duLog) du(_ context.Context, p string) (int64, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.paths = append(l.paths, p)
	return 1000, false, nil
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	dirs := map[string]string{}
	for _, s := range []string{"api", "shop", "web", "parked"} {
		dirs[s] = filepath.Join(root, s, "atelier")
		if err := os.MkdirAll(dirs[s], 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tasks := []Task{
		{ID: 1, Slug: "api", Status: model.StatusActive, SandboxID: "api-aaaaaa", Worktrees: []string{dirs["api"]}, Live: 1, Ran: true},
		{ID: 2, Slug: "shop", Status: model.StatusReview, SandboxID: "shop-bbbbbb", Worktrees: []string{dirs["shop"]}, Ran: true},
		{ID: 3, Slug: "web", Status: model.StatusActive, SandboxID: "web-cccccc", Worktrees: []string{dirs["web"]}, Ran: true},
		{ID: 4, Slug: "old", Status: model.StatusDone, SandboxID: "old-dddddd", Worktrees: []string{filepath.Join(root, "old", "atelier")}, Ran: true},
		{ID: 5, Slug: "parked", Status: model.StatusBacklog, SandboxID: "parked-eeeeee", Worktrees: []string{dirs["parked"]}, Ran: true},
		{ID: 6, Slug: "idle", Status: model.StatusBacklog, SandboxID: "idle-a1a1a1"},
		{ID: 7, Slug: "fresh", Status: model.StatusActive, SandboxID: "fresh-b2b2b2", Worktrees: []string{filepath.Join(root, "fresh", "atelier")}},
	}
	both := map[string]string{sandbox.LabelTask: "api-aaaaaa", sandbox.LabelAgent: "api-aaaaaa"}
	mixed := map[string]string{sandbox.LabelTask: "api-ffffff", sandbox.LabelAgent: "api-aaaaaa"}
	d := &fakeDocker{
		containers: []fakeObj{
			fakeContainer(cAPI, "atl-api-aaaaaa", "running", iTask, "atelier-task-me", agent("api-aaaaaa")),
			fakeContainer(cDB, "atl_aaaaaa-db-1", "running", iPG, "postgres:16", both, vAnon1, "atl_aaaaaa_pgdata"),
			fakeContainer(cShop, "atl-shop-bbbbbb", "exited", iTask, "atelier-task-me", agent("shop-bbbbbb")),
			fakeContainer(cOld, "atl_dddddd-web-1", "exited", iNginx, "nginx", task("old-dddddd")),
			fakeContainer(cOther, "atl-api-ffffff", "running", iTask, "atelier-task-me", agent("api-ffffff")),
			fakeContainer(cAssist, "atl-assistant-123456", "running", iTask, "atelier-task-me", agent("assistant-123456")),
			fakeContainer(cMixed, "atl_ffffff-x-1", "running", iNginx, "nginx", mixed),
		},
		networks: []fakeObj{
			fakeNetwork(nAPI, "atl_aaaaaa_default", task("api-aaaaaa")),
			fakeNetwork(nOther, "atl_ffffff_default", task("api-ffffff")),
			fakeNetwork(nIdle, "atl_a1a1a1_default", task("idle-a1a1a1")),
		},
		volumes: []fakeObj{
			fakeVolume("atl_aaaaaa_pgdata", task("api-aaaaaa")),
			fakeVolume(vAnon1, map[string]string{"com.docker.volume.anonymous": ""}),
			fakeVolume(vAnon2, nil),
			fakeVolume("foreign", task("api-ffffff")),
			fakeVolume("unrelated", nil),
		},
		images: []fakeObj{
			fakeImage(iTask, 2*gib, map[string]string{image.TaskLayerLabel: "1"}, "atelier-task-me:latest"),
			fakeImage(iPG, 400e6, nil, "postgres:16"),
			fakeImage(iOldPG, 390e6, nil),
			fakeImage(iBuilt, 100e6, task("api-aaaaaa"), "atl_aaaaaa-app:latest"),
			fakeImage(iFor, 50e6, task("api-ffffff"), "atl_ffffff-app:latest"),
			fakeImage(iBase, 1*gib, nil, "ghcr.io/andreujuanc/atelier-base:v1.2"),
			fakeImage(iRedis, 30e6, nil, "redis:7"),
			fakeImage(iProj, 300e6, nil, "registry.example.com/team/dev:latest"),
			fakeImage(iNginx, 70e6, nil, "nginx:latest"),
		},
		stats: map[string]string{
			cAPI:   `{"BlockIO":"0B / 0B","CPUPerc":"9.00%","Container":"` + cAPI + `","ID":"` + cAPI + `","MemPerc":"7%","MemUsage":"1GiB / 15GiB","Name":"atl-api-aaaaaa","NetIO":"1kB / 2kB","PIDs":"41"}`,
			cDB:    `{"CPUPerc":"3.00%","Container":"` + cDB + `","ID":"` + cDB + `","MemUsage":"256MiB / 15GiB","PIDs":"7"}`,
			cOther: `{"CPUPerc":"50.00%","Container":"` + cOther + `","ID":"` + cOther + `","MemUsage":"4GiB / 15GiB","PIDs":"7"}`,
		},
		df: `{"BuildCache":[],"Containers":[` +
			`{"ID":"` + cAPI[:12] + `","Names":"atl-api-aaaaaa","Size":"1.5GB"},` +
			`{"ID":"` + cDB + `","Size":"20MB (virtual 400MB)"},` +
			`{"ID":"` + cShop[:12] + `","Size":"1.8GB"},` +
			`{"ID":"` + cOld[:12] + `","Size":"0B"},` +
			`{"ID":"` + cOther[:12] + `","Size":"9GB"}],` +
			`"Images":[{"ID":"x","Size":"1GB"}],` +
			`"Volumes":[{"Name":"atl_aaaaaa_pgdata","Size":"850MB"},{"Name":"` + vAnon1 + `","Size":"1MB"},{"Name":"` + vAnon2 + `","Size":"2MB"},{"Name":"foreign","Size":"5GB"}]}`,
		info: "8 17179869184\n",
	}
	images := []ImageRow{
		{TaskID: 1, ImageID: iPG, Ref: "docker.io/library/postgres:16", Kind: sandbox.LedgerPulled},
		{TaskID: 2, ImageID: iPG, Ref: "docker.io/library/postgres:16", Kind: sandbox.LedgerUsed, Seeded: true},
		{TaskID: 1, ImageID: iOldPG, Ref: "docker.io/library/postgres:15", Kind: sandbox.LedgerPulled},
		{TaskID: 1, Ref: "docker.io/library/redis:7", Kind: sandbox.LedgerPulled},                            // a ref only: names no image
		{TaskID: 1, ImageID: iFor, Ref: "docker.io/library/atl_ffffff-app:latest", Kind: sandbox.LedgerUsed}, // another workspace's built image
		{TaskID: 1, ImageID: "sha256:" + hexID("f0"), Ref: "docker.io/library/gone:1", Kind: sandbox.LedgerPulled},
		{TaskID: 99, ImageID: iNginx, Ref: "docker.io/library/nginx:latest", Kind: sandbox.LedgerPulled},
	}
	volumes := []VolumeRow{{TaskID: 2, Name: vAnon2}, {TaskID: 1, Name: "foreign"}, {TaskID: 1, Name: "gone"}}
	du := &duLog{}
	f := &fixture{d: d, tasks: tasks, dirs: dirs, du: du}
	f.c = Config{
		Run:      d.run,
		Sandbox:  true,
		Tasks:    func(context.Context) ([]Task, error) { return f.tasks, nil },
		Images:   func(context.Context) ([]ImageRow, error) { return images, nil },
		Volumes:  func(context.Context) ([]VolumeRow, error) { return volumes, nil },
		Reserved: func() ([]string, error) { return []string{"Registry.Example.com/team/dev", ""}, nil },
		Du:       du.du,
		Now:      func() time.Time { return time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC) },
	}
	return f
}

// slugs returns the slugs and groups of inv's tasks, with their markers.
func slugs(inv Inventory) []string {
	var s []string
	for _, tr := range inv.Tasks {
		e := tr.Task.Slug + ":" + string(tr.Group)
		if tr.Rest != "" {
			e += ":" + string(tr.Rest)
		}
		s = append(s, e)
	}
	return s
}

// names returns the kind and name of each object.
func names(objs []Object) []string {
	var s []string
	for _, o := range objs {
		n := string(o.Kind) + " " + o.Name
		if o.Agent {
			n += " (agent)"
		}
		if o.Anonymous {
			n += " (anonymous)"
		}
		if o.Built {
			n += " (built)"
		}
		s = append(s, n)
	}
	return s
}

func taskOf(t *testing.T, inv Inventory, slug string) TaskResources {
	t.Helper()
	for _, tr := range inv.Tasks {
		if tr.Task.Slug == slug {
			return tr
		}
	}
	t.Fatalf("no task %s in %v", slug, slugs(inv))
	return TaskResources{}
}

func TestCollectAttribution(t *testing.T) {
	f := newFixture(t)
	inv, err := Collect(context.Background(), f.c, false)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := slugs(inv), []string{"api:task", "shop:task:suspended", "web:task:freed", "old:finished", "idle:finished"}; !slices.Equal(got, want) {
		t.Errorf("tasks = %v, want %v", got, want)
	}
	api := taskOf(t, inv, "api")
	want := []string{
		"container atl-api-aaaaaa (agent)", "container atl_aaaaaa-db-1",
		"network atl_aaaaaa_default",
		"volume atl_aaaaaa_pgdata", "volume " + vAnon1 + " (anonymous)",
		"image <untagged> (was postgres:15)", "image atl_aaaaaa-app:latest (built)", "image postgres:16",
		"worktree atelier",
	}
	if got := names(api.Objects); !slices.Equal(got, want) {
		t.Errorf("api's objects:\n got %q\nwant %q", got, want)
	}
	if got, want := names(taskOf(t, inv, "shop").Objects), []string{
		"container atl-shop-bbbbbb (agent)", "volume " + vAnon2 + " (anonymous)", "image postgres:16", "worktree atelier",
	}; !slices.Equal(got, want) {
		t.Errorf("shop's objects:\n got %q\nwant %q", got, want)
	}
	if got, want := names(taskOf(t, inv, "old").Objects), []string{"container atl_dddddd-web-1"}; !slices.Equal(got, want) {
		t.Errorf("old's objects = %q, want %q", got, want)
	}
	if got, want := names(inv.Shared), []string{"image atelier-task-me:latest", "image registry.example.com/team/dev:latest"}; !slices.Equal(got, want) {
		t.Errorf("shared = %q, want %q", got, want)
	}
	// postgres:16 is under api and shop, with both ledger rows.
	for _, slug := range []string{"api", "shop"} {
		tr := taskOf(t, inv, slug)
		i := slices.IndexFunc(tr.Objects, func(o Object) bool { return o.ID == iPG })
		if i < 0 || len(tr.Objects[i].Uses) != 2 || tr.Objects[i].TaskID != tr.Task.ID {
			t.Errorf("%s's postgres:16 = %+v", slug, tr.Objects)
		}
	}
	// Stats only for this workspace's running containers, sampled once.
	if calls := f.d.ran("stats"); len(calls) != 1 || !slices.Equal(slices.Sorted(slices.Values(after(calls[0], "--format"))), []string{cAPI, cDB}) {
		t.Errorf("stats calls = %q", calls)
	}
	if s := api.Summary; s.Containers != 2 || s.Running != 2 || s.CPU != 12 || s.Mem != gib+256<<20 || s.Volumes != 2 || s.Images != 3 ||
		s.VolumeBytes != -1 || s.Disk != -1 || s.Freeable != -1 {
		t.Errorf("api's summary = %+v", s)
	}
	c := api.Objects[0]
	if c.Stats == nil || c.Stats.PIDs != 41 || c.Stats.MemLimit != 15*gib || c.Image != "atelier-task-me" || c.ImageID != iTask || c.Created.IsZero() || c.Size != -1 {
		t.Errorf("api's container = %+v (stats %+v)", c, c.Stats)
	}
	if !inv.Sandbox || inv.Docker != nil || inv.ObjectsAt.IsZero() || inv.StatsAt.IsZero() || !inv.DiskAt.IsZero() {
		t.Errorf("inventory = sandbox %v, docker %v, at %v %v %v", inv.Sandbox, inv.Docker, inv.ObjectsAt, inv.StatsAt, inv.DiskAt)
	}
	// Nothing of another workspace or the assistant was even inspected;
	// only labelled containers were listed.
	for _, call := range f.d.ran("container inspect") {
		for _, id := range []string{cOther, cAssist} {
			if slices.Contains(call, id) {
				t.Errorf("inspected %s: %q", id, call)
			}
		}
	}
	for _, call := range f.d.ran("ps") {
		if l, ok := filterLabel(call); !ok || (l != sandbox.LabelTask && l != sandbox.LabelAgent) {
			t.Errorf("ps without a label filter: %q", call)
		}
	}
	for _, call := range f.d.ran("volume inspect") {
		if slices.Contains(call, "unrelated") || slices.Contains(call, "gone") {
			t.Errorf("volume inspect of what is not the workspace's or not there: %q", call)
		}
	}
	for _, call := range f.d.ran("image inspect") {
		if slices.Contains(call, iBase) || slices.Contains(call, "sha256:"+hexID("f0")) {
			t.Errorf("image inspect of an unused image or a gone one: %q", call)
		}
	}
	// Another workspace's built image, though our ledger has it, and
	// what carries the tag of a ref-only ledger row, are no task's.
	for _, ref := range []string{iFor, "redis:7"} {
		if got := inv.Find(ref, ""); len(got) != 0 {
			t.Errorf("Find(%s) = %q", ref, names(got))
		}
	}
}

// No disk command runs unless asked: an object scan never runs docker
// system df nor measures a worktree; Collect does with disk only.
func TestDiskOnlyOnRequest(t *testing.T) {
	f := newFixture(t)
	s := NewScanner(f.c)
	for range 3 {
		if err := s.Objects(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Collect(context.Background(), f.c, false); err != nil {
		t.Fatal(err)
	}
	if calls := f.d.ran("system df"); len(calls) != 0 {
		t.Errorf("system df ran without a disk pass: %q", calls)
	}
	if len(f.du.paths) != 0 {
		t.Errorf("du ran without a disk pass: %q", f.du.paths)
	}
	if _, err := Collect(context.Background(), f.c, true); err != nil {
		t.Fatal(err)
	}
	if calls := f.d.ran("system df"); len(calls) != 1 || !slices.Equal(calls[0], []string{"system", "df", "-v", "--format", "{{json .}}"}) {
		t.Errorf("system df calls = %q", calls)
	}
	slices.Sort(f.du.paths)
	if want := []string{f.dirs["api"], f.dirs["shop"], f.dirs["web"]}; !slices.Equal(f.du.paths, want) {
		t.Errorf("du of %q, want %q", f.du.paths, want)
	}
	if calls := f.d.ran("info"); len(calls) != 2 {
		t.Errorf("docker info ran %d times for two Collects", len(calls))
	}
}

func TestTotal(t *testing.T) {
	f := newFixture(t)
	inv, err := Collect(context.Background(), f.c, false)
	if err != nil {
		t.Fatal(err)
	}
	images := int64(2*gib + 400e6 + 390e6 + 100e6 + 300e6) // postgres:16 and the task image once
	tot := inv.Total
	if tot.Tasks != 5 || tot.Containers != 4 || tot.Running != 2 || tot.CPU != 12 || tot.NCPU != 8 ||
		tot.Mem != gib+256<<20 || tot.MemTotal != 16*gib || !tot.Partial || tot.Disk != images {
		t.Errorf("total before a disk pass = %+v, want disk %d, partial", tot, images)
	}

	inv, err = Collect(context.Background(), f.c, true)
	if err != nil {
		t.Fatal(err)
	}
	want := images + 1.5e9 + 20e6 + 1.8e9 + 0 + 850e6 + 1e6 + 2e6 + 3*1000
	if tot := inv.Total; tot.Partial || tot.Disk != want {
		t.Errorf("total after a disk pass = %+v, want disk %d, not partial", tot, want)
	}
	api := taskOf(t, inv, "api").Summary
	if api.VolumeBytes != 851e6 || api.Disk != 1000 || api.Freeable != 1.52e9 || api.SizeAt.IsZero() {
		t.Errorf("api's summary after a disk pass = %+v", api)
	}

	// A volume made since the disk pass, of unknown size, makes it
	// partial again.
	s := NewScanner(f.c)
	ctx := context.Background()
	if err := errors.Join(s.Objects(ctx), s.Disk(ctx)); err != nil {
		t.Fatal(err)
	}
	f.d.volumes = append(f.d.volumes, fakeVolume("atl_aaaaaa_newer", task("api-aaaaaa")))
	if err := s.Objects(ctx); err != nil {
		t.Fatal(err)
	}
	inv = s.Snapshot()
	if !inv.Total.Partial || taskOf(t, inv, "api").Summary.VolumeBytes != -1 {
		t.Errorf("total with an unmeasured volume = %+v", inv.Total)
	}
}

// Attribute on its own: edge cases of the labels, the shared names and
// the markers.
func TestAttribute(t *testing.T) {
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	img := func(id string, labels map[string]string, refs ...string) RawObject {
		return RawObject{Object{Kind: KindImage, ID: id, Size: 10, Refs: refs}, labels}
	}
	ctr := func(id, state, image string, labels map[string]string) RawObject {
		return RawObject{Object{Kind: KindContainer, ID: id, State: state, ImageID: image, Size: -1}, labels}
	}
	tasks := []Task{
		{ID: 1, Slug: "a", Status: model.StatusActive, SandboxID: "a-111111", Ran: true},
		{ID: 2, Slug: "b", Status: model.StatusActive, SandboxID: "b-222222", Ran: true},
		{ID: 3, Slug: "c", Status: model.StatusBacklog, SandboxID: "c-333333", Live: 1, Ran: true},
		{ID: 4, Slug: "d", Status: model.StatusCancelled, SandboxID: "d-444444"},
	}
	for _, c := range []struct {
		name     string
		raw      Raw
		images   []ImageRow
		reserved []string
		tasks    []string // slug:group[:rest]
		shared   []string
	}{
		{
			name: "shared names in every spelling, used or reserved",
			raw: Raw{Objects: []RawObject{
				ctr(hexID("c1"), "running", "sha256:"+hexID("e1"), agent("a-111111")),
				ctr(hexID("c2"), "running", "sha256:"+hexID("e2"), task("a-111111")),
				ctr(hexID("c3"), "running", "sha256:"+hexID("e3"), task("a-111111")),
				ctr(hexID("c4"), "running", "sha256:"+hexID("e4"), task("a-111111")),
				img("sha256:"+hexID("e1"), nil, "atelier-task:latest"),
				img("sha256:"+hexID("e2"), nil, "ghcr.io/andreujuanc/atelier-base:v9"),
				img("sha256:"+hexID("e3"), nil, "docker.io/library/atelier-base:dev"),
				img("sha256:"+hexID("e4"), map[string]string{image.TaskLayerLabel: "1"}, "mine:1"),
				img("sha256:"+hexID("e5"), nil, "library/project:latest"),
				img("sha256:"+hexID("e6"), nil, "atelier-task-other:latest"), // no task uses it
				img("sha256:"+hexID("e7"), nil, "atelier:latest"),            // the box, unused
			}, ObjectsAt: at},
			reserved: []string{"docker.io/library/project", "not a ref"},
			tasks:    []string{"a:task"},
			shared: []string{"atelier-task:latest", "ghcr.io/andreujuanc/atelier-base:v9", "docker.io/library/atelier-base:dev",
				"mine:1", "library/project:latest"},
		},
		{
			name: "a shared image a task pulled stays shared",
			raw: Raw{Objects: []RawObject{
				img("sha256:"+hexID("e1"), task("a-111111"), "atelier-task-me:latest"),
			}, ObjectsAt: at},
			images: []ImageRow{{TaskID: 2, ImageID: "sha256:" + hexID("e1"), Kind: sandbox.LedgerPulled}},
			shared: []string{"atelier-task-me:latest"},
		},
		{
			name: "an image with another ID's label is no task's, whatever the ledger says",
			raw: Raw{Objects: []RawObject{
				img("sha256:"+hexID("e1"), task("x-000000"), "atl_000000-app:latest"),
				img("sha256:"+hexID("e2"), map[string]string{sandbox.LabelTask: ""}, "atl_000000-b:latest"),
			}, ObjectsAt: at},
			images: []ImageRow{
				{TaskID: 1, ImageID: "sha256:" + hexID("e1"), Kind: sandbox.LedgerUsed},
				{TaskID: 2, ImageID: "sha256:" + hexID("e2"), Kind: sandbox.LedgerPulled},
			},
		},
		{
			name:   "a ledger row with a ref only names no image",
			raw:    Raw{Objects: []RawObject{img("sha256:"+hexID("e1"), nil, "redis:7")}, ObjectsAt: at},
			images: []ImageRow{{TaskID: 1, Ref: "docker.io/library/redis:7", Kind: sandbox.LedgerPulled}},
		},
		{
			name: "an old copy of a shared or reserved image, known by the ledger's ref, is shared",
			raw: Raw{Objects: []RawObject{
				img("sha256:"+hexID("e1"), nil),
				img("sha256:"+hexID("e2"), nil, "mine:1"),
				img("sha256:"+hexID("e3"), nil, "other:2"),
			}, ObjectsAt: at},
			images: []ImageRow{
				{TaskID: 1, ImageID: "sha256:" + hexID("e1"), Ref: "docker.io/library/project:latest", Kind: sandbox.LedgerPulled},
				{TaskID: 1, ImageID: "sha256:" + hexID("e2"), Ref: "docker.io/library/atelier-task-me:latest", Kind: sandbox.LedgerUsed},
				{TaskID: 1, ImageID: "sha256:" + hexID("e3"), Ref: "ghcr.io/andreujuanc/atelier-base:v1", Kind: sandbox.LedgerUsed},
			},
			reserved: []string{"project"},
			shared:   []string{"<untagged> (was project:latest)", "mine:1", "other:2"},
		},
		{
			name: "no image when the reserved names could not be read",
			raw: Raw{Objects: []RawObject{
				ctr(hexID("c1"), "running", "sha256:"+hexID("e1"), agent("a-111111")),
				img("sha256:"+hexID("e1"), nil, "atelier-task:latest"),
				img("sha256:"+hexID("e2"), task("a-111111"), "atl_111111-app:latest"),
				img("sha256:"+hexID("e3"), nil, "postgres:16"),
			}, ImagesErr: errors.New("bad toml"), ObjectsAt: at},
			images: []ImageRow{{TaskID: 2, ImageID: "sha256:" + hexID("e3"), Kind: sandbox.LedgerPulled}},
			tasks:  []string{"a:task"},
		},
		{
			name: "no markers when a container listing failed",
			raw: Raw{Objects: []RawObject{ctr(hexID("c1"), "exited", "", agent("a-111111"))}, Worktrees: map[string]bool{"/w/b": true},
				ContainersErr: errors.New("docker ps: timeout"), ObjectsAt: at},
			tasks: []string{"a:task", "b:task"},
		},
		{
			name: "markers: running, suspended, freed, never ran, live session; finished only by labels",
			raw: Raw{Objects: []RawObject{
				ctr(hexID("c1"), "exited", "", agent("a-111111")),
				ctr(hexID("c2"), "exited", "", task("c-333333")),
				img("sha256:"+hexID("e1"), nil, "postgres:16"),
			}, Worktrees: map[string]bool{"/w/b": true}, ObjectsAt: at},
			images: []ImageRow{{TaskID: 4, ImageID: "sha256:" + hexID("e1"), Kind: sandbox.LedgerPulled}},
			tasks:  []string{"a:task:suspended", "b:task:freed", "c:task"},
		},
		{
			name:  "no markers when docker was not reached",
			raw:   Raw{Worktrees: map[string]bool{"/w/b": true}, Docker: errors.New("docker ps: Cannot connect"), ObjectsAt: at},
			tasks: []string{"b:task"},
		},
		{
			name: "unknown labels and a label of another workspace hide",
			raw: Raw{Objects: []RawObject{
				ctr(hexID("c1"), "running", "", agent("a-999999")),
				ctr(hexID("c2"), "running", "", map[string]string{sandbox.LabelAgent: "a-111111", sandbox.LabelTask: "x-000000"}),
				ctr(hexID("c3"), "running", "", map[string]string{sandbox.LabelAgent: "a-111111", sandbox.LabelTask: ""}),
				ctr(hexID("c4"), "running", "", nil),
				{Object{Kind: KindNetwork, ID: hexID("a1")}, task("b-999999")},
				{Object{Kind: KindVolume, ID: "v"}, task("b-999999")},
			}, ObjectsAt: at},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			tasks := slices.Clone(tasks)
			tasks[1].Worktrees = []string{"/w/b"}
			inv := Attribute(c.raw, tasks, c.images, nil, c.reserved)
			if got := slugs(inv); !slices.Equal(got, c.tasks) {
				t.Errorf("tasks = %v, want %v", got, c.tasks)
			}
			var shared []string
			for _, o := range inv.Shared {
				shared = append(shared, o.Name)
				if o.TaskID != 0 {
					t.Errorf("shared %s has task %d", o.Name, o.TaskID)
				}
			}
			slices.Sort(shared)
			slices.Sort(c.shared)
			if !slices.Equal(shared, c.shared) {
				t.Errorf("shared = %q, want %q", shared, c.shared)
			}
		})
	}
}

// An unlabelled anonymous volume goes to the task whose container mounts
// it, else to its ledger row's; a volume with another ID's label is hidden
// even if the ledger has it; so is an unlabelled named one.
func TestAttributeVolumes(t *testing.T) {
	tasks := []Task{
		{ID: 1, Slug: "a", Status: model.StatusActive, SandboxID: "a-111111"},
		{ID: 2, Slug: "b", Status: model.StatusActive, SandboxID: "b-222222"},
	}
	m, l := hexID("d1"), "l"
	anon := map[string]string{anonymousLabel: ""}
	raw := Raw{Objects: []RawObject{
		{Object{Kind: KindContainer, ID: hexID("c1"), State: "exited", Mounts: []string{m}}, task("b-222222")},
		{Object{Kind: KindVolume, ID: m, Name: m}, nil},
		{Object{Kind: KindVolume, ID: l, Name: l}, anon},
		{Object{Kind: KindVolume, ID: "x", Name: "x"}, task("z-000000")},
	}}
	vols := []VolumeRow{{TaskID: 1, Name: m}, {TaskID: 1, Name: l}, {TaskID: 1, Name: "x"}, {TaskID: 9, Name: l}}
	inv := Attribute(raw, tasks, nil, vols, nil)
	if got := names(taskOf(t, inv, "a").Objects); !slices.Equal(got, []string{"volume l (anonymous)"}) {
		t.Errorf("a = %q", got)
	}
	if got := names(taskOf(t, inv, "b").Objects); !slices.Equal(got, []string{"container ", "volume " + m + " (anonymous)"}) {
		t.Errorf("b = %q", got)
	}
}

// On the host, `docker run -v pgdata:/x atl_aaaaaa-app`: the container
// takes over atelier.task from the task's built image, and mounts the
// user's own named volume pgdata, which has no label. Neither that mount
// nor a ledger row makes pgdata the task's: a release or a prune would
// remove it.
func TestNamedVolumeNeverAttributed(t *testing.T) {
	for _, path := range []string{"mounts", "ledger"} {
		t.Run(path, func(t *testing.T) {
			f := newFixture(t)
			f.d.volumes = append(f.d.volumes, fakeVolume("pgdata", nil))
			switch path {
			case "mounts":
				f.d.containers = append(f.d.containers, fakeContainer(hexID("c8"), "host-pg", "running", iBuilt, "atl_aaaaaa-app",
					task("api-aaaaaa"), "pgdata"))
			case "ledger":
				volumes, err := f.c.Volumes(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				volumes = append(slices.Clone(volumes), VolumeRow{TaskID: 1, Name: "pgdata"})
				f.c.Volumes = func(context.Context) ([]VolumeRow, error) { return volumes, nil }
			}
			inv, err := Collect(context.Background(), f.c, true)
			if err != nil {
				t.Fatal(err)
			}
			if got := inv.Find("pgdata", ""); len(got) != 0 {
				t.Errorf("pgdata attributed: %+v", got)
			}
			if got := names(taskOf(t, inv, "api").Objects); !slices.Contains(got, "volume "+vAnon1+" (anonymous)") {
				t.Errorf("api lost its anonymous volume: %q", got)
			}
		})
	}
}

func TestFind(t *testing.T) {
	f := newFixture(t)
	inv, err := Collect(context.Background(), f.c, false)
	if err != nil {
		t.Fatal(err)
	}
	// A network named as a container, to make a name two kinds share.
	tr := &inv.Tasks[0]
	tr.Objects = append(tr.Objects, Object{Kind: KindNetwork, ID: hexID("a9"), Name: "atl_aaaaaa-db-1", TaskID: 1})
	for _, c := range []struct {
		ref  string
		kind Kind
		want []string // IDs
	}{
		{cAPI, "", []string{cAPI}},
		{cAPI[:12], "", []string{cAPI}},
		{strings.ToUpper(cAPI[:16]), "", []string{cAPI}},
		{cAPI[:11], "", nil}, // too short a prefix
		{"atl-api-aaaaaa", "", []string{cAPI}},
		{"/atl-api-aaaaaa", "", []string{cAPI}},
		{"atl-api-ffffff", "", nil}, // another workspace's
		{cOther, "", nil},
		{"atl-assistant-123456", "", nil},
		{"atl_aaaaaa-db-1", "", []string{cDB, hexID("a9")}},
		{"atl_aaaaaa-db-1", KindNetwork, []string{hexID("a9")}},
		{"atl_aaaaaa-db-1", KindContainer, []string{cDB}},
		{"postgres:16", "", []string{iPG}}, // under two tasks, once
		{"docker.io/library/postgres:16", "", []string{iPG}},
		{"postgres", "", nil}, // postgres:latest
		{iPG, "", []string{iPG}},
		{strings.TrimPrefix(iPG, "sha256:"), "", []string{iPG}},
		{"sha256:" + hexID("e2")[:12], "", []string{iPG}},
		{"redis:7", KindContainer, nil},
		{"atelier-task-me", "", []string{iTask}}, // Shared is found; acting on it is refused elsewhere
		{vAnon1[:12], "", []string{vAnon1}},
		{"atl_aaaaaa_pgdata", "", []string{"atl_aaaaaa_pgdata"}},
		{f.dirs["api"], "", []string{f.dirs["api"]}},
		{"nginx", "", nil},
		{"", "", nil},
	} {
		var got []string
		for _, o := range inv.Find(c.ref, c.kind) {
			got = append(got, o.ID)
		}
		slices.Sort(got)
		slices.Sort(c.want)
		if !slices.Equal(got, c.want) {
			t.Errorf("Find(%q, %q) = %q, want %q", c.ref, c.kind, got, c.want)
		}
	}
	// A prefix of two IDs is ambiguous.
	inv.Tasks[0].Objects = append(inv.Tasks[0].Objects, Object{Kind: KindVolume, ID: hexID("d1")[:60] + "ffff", Name: "x"})
	if got := inv.Find(vAnon1[:12], ""); len(got) != 2 {
		t.Errorf("Find of a prefix of two IDs = %d objects", len(got))
	}
}

// Docker unreachable: its objects are dropped, its error kept and
// returned once; the worktrees stay; nothing panics.
func TestDockerUnreachable(t *testing.T) {
	f := newFixture(t)
	down := errors.New("docker ps: Cannot connect to the Docker daemon at unix:///var/run/docker.sock")
	f.d.fail = map[string]error{
		"ps": down, "info": errors.New("docker info: Cannot connect"), "system df": errors.New("docker system: Cannot connect"),
	}
	inv, err := Collect(context.Background(), f.c, true)
	if err == nil || err.Error() != down.Error() {
		t.Errorf("err = %v, want only %v", err, down)
	}
	if inv.Docker == nil || inv.Docker.Error() != down.Error() {
		t.Errorf("Docker = %v", inv.Docker)
	}
	if got, want := slugs(inv), []string{"api:task", "shop:task", "web:task"}; !slices.Equal(got, want) {
		t.Errorf("tasks = %v, want %v (worktrees only, no markers)", got, want)
	}
	if tot := inv.Total; tot.Containers != 0 || tot.Disk != 3000 || tot.Partial {
		t.Errorf("total = %+v", tot)
	}
	if n := len(f.d.ran("system df")); n != 0 {
		t.Errorf("system df ran %d times with docker down", n)
	}
	if calls := f.d.calls; len(calls) != 2 {
		t.Errorf("docker calls with docker down = %q, want info and the first ps", calls)
	}
}

// A failure of one call leaves out what it concerns and keeps the rest.
func TestPartialFailures(t *testing.T) {
	for _, key := range []string{"network ls", "network inspect", "volume ls", "volume inspect", "image ls", "image inspect",
		"container inspect", "stats", "system df", "info"} {
		t.Run(key, func(t *testing.T) {
			f := newFixture(t)
			f.d.fail = map[string]error{key: errors.New("docker " + key + ": boom")}
			inv, err := Collect(context.Background(), f.c, true)
			if err == nil || !strings.Contains(err.Error(), "boom") {
				t.Errorf("err = %v", err)
			}
			if inv.Docker != nil {
				t.Errorf("Docker = %v: docker was reached", inv.Docker)
			}
			if len(inv.Tasks) == 0 {
				t.Errorf("nothing shown")
			}
			if key != "container inspect" && taskOf(t, inv, "api").Summary.Containers != 2 {
				t.Errorf("api's containers lost: %q", names(taskOf(t, inv, "api").Objects))
			}
		})
	}
	// The image ledger: left out, the rest shown.
	f := newFixture(t)
	f.c.Images = func(context.Context) ([]ImageRow, error) { return nil, errors.New("database is locked") }
	inv, err := Collect(context.Background(), f.c, false)
	if err == nil || !strings.Contains(err.Error(), "database is locked") {
		t.Errorf("err = %v", err)
	}
	if got := names(taskOf(t, inv, "api").Objects); slices.Contains(got, "image postgres:16") || !slices.Contains(got, "image atl_aaaaaa-app:latest (built)") {
		t.Errorf("api without the ledger = %q", got)
	}
	// The reserved names: any image may be a shared one, so none is
	// shown, the rest is.
	f = newFixture(t)
	f.c.Reserved = func() ([]string, error) { return nil, errors.New("bad toml") }
	inv, err = Collect(context.Background(), f.c, false)
	if err == nil || !strings.Contains(err.Error(), "bad toml") {
		t.Errorf("err = %v", err)
	}
	if len(inv.Shared) != 0 || taskOf(t, inv, "api").Summary.Images != 0 || taskOf(t, inv, "shop").Summary.Images != 0 || taskOf(t, inv, "api").Summary.Containers != 2 {
		t.Errorf("without the reserved names: shared %q, api %q", names(inv.Shared), names(taskOf(t, inv, "api").Objects))
	}
	// The tasks: nothing.
	f.c.Tasks = func(context.Context) ([]Task, error) { return nil, errors.New("no db") }
	if inv, err := Collect(context.Background(), f.c, false); err == nil || len(inv.Tasks) != 0 {
		t.Errorf("without tasks: %v, %v", slugs(inv), err)
	}
}

// Odd, truncated and garbage answers to every call: what can be read is
// shown, the rest is an error, and nothing panics.
func TestOddAnswers(t *testing.T) {
	for _, out := range []string{"", "\n\n", "garbage", "{", `{"Id":`, "\x00\xff", "[]", "null", `{"Id":"x"}`, strings.Repeat("a\t", 1000)} {
		for _, key := range []string{"ps", "container inspect", "network ls", "network inspect", "volume ls", "volume inspect",
			"image ls", "image inspect", "stats", "system df", "info"} {
			f := newFixture(t)
			f.d.out = map[string]string{key: out}
			inv, _ := Collect(context.Background(), f.c, true)
			_ = inv.Find("x", "")
			if inv.Docker != nil {
				t.Errorf("%s answering %q: Docker = %v", key, out, inv.Docker)
			}
		}
	}
	// A truncated inspect keeps the objects before the cut.
	f := newFixture(t)
	full, err := f.d.run(context.Background(), "container", "inspect", "--format", "{{json .}}", cAPI, cDB)
	if err != nil {
		t.Fatal(err)
	}
	f.d.out = map[string]string{"container inspect": full[:len(full)-40]}
	inv, err := Collect(context.Background(), f.c, false)
	if err == nil || !strings.Contains(err.Error(), "unreadable") {
		t.Errorf("err = %v", err)
	}
	if got := names(taskOf(t, inv, "api").Objects); !slices.Contains(got, "container atl-api-aaaaaa (agent)") {
		t.Errorf("api = %q", got)
	}
}

// An object removed between its listing and its inspection is skipped,
// and the others are still read; so for docker stats.
func TestGoneMeanwhile(t *testing.T) {
	f := newFixture(t)
	// The volume ledger names a volume that docker ls lists, then it goes.
	f.d.out = map[string]string{"volume ls": "atl_aaaaaa_pgdata\tapi-aaaaaa\nvanished\tapi-aaaaaa"}
	// cDB stops sampling: docker stats fails for it.
	delete(f.d.stats, cDB)
	inv, err := Collect(context.Background(), f.c, false)
	if err != nil {
		t.Fatal(err)
	}
	api := taskOf(t, inv, "api")
	if got := names(api.Objects); !slices.Contains(got, "volume atl_aaaaaa_pgdata") || slices.Contains(got, "volume vanished") {
		t.Errorf("api = %q", got)
	}
	if api.Summary.CPU != 9 || api.Objects[1].Stats != nil {
		t.Errorf("stats after a retry = %+v", api.Summary)
	}
	if n := len(f.d.ran("stats")); n != 2 {
		t.Errorf("stats ran %d times, want a retry", n)
	}
}

func TestBusyAndSnapshot(t *testing.T) {
	f := newFixture(t)
	f.d.block = make(chan struct{})
	s := NewScanner(f.c)
	done := make(chan error)
	go func() { done <- s.Objects(context.Background()) }()
	for f.d.ncalls() == 0 {
		time.Sleep(time.Millisecond)
	}
	if err := s.Objects(context.Background()); !errors.Is(err, ErrBusy) {
		t.Errorf("a second Objects = %v, want ErrBusy", err)
	}
	if inv := s.Snapshot(); len(inv.Tasks) != 0 || !inv.ObjectsAt.IsZero() {
		t.Errorf("snapshot before any result = %+v", inv)
	}
	close(f.d.block)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	n := f.d.ncalls()
	inv := s.Snapshot()
	if f.d.ncalls() != n {
		t.Error("Snapshot ran docker")
	}
	if len(inv.Tasks) != 5 {
		t.Errorf("snapshot = %v", slugs(inv))
	}
	// Disk measures the worktrees of the last object scan.
	if err := s.Disk(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.du.paths) != 3 || s.Snapshot().DiskAt.IsZero() {
		t.Errorf("du of %q", f.du.paths)
	}
	// Host is kept for later scans.
	if err := s.Host(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.d.fail = map[string]error{"info": errors.New("docker info: boom")}
	if err := s.Host(context.Background()); err == nil {
		t.Error("Host with a failing docker info = nil")
	}
	if tot := s.Snapshot().Total; tot.NCPU != 8 || tot.MemTotal != 16*gib {
		t.Errorf("host after a failure = %d CPUs, %d", tot.NCPU, tot.MemTotal)
	}
}

// A cancelled scan is no result: the previous one stays.
func TestCancelled(t *testing.T) {
	f := newFixture(t)
	s := NewScanner(f.c)
	if err := s.Objects(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.d.block = make(chan struct{})
	if err := s.Objects(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled Objects = %v", err)
	}
	if inv := s.Snapshot(); len(inv.Tasks) != 5 || inv.Docker != nil {
		t.Errorf("after a cancelled scan: %v, %v", slugs(inv), inv.Docker)
	}
}

// A container listing or inspection that fails, times out or cannot be
// read may hide a container: then no task is marked suspended or freed.
func TestNoMarkersWhenContainersUnsure(t *testing.T) {
	for _, c := range []struct {
		name   string
		failIf func([]string) error
		out    map[string]string
	}{
		{name: "the agent listing fails", failIf: func(args []string) error {
			if l, _ := filterLabel(args); args[0] == "ps" && l == sandbox.LabelAgent {
				return errors.New("docker ps: boom")
			}
			return nil
		}},
		{name: "the inspection times out", failIf: func(args []string) error {
			if cmdKey(args) == "container inspect" {
				return context.DeadlineExceeded
			}
			return nil
		}},
		{name: "a listing line cannot be read", out: map[string]string{"ps": hexID("c3") + "\tshop-bbbbbb\nnot an id\tweb-cccccc"}},
		{name: "an inspection line cannot be read", out: map[string]string{"container inspect": `{"Id":"` + hexID("c3")}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.d.failIf, f.d.out = c.failIf, c.out
			inv, err := Collect(context.Background(), f.c, false)
			if err == nil {
				t.Error("no error")
			}
			if inv.Docker != nil {
				t.Errorf("Docker = %v", inv.Docker)
			}
			for _, tr := range inv.Tasks {
				if tr.Rest != RestNone {
					t.Errorf("%s marked %s", tr.Task.Slug, tr.Rest)
				}
			}
		})
	}
	// The same scans without a failure mark them.
	f := newFixture(t)
	inv, err := Collect(context.Background(), f.c, false)
	if err != nil || taskOf(t, inv, "shop").Rest != RestSuspended || taskOf(t, inv, "web").Rest != RestFreed {
		t.Errorf("markers = %v, %v", slugs(inv), err)
	}
}

// The package only reads: every docker command any part runs is one that
// lists, inspects or samples. An rm, stop, prune or create fails this.
func TestOnlyReads(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	s := NewScanner(f.c)
	for _, err := range []error{s.Host(ctx), s.Objects(ctx), s.Disk(ctx), s.Objects(ctx)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Collect(ctx, f.c, true); err != nil {
		t.Fatal(err)
	}
	// And when calls fail: the fallbacks and retries read too.
	delete(f.d.stats, cDB)
	f.d.out = map[string]string{"volume ls": "atl_aaaaaa_pgdata\tapi-aaaaaa\nvanished\tapi-aaaaaa"}
	if _, err := Collect(ctx, f.c, true); err != nil {
		t.Fatal(err)
	}
	reads := map[string]bool{
		"ps": true, "stats": true, "info": true, "version": true,
		"container inspect": true, "network ls": true, "network inspect": true, "volume ls": true, "volume inspect": true,
		"image ls": true, "image inspect": true, "system df": true,
	}
	kinds := map[string]bool{}
	for _, call := range f.d.calls {
		kinds[cmdKey(call)] = true
		if !reads[cmdKey(call)] {
			t.Errorf("a docker command that is no read: %q", call)
		}
		for _, a := range call {
			if a == "-f" || a == "--force" || a == "rm" || a == "prune" || a == "stop" || a == "kill" {
				t.Errorf("a docker command with %s: %q", a, call)
			}
		}
	}
	for k := range reads {
		if !kinds[k] && k != "version" {
			t.Errorf("%s never ran: the test covers less than the scans do", k)
		}
	}
}

// Disk does nothing before an object scan; a docker system df that fails
// keeps the sizes and the time of the last one that did not.
func TestDiskWithoutObjectsOrDf(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	s := NewScanner(f.c)
	if err := s.Disk(ctx); err != nil {
		t.Fatal(err)
	}
	if n := f.d.ncalls(); n != 0 || len(f.du.paths) != 0 || !s.Snapshot().DiskAt.IsZero() {
		t.Errorf("Disk before any object scan: %d docker calls, du of %q", n, f.du.paths)
	}
	if err := errors.Join(s.Objects(ctx), s.Disk(ctx)); err != nil {
		t.Fatal(err)
	}
	at := s.Snapshot().DiskAt
	if at.IsZero() {
		t.Fatal("no DiskAt after a disk pass")
	}
	f.c.Now = func() time.Time { return at.Add(time.Hour) }
	s.c.Now = f.c.Now
	for _, fail := range []map[string]string{{"system df": "garbage"}, nil} {
		f.d.out = fail
		if fail == nil {
			f.d.fail = map[string]error{"system df": errors.New("docker system: timeout")}
		}
		if err := s.Disk(ctx); err == nil {
			t.Error("Disk with a failing df = nil")
		}
		inv := s.Snapshot()
		if !inv.DiskAt.Equal(at) {
			t.Errorf("DiskAt = %v after a failed df, want %v", inv.DiskAt, at)
		}
		if api := taskOf(t, inv, "api").Summary; api.VolumeBytes != 851e6 || api.Disk != 1000 {
			t.Errorf("sizes after a failed df = %+v", api)
		}
	}
}
