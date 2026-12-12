# Resource management (design)

Status: design for review. Task `atelier-resource-management`. Nothing here is built yet. Based on
main at 1989ec5.

atl makes Docker objects for every task: its container, and, through the gate, whatever the
task's `docker` and `docker compose` create. It also makes worktrees on disk. A status change
already brings a task's resources in line with its status: moving it to backlog or closing it
removes everything that carries its Docker tag ([sandbox.md](sandbox.md#backlog-and-close)).
What is missing is a view of what each task costs, and a way to give resources back without
changing the status. This feature shows, per task of the current workspace, what exists and
what it costs (CPU, memory, disk). From the TUI and the CLI it can release resources step by
step and clean up what finished tasks left.

## Decisions

| | |
|---|---|
| scope | this workspace's tasks only, any status. An object is shown only if it maps to one of them, or is a shared image they run from |
| not shown | Docker objects atl did not make (host `docker run`, your own compose projects, kind, devcontainers); other workspaces' objects; the assistant's and the learner's containers; the tasks' Claude and Antigravity config dirs (transcripts) |
| where | new package `internal/resource`, on the host, with the docker CLI (`sandbox.Runner`). Not through the gate |
| ledger | Docker cannot label a pulled image, and an anonymous volume has no label. The gate records pulls and, on container create, the image and the container's volume mounts, in a ledger (two new tables). Best effort: it never refuses or slows a Docker call. Built images carry the task's Docker tag and need no ledger |
| release levels | one app function, `Release`, with three levels: 1 runtime (CPU, memory), 2 containers (disk), 3 everything on Docker (today's move to backlog). Suspend is level 1, free disk is level 2; `park`, `closeTask` and prune use level 3 |
| files | suspend, free disk and per-object actions touch Docker objects only. Level 3 also removes the run dir and gate log, as the status change does today; they are made again at the next launch |
| in use | never checked beforehand. Docker refuses `rmi` (without `-f`) and `volume rm` for anything in use; atl tries, and reports the refusal as "in use, kept": a skip, not an error |
| confirmation | the pattern of `atl status`: plan, show, ask. The TUI asks in its confirm dialog; the CLI asks on a terminal and needs `--yes` when stdin is not one. No `--force` in this feature |
| cost | the object list and CPU/memory are sampled only while the TUI runs, and once per `atl res` run, for this workspace's running containers only. Volume sizes and worktree `du` only on demand. No periodic `docker system df` |
| TUI | `M` ("monitor") opens the view. In it, `s` suspends a task and `f` frees its disk |
| status | suspend and free disk keep the task's status. `suspended` and `freed` are markers derived from Docker and session state, never stored |

## Goals

- Per task: its containers (state, CPU, memory, PIDs), networks, volumes (named and
  anonymous), the images it pulled, built or ran, and the disk its rw worktrees use.
- Short on RAM or disk: put a task you will not work on today to rest without changing its
  status. Suspend first, which gives back CPU and memory and loses nothing. Then, if needed,
  free its disk: containers are removed, and worktrees and conversations are kept.
- One prune that cleans up what finished tasks left on Docker, and the workspace's images no
  container uses.
- The shared images (the workspace's task image, base image, project images), with their size.
  Not removable here.
- A Resources block in the task panel, a full-screen view, and every action in the CLI.

## Non-goals

- Objects outside the scope above. The canonical clones and their shared `.git`. The build
  cache.
- The tasks' config dirs (`<workspace>/run/claude/<hash>`, `run/agy/<hash>`): not shown, not
  counted, never touched.
- Limits, quotas, alerts, history or graphs. Only the last sample is kept.
- Removing worktrees or branches: that is `atl status` and `atl repo rm`.
- Changes to `atl doctor`.
- `docker rmi -f`, `docker system prune`, `image prune`.

## Attribution model

Every object is attributed to a task of the workspace, to the Shared group, or hidden. Each
inventory builds the map from the database:

```
ids: sandbox ID → task
  for each task (all statuses): app.sandboxID(t) = sandbox.ID(t.Slug, p.TaskDir(t.Slug))
                                (internal/app/sandbox.go:39, internal/sandbox/sandbox.go:119)
```

`sandbox.ID` is `<slug>-<6 hex of the task dir>`, so another workspace's ID is never in the
map. The slug and the task dir never change, not even on `atl rename`
(internal/app/rename_test.go).

| kind | how it maps | source |
|---|---|---|
| task container | `atelier.agent=<id>` and no `atelier.task` label, the rule of `sandbox.Agent` (sandbox.go:499) | `docker ps -a` + inspect |
| task-created container | `atelier.task=<id>`, set by `Gate.label` (gate.go:911) | same |
| network, named volume | `atelier.task=<id>` (gateNetworkCreate; gateVolumeCreate, gate.go:921; a volume a mount names, gate.go:1497) | `network ls` / `volume ls --filter label=atelier.task` + inspect |
| anonymous volume | unlabelled; maps through a `volume_ledger` row of the task, and through the `Mounts` of an attributed container while it exists | ledger, container inspect |
| built image | `atelier.task=<id>` (`Gate.buildTags`, images.go:275); removable as `builtImages` (sandbox.go:966) decides: its tags in the task's namespace, or its ID when untagged | `image ls --filter label=atelier.task` |
| pulled image | an `image_ledger` row of the task | ledger |
| worktree | the task's rw repos at `p.WorktreePath(slug, repo)` (internal/config/config.go:132), if present | `model.Task.Repos` |

A container with both labels was created by the task (its image carried `atelier.agent`). It
is attributed by `atelier.task`, never as the task container. A label value not in the map
hides the object. A ledger volume that now carries another ID's `atelier.task` label is hidden.
So is an image with another ID's `atelier.task` label, whatever the ledger says. A ledger row
with a ref and no image ID attributes nothing (the tag may have moved to another image). An
image a ledger row knows by a shared or reserved ref is Shared. Attribution fails closed: when
the reserved names cannot be read no image is shown, and when a container listing or inspect
fails no marker is derived.

### Groups

- **Task**: open tasks (active, review; backlog with a live session) that have objects.
- **Finished**: closed tasks, and backlog tasks with no live session, that still have Docker
  objects (labelled with `atelier.task`, or a task container with `atelier.agent`). Moving to
  backlog and closing remove everything, and a failure keeps the old status
  ([tasks.md](tasks.md#closing)). So these come from an older atl, or from a failure that
  still let the status change. The inventory finds them itself, from its own listing; it
  shares no code with `atl doctor`'s similar check (internal/app/doctor.go:679).
- **Shared**: the images atl runs its own containers from: `atelier-task`, `atelier`,
  `atelier-base`, `ghcr.io/andreujuanc/atelier-base`, every workspace's own task image
  (`sandbox.WorkspaceImageName`, images.go:163), the workspace's `[sandbox] image` and every
  project's `image` (the list `app.ReservedImages` builds for the gate,
  internal/app/resources.go), and any image with `image.TaskLayerLabel`. Only those this
  workspace's tasks use, plus the workspace's own names. Shown with size, never removable here.
- Hidden: everything else, the assistant's and learner's containers included.

An image used by two tasks is listed under each, marked `also <slug>`, and counted once in
totals. An image whose tag moved (pulled again) stays attributed by its ID, shown as
`<untagged> (was postgres:16)`.

## Release levels

One app function, three levels. A status change already does the top level, and suspend and
free disk are the two below it. The names are placeholders.

```go
type ReleaseLevel int

const (
	ReleaseRuntime    ReleaseLevel = iota + 1 // 1: end sessions (resumable), stop the gate, docker stop the containers (kept) → CPU, memory
	ReleaseContainers                         // 2: level 1, then remove the containers (rm -v, never -f); volumes kept unless asked → disk
	ReleaseDocker                             // 3: today's park: sessions and gate as level 1 but the task container removed at once (rm -f), then everything with the tag, run dir, gate log
)

type ReleaseOpts struct {
	Volumes bool // level 2: also remove the task's volumes (labelled and ledger-known anonymous)
	EndTmux bool // kill the task's tmux session (park, close, prune)
}

// ReleasePlan follows StatusPlan (internal/app/status.go:206): Confirm,
// NeedsForce (always false here), Question, Lines, RepoLines (nil), so the
// TUI's confirm dialog and the CLI's confirmPlan (internal/cli/commands.go:727)
// take it as they are.
type ReleasePlan struct {
	Task       model.Task
	Level      ReleaseLevel
	Opts       ReleaseOpts
	Sessions   []model.Session   // live: ended, resumable
	Busy       []string          // busyLines (internal/app/restart.go:234): what runs that ending loses
	Running    []string          // running containers (sandbox.Running, sandbox.go:857)
	Containers []resource.Object // level 2: removed, Size = writable layer, measured now
	Volumes    []resource.Object // level 2 with Volumes: with the last disk pass's sizes
	Freed      int64
	dockerTag  string // as StatusPlan's
}

func (a *App) PlanRelease(ctx context.Context, t *model.Task, level ReleaseLevel, o ReleaseOpts) (*ReleasePlan, error)
func (a *App) Release(ctx context.Context, p *ReleasePlan) error                          // locks, re-checks, runs release
func (a *App) release(ctx context.Context, t *model.Task, level ReleaseLevel, o ReleaseOpts, check func(context.Context) error) error // under the caller's locks

func (p *ReleasePlan) Confirm() bool    // level 1: something runs, as park's Confirm; level 2: something is removed
func (p *ReleasePlan) Question() string // "Suspend %q?", "Free the disk of %q?"
func (p *ReleasePlan) Lines() []string  // what ends, stops, is removed and freed; what is lost; what is kept
```

Everything runs under `lockTask`, then `lockLaunches` (internal/app/repos.go:46, :62). That is
what `ChangeStatus` (status.go:352) holds when it calls `park` and `closeTask`, so those two call
the unexported `release`. `Release` refuses the assistant, as `ChangeStatus` does. A release
stays interruptible: cancelling ctx stops it at the step it is at, and running it again goes on.
The exception is a `check` (`closeTask` passes `checkLosses`): it runs once the sessions are
closed and before anything is removed, and once it has passed the rest runs to its end even if
ctx is cancelled, as a close does today. A move to backlog keeps today's interruptible
behaviour.

### What each level does

**Level 1, runtime:**

1. Sessions: `closeSessions` (internal/app/restart.go; `stopSessions` is its `rm -f` form)
   takes how it closes the task container as a parameter. Today it always runs `docker rm -f`.
   Level 1 passes `docker stop <full ID>`.
   The container runs `--init … sleep infinity` (`Spec.runArgs`, sandbox.go:210), so stopping
   it ends every process in it, each `docker exec`'d agent included. No agent reports its end,
   so its session becomes `stopped`, as with `rm -f`; the container and what is installed in
   it stay. The windows are then killed and the sessions marked stopped. On a failure, what was
   closed is resumed, as today.
2. tmux: only with `EndTmux`, `Tmux.KillSession`, which `endSessions` (status.go:528) runs
   when its `endTmux` is set. Suspend leaves the task's tmux session and your other windows in
   it alone.
3. Gate: `sandbox.StopAndWait(runDir, 15s)` (internal/sandbox/serve.go:345). It goes before
   the task-created containers, so none of them can create another through it meanwhile.
4. Task-created containers: `docker stop <id>` of each running one, by full ID; one already
   gone (a `--rm` container that ended) is told as such and the others go on.

**Level 2, containers:** level 1, then `docker rm -v <id>`, one per container, of the task
container (atl's own, `sandbox.Agent`) and every task-created container. They are stopped, so no `-f` is needed, and
`-v` takes their anonymous volumes with them. With `Volumes`, also `docker volume rm` (no `-f`)
of the task's labelled and ledger-known anonymous volumes.

**Level 3, Docker:** today's `park` steps, unchanged: `endSessions` (`stopSessions` with
`rm -f`, then the tmux session with `EndTmux`), then `removeSandbox` (status.go:552): gate,
`sandbox.Cleanup` (sandbox.go:820, which removes containers with `rm -f -v`, built images,
networks and volumes), run dir, gate log. Sessions and the gate are handled as in level 1.
Containers, though, are removed at once rather than stopped gracefully first: their volumes go
in the same step, so a clean shutdown would save nothing. It also keeps a move to backlog or a
close as fast as today, with the same `docker` calls.

The run dir and the gate log come back at the next launch. `ensureContainer`
(internal/app/sandbox.go:415) runs `sandbox.MakeRunDir` (sandbox.go:417 there), writes the
run dir's `task` file and installs atl in it. `startGate` then opens the gate log with
`O_CREATE` (`sandbox.start`, internal/sandbox/serve.go:269).

With `ATL_SANDBOX=off`, every Docker step runs only when the task may have something there
(`onDocker`, status.go:543), as today.

### Who calls it

| caller | level |
|---|---|
| Suspend: view `s`, `atl suspend <task>` | 1 |
| Free disk: view `f`, `atl res free <task> [--volumes]` | 2 (on a running task it suspends first: one plan, one question) |
| `park` (status.go:414), a move to backlog | 3 with `EndTmux`, then the status |
| `closeTask` (status.go:438), a close | 3 with `EndTmux` and `checkLosses` as its `check`, as today, then its file steps |
| prune | 3 with `EndTmux`, per finished task with leftovers, no status change |

`PlanStatus` (status.go:226) gets its sessions, containers and tag from
`PlanRelease(…, ReleaseDocker, …)`. Its `Confirm`, `Question` and `Lines` stay as they are.

### Comparison

| | Suspend | Free disk | Set to backlog | level |
|---|---|---|---|---|
| sessions | ended, resumable (`stopped`) | same | same | 1 |
| task's tmux session | kept | kept | killed | 3 (`EndTmux`) |
| gate | stopped | stopped | stopped; run dir and log removed | 1 (3 for the files) |
| task container | stopped, kept | removed | removed at once (`rm -f`) | 1, 2, 3 |
| task-created containers | stopped, kept | removed | removed at once | 1, 2, 3 |
| frees | CPU, memory | + container writable layers | + volumes, built images | 1, 2, 3 |
| data lost | work in flight of busy sessions (asked first) | + tools installed in the task container, data inside containers | + volume data, built images | 1, 2, 3 |
| volumes | kept | kept (removed with `--volumes`) | removed | 2 (option), 3 |
| networks, built images | kept | kept | removed | 3 |
| task status | unchanged | unchanged | backlog | caller |
| coming back | `r` resumes; container started | `r` resumes; new container from the image | `r` or `s` moves it to active; new container | |
| pulled images, worktrees, branch, conversations | kept | kept | kept | never |

## Data model

Migration v18 (`migrations[17]` in internal/store/store.go; main's last is v17, store.go:237).
It takes whatever number is next when it merges. Times are unix ms (`toMS`, store.go:512).

```sql
-- v18: the ledger (docs/resources.md). image_ledger: which task pulled or
-- ran which image, as its gate saw it, or as the one-off seeding found it
-- on containers (seeded = 1). image_id: full ID, '' when unresolved. ref:
-- the reference the task named, normalised, '' for a container made from an
-- ID. One row per (task, image, ref, kind): later events only move at.
CREATE TABLE image_ledger (
  task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  image_id TEXT NOT NULL DEFAULT '',
  ref TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL CHECK (kind IN ('pulled','used')),
  seeded INTEGER NOT NULL DEFAULT 0,
  at INTEGER NOT NULL,
  PRIMARY KEY (task_id, image_id, ref, kind)
);
CREATE INDEX image_ledger_image ON image_ledger(image_id);
-- volume_ledger: the volumes (Type volume) mounted by containers a task
-- created, so an anonymous one stays the task's after its container is gone.
CREATE TABLE volume_ledger (
  task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  name TEXT NOT NULL,
  container_id TEXT NOT NULL DEFAULT '',
  seeded INTEGER NOT NULL DEFAULT 0,
  at INTEGER NOT NULL,
  PRIMARY KEY (task_id, name)
);
CREATE INDEX volume_ledger_name ON volume_ledger(name);
-- One row once seeding has finished in this workspace. No row: not yet.
CREATE TABLE ledger_seed (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  done_at INTEGER NOT NULL
);
```

Volumes get their own table: a volume's identity is its name, while an image row is keyed by
ID, ref and kind. Upserts are single statements
(`ON CONFLICT … DO UPDATE SET at = max(at, excluded.at), seeded = min(seeded, excluded.seeded)`).
Rows go with their task (`ON DELETE CASCADE`); rows of gone objects stay and are ignored.

Store API (internal/store/ledger.go):

```go
type ImageUse struct {
	TaskID       int64
	ImageID, Ref string
	Kind         string // LedgerPulled | LedgerUsed
	Seeded       bool
	At           time.Time
}
type VolumeUse struct {
	TaskID            int64
	Name, ContainerID string
	Seeded            bool
	At                time.Time
}

func (s *Store) RecordImage(ctx context.Context, u ImageUse) error
func (s *Store) RecordVolume(ctx context.Context, u VolumeUse) error
func (s *Store) ImageLedger(ctx context.Context) ([]ImageUse, error)
func (s *Store) VolumeLedger(ctx context.Context, taskID int64) ([]VolumeUse, error) // 0: every task
func (s *Store) LedgerSeeded(ctx context.Context) (bool, error)
func (s *Store) MarkLedgerSeeded(ctx context.Context) error
```

## Gate changes

The gate already holds the database, scoped to its task: `hook.OpenTaskServer`
(internal/hook/gate.go:202) opens it with the hook's 500ms busy timeout
(internal/hook/hook.go:153), and every `TaskServer` method acts on its own task. The ledger
works the same way, through a callback, since `internal/sandbox` does not import the store.

```go
// internal/sandbox/ledger.go
type LedgerEvent struct {
	Kind        string   // "pulled" | "used"
	Ref         string   // normalised; "" for a create by ID
	ImageID     string   // full ID, resolved by the gate
	ContainerID string   // used only
	Volumes     []string // used only: names of the container's Type=volume mounts
	At          time.Time
}

// Gate.Ledger, if not nil, records an event, in the gate's ledger
// goroutine, never in a request's; its error is logged.
Ledger func(LedgerEvent) error
```

It is wired in `taskGate` (internal/cli/commands.go:991) as `g.Ledger = ts.RecordLedger`,
which writes for its own task with a 2s context. The assistant's gate has none.

Hook points: each handler forwards as today and then queues a job. The `ResponseWriter` given
to `g.forward` (gate.go:323) is wrapped in a `ledgerWriter`. It records the status and, for a
create, the first 4 KiB of the body. It implements `Unwrap()` so the proxy's flushes
(gate.go:169) still work.

| handler | queued when | job |
|---|---|---|
| `gateImagePull` (images.go:214) | status 200 | `pulled`: `GET /images/<ref>/json` → `Id`; not found means the pull failed, and nothing is recorded |
| `gateContainerCreate` (gate.go:1104) | status 201 with an `Id` | `used`: `GET /containers/<id>/json` → `Image` and the `Name` of each `volume` mount |

Builds are not hooked: their images carry the task's Docker tag. Lookups use the gate's
`call` (gate.go:337) with a 5s timeout.

The ledger is best effort:

- Jobs are queued after the reply is written, so the ledger never refuses, delays or changes a
  Docker call.
- One goroutine per gate (started in `Gate.init`, gate.go:160) reads a 64-job channel. When it
  is full, the job is dropped and one line goes to `gate-<slug>.log`.
- Jobs run one at a time. A failure is one log line and is not retried; queued jobs are dropped
  when the gate stops.
- A gate from an older atl writes nothing until the next launch replaces it (`sandbox.Ident`).

## internal/resource

A host-side package that lists and measures; it changes nothing. It imports `internal/sandbox`
and `internal/model`, not the store: `app` passes tasks and ledger rows in.

```go
package resource

type Kind string  // "container" | "network" | "volume" | "image" | "worktree"
type Group string // "task" | "finished" | "shared"
type Part string  // "objects" (with stats) | "disk" (volume sizes, container layers, worktrees)
type Rest string  // "" | "suspended" | "freed"

type Task struct {
	ID        int64
	Slug      string
	Status    model.Status
	SandboxID string
	Worktrees []string
	Live      int  // sessions in a live state in the database
	Ran       bool // the task has had a session
}

type ImageRow struct {
	TaskID       int64
	ImageID, Ref string
	Kind         string
	Seeded       bool
	At           time.Time
}
type VolumeRow struct {
	TaskID int64
	Name   string
}

type Stats struct {
	CPU      float64 // percent of one CPU, as docker stats
	Mem      int64
	MemLimit int64
	PIDs     int
	At       time.Time
}

type Object struct {
	Kind      Kind
	ID        string // full Docker ID; a volume's name; a worktree's path
	Name      string
	TaskID    int64 // 0: Shared
	Agent     bool  // the task container
	Anonymous bool  // volume
	Built     bool  // image: carries the task's Docker tag
	State     string
	ImageID   string // container
	Image     string // container: the ref it was made from
	Mounts    []string // container: its volume names
	Created   time.Time
	Size      int64 // -1 unknown
	SizeAt    time.Time
	Partial   bool // worktree
	Stats     *Stats
	Refs      []string   // image, familiar form
	Uses      []ImageRow // image
}

type TaskResources struct {
	Task    Task
	Group   Group
	Rest    Rest
	Objects []Object
	Summary Summary
}

type Summary struct {
	Containers, Running int
	CPU                 float64
	Mem                 int64
	Volumes             int
	VolumeBytes         int64 // -1 never measured
	Images              int
	Disk                int64 // worktrees; -1 never measured
	Freeable            int64 // container writable layers, last on-demand measure; -1 unknown
	SizeAt              time.Time
}

type Inventory struct {
	Tasks    []TaskResources // open, then finished
	Shared   []Object
	Total    Total
	Sandbox  bool
	Docker   error // nil: reachable at the last scan
	ObjectsAt, StatsAt, DiskAt time.Time
}

// Total is the whole workspace: the TOTAL row, `atl res`'s TOTAL line
// and its `total` JSON object. Attribute computes it with the rest.
type Total struct {
	Tasks, Containers, Running int
	CPU      float64 // sum of the containers' docker stats CPU% (percent of one CPU)
	NCPU     int     // host CPUs (docker info); CPU/NCPU is the share shown
	Mem      int64   // sum of the containers' memory
	MemTotal int64   // host memory (docker info)
	Disk     int64   // container writable layers + volumes + images (each image ID once, Shared included) + worktrees
	Partial  bool    // some size in Disk is unknown (never measured): Disk is a lower bound
}

type Config struct {
	Run      sandbox.Runner
	Sandbox  bool // Inventory.Sandbox
	Tasks    func(ctx context.Context) ([]Task, error)
	Images   func(ctx context.Context) ([]ImageRow, error)
	Volumes  func(ctx context.Context) ([]VolumeRow, error)
	Reserved func() ([]string, error)
	Du       func(ctx context.Context, path string) (int64, bool, error) // nil: DirSize
	Now      func() time.Time
	Logf     func(format string, args ...any)
}

type Scanner struct{ /* last result of each part; Snapshot never does I/O */ }

func NewScanner(c Config) *Scanner
func (s *Scanner) Objects(ctx context.Context) error // listing, attribution, then stats
func (s *Scanner) Disk(ctx context.Context) error    // docker system df -v and Du of each worktree
func (s *Scanner) Host(ctx context.Context) error    // docker info --format '{{.NCPU}} {{.MemTotal}}', kept for later scans
func (s *Scanner) Snapshot() Inventory
var ErrBusy = errors.New("a refresh of this part runs")

func Collect(ctx context.Context, c Config, disk bool) (Inventory, error) // Host, Objects, Disk if disk; Total included
func (inv Inventory) Find(ref string, kind Kind) []Object // only objects of inv
func Attribute(raw Raw, tasks []Task, images []ImageRow, volumes []VolumeRow, reserved []string) Inventory // Raw: what the parts read (RawObject with labels, Measure), no I/O
func DirSize(ctx context.Context, path string) (int64, bool, error) // no symlinks, one device, the worktree's .git file skipped
func Bytes(n int64) string
```

What `Objects` runs:

1. `ps -a --no-trunc --filter label=atelier.task` and `--filter label=atelier.agent`, each
   with the label's value, then `container inspect` (Id, Name, Image, Config.Image, Created,
   State, Labels, Mounts) of those whose value is one of the workspace's IDs. Only labelled
   containers are ever listed.
2. `network ls --filter label=atelier.task` with the label's value, then inspect of ours.
3. `volume ls` (every name, with its `atelier.task` value), then one `volume inspect` of ours,
   and of the unlabelled ones the ledger or our containers' mounts name; a ledger name
   not listed is gone and never inspected.
4. `image ls --no-trunc --filter label=atelier.task` (as `taskObjects` lists them,
   sandbox.go:932), and `image ls --no-trunc` (ID and tag of every image) to find which of
   the ledger's image IDs and the reserved names are there; then one `image inspect`
   of those, and of the images our containers run (Id, RepoTags, Size, Created, Labels).
5. `stats --no-stream` of the running attributed containers.

`Disk` runs `system df -v --format '{{json .}}'` (volume sizes, container writable layers) and
`DirSize` of each worktree the last object scan found, on demand only; no `df` before an object scan or while that
scan found Docker unreachable; `DiskAt` moves only when `df` was read. Image sizes come from `image inspect` and include
shared layers, so a total over several images is shown with `≈`.

`Host` runs `docker info` once: in the TUI after the App's first object scan that reaches Docker (`Resources` runs it, after the object scan, until it has read it once; never while that scan found Docker unreachable, and after a failure with Docker reachable, not again for a minute), and once per `Collect`. The host's CPUs
and memory do not change while atl runs, so the result is kept for later scans.

`Total` adds up the workspace. Containers and running containers are counted across every
task. CPU is the sum of the containers' `docker stats` CPU% divided by `NCPU`; memory is the
sum against `MemTotal`. Disk is container writable layers + volumes + images + worktrees. An
image used by several tasks, and every Shared image, counts once (deduplicated by image ID).
Any size not measured yet makes the total partial: its Disk is then a lower bound, shown with
`?`.

## Refresh and caching

- **CLI**: `Collect` once per command, with one stats sample. Disk only with `--disk`.
- **TUI**: one Scanner owned by the `App`. Object scan and stats run as a chain while the TUI
  runs: every 4s with the view open, 8s otherwise, each tick armed by the previous result (the
  dirty check's pattern, internal/tui/model.go:958). `docker info` runs once (see `Host`). While another program runs on the terminal the TUI handles no message, so no scan starts:
  a scan in flight runs to its end, and a tick that came due fires once the TUI is back. The disk pass runs when the view opens (not again within 30s), on `d`, and
  on `f` (if none in the last 60s). Timeouts: 10s per object or stats call, 90s for df, 5 min
  for du.

The panel never starts a scan: it shows the last values and their age, and leaves out what was
never measured.

### Seeding the ledgers

Seeding runs once per workspace, on the first inventory after the migration
(`LedgerSeeded` is false) that read everything without an error (else a container may be
missing). For each attributed container it records `used` (image ID,
`Config.Image`, created time, `seeded = 1`) and each `volume` mount, as attribution would
give them to its task, as its gate would have: not the task container's image, no Shared or reserved image,
no image with another ID's label, no volume but one with the task's
label or an anonymous one, no row by ref only. An image or volume that is gone or cannot be
inspected is skipped, with one line in `<StateDir>/resource.log`; a call that times out leaves the
seeding unfinished.
`MarkLedgerSeeded` comes at the end. Unfinished, or with Docker unreachable, no flag is set and the next
inventory retries. It never fails a command or the TUI. The TUI runs it in the background, for at
most 2 min, and `App.Close` cancels it and waits for it (5s at most);
`atl res` runs it after printing, bounded to 5s. Pulled images that no container uses, and
anonymous volumes whose container is already gone, cannot be seeded.

## TUI

### Task panel

A `Resources` rule after `Sessions` in `infoLines` (internal/tui/view.go:544), one line, two
when narrow, built from the last inventory only:

```
──── Resources ────────────────────────────────────────
 suspended · 1.8G freeable · containers 3 · volumes 2 (850M) · images 1 · disk 2.3G · sizes 12m ago
 containers 3 (2 running) · cpu 12% · mem 1.4G · volumes 2 · images 1
```

- Parts with nothing are left out. Sizes come from the last disk pass, with its age, and are
  left out if none ran. A partial `du` is shown as `≥`.
- Markers come first, dimmed: `suspended` (with `freeable` from the last measure, if any) or
  `freed`.
- A finished task with leftovers: the line is in the warning colour and ends with `· prune: M`
  (`· prune: atl res prune` until the view exists, milestone 10).
- Docker unreachable with the sandbox on: `docker not reachable`.
- A release in progress shows its steps as a status change does (`changeLines`,
  view.go:590, through `app.WithOut`, internal/app/app.go:162).

### The monitor view

`M` opens it from the task list (`normalKey`, internal/tui/model.go:1745, binds no `M`; no
other mode does). It adds `modeResources` with state `Model.res`, modelled on the learnings
view (`learnView`, internal/tui/learnings.go:33). Its keys are its own, as the learnings
view's are.

As it opens, everything is collapsed:

```
 atelier · me                                                    docker ok · sizes 40s ago
┌ Monitor ──────────────────────────────────────────────────────────────────────────────┐
│  TOTAL  5 tasks · 9 containers (4 running)   CPU 38% of 8   MEM 3.2G of 16G   DISK 9.4G │
│ ───────────────────────────────────────────────────────────────────────────────────── │
│  TASK                          STATUS  STATE                      CPU    MEM   SIZE   │
│ ▸ atelier-resource-management  active  running                    12%   1.4G   3.1G   │
│ ▸ shop-checkout                review  suspended · 1.8G freeable                0.9G   │
│ ▸ api-auth                     active  running                    26%   1.8G   1.3G   │
│ ── Finished · P prunes ─────────────────────────────────────────────────────────────── │
│ ▸ old-spike                    done 12d                                         2.1G   │
│ ── Shared ──────────────────────────────────────────────────────────────────────────── │
│ ▸ images                                                                        2.9G   │
└───────────────────────────────────────────────────────────────────────────────────────┘
 s suspend  f free disk  o start/stop  x remove  P prune  l logs  ! shell  tab images  d measure  esc close
```

With one task expanded (`enter`), and before any disk pass:

```
│  TOTAL  5 tasks · 9 containers (4 running)   CPU 38% of 8   MEM 3.2G of 16G   DISK ≥4.1G ? │
│ ▾ atelier-resource-management  active  running                    12%   1.4G    ?     │
│     atl-atelier-resource-man…  task ctr  running                   9%   1.1G    ?     │
│     atl_4a2f21-db-1            container running                   3%   280M    ?     │
│     atl_4a2f21_pgdata          volume                                           ?     │
│     3c9e1f…a07b                volume    anonymous                              ?     │
│     postgres:16                image     pulled                               438M    │
│     atelier                    worktree                                         ?     │
│ ▸ shop-checkout                review  suspended                                ?     │
```

- **Collapsed by default.** Every task row, every finished task and the Shared `images` row
  starts collapsed, showing only its totals. `enter`/`space` expands one. The expanded set is
  kept while the view is open, by task ID and across rescans, and forgotten when it closes:
  each opening starts collapsed. Collapsing is display only, and collects no less data: one
  `docker stats` call covers every running container, and disk stays on demand.
- **TOTAL** is the whole workspace (`Inventory.Total`): tasks, containers (running), CPU as a
  share of the host's CPUs, memory against the host's total (both from `docker info`, read once
  per App: see `Host`), and DISK = container writable layers + volumes + images + worktrees. An
  image shared by several tasks, and each Shared image, counts once (by image ID). A size not
  measured yet shows as `?` in its row; the total then shows `≥` and a `?`, meaning it is
  partial. `d` measures.
- A task row's STATE is `running`, `stopped`, or its marker; its CPU, MEM and SIZE are its
  totals. Object rows show KIND and STATE (container state, `anonymous`, `built`/`pulled`/`used`,
  `also <slug>`).

| key | does | on |
|---|---|---|
| `j`/`k`, `↑`/`↓`, `pgup`/`pgdn`, `home`/`end` | move (`navDelta`, internal/tui/keys.go:54) | |
| `enter`, `space` | expand or collapse | task row, finished task, Shared `images` |
| `s` | suspend: `PlanRelease(level 1)`, then the confirm dialog when `Confirm()` | an open task or any of its objects |
| `f` | free disk: a measure, then `PlanRelease(level 2)` and the dialog, with the box "Also remove its volumes (their data is lost)" | an open task or any of its objects |
| `o` | start a stopped task-created container, or stop a running one | container |
| `x` | remove (dialog) | container, network, volume, image |
| `P` | prune (dialog listing what goes) | anywhere |
| `l` | logs: `atl res logs -f <id>`'s docker command (`App.ResourceLogs`) on the terminal, as `D` runs `atl diff` (model.go:476) | container, task ctr |
| `!` | shell: `atl res shell <id>`'s docker command (`App.ResourceShell`) on the terminal; only docker exec's own statuses (125-127), or a refusal, are a failure | container, task ctr |
| `tab` | tree ↔ flat images list (REF, SIZE, TASKS) | |
| `d` | measure sizes now | |
| `esc`, `q`, `M` | close | |
| `?` | the view's keys | |

Each key is bound once in the view. `s` and `f` act on the task, so starting and stopping a
single container moves to `o`. On the task container, `o` and `x` point to `s`/`f` (and to `S`
in the task list for a restart).

The dialogs are the confirm dialog (`confirmState`, internal/tui/model.go:76), whose
`confirmPlan` interface `ReleasePlan` and the other plans implement. Its box today appears only
for a plan that `NeedsForce`, and must be ticked to go on (`tick`, model.go:108). `f`'s box is
optional: ticking it re-plans with `Volumes` and its lines say which volumes and what they
hold; `enter` goes on either way. This is the only change to the dialog: a plan may name an
optional box.

Help (`helpSections`, view.go:1249): `{"M", "monitor: resources; suspend, free disk, prune"}`

Backend (internal/tui/backend.go:19) grows `Resources`, `PlanRelease`/`Release`,
`PlanResource`/`ResourceAction`, `PlanPrune`/`Prune` and `ResourceLogs`/`ResourceShell`.

## CLI

Neither `atl res` nor `atl suspend` clashes with an existing command (internal/cli/cli.go:362;
the repo commands are under `atl repo`). Subcommands win over a task name: a task slugged `stop`
is listed with `atl res ls stop`.

```
atl res [ls] [<task>] [--disk] [--json]
atl res stop|start <ref> [--kind K]
atl res rm <ref>... [--kind K] [--yes]
atl res prune [--dry-run] [--yes] [--json]
atl res free <task> [--volumes] [--yes] [--json]
atl res logs <ref> [-f] [--tail N]
atl res shell <ref> [--root]
atl suspend <task> [--yes]
```

Destructive commands follow `atl status`: plan, lines on stderr, a question there
(`confirmPlan`, internal/cli/commands.go:727). Off a terminal they need `--yes`; declined,
nothing changes and they exit 1.

- `<ref>`: a full or 12+ character ID, a name, or an image ref. Only objects of the inventory
  resolve; `--kind` settles a name shared by two kinds.
- `ls`: a table (a TOTAL line first, as the view's: `TOTAL  5 tasks · 9 containers (4 running)
  · CPU 38% of 8 · MEM 3.2G of 16G · DISK ≥4.1G ?`), or `--json`. Without `--disk`, volume
  and worktree sizes are unknown and the total is partial. With `<task>`, the TOTAL line is
  left out. Docker unreachable: what can be shown is shown, the error goes to stderr, exit 0.
- `stop`, `start`: task-created containers only, no question. A task container is refused
  with `use atl suspend <task>, atl res free <task> or atl restart <task>`.
- `rm`: always asks. A running container is stopped first. Docker's in-use refusal is
  reported as `in use, kept`.
- `prune`: see [Prune](#prune). Asks when there is anything to do; `--dry-run` only lists.
- `free`: level 2, suspending first if anything runs. `--volumes` adds the volumes and runs a
  disk pass for their sizes. Prints `freed 1.8G from shop-checkout: 3 containers removed;
  volumes, worktrees, conversations and images kept`.
- `suspend`: level 1. It asks when something runs, as a move to backlog does, and the plan lists
  what is busy. On a task where nothing runs it says so and exits 0. `suspend` is top-level,
  next to `atl resume`, its way back.
- `logs`: `docker logs [--follow] [--tail N] <full ID>`, default `--tail 200`.
- `shell`:
  - task container: `sandbox.ExecArgv(id, taskDir, nil, [sh -c 'command -v bash >/dev/null
    2>&1 && exec bash; exec sh'])` (sandbox.go:257), as your user (a failed `exec` ends `sh`, so
    `exec bash || exec sh` would never reach `sh`);
  - task-created container: `docker exec -it <id> sh -c '…'`;
  - `--root` adds `-u 0`; needs a terminal.
- All of these are refused inside a task container (`outsideSandbox`), and are not on the
  assistant's allowlist.

`--json` is stable snake_case, as `atl show --json` (internal/cli/info.go). Sizes are in bytes,
`null` when unknown. `cpu_percent` and `mem_bytes` of `total` and of a `summary` are `null` when a
running container they add up has no stats sample. `total` is always the whole workspace, also
with `<task>`, whose `tasks` and `shared` are only that task and the shared images its containers
run. A use names its task by `task` (slug) and `task_id`, any task of the workspace:

```json
{
  "sandbox": true,
  "docker": {"reachable": true, "error": ""},
  "measured": {"objects": "2026-12-11T10:00:00Z", "stats": "…", "disk": null},
  "total": {"tasks": 5, "containers": 9, "running": 4, "cpu_percent": 302.4, "ncpu": 8,
            "mem_bytes": 3435973837, "mem_total_bytes": 17179869184, "disk_bytes": 4402341478, "partial": true},
  "tasks": [
    {"slug": "atelier-resource-management", "status": "active", "group": "task", "rest": "",
     "summary": {"containers": 3, "running": 2, "cpu_percent": 12.1, "mem_bytes": 1503238553,
                 "volumes": 2, "volume_bytes": null, "images": 2, "disk_bytes": null, "freeable_bytes": null},
     "objects": [
       {"kind": "container", "id": "3f9c…", "name": "atl-atelier-resource-management-4a2f21", "agent": true,
        "state": "running", "image": "atelier-task-me", "image_id": "sha256:…", "created": "…", "size_bytes": null,
        "stats": {"cpu_percent": 9.0, "mem_bytes": 1181116006, "mem_limit_bytes": 16106127360, "pids": 41}},
       {"kind": "volume", "id": "3c9e1f…a07b", "name": "3c9e1f…a07b", "anonymous": true, "size_bytes": null},
       {"kind": "image", "id": "sha256:…", "name": "postgres:16", "refs": ["postgres:16"], "built": false,
        "uses": [{"task": "atelier-resource-management", "task_id": 7, "kind": "pulled", "at": "…", "seeded": false}],
        "size_bytes": 459276288}
     ]}
  ],
  "shared": [ {"kind": "image", "…": "…"} ]
}
```

`prune --json` / `free --json`: `{"dry_run": bool, "removed": [object], "kept": [{"object":
object, "reason": "in use"}], "skipped": [{"task": "…", "reason": "…"}], "failed": [{"task": "…",
"object": object, "error": "…"}], "freed_bytes": n}`. A kept image's reason is `in use`,
`other tags` (it lost the workspace's tags and keeps others), `tagged since` (untagged at the plan,
tagged now) or `tag gone` (the workspace's tags were no longer on it); a failed task has `object` null,
a failed object `task` "". In `free --json`, `skipped` is always an empty list and `dry_run` always
false; a container or volume it kept is `in use` or `not in the plan` (made after the plan the user
confirmed).

## app layer

`internal/app/release.go` holds the levels (above). `internal/app/resources.go` holds the rest:

```go
type ResourceOp string // "stop" | "start" | "rm"

func (a *App) Resources(ctx context.Context, part resource.Part) (resource.Inventory, error) // TUI, cached
func (a *App) CollectResources(ctx context.Context, disk bool) (resource.Inventory, error)  // CLI, then seeding
func (a *App) SeedLedger(ctx context.Context) error // the seeding: the CLI's after printing, bounded; Resources starts it itself
func (a *App) ResolveResource(ctx context.Context, ref string, kind resource.Kind) (resource.Object, error)
func (a *App) PlanResource(ctx context.Context, op ResourceOp, objs []resource.Object) (*ResourcePlan, error) // Confirm: rm
func (a *App) ResourceAction(ctx context.Context, p *ResourcePlan) (string, error)
func (a *App) PlanPrune(ctx context.Context) (*PrunePlan, error) // Confirm: anything to do
func (a *App) Prune(ctx context.Context, p *PrunePlan) (*PruneResult, error)
```

`resource.Config` comes from the app: `a.docker()`, `Store.ListTasks` (all statuses) with
`a.sandboxID` and session states, the two ledgers. `Reserved` is the gate's list, moved from
internal/cli/commands.go into the app (`app.ReservedImages`, internal/app/resources.go). Shared names are matched with a new exported
`sandbox.SameImage(a, b string) bool` over the unexported `parseImageRef` (images.go:64).

## Prune

One action with no options except `--dry-run`. In order:

1. **Finished tasks.** For each closed task, and each backlog task with no live session, whose
   level 3 would remove something (the rules of `sandbox.Cleanup`: a container, a network, a
   labelled volume, or a built image with a tag in its namespace or no tag at all; an image
   built on the host on a task's one, with other tags only, does not count): `release` at
   level 3 with `EndTmux`, under `lockTask` and `lockLaunches`, with no status change. That
   removes its containers at once, then networks, volumes, built images, its run dir and its
   gate log, exactly what its status change would have done, and kills its tmux session.
   Level 3 runs `sandbox.Cleanup` unchanged, as a move to backlog and a close do: its
   containers go with `rm -f -v` (the task container's with `rm -f`, which keeps its anonymous
   volumes) and its labelled volumes with `volume rm -f`. These are the only forced removals of
   this feature. So a finished task with any running container is skipped, with `running
   container <name> carries its Docker tag; stop or remove it first`: a container the user ran
   on the host from an image built on a task's one carries the task's label too. Active and
   review tasks are never touched. A finished task with a live session or a running gate is
   skipped, with its reason, and so is one that, with `ATL_SANDBOX=off`, has no run dir
   (`onDocker`: level 3 would not touch Docker). The running containers are checked again under
   the locks.
2. **Images.** Then each image of the workspace: every ref in the image ledger, and every built
   image with one of its tasks' Docker tags (per `builtImages`), Shared excluded. atl tries a
   plain `docker rmi` on each. A pulled image loses only the refs the ledger recorded, and the
   image goes when its last tag goes; an image with no tag at all goes by its ID, as `builtImages`
   does. Docker refuses an image a container uses; that refusal is
   counted as kept, not reported as an error. An image pulled by an active task that no container uses
   right now is removed, and pulled again when needed.

The plan names, per finished task, each container (with its state), network, volume and built
image its level 3 removes, its run dir and gate log, and that its tmux session is killed; then
the tasks skipped and why, and the images tried. Prune acts only on what the confirmed plan
listed: it plans again first, and refuses, with nothing done, a task or object the plan did not
have, or an image of the plan the workspace no longer ties its refs to (gone from the
inventory but still on the daemon, Shared or reserved now, another's label, its ledger refs no
longer on it). The result says `pruned 2 tasks (3.4G), removed 5 images, 3 in use kept`, and
the images kept for another reason (`tagged since`, a tag gone).

## Safety rules

1. **Only objects of the inventory**, and only labelled containers are ever listed. Shared
   images refuse every action. Levels 1 and 2 are stricter: they act only on what live
   listings by the task's own label find at action time (`ps --no-trunc --filter
   label=atelier.task=<id>`, `volume ls --filter label=atelier.task=<id>`), the task
   container as `sandbox.Agent` checks it, and the volumes its volume ledger names.
2. **Checked again by full ID right before acting.** `docker inspect` of the full ID (not the
   name, which the daemon resolves and which can change, as `Gate.owner`, gate.go:533,
   explains) must still map to a task of the workspace in the same role. Otherwise the action
   is refused. At levels 1 and 2 a container is stopped or removed by the full ID that
   `ps --no-trunc` (or `sandbox.Agent`'s inspect) gives at action time, and every volume, the
   labelled ones too, is inspected by name just before its removal: only one still with the
   task's label, or unlabelled with a name Docker made up, goes. `Release` also plans again
   under the locks and refuses, with nothing done, a task that now has a session, busy line,
   running container, container or volume the confirmed plan did not; it then acts only on
   the plan's objects, and what the plan had that is gone since is skipped.
3. **No `-f`**, with one exception: level 3 (a move to backlog, a close, and prune's finished
   tasks) runs `stopSessions` and `sandbox.Cleanup` unchanged, which remove containers with
   `rm -f` / `rm -f -v` and the task's labelled volumes with `volume rm -f`. Prune therefore
   skips a finished task with any running container. Everything else (levels 1 and 2, stop,
   start, rm, prune's image step) never uses `-f`: `rm -v`, `volume rm`, `network rm` and
   `docker image rm` are plain, so Docker keeps whatever is in use ("in use, kept").
4. **Files**: only level 3 touches any (run dir, gate log), and the next launch makes both
   again.
5. **Plan, show, ask** before anything destructive.

| action | rule |
|---|---|
| suspend | open tasks (`lockOpenTask`, repos.go:99), the locks above. Asks when something runs; the plan lists `busyLines` (a session mid-turn or waiting for a permission answer, background work, one with no conversation id, processes or `docker exec` shells), as a move to backlog does |
| free disk | open tasks, same locks. Level 1 first if anything runs, one question. Volumes only with the box ticked or `--volumes` |
| stop, start | task-created containers only; start not a finished task's (closed, or backlog with no live session), its gate started first when the sandbox is on and its run dir is there |
| prune | finished tasks only for containers, volumes and files, and none with a running container (level 3 forces); images only by plain `rmi` |
| prune | finished tasks only for containers, volumes and files, and none with a running container (its level 3 forces); images only by plain `rmi` |
| logs, shell | no question |

## Suspend and free disk: coming back

- `r` (`atl resume`, internal/app/session.go:314) resumes the stopped sessions; `s` in the task
  list starts a new one. Each launch runs `ensureContainer` (internal/app/sandbox.go:415): run
  dir, `startGate`, then `sandbox.Ensure` (sandbox.go:643). That starts the stopped container
  after a suspend, or creates a new one from the image after a free.
- Compose services stay stopped (after suspend) or gone (after free) until you or the agent
  start them again. The view's `o` starts a stopped one, starting the task's gate first
  (`StartGate`, as `ensureContainer` calls it), since such a container may mount the gate's
  socket.

The markers are derived at every scan, never stored:

- `suspended`: an open task with containers, none running, and no live session.
- `freed`: an open task with no container, no live session, and at least one session in its
  past.

## Anonymous volumes at level 3

`sandbox.Cleanup` removes containers with `rm -f -v`, which takes the anonymous volumes of
containers that still exist. It lists volumes by label, so an anonymous volume whose container
the task removed earlier without `-v` stays. Level 3 gains one step after `Cleanup`:
`sandbox.RemoveVolumes(ctx, run, names)` with the task's `volume_ledger` names. It skips a
volume that is gone or carries another ID's label, and runs `docker volume rm` without `-f`.
Its errors are warnings, so a volume in use never fails a status change or a prune. It is a
milestone of its own because it changes `atl status`.

## ATL_SANDBOX=off

`App.Sandbox` is nil. Worktree disk works as usual. Docker objects show if Docker is reachable,
since a task that ran with the sandbox on may have some, and `onDocker` covers it in every
level. Suspend closes the session windows. Docker unreachable is not an error. No gate runs,
so nothing new is ledgered.

## Failure modes

| failure | behaviour |
|---|---|
| Docker down, socket missing, permission denied | The scan fails fast and `Inventory.Docker` holds docker's message. Docker data is dropped; worktree sizes stay. CLI: stderr, exit 0. Seeding waits. Actions fail with the message |
| A docker call hangs | timeouts; the chain arms again |
| `df -v` slow or unreadable | on demand only, 90s; sizes stay `…`, one log line |
| `du` errors | partial, shown `≥` |
| Database busy | gate ledger writes are logged and dropped; inventory reads retry at the next tick |
| Level 1: closing the sessions fails | `stopSessions` resumes what it closed; nothing else changes |
| Level 1: a container or the gate does not stop | reported; the sessions stay stopped; `s` again retries; the next launch replaces a gate that does not answer |
| Level 2: Docker refuses a removal | "in use, kept" or the error, per object; the rest goes on |
| Level 3 fails | as today: the status does not change, and `atl status` again goes on. In a prune, the task is listed as failed and the prune goes on |
| A launch races a release | both hold `lockLaunches`; the launch waits, then sees the new state |
| The daemon restarts while a task is suspended | `restart: always` containers come back without the gate, until the next launch; the marker goes off |
| An object changes or goes between scan and action | the check by full ID refuses; "No such" is reported as `already gone` |

## Test plan

- **Release refactor** (milestone 1): the existing backlog and close tests
  (internal/app/status_test.go, the TUI status dialog tests, the e2e status steps) pass
  unchanged. `PlanStatus` gets the same sessions, containers and tag through `PlanRelease`.
- **Levels 1 and 2** (internal/app/release_test.go, `fakeDocker`,
  internal/app/sandbox_test.go:282):
  - level 1: `docker stop` of the task container before the windows are killed; sessions
    `stopped`; the gate stopped before the task-created containers; tmux kept without
    `EndTmux`; `Resume` then starts the same container;
  - level 2: `rm -v` without `-f`; volumes only with `Volumes`; level 1 first on a running
    task;
  - park, close and `RestartTask` argv unchanged; no file touched at levels 1 and 2.
- **internal/resource** (fake Runner):
  - `Attribute`: the two container labels, a container with both, unknown IDs, assistant and
    learner hidden, finished group, anonymous volume through the ledger and through mounts,
    built image, shared names in every spelling, image under two tasks, markers;
  - `Total`: an image used by two tasks and a Shared image counted once by ID; CPU share from
    `NCPU`; one unmeasured size makes it `Partial`;
  - parsers; `ErrBusy`; `Snapshot` without I/O; `Objects` never runs `system df`; only
    labelled containers listed;
  - `DirSize`, `Find`.
- **Store**: `TestMigrationsIdempotent` covers v18; upserts; cascade.
- **Gate** (`newGateWith`, internal/sandbox/gate_test.go:327):
  - a pull that leaves the image → `pulled`; a failed or refused pull → none;
  - a create → `used` with the image and volume mounts (no bind mounts); builds record nothing;
  - a blocking `Ledger` does not delay the reply; overflow drops; `ledgerWriter` flushes.
- **App**:
  - refusals: outside the inventory, a changed label, Shared, a task container for `stop`/`rm`;
  - `rmi` and `volume rm` never get `-f`; Docker's in-use refusal becomes "kept";
  - prune: level 3 only for finished tasks, never an active or review task's containers or
    volumes; images by plain `rmi` of our refs; run dir and gate log gone; `--dry-run` changes
    nothing;
  - seeding: rows, log-and-continue, no flag with Docker down.
- **Level 3 anonymous volumes**: removed after `Cleanup`; a failure is a warning; another ID's
  volume is left.
- **CLI**: `--json` golden, `total` included; the TOTAL line (left out for one task); `res ls stop`; the plan pattern as in the `atl status` tests (stderr,
  `--yes` off a terminal, declined → exit 1); `atl suspend` on an idle task asks nothing.
- **TUI** (`fakeBackend`, `key`/`press`, internal/tui/tui_test.go:568):
  - panel lines and markers, never a disk pass from the panel;
  - `M` opens with one disk pass, every row collapsed (`docker info` is read once per App, not per opening); `enter` expands
    one, which stays expanded across rescans and is collapsed again on the next opening;
    expanding changes no backend call;
  - the TOTAL row: `?`/`≥` while partial, the host's CPUs and memory;
  - `s`/`f` open the dialog; `f`'s optional box re-plans with volumes and `enter` works ticked
    or not;
  - `o`/`x` on the task container point to `s`/`f`;
  - release steps shown as status change lines; the chain arms only from results.
- **e2e** (test/e2e.sh, `ATL_SANDBOX=off`):
  - `atl res --json` with a failing `docker` stub exits 0;
  - with a canned stub, attribution works and `atl res rm --yes` passes the full ID, no `-f`;
  - `atl suspend <task> --yes` then `atl resume`;
  - `atl status <task> backlog --yes` unchanged.

## Milestones

1. **Release refactor, no behaviour change**: `ReleaseLevel`, `ReleaseOpts`, `ReleasePlan`,
   `PlanRelease`, `Release`/`release`. Level 3 is today's `endSessions` + `removeSandbox`,
   verbatim. `park`, `closeTask` and `PlanStatus` move onto it; existing tests unchanged.
2. **Store**: migration v18 and the ledger API.
3. **Gate ledger**: pull and create hook points, `TaskServer.RecordLedger`, wiring.
4. **internal/resource**: attribution with markers and `Total`, scanner (`Host` included),
   parsers, `Collect`, `Find`, `DirSize`, and `sandbox.SameImage`, which it matches names with.
5. **app, read only**: `Resources`, `CollectResources`, seeding, `ResolveResource`, the reserved
   list moved from the CLI.
6. **CLI, read only**: `atl res [ls] [task] [--disk] [--json]` with the TOTAL line and `total`,
   `logs`, `shell`.
7. **Levels 1 and 2**: `closeSessions` takes how to close the container (`stopSessions` keeps
   `rm -f`); level 3 unchanged. Levels 1 and 2 refuse closed tasks (`lockOpenTask`, `checkOpen`, repos.go:99); a plan with `EndTmux`
   says that it kills the task's tmux session.
8. **Per-object actions and prune**: `stop`, `start`, `rm`, `prune` (level 3 for finished tasks,
   then images), with the plan pattern. Image removal keeps `builtImages`' rule (only tags in
   the task's namespace): a host image built `FROM` a task's image inherits `atelier.task`.
9. **TUI panel**: the chain, the Resources block, markers, release steps.
10. **TUI view**: `M`, the TOTAL row, the collapsed tree, the images list, on-demand disk, `o`, `x`, `P`, `l`, `!`,
    help.
11. **Suspend**: `atl suspend <task> [--yes]` and `s` in the view.
12. **Free disk**: `atl res free <task> [--volumes] [--yes] [--json]` and `f` in the view, with the
    optional dialog box (its only user).
13. **Level 3 removes ledger-known anonymous volumes**: `sandbox.RemoveVolumes`, warnings only.
14. **Docs and e2e**: README, [tasks.md](tasks.md), [sandbox.md](sandbox.md) (Lifecycle,
    "Backlog and close"), the docker stub, the e2e steps.

## Defaults (to tune)

| | |
|---|---|
| object scan + stats (TUI) | 4s with the view open, 8s otherwise, after the previous run |
| disk pass | view open (not within 30s), `d`, `f` (if none in 60s), `--disk`, `free --volumes`; never periodic |
| timeouts | 10s per call, df 90s, du 5 min, gate stop 15s, `docker stop` docker's 10s |
| gate ledger | 64 jobs, 5s lookups |
| `atl res logs` tail | 200 |
| seeding bound in the CLI | 5s |
| log | `<StateDir>/resource.log` |

## Open questions

None. Settled by the user: untag only our refs; no "in use" pre-check; one prune with no
`--images`; the default log path; one stats sample per `atl res`; `s`/`f` in the view; level 3
keeps `rm -f`; prune removes the run dir and gate log; `atl doctor` unchanged; volumes and busy
work are asked about, never forced.
