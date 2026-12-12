package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/project"
	"github.com/andreujuanc/atelier/internal/resource"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/store"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// The resources of the workspace's tasks (docs/resources.md): what each
// task holds on Docker and on disk, read with package resource. Everything
// here only reads Docker; the ledger seeding writes to the store only.

// The time limits of the resources' calls. Variables for the tests.
var (
	// hostRetry is how long after a failed docker info, with docker
	// reachable, Resources waits before it reads the host again.
	hostRetry = time.Minute
	// seedCallTimeout bounds each docker call of the seeding.
	seedCallTimeout = 10 * time.Second
	// seedTimeout bounds a seeding Resources starts in the background.
	seedTimeout = 2 * time.Minute
	// seedCloseWait is how long Close waits for a background seeding it
	// has cancelled.
	seedCloseWait = 5 * time.Second
)

// logCap is how many different lines each of the resource log's sets
// (resourceState.logged, seedLogged) holds: past it, new lines are dropped
// until the set is cleared, so the log cannot grow without bound.
const logCap = 64

// resourceState is what an App keeps of the resources between calls: the
// TUI's Scanner, and the state of the one-off ledger seeding.
type resourceState struct {
	once    sync.Once
	scanner *resource.Scanner

	// hostRead: the scanner has read the host's CPUs and memory;
	// hostNext: before it, Resources does not try again. Guarded by
	// hostMu.
	hostMu   sync.Mutex
	hostRead bool
	hostNext time.Time

	// mu guards collected, the last inventory CollectResources read
	// without an error, which SeedLedger seeds from; closed, set by Close,
	// after which no seeding starts; and seedCancel, which cancels the
	// background seeding.
	mu         sync.Mutex
	collected  *resource.Inventory
	closed     bool
	seedCancel context.CancelFunc

	seeded  atomic.Bool    // the ledgers are seeded in this workspace
	seeding atomic.Bool    // a seeding runs
	seedWG  sync.WaitGroup // the seedings run in the background

	// logged are the lines the scans wrote to the resource log since the
	// last scan that read everything; seedLogged the seeding's, for the
	// App's life. Guarded by logMu.
	logMu      sync.Mutex
	logged     map[string]bool
	seedLogged map[string]bool
}

// ReservedImages returns a task gate's sandbox.Gate.Reserved, which the
// inventory of the tasks' resources shares: the image names atl runs its
// own containers from, besides the default task image, every workspace's
// own (sandbox.WorkspaceImageName) and the box image. startImages (for a
// gate, the task image and box image it was started with: its environment
// is atl's, the workspace applied) are fixed; the workspace's
// sandbox.image and every project's image are read again on each call, so
// a name the user sets while the gate runs is reserved at once. A file
// that cannot be read is an error: the gate then refuses, and the
// inventory shows no image.
func ReservedImages(p config.Paths, startImages ...string) func() ([]string, error) {
	return func() ([]string, error) {
		names := append([]string(nil), startImages...)
		if p.Workspace != "" {
			c, err := workspace.ReadConfig(p.Workspace)
			if err != nil {
				return nil, err
			}
			if c.Sandbox != nil {
				names = append(names, c.Sandbox.Image)
			}
		}
		projects, err := project.List(p)
		if err != nil {
			return nil, err
		}
		for _, n := range projects {
			pr, err := project.Load(p, n)
			if err != nil {
				return nil, err
			}
			names = append(names, pr.Image)
		}
		return names, nil
	}
}

// reserved returns the image names the workspace's own containers run
// from, as the inventory takes them (resource.Config.Reserved):
// ReservedImages, with the task image and box image of atl's environment
// and the workspace's own task image.
func (a *App) reserved() func() ([]string, error) {
	taskImage := strings.TrimSpace(os.Getenv("ATL_SANDBOX_IMAGE"))
	if a.Sandbox != nil {
		taskImage = a.Sandbox.Image
	}
	return ReservedImages(a.Paths, taskImage, os.Getenv("ATL_BOX_IMAGE"), a.OwnImage())
}

// resourceConfig is what the inventory reads: the workspace's tasks (all
// statuses) with their sandbox IDs, sessions and rw worktrees, the two
// ledgers, the image names the workspace's own containers run from
// (reserved), docker through a.docker(), and the resource log.
func (a *App) resourceConfig() resource.Config {
	return resource.Config{
		Run:      a.docker(),
		Sandbox:  a.Sandbox != nil,
		Tasks:    a.resourceTasks,
		Images:   a.imageRows,
		Volumes:  a.volumeRows,
		Reserved: a.reserved(),
		Now:      a.now,
		Logf:     a.resourceLogf,
	}
}

// resourceTasks are the workspace's tasks as the inventory takes them.
func (a *App) resourceTasks(ctx context.Context) ([]resource.Task, error) {
	tasks, err := a.Store.ListTasks(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(tasks))
	for i, t := range tasks {
		ids[i] = t.ID
	}
	sessions, err := a.Store.ListSessionsByTask(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]resource.Task, len(tasks))
	for i := range tasks {
		t := &tasks[i]
		rt := resource.Task{ID: t.ID, Slug: t.Slug, Status: t.Status, SandboxID: a.sandboxID(t), Ran: len(sessions[t.ID]) > 0}
		for _, s := range sessions[t.ID] {
			if s.State.Live() {
				rt.Live++
			}
		}
		for _, r := range t.Repos {
			if r.Mode == model.ModeRW {
				rt.Worktrees = append(rt.Worktrees, a.Paths.WorktreePath(t.Slug, r.Name))
			}
		}
		out[i] = rt
	}
	return out, nil
}

// imageRows is the image ledger.
func (a *App) imageRows(ctx context.Context) ([]resource.ImageRow, error) {
	rows, err := a.Store.ImageLedger(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]resource.ImageRow, len(rows))
	for i, u := range rows {
		out[i] = resource.ImageRow{TaskID: u.TaskID, ImageID: u.ImageID, Ref: u.Ref, Kind: u.Kind, Seeded: u.Seeded, At: u.At}
	}
	return out, nil
}

// volumeRows is the volume ledger, every task's.
func (a *App) volumeRows(ctx context.Context) ([]resource.VolumeRow, error) {
	rows, err := a.Store.VolumeLedger(ctx, 0)
	if err != nil {
		return nil, err
	}
	out := make([]resource.VolumeRow, len(rows))
	for i, u := range rows {
		out[i] = resource.VolumeRow{TaskID: u.TaskID, Name: u.Name}
	}
	return out, nil
}

// resourceLogf writes a line of the scans to the resource log
// (Paths.ResourceLog), once while the failure it tells of lasts: a line
// already written since the last scan that read everything (cleanScan) is
// not written again, so errors that persist while the TUI scans every few
// seconds, one or several, make a line each. Once a scan reads everything,
// the same error coming back is written again.
func (a *App) resourceLogf(format string, args ...any) {
	a.logOnce(&a.res.logged, fmt.Sprintf(format, args...))
}

// seedLogf writes a line of the seeding to the resource log, once in the
// App's life: a seeding tried again says what it skips once.
func (a *App) seedLogf(format string, args ...any) {
	a.logOnce(&a.res.seedLogged, fmt.Sprintf(format, args...))
}

// cleanScan notes that a scan read everything: the lines of the scans may
// be written again.
func (a *App) cleanScan() {
	a.res.logMu.Lock()
	a.res.logged = nil
	a.res.logMu.Unlock()
}

// logOnce writes msg to the resource log unless the set *seen has it, or
// is full (logCap). A log that cannot be written is ignored: the log never
// fails what writes to it.
func (a *App) logOnce(seen *map[string]bool, msg string) {
	a.res.logMu.Lock()
	defer a.res.logMu.Unlock()
	if (*seen)[msg] || len(*seen) >= logCap {
		return
	}
	if *seen == nil {
		*seen = map[string]bool{}
	}
	(*seen)[msg] = true
	if a.Paths.StateDir == "" || a.Paths.EnsureStateDir() != nil {
		return
	}
	f, err := os.OpenFile(a.Paths.ResourceLog(), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(f, "%s %s\n", a.now().UTC().Format(time.RFC3339), msg)
	_ = f.Close()
}

// scanner is the App's Scanner, made on first use.
func (a *App) scanner() *resource.Scanner {
	a.res.once.Do(func() { a.res.scanner = resource.NewScanner(a.resourceConfig()) })
	return a.res.scanner
}

// Resources refreshes part of the App's own inventory (the TUI's, kept
// between calls: docs/resources.md, "Refresh and caching") and returns it
// with what the refresh could not read. resource.PartObjects lists the
// objects and samples the running containers; once that scan has read
// everything, and the ledgers are not seeded yet, it starts their seeding
// in the background (SeedLedger). Then, when the scan reached docker, it
// reads the host's CPUs and memory until that has been read once
// (readHost), whatever became of the seeding: never while docker cannot be
// reached (or hangs), so a scan then waits for one docker call only.
// resource.PartDisk measures the sizes. A part already running is
// resource.ErrBusy, with the inventory as it is.
func (a *App) Resources(ctx context.Context, part resource.Part) (resource.Inventory, error) {
	s := a.scanner()
	switch part {
	case resource.PartObjects:
		err := s.Objects(ctx)
		inv := s.Snapshot()
		if err == nil {
			a.cleanScan()
			a.seedInBackground(inv)
		}
		if inv.Docker != nil {
			return inv, err
		}
		read, hostErr := a.readHost(ctx, s)
		switch {
		case hostErr != nil:
			a.res.hostMu.Lock()
			a.res.hostNext = a.now().Add(hostRetry) // docker answers, but not that
			a.res.hostMu.Unlock()
			err = errors.Join(hostErr, err)
		case read:
			inv = s.Snapshot()
		}
		return inv, err
	case resource.PartDisk:
		err := s.Disk(ctx)
		return s.Snapshot(), err
	}
	return resource.Inventory{}, fmt.Errorf("resources: no part %q", part)
}

// readHost reads the host's CPUs and memory into s (Scanner.Host) unless
// that has been read, or failed less than hostRetry ago (see Resources);
// read: it was read now. A host read running is no error.
func (a *App) readHost(ctx context.Context, s *resource.Scanner) (read bool, err error) {
	a.res.hostMu.Lock()
	skip := a.res.hostRead || a.now().Before(a.res.hostNext)
	a.res.hostMu.Unlock()
	if skip {
		return false, nil
	}
	err = s.Host(ctx)
	if errors.Is(err, resource.ErrBusy) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	a.res.hostMu.Lock()
	a.res.hostRead = true
	a.res.hostMu.Unlock()
	return true, nil
}

// CollectResources reads the inventory once, for a command: the host, the
// objects with one stats sample, and the sizes if disk
// (resource.Collect). What could be read is returned with what could not.
// The command seeds the ledgers after it has printed (SeedLedger).
func (a *App) CollectResources(ctx context.Context, disk bool) (resource.Inventory, error) {
	inv, err := resource.Collect(ctx, a.resourceConfig(), disk)
	if err == nil {
		a.res.mu.Lock()
		a.res.collected = &inv
		a.res.mu.Unlock()
	}
	return inv, err
}

// ResolveResource finds the object of the workspace's inventory that ref
// names (resource.Inventory.Find), of kind (any when ""), from a scan of
// the objects made now. Only objects of the workspace's tasks, and the
// Shared images, are found. None is an error wrapping store.ErrNotFound,
// several one wrapping store.ErrAmbiguous that lists them.
func (a *App) ResolveResource(ctx context.Context, ref string, kind resource.Kind) (resource.Object, error) {
	s := resource.NewScanner(a.resourceConfig())
	scanErr := s.Objects(ctx)
	inv := s.Snapshot()
	if inv.Docker != nil {
		return resource.Object{}, fmt.Errorf("docker cannot be reached: %w", inv.Docker)
	}
	what := "object"
	if kind != "" {
		what = string(kind)
	}
	found := inv.Find(ref, kind)
	switch len(found) {
	case 0:
		err := fmt.Errorf("no %s %q among the resources of this workspace's tasks: %w", what, ref, store.ErrNotFound)
		if scanErr != nil {
			err = fmt.Errorf("%w (some could not be read: %v)", err, scanErr)
		}
		return resource.Object{}, err
	case 1:
		return found[0], nil
	}
	var names []string
	kinds := map[resource.Kind]bool{}
	for _, o := range found {
		kinds[o.Kind] = true
		names = append(names, fmt.Sprintf("%s %s (%s)", o.Kind, o.Name, shortObjectID(o)))
	}
	hint := ""
	if len(kinds) > 1 {
		hint = "; name its kind"
	}
	return resource.Object{}, fmt.Errorf("%q names %d objects: %s%s: %w", ref, len(found), strings.Join(names, ", "), hint, store.ErrAmbiguous)
}

// DefaultLogTail is how many of a container's last log lines atl res logs
// shows when not told (docker logs --tail).
const DefaultLogTail = 200

// shellScript is the shell atl res shell starts in a container: bash if it
// has one, else sh. It looks for bash first, since an exec that fails ends
// sh at once (`exec bash || exec sh` never gets to sh).
const shellScript = "command -v bash >/dev/null 2>&1 && exec bash; exec sh"

// ResourceLogs returns the command line that shows the logs of the
// container ref names (docs/resources.md, CLI): docker logs of its full ID,
// its last tail lines, and with follow what comes next too. Only a
// container of the workspace's inventory resolves (ResolveResource): the
// task container or one a task created. It only reads.
func (a *App) ResourceLogs(ctx context.Context, ref string, follow bool, tail int) ([]string, error) {
	if err := outsideSandbox("show a container's logs"); err != nil {
		return nil, err
	}
	if tail < 0 {
		return nil, fmt.Errorf("a tail of %d lines: it takes 0 or more", tail)
	}
	o, err := a.ResolveResource(ctx, ref, resource.KindContainer)
	if err != nil {
		return nil, err
	}
	argv := []string{"docker", "logs"}
	if follow {
		argv = append(argv, "--follow")
	}
	return append(argv, "--tail", strconv.Itoa(tail), o.ID), nil
}

// ResourceShell returns the command line that opens an interactive shell
// (shellScript) in the running container ref names, by its full ID
// (docs/resources.md, CLI): in the task container as a session runs there
// (sandbox.ExecArgv: your user, in the task dir); in one a task created,
// as its image's user; with root, as root (-u 0). Only a container of the
// workspace's inventory resolves (ResolveResource). It needs a terminal,
// which the caller gives it.
func (a *App) ResourceShell(ctx context.Context, ref string, root bool) ([]string, error) {
	if err := outsideSandbox("open a shell in a container"); err != nil {
		return nil, err
	}
	o, err := a.ResolveResource(ctx, ref, resource.KindContainer)
	if err != nil {
		return nil, err
	}
	if o.State != "running" {
		return nil, fmt.Errorf("container %s is %s, not running: a shell needs it running", o.Name, cmp.Or(o.State, "in no known state"))
	}
	shell := []string{"sh", "-c", shellScript}
	var argv []string
	if o.Agent {
		t, err := a.Store.GetTaskBrief(ctx, o.TaskID)
		if err != nil {
			return nil, err
		}
		argv = sandbox.ExecArgv(o.ID, a.Paths.TaskDir(t.Slug), nil, shell)
	} else {
		argv = append([]string{"docker", "exec", "-it", o.ID}, shell...)
	}
	if root {
		argv = slices.Insert(argv, 2, "-u", "0") // right after docker exec
	}
	return argv, nil
}

// shortObjectID is o's ID as docker shows it short: 12 hex digits.
func shortObjectID(o resource.Object) string {
	id := strings.TrimPrefix(o.ID, "sha256:")
	if o.Kind == resource.KindVolume || o.Kind == resource.KindWorktree || len(id) <= 12 {
		return o.ID
	}
	return id[:12]
}

// seedInBackground starts SeedLedger's seeding from inv, an inventory read
// without an error, unless it has finished in this workspace, runs, or
// the App is closed. It runs for at most seedTimeout, apart from the scan
// that started it; Close cancels it (stopSeeding).
func (a *App) seedInBackground(inv resource.Inventory) {
	if a.res.seeded.Load() {
		return
	}
	a.res.mu.Lock()
	defer a.res.mu.Unlock()
	if a.res.closed || !a.res.seeding.CompareAndSwap(false, true) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), seedTimeout)
	a.res.seedCancel = cancel
	a.res.seedWG.Add(1)
	go func() {
		defer a.res.seedWG.Done()
		defer a.res.seeding.Store(false)
		defer cancel()
		_ = a.seed(ctx, &inv)
	}()
}

// stopSeeding cancels a background seeding, starts no other, and waits for
// it to end, at most seedCloseWait: once it returns, the seeding writes
// nothing more (each of its writes takes the cancelled context).
func (a *App) stopSeeding() {
	a.res.mu.Lock()
	a.res.closed = true
	cancel := a.res.seedCancel
	a.res.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	done := make(chan struct{})
	go func() {
		a.res.seedWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(seedCloseWait):
	}
}

// SeedLedger seeds the ledgers once per workspace (docs/resources.md,
// "Seeding the ledgers"), unless that has finished (Store.LedgerSeeded):
// the containers the workspace's tasks created before their gates recorded
// anything are recorded as if their gates had seen them. Best effort, it
// only reads Docker, and it skips, with a line in the resource log, what is
// gone or cannot be read. It seeds from the last inventory
// CollectResources read without an error, else from a scan of the objects
// made now; a scan with an error seeds nothing. The ledgers are marked
// seeded only once every container was gone through: when docker cannot
// be reached, a call times out, ctx ends or a row cannot be written, the
// next inventory tries again. Its error is for the caller to drop: it
// never fails a command.
func (a *App) SeedLedger(ctx context.Context) error {
	if !a.res.seeding.CompareAndSwap(false, true) {
		return nil // one runs, from the TUI's scan
	}
	defer a.res.seeding.Store(false)
	a.res.mu.Lock()
	inv := a.res.collected
	a.res.mu.Unlock()
	return a.seed(ctx, inv)
}

// seed is SeedLedger, from inv (nil: a scan made now), under the caller's
// claim of res.seeding.
func (a *App) seed(ctx context.Context, inv *resource.Inventory) error {
	if a.res.seeded.Load() {
		return nil
	}
	done, err := a.Store.LedgerSeeded(ctx)
	if err != nil {
		return fmt.Errorf("seeding the ledgers: %w", err)
	}
	if done {
		a.res.seeded.Store(true)
		return nil
	}
	if inv == nil {
		s := resource.NewScanner(a.resourceConfig())
		err := s.Objects(ctx)
		snap := s.Snapshot()
		if err != nil {
			return fmt.Errorf("seeding the ledgers: %w", err)
		}
		inv = &snap
	}
	if inv.Docker != nil {
		return fmt.Errorf("seeding the ledgers: docker cannot be reached: %w", inv.Docker)
	}
	reserved, err := a.reserved()()
	if err != nil {
		return fmt.Errorf("seeding the ledgers: the image names atl uses: %w", err)
	}
	sd := &seeder{a: a, run: a.docker(), reserved: reserved, shared: map[string]bool{},
		images: map[string]seedLookup{}, volumes: map[string]seedLookup{}}
	for _, o := range inv.Shared {
		sd.shared[o.ID] = true
	}
	var errs []error
	for _, tr := range inv.Tasks {
		for _, o := range tr.Objects {
			if o.Kind != resource.KindContainer {
				continue
			}
			if err := sd.container(ctx, tr.Task, o); err != nil {
				if sd.stop != nil {
					a.seedLogf("seeding the ledgers: not finished, tried again later: %s", oneLine(err.Error()))
					return fmt.Errorf("seeding the ledgers: %w", err)
				}
				errs = append(errs, err)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("seeding the ledgers: %w", err)
	}
	if err := errors.Join(errs...); err != nil {
		a.seedLogf("seeding the ledgers: not finished, tried again later: %s", oneLine(err.Error()))
		return fmt.Errorf("seeding the ledgers: %w", err)
	}
	if err := a.Store.MarkLedgerSeeded(ctx); err != nil {
		a.seedLogf("seeding the ledgers: not marked done, tried again later: %s", oneLine(err.Error()))
		return fmt.Errorf("seeding the ledgers: %w", err)
	}
	a.res.seeded.Store(true)
	return nil
}

// seeder records the ledger rows of the containers of one seeding, each
// image and volume looked up once.
type seeder struct {
	a               *App
	run             sandbox.Runner
	reserved        []string              // the image names atl uses (App.reserved)
	shared          map[string]bool       // the IDs of the inventory's Shared images
	images, volumes map[string]seedLookup // by ID, by name
	// stop is why the seeding cannot go on: docker cannot be reached, or a
	// call timed out or was cancelled. It is not finished then.
	stop error
}

// seedLookup is what docker told of an image or volume: its labels, or
// why it was not read (a line for the log).
type seedLookup struct {
	labels map[string]string
	skip   string
}

// container records what container o of task t ran (its image, as used,
// by ID, with the ref it was made from) and the volumes it mounts, marked
// seeded, at its creation, as t's gate would have. It records only what
// the inventory would attribute to t: not the image of the task container
// (atl makes it, not the task through its gate), no Shared image nor one
// the reserved names name (if they changed later, a row would make an
// image atl runs from, or the user's, the task's), no image with another
// task's label, no volume but one labelled as t's or one Docker made up
// for a container. What is gone or cannot be read is skipped with a line
// in the log. Its error is a row that could not be written, or s.stop.
func (s *seeder) container(ctx context.Context, t resource.Task, o resource.Object) error {
	skip := func(what, why string) {
		s.a.seedLogf("seeding the ledgers: task %s: container %s: %s: %s; skipped", t.Slug, shortObjectID(o), what, why)
	}
	at := o.Created
	var errs []error
	switch {
	case o.Agent, s.shared[o.ImageID], o.Image != "" && namedReserved(o.Image, s.reserved):
		// atl's own image: never the task's
	case o.ImageID == "":
		skip("its image", "docker did not tell which it is")
	default:
		switch l := s.lookup(ctx, s.images, o.ImageID, "image", "{{json .Config.Labels}}"); {
		case s.stop != nil:
			return s.stop
		case l.skip != "":
			skip("image "+o.ImageID, l.skip)
		case foreign(l.labels, t.SandboxID):
			// another task's image: never this one's
		default:
			errs = append(errs, s.a.Store.RecordImage(ctx, store.ImageUse{
				TaskID: t.ID, ImageID: o.ImageID, Ref: sandbox.LedgerRef(o.Image, o.ImageID),
				Kind: store.LedgerUsed, Seeded: true, At: at,
			}))
		}
	}
	for _, name := range o.Mounts {
		l := s.lookup(ctx, s.volumes, name, "volume", "{{json .Labels}}")
		switch {
		case s.stop != nil:
			return s.stop
		case l.skip != "":
			skip("volume "+name, l.skip)
		case !ownVolume(name, l.labels, t.SandboxID):
			// another task's, or a named volume (the user's own, say)
		default:
			errs = append(errs, s.a.Store.RecordVolume(ctx, store.VolumeUse{
				TaskID: t.ID, Name: name, ContainerID: o.ID, Seeded: true, At: at,
			}))
		}
	}
	return errors.Join(errs...)
}

// namedReserved reports whether ref is one of the reserved image names,
// as dockerd reads them.
func namedReserved(ref string, reserved []string) bool {
	for _, n := range reserved {
		if n = strings.TrimSpace(n); n != "" && sandbox.SameImage(ref, n) {
			return true
		}
	}
	return false
}

// foreign reports whether labels carry another task label than id's.
func foreign(labels map[string]string, id string) bool {
	v, ok := labels[sandbox.LabelTask]
	return ok && v != id
}

// ownVolume reports whether the volume name, with labels, is one the
// inventory attributes to the task of sandbox ID id when its container
// mounts it: labelled with id, or unlabelled and made up by Docker.
func ownVolume(name string, labels map[string]string, id string) bool {
	if v, ok := labels[sandbox.LabelTask]; ok {
		return v == id
	}
	return resource.AnonymousVolume(name, labels)
}

// lookup inspects the image or volume (kind) of ID or name key, once per
// seeding (cache), for its labels (format). A call that timed out or was
// cancelled is s.stop: the seeding is not finished. Another error that is
// not docker's "No such" is a skip if docker still answers a probe, else
// s.stop.
func (s *seeder) lookup(ctx context.Context, cache map[string]seedLookup, key, kind, format string) seedLookup {
	if l, ok := cache[key]; ok {
		return l
	}
	var l seedLookup
	out, expired, err := s.call(ctx, kind, "inspect", "--format", format, key)
	switch {
	case expired:
		s.stop = fmt.Errorf("%s %s: not read in time: %w", kind, key, err)
		return l
	case sandbox.IsNoSuch(err):
		l.skip = "gone"
	case err != nil:
		if !s.reachable(ctx) {
			s.stop = err
			return l
		}
		l.skip = "cannot be read: " + oneLine(err.Error())
	default:
		if out = strings.TrimSpace(out); out != "" && out != "null" {
			if err := json.Unmarshal([]byte(out), &l.labels); err != nil {
				l.skip = "cannot be read: " + oneLine(err.Error())
			}
		}
	}
	cache[key] = l
	return l
}

// reachable reports whether docker still answers, after a call failed
// with another error than "No such": the object could not be read, or
// docker cannot be reached (or the call ran out of time), which stops the
// seeding.
func (s *seeder) reachable(ctx context.Context) bool {
	_, expired, err := s.call(ctx, "version", "--format", "{{.Server.Version}}")
	return err == nil && !expired
}

// call runs docker with args, for at most seedCallTimeout; expired: the
// call's context ended (timed out, or ctx did) before it returned.
func (s *seeder) call(ctx context.Context, args ...string) (out string, expired bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, seedCallTimeout)
	defer cancel()
	out, err = s.run(ctx, args...)
	return out, err != nil && ctx.Err() != nil, err
}
