package resource

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andreujuanc/atelier/internal/sandbox"
)

// The time a docker call may take: one of the object scan's, docker system
// df, and all the worktrees' DirSize of a disk pass together. Variables
// for the tests.
var (
	callTimeout = 10 * time.Second
	dfTimeout   = 90 * time.Second
	duTimeout   = 5 * time.Minute
)

// ErrBusy is the error of a Scanner part called while the same part runs:
// the call does nothing, and the result of the one running will be in
// the next Snapshot.
var ErrBusy = errors.New("a refresh of this part runs")

// Scanner keeps the last result of each part of a scan (Objects, Disk,
// Host) and makes an Inventory of them (Snapshot). Its methods may be
// called from several goroutines; each part runs once at a time
// (ErrBusy).
type Scanner struct {
	c                      Config
	objects, disk, hostRun atomic.Bool // a part runs

	mu       sync.Mutex
	raw      Raw
	tasks    []Task
	images   []ImageRow
	volumes  []VolumeRow
	reserved []string
}

// NewScanner returns a Scanner that reads from c, with nothing scanned
// yet.
func NewScanner(c Config) *Scanner {
	if c.Run == nil {
		c.Run = sandbox.Docker
	}
	if c.Du == nil {
		c.Du = DirSize
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Logf == nil {
		c.Logf = func(string, ...any) {}
	}
	return &Scanner{c: c, raw: Raw{Sandbox: c.Sandbox}}
}

// Snapshot is the Inventory of the last result of each part. It does no
// I/O.
func (s *Scanner) Snapshot() Inventory {
	s.mu.Lock()
	raw, tasks, images, volumes, reserved := s.raw, s.tasks, s.images, s.volumes, s.reserved
	s.mu.Unlock()
	return Attribute(raw, tasks, images, volumes, reserved)
}

// Host reads the host's CPUs and memory (docker info), which later scans
// keep: they do not change while atl runs.
func (s *Scanner) Host(ctx context.Context) error {
	if !s.hostRun.CompareAndSwap(false, true) {
		return ErrBusy
	}
	defer s.hostRun.Store(false)
	out, err := s.run(ctx, callTimeout, "info", "--format", "{{.NCPU}} {{.MemTotal}}")
	if err != nil {
		return err
	}
	ncpu, mem, err := parseInfo(out)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.raw.NCPU, s.raw.MemTotal = ncpu, mem
	s.mu.Unlock()
	return nil
}

// Objects reads the tasks and the ledgers, looks for the tasks' worktrees,
// lists the Docker objects that may be the workspace's, and samples the
// running ones among its containers with one docker stats call
// (docs/resources.md, "What Objects runs"). It measures no size but the
// images' (docker image inspect has them).
//
// When docker cannot be reached (its first call fails), the Docker objects
// are dropped and Inventory.Docker holds docker's error, which is also
// returned; the worktrees stay. Any other failure leaves out what it
// concerns, keeps the rest, and is returned. When the tasks cannot be
// read, nothing changes.
func (s *Scanner) Objects(ctx context.Context) error {
	if !s.objects.CompareAndSwap(false, true) {
		return ErrBusy
	}
	defer s.objects.Store(false)
	var tasks []Task
	if s.c.Tasks != nil {
		var err error
		if tasks, err = s.c.Tasks(ctx); err != nil {
			return fmt.Errorf("resources: cannot read the tasks: %w", err)
		}
	}
	var errs []error
	var images []ImageRow
	var volumes []VolumeRow
	var reserved []string
	var reservedErr error
	if s.c.Images != nil {
		var err error
		if images, err = s.c.Images(ctx); err != nil {
			errs = append(errs, fmt.Errorf("resources: cannot read the image ledger: %w", err))
		}
	}
	if s.c.Volumes != nil {
		var err error
		if volumes, err = s.c.Volumes(ctx); err != nil {
			errs = append(errs, fmt.Errorf("resources: cannot read the volume ledger: %w", err))
		}
	}
	if s.c.Reserved != nil {
		var err error
		if reserved, err = s.c.Reserved(); err != nil {
			reservedErr = fmt.Errorf("resources: cannot read the image names atl uses, so no image is shown: %w", err)
			errs = append(errs, reservedErr)
		}
	}
	worktrees := map[string]bool{}
	for _, t := range tasks {
		for _, p := range t.Worktrees {
			fi, err := os.Lstat(p)
			worktrees[p] = err == nil && fi.IsDir()
		}
	}
	l := s.list(ctx, tasks, images, volumes, reserved)
	if ctx.Err() != nil {
		return ctx.Err() // cut short: not a result
	}
	errs = append(errs, l.errs...)
	for _, err := range errs {
		s.c.Logf("%v", err)
	}
	now := s.c.Now()
	s.mu.Lock()
	s.tasks, s.images, s.volumes, s.reserved = tasks, images, volumes, reserved
	s.raw.Objects, s.raw.Stats, s.raw.Worktrees, s.raw.Docker = l.objects, l.stats, worktrees, l.down
	s.raw.ObjectsAt, s.raw.StatsAt = now, l.statsAt
	s.raw.ContainersErr, s.raw.ImagesErr = l.containersErr, reservedErr
	s.mu.Unlock()
	return errors.Join(errs...)
}

// listing is what an object scan read from docker.
type listing struct {
	objects []RawObject
	stats   map[string]Stats
	statsAt time.Time
	down    error // docker could not be reached
	// containersErr is the failures of the containers' listings and
	// inspection (Raw.ContainersErr).
	containersErr error
	errs          []error
}

// list runs the docker calls of an object scan. Only the containers that
// carry atl's labels are ever listed, and only those whose label is one
// of tasks' sandbox IDs are inspected; so for networks. Every volume and
// image is listed, by name only, so that what the ledger and the shared
// names point to is inspected only if it is there.
func (s *Scanner) list(ctx context.Context, tasks []Task, images []ImageRow, volumes []VolumeRow, reserved []string) listing {
	var l listing
	ours := map[string]bool{}
	taskIDs := map[int64]bool{}
	for _, t := range tasks {
		if t.SandboxID != "" {
			ours[t.SandboxID] = true
		}
		taskIDs[t.ID] = true
	}
	fail := func(err error) { l.errs = append(l.errs, err) }
	failContainers := func(err error) {
		fail(err)
		l.containersErr = errors.Join(l.containersErr, err)
	}

	// Containers: by either label, the task's first: docker's failure
	// there is docker unreachable.
	var cids []string
	for i, label := range []string{sandbox.LabelTask, sandbox.LabelAgent} {
		out, err := s.run(ctx, callTimeout, "ps", "-a", "--no-trunc", "--filter", "label="+label, "--format", labelFormat(".ID", label))
		if err != nil {
			if i == 0 {
				l.down = err
				l.errs, l.containersErr = []error{err}, err
				return l
			}
			failContainers(err)
			continue
		}
		ls, err := parseListed("ps", out, true)
		if err != nil {
			failContainers(err)
		}
		for _, e := range ls {
			if ours[e.label] && !slices.Contains(cids, e.id) {
				cids = append(cids, e.id)
			}
		}
	}
	containers, err := s.inspect(ctx, []string{"container", "inspect", "--format", "{{json .}}"}, cids, parseContainers)
	if err != nil {
		failContainers(err)
	}
	usedImages, mounted := map[string]bool{}, map[string]bool{}
	var running []string
	for _, c := range containers {
		if id, _ := containerTask(c.Labels); !ours[id] {
			continue
		}
		l.objects = append(l.objects, c)
		usedImages[c.ImageID] = true
		for _, m := range c.Mounts {
			mounted[m] = true
		}
		if c.State == "running" {
			running = append(running, c.ID)
		}
	}

	// Networks.
	if out, err := s.run(ctx, callTimeout, "network", "ls", "--no-trunc", "--filter", "label="+sandbox.LabelTask, "--format", labelFormat(".ID", sandbox.LabelTask)); err != nil {
		fail(err)
	} else {
		ls, err := parseListed("network ls", out, true)
		if err != nil {
			fail(err)
		}
		var ids []string
		for _, e := range ls {
			if ours[e.label] {
				ids = append(ids, e.id)
			}
		}
		nets, err := s.inspect(ctx, []string{"network", "inspect", "--format", "{{json .}}"}, ids, parseNetworks)
		if err != nil {
			fail(err)
		}
		l.objects = append(l.objects, nets...)
	}

	// Volumes: labelled with a task's ID, or unlabelled and named by the
	// ledger or a container's mounts.
	ledgered := map[string]bool{}
	for _, v := range volumes {
		if taskIDs[v.TaskID] {
			ledgered[v.Name] = true
		}
	}
	if out, err := s.run(ctx, callTimeout, "volume", "ls", "--format", labelFormat(".Name", sandbox.LabelTask)); err != nil {
		fail(err)
	} else {
		ls, err := parseListed("volume ls", out, false)
		if err != nil {
			fail(err)
		}
		var names []string
		for _, e := range ls {
			if ours[e.label] || (e.label == "" && (ledgered[e.id] || mounted[e.id])) {
				names = append(names, e.id)
			}
		}
		vols, err := s.inspect(ctx, []string{"volume", "inspect", "--format", "{{json .}}"}, names, parseVolumes)
		if err != nil {
			fail(err)
		}
		l.objects = append(l.objects, vols...)
	}

	// Images: those with a task's label (any: a label is read by
	// inspect), and, of those on the daemon, those the ledger's IDs, the
	// containers and the reserved names point to.
	var want []string
	addImage := func(id string) {
		if id != "" && !slices.Contains(want, id) {
			want = append(want, id)
		}
	}
	if out, err := s.run(ctx, callTimeout, "image", "ls", "--no-trunc", "--filter", "label="+sandbox.LabelTask, "--format", "{{.ID}}"); err != nil {
		fail(err)
	} else {
		ls, err := parseImageList(out)
		if err != nil {
			fail(err)
		}
		for _, e := range ls {
			addImage(e.id)
		}
	}
	// A ledger row with a ref only names no image (see Attribute).
	var ledgerIDs []string
	for _, u := range images {
		if taskIDs[u.TaskID] && u.ImageID != "" {
			ledgerIDs = append(ledgerIDs, u.ImageID)
		}
	}
	if out, err := s.run(ctx, callTimeout, "image", "ls", "--no-trunc", "--format", "{{.ID}}\t{{.Repository}}:{{.Tag}}"); err != nil {
		fail(err)
		for _, id := range ledgerIDs {
			addImage(id) // gone ones fall to inspect's "No such"
		}
	} else {
		ls, err := parseImageList(out)
		if err != nil {
			fail(err)
		}
		for _, e := range ls {
			if slices.Contains(ledgerIDs, e.id) || (e.ref != "" && namedBy([]string{e.ref}, reserved)) {
				addImage(e.id)
			}
		}
	}
	for id := range usedImages {
		addImage(id)
	}
	slices.Sort(want) // the same argv for the same daemon
	imgs, err := s.inspect(ctx, []string{"image", "inspect", "--format", "{{json .}}"}, want, parseImages)
	if err != nil {
		fail(err)
	}
	l.objects = append(l.objects, imgs...)

	// Stats: one sample of the running containers.
	if len(running) > 0 {
		stats, err := s.stats(ctx, running)
		if err != nil {
			fail(err)
		}
		if stats != nil {
			l.stats, l.statsAt = stats, s.c.Now()
		}
	}
	return l
}

// noSuchContainer finds the containers docker stats names as gone.
var noSuchContainer = regexp.MustCompile(`(?i)no such container:?\s*([0-9a-f]{12,64})`)

// stats runs docker stats once for ids. A container removed since the
// listing makes docker fail and tell nothing of the others: the call is
// then made once more without those it names.
func (s *Scanner) stats(ctx context.Context, ids []string) (map[string]Stats, error) {
	args := []string{"stats", "--no-stream", "--no-trunc", "--format", "{{json .}}"}
	out, err := s.run(ctx, callTimeout, append(args, ids...)...)
	if sandbox.IsNoSuch(err) {
		left := ids
		for _, m := range noSuchContainer.FindAllStringSubmatch(err.Error(), -1) {
			left = slices.DeleteFunc(slices.Clone(left), func(id string) bool { return strings.HasPrefix(id, m[1]) })
		}
		if len(left) == 0 || len(left) == len(ids) {
			return nil, err
		}
		out, err = s.run(ctx, callTimeout, append(args, left...)...)
	}
	if err != nil {
		return nil, err
	}
	return parseStats(out, s.c.Now())
}

// inspect runs the docker inspect command cmd for items, all at once, and
// reads the answer with parse. One of them removed since its listing makes
// docker fail and drop what it told of the others: each is then inspected
// alone, and those gone are skipped.
func (s *Scanner) inspect(ctx context.Context, cmd, items []string, parse func(string) ([]RawObject, error)) ([]RawObject, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out, err := s.run(ctx, callTimeout, append(slices.Clone(cmd), items...)...)
	if sandbox.IsNoSuch(err) {
		var outs []string
		for _, it := range items {
			o, err := s.run(ctx, callTimeout, append(slices.Clone(cmd), it)...)
			if sandbox.IsNoSuch(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			outs = append(outs, o)
		}
		out, err = strings.Join(outs, "\n"), nil
	}
	if err != nil {
		return nil, err
	}
	return parse(out)
}

// Disk measures, on demand, the volumes and the containers' writable
// layers (one docker system df -v) and, with DirSize (Config.Du), the
// worktrees the last object scan found. Before any object scan it does
// nothing: no docker call, no walk. A worktree that cannot all be read
// keeps what was counted, as a lower bound (Object.Partial). When docker
// system df fails, or the last object scan could not reach docker, the
// previous sizes of Docker objects stay, and so does Inventory.DiskAt,
// the time of the last docker system df read; the worktrees are measured
// all the same.
func (s *Scanner) Disk(ctx context.Context) error {
	if !s.disk.CompareAndSwap(false, true) {
		return ErrBusy
	}
	defer s.disk.Store(false)
	snap := s.Snapshot()
	if snap.ObjectsAt.IsZero() {
		return nil
	}
	var paths []string
	for _, tr := range snap.Tasks {
		for _, o := range tr.Objects {
			if o.Kind == KindWorktree {
				paths = append(paths, o.ID)
			}
		}
	}
	s.mu.Lock()
	down := s.raw.Docker
	s.mu.Unlock()

	var errs []error
	var containers, volumes map[string]Measure
	if down == nil {
		out, err := s.run(ctx, dfTimeout, "system", "df", "-v", "--format", "{{json .}}")
		var cs, vs map[string]int64
		if err == nil {
			cs, vs, err = parseDf(out)
		}
		if err != nil {
			s.c.Logf("resources: sizes of the Docker objects: %v", err)
			errs = append(errs, err)
		}
		if cs != nil {
			at := s.c.Now()
			containers, volumes = map[string]Measure{}, map[string]Measure{}
			for id, n := range cs {
				containers[id] = Measure{Size: n, At: at}
			}
			for name, n := range vs {
				volumes[name] = Measure{Size: n, At: at}
			}
		}
	}

	du := map[string]Measure{}
	dctx, cancel := context.WithTimeout(ctx, duTimeout)
	defer cancel()
	for _, p := range paths {
		n, partial, err := s.c.Du(dctx, p)
		switch {
		case errors.Is(err, os.ErrNotExist) && n == 0:
			continue // gone since
		case err != nil:
			s.c.Logf("resources: size of %s: %v", p, err)
			errs = append(errs, fmt.Errorf("size of %s: %w", p, err))
			partial = true
		}
		du[p] = Measure{Size: n, Partial: partial, At: s.c.Now()}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	s.mu.Lock()
	if containers != nil {
		s.raw.Containers, s.raw.Volumes = containers, volumes
		s.raw.DiskAt = s.c.Now()
	}
	if len(du) > 0 {
		merged := make(map[string]Measure, len(s.raw.Du)+len(du))
		for p, m := range s.raw.Du {
			merged[p] = m
		}
		for p, m := range du {
			merged[p] = m
		}
		s.raw.Du = merged
	}
	s.mu.Unlock()
	return errors.Join(errs...)
}

// run runs docker with args, for at most timeout.
func (s *Scanner) run(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return s.c.Run(ctx, args...)
}

// Collect is one scan, for a command: Host, Objects, and Disk if disk,
// then the Snapshot. What could be read is returned with every error
// joined; when docker cannot be reached, its error once.
func Collect(ctx context.Context, c Config, disk bool) (Inventory, error) {
	s := NewScanner(c)
	hostErr := s.Host(ctx)
	errs := []error{s.Objects(ctx)}
	if disk {
		errs = append(errs, s.Disk(ctx))
	}
	inv := s.Snapshot()
	if inv.Docker == nil {
		errs = append([]error{hostErr}, errs...)
	}
	return inv, errors.Join(errs...)
}

// labelFormat is the docker ls format of field and the value of label,
// tab-separated (see parseListed).
func labelFormat(field, label string) string {
	return "{{" + field + "}}\t{{.Label \"" + label + "\"}}"
}
