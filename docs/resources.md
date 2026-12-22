# Resource management

atl makes Docker objects for every task: its container and, through the gate, whatever the
task's `docker` and `docker compose` create. It also makes worktrees on disk. A status change
brings a task's resources in line with its status: moving it to backlog or closing it removes
everything that carries its Docker tag ([sandbox.md](sandbox.md#backlog-and-close)). Resource
management shows, per task of the current workspace, what exists and what it costs (CPU,
memory, disk), gives resources back without changing the status (suspend, free disk), and
cleans up what finished tasks left (prune).

| where | what |
|---|---|
| `atl res [ls] [<task>] [--disk] [--json]` | the inventory: a TOTAL line, then each task's objects, then the shared images |
| `atl suspend <task> [--yes]` | release level 1: CPU and memory |
| `atl res free <task> [--volumes] [--yes] [--json]` | release level 2: the containers' disk (and the volumes') |
| `atl res stop\|start\|rm`, `atl res logs\|shell` | one object of the inventory |
| `atl res prune [--dry-run] [--yes] [--json]` | finished tasks' leftovers, then the images no container uses |
| TUI task panel | a Resources line from the last scan |
| TUI `M` | the monitor view: the same, as a tree, with `s` suspend, `f` free disk, `P` prune, … |

## Decisions

| | |
|---|---|
| scope | this workspace's tasks only, any status. An object is shown only if it maps to one of them, or is a shared image they run from |
| not shown | Docker objects atl did not make (host `docker run`, your own compose projects, kind, devcontainers); other workspaces' objects; the assistant's and the learner's containers; the tasks' Claude and Antigravity config dirs (transcripts) |
| where | `internal/resource`, on the host, with the docker CLI (`sandbox.Runner`). Not through the gate |
| ledger | Docker cannot label a pulled image, and an anonymous volume has no label. The gate records pulls and, on container create, the image and the container's volume mounts, in a ledger. Best effort: it never refuses or slows a Docker call. Built images carry the task's Docker tag and need no ledger |
| release levels | one app function with three levels: 1 runtime (CPU, memory), 2 containers (disk), 3 everything on Docker (a move to backlog). Suspend is level 1, free disk level 2; a move to backlog, a close and prune use level 3 |
| files | suspend, free disk and per-object actions touch Docker objects only. Level 3 also removes the run dir and gate log; the next launch makes them again |
| in use | never checked beforehand. Docker refuses `rmi` (without `-f`) and `volume rm` for anything in use; atl tries, and reports the refusal as "in use, kept": a skip, not an error |
| confirmation | the pattern of `atl status`: plan, show, ask. The TUI asks in its confirm dialog; the CLI asks on a terminal and needs `--yes` when stdin is not one. No `--force` |
| cost | the objects and CPU/memory are sampled only while the TUI runs, and once per `atl res` run, for this workspace's running containers only. Volume, container-layer and worktree sizes only on demand. No periodic `docker system df` |
| status | suspend and free disk keep the task's status. `suspended` and `freed` are markers derived from Docker and session state, never stored |
| settled with the user | only the workspace's refs of an image are untagged; no "in use" pre-check; one prune, no `--images`; one stats sample per `atl res`; `s`/`f` in the view; level 3 keeps `rm -f`; prune removes the run dir and gate log; `atl doctor` unchanged; volumes and busy work are asked about, never forced |

Not done here: limits, quotas, alerts, history or graphs (only the last sample is kept);
removing worktrees or branches (`atl status`, `atl repo rm`); the canonical clones, the build
cache, the tasks' config dirs; `docker rmi -f`, `system prune`, `image prune`.

## Attribution model

Every object is attributed to a task of the workspace, to the Shared group, or hidden. Each
scan builds the map from the database: for each task, any status, its sandbox ID
`sandbox.ID(slug, task dir)` = `<slug>-<6 hex of the task dir>`. Another workspace's ID is
never in the map. The slug and the task dir never change, not even on `atl rename`.

| kind | how it maps | listed with |
|---|---|---|
| task container | `atelier.agent=<id>` and no `atelier.task` label (the rule of `sandbox.Agent`) | `docker ps -a`, inspect |
| task-created container | `atelier.task=<id>`, which the gate sets | same |
| network, named volume | `atelier.task=<id>` | `network ls` / `volume ls`, inspect |
| anonymous volume | unlabelled; maps through a `volume_ledger` row of the task, and through the mounts of an attributed container while it exists | ledger, container inspect |
| built image | `atelier.task=<id>`; removable as `sandbox.Cleanup` removes built images: its tags in the task's namespace, or its ID when untagged | `image ls --filter label=atelier.task` |
| pulled or used image | an `image_ledger` row of the task | ledger |
| worktree | the task's rw repos at `<task dir>/<repo>`, if present | the task's repos |

A container with both labels was created by the task (its image carried `atelier.agent`): it
is attributed by `atelier.task`, never as the task container. A label value not in the map
hides the object. A ledger volume that now carries another ID's `atelier.task` is hidden; so is
an image with another ID's label, whatever the ledger says. A ledger row with a ref and no
image ID attributes nothing (the tag may have moved). An image a ledger row knows by a shared
or reserved ref is Shared. Attribution fails closed: when the reserved names cannot be read no
image is shown, and when a container listing or inspect fails no marker is derived.

Groups:

- **Task**: open tasks (active, review; backlog with a live session) that have objects.
- **Finished**: closed tasks, and backlog tasks with no live session, that still have Docker
  objects with their labels. A move to backlog and a close remove everything, and a failure
  keeps the old status ([tasks.md](tasks.md#closing)), so these come from an older atl, from a
  failure that still let the status change, or from something made on the host from a task's
  image ([Known limits](#known-limits)).
- **Shared**: the images atl runs its own containers from: `atelier-task`, `atelier`,
  `atelier-base`, `ghcr.io/andreujuanc/atelier-base`, every workspace's own task image, the
  workspace's `[sandbox] image` and every project's `image` (`app.ReservedImages`, the list the
  gate guards), and any image with atl's task-layer label. Only those the workspace uses (a
  container or a ledger row) or reserves by name. Shown with their size, never acted on.
- Hidden: everything else, the assistant's and the learner's containers included.

An image used by two tasks is listed under each, marked `also <slug>`, and counted once in
totals. An image whose tag moved (pulled again) stays attributed by its ID, shown untagged.

## Release levels

One app function, three levels (`internal/app/release.go`):

| level | does | frees |
|---|---|---|
| 1 `ReleaseRuntime` | end the sessions (resumable), `docker stop` the task container, stop the gate, `docker stop` the running task-created containers (kept) | CPU, memory |
| 2 `ReleaseContainers` | level 1, then `docker rm -v` (never `-f`) of the task container and every task-created container; with `Volumes`, `docker volume rm` (never `-f`) of the task's labelled and ledger-known anonymous volumes | + disk |
| 3 `ReleaseDocker` | a move to backlog's release: sessions end and the task container goes at once (`rm -f`), then `sandbox.Cleanup` (containers `rm -f -v`, built images, networks, labelled volumes `volume rm -f`), the run dir and gate log, then the ledger's anonymous volumes | everything on Docker |

`PlanRelease(task, level, opts)` makes a plan (`ReleasePlan`: sessions, what runs that ending
loses, running containers, at level 2 the containers and volumes removed with their sizes)
that the TUI's confirm dialog and the CLI's `confirmPlan` take as they take a `StatusPlan`.
`Release`/`ReleaseReport` carry it out under the task's lock, then its launch lock (what
`ChangeStatus` holds), so no session starts meanwhile. They refuse the assistant, atl in a
task container, a task whose status changed since the plan, and a closed task below level 3.

Below level 3 a release acts on no more than was confirmed: under the locks it plans again and
refuses, with nothing done, a task that now has a session, a busy line, a running container, a
container or a volume the plan did not have, or now asks where the plan did not. A busy line of
a session that was mid-turn in the plan (working, or waiting for a permission answer) is no
change: ending that turn, whichever command it is at, is what was confirmed. It then acts
only on the plan's objects; what the plan had that is gone since is skipped, and what came
after it is kept (`not in the plan`). Cancelling stops a release at the step it is at, and
running it again goes on; a close's `checkLosses` runs once the sessions are closed, and once
it has passed the rest runs to its end.

**Level 1.** The task container runs `--init … sleep infinity` (or `… atl relay`, see
[sandbox.md](sandbox.md#the-gates-transport)), so `docker stop <full ID>` ends
every process in it, each `docker exec`'d agent included. No agent reports its end, so its
session becomes `stopped`, as with `rm -f`; the container and what is installed in it stay.
The windows are then killed and the sessions marked stopped; on a failure what was closed is
resumed. The task's tmux session is not killed: your other windows in it stay (a session
whose last window closes ends, as tmux does). The gate stops before the task-created
containers, so none of them can create another through it meanwhile. One already gone (a
`--rm` container that ended) is told as such and the others go on.

**Level 2.** The containers are stopped, so no `-f` is needed, and `-v` takes their anonymous
volumes with them. A running task is suspended first, in the same plan and question.

**Level 3.** The steps of a move to backlog: containers are removed at once rather than stopped
first, since their volumes go in the same step and a clean shutdown would save nothing. Then
the ledger's anonymous volumes (below).

The run dir and the gate log come back at the next launch. With `ATL_SANDBOX=off` every Docker
step runs only when the task may have something there: it has a run dir (it ran while the
sandbox was on), and, below level 3, Docker answers.

### Anonymous volumes at level 3

`sandbox.Cleanup` lists volumes by label, so an anonymous volume whose container the task
removed earlier without `-v` stays. Level 3 ends with `sandbox.RemoveVolumes` of the task's
`volume_ledger` names. It skips one that is gone, named, or carries an `atelier.task` label,
and runs `docker volume rm` without `-f`; its failures and "in use" are warnings, so they never
fail a status change or a prune. A task whose ledger names no volume makes no docker call.

### Who calls it

| caller | level |
|---|---|
| suspend: view `s`, `atl suspend <task>` | 1 |
| free disk: view `f`, `atl res free <task> [--volumes]` | 2 |
| a move to backlog (`park`) | 3 with `EndTmux`, then the status |
| a close (`closeTask`) | 3 with `EndTmux` and `checkLosses`, then its file steps |
| prune | 3 with `EndTmux`, per finished task with leftovers, no status change |

### Comparison

| | Suspend | Free disk | Set to backlog |
|---|---|---|---|
| sessions | ended, resumable (`stopped`) | same | same |
| task's tmux session | kept | kept | killed |
| gate | stopped | stopped | stopped; run dir and log removed |
| task container | stopped, kept | removed | removed at once (`rm -f`) |
| task-created containers | stopped, kept | removed | removed at once |
| frees | CPU, memory | + container writable layers | + volumes, built images |
| data lost | work in flight of busy sessions (asked first) | + tools installed in the task container, data inside containers | + volume data, built images |
| volumes | kept | kept (removed with `--volumes`) | removed |
| networks, built images | kept | kept | removed |
| task status | unchanged | unchanged | backlog |
| coming back | `r` resumes; the container starts | `r` resumes; a new container from the image | `r` or `s` moves it to active; a new container |
| pulled images, worktrees, branch, conversations | kept | kept | kept |

### Coming back

Each launch runs `ensureContainer` (run dir, gate, `sandbox.Ensure`), which starts
the stopped container after a suspend, or makes a new one from the image as it is now after a
free. Compose services stay stopped (after suspend) or gone (after free) until you or the agent
start them again; the view's `o` starts a stopped one, the task's gate first, since such a
container may mount the gate's socket.

The markers, derived at every scan for open tasks, and only when every container was read:

- `suspended`: containers, none running, and no live session.
- `freed`: no container, no live session, and at least one session in its past.

## The ledger

Migration v18 adds `image_ledger` (task, image ID, ref, kind `pulled`|`used`, seeded, at; one
row per task, image, ref and kind: later events only move `at`), `volume_ledger` (task, volume
name, container, seeded, at) and `ledger_seed` (one row once seeding has finished). Volumes get
their own table: a volume's identity is its name. Upserts are single statements; rows go with
their task (`ON DELETE CASCADE`); rows of gone objects stay and are ignored.

The gate records, through `Gate.Ledger` (wired to the task server's `RecordLedger`, which
writes for its own task; the assistant's gate has none):

| request | recorded when | job |
|---|---|---|
| image pull | status 200 | `pulled`: `GET /images/<ref>/json` → its ID; not found means the pull failed, and nothing is recorded |
| container create | status 201 with an `Id` | `used`: `GET /containers/<id>/json` → its image and the name of each `volume` mount |

Builds are not hooked: their images carry the task's Docker tag. Each handler forwards as
before and then queues a job: the reply is never refused, delayed or changed. One goroutine
per gate reads a 64-job queue; when it is full the job is dropped, with a log line in
`gate-<slug>.log`. Jobs run one at a time, lookups take at most 5s and writes 2s; a failure is
one log line and is not retried. A gate from an older atl writes nothing until the next launch
replaces it.

### Seeding the ledgers

Tasks that ran before the ledger have no rows. Seeding runs once per workspace, on the first
inventory that read everything: for each attributed container it records `used` (image ID,
the ref it was made from, `seeded = 1`) and each anonymous or task-labelled `volume` mount, as
its gate would have: not the task container's image, no shared or reserved image, no image
with another ID's label, no row by ref only. An image or volume that is gone or cannot be read
is skipped, with a line in `<StateDir>/resource.log`; a call that times out (10s) leaves it
unfinished, and the next inventory tries again. It never fails a command or the TUI: `atl res`
runs it after printing, for at most 5s; the TUI in the background, for at most 2 min.

## Scanning

`internal/resource` lists and measures; it changes nothing. It does not import the store: the
app passes tasks and ledger rows in (`resource.Config`).

### What Objects runs

An object scan (`Scanner.Objects`):

1. `ps -a --no-trunc` filtered on each label, then `container inspect` of those whose value is
   one of the workspace's IDs. Only labelled containers are ever listed.
2. `network ls` filtered on `atelier.task`, then inspect of ours.
3. `volume ls` (names and their `atelier.task` value), then inspect of ours, and of the
   unlabelled ones the ledger or our containers' mounts name.
4. `image ls` of the labelled images, and `image ls` of every ID and tag to find which of the
   ledger's IDs and the reserved names are there; then one `image inspect` of those and of the
   images our containers run.
5. One `stats --no-stream` of the running attributed containers.

### Disk, host and total

A disk pass (`Scanner.Disk`) runs `system df -v` (volume sizes, container writable layers) and
`DirSize` of each worktree (no symlinks followed, one device; a partial walk is a lower bound,
`≥`). Image sizes come from `image inspect` and include shared layers, so a total over several
images is shown with `≈`. `Host` reads `docker info` (CPUs, memory) once per App, and once per
`atl res`.

`Total` is the whole workspace: containers and running ones; CPU as the sum of `docker stats`
CPU% over the host's CPUs; memory against the host's; DISK = container writable layers +
volumes + images (each image ID once, Shared included) + worktrees. A size not measured yet
makes it partial: a lower bound, shown `≥…?`.

When Docker cannot be reached the scan says so (`Inventory.Docker`), drops the Docker objects
and keeps the worktrees. Any other failure leaves out what it concerns and keeps the rest.

### Refresh and caching

- **CLI**: one scan per command, with one stats sample; the disk pass only with `--disk`
  (and `atl res free --volumes`, for the sizes it lists).
- **TUI**: one scanner per App. Object scans run as a chain while the TUI runs, every 4s with
  the view open and 8s otherwise, each armed by the previous result. While another program
  runs on the terminal no scan starts. The disk pass runs when the view opens (not again within
  30s), on `d`, and on `f` (if none in the last 60s). The task panel never starts a scan.

## TUI

### Task panel

A `Resources` rule after `Sessions`, then one line (two when narrow) from the last scan only;
here a suspended task's and a running one's:

```
──── Resources ────────────────────────────────────────
 suspended · 1.8G freeable · containers 3 · volumes 2 (850M) · images 1 · disk 2.3G · sizes 12m ago
 containers 3 (2 running) · cpu 12% · mem 1.4G · volumes 2 · images 1
```

Parts with nothing are left out; sizes come with the age of the disk pass that measured them,
and are left out if none ran. The markers come first, dimmed. A finished task with leftovers
gets the line in the warning colour, ending `· prune: M`. With the sandbox on and Docker
unreachable: `docker not reachable`. A release shows its steps as a status change does.

### The monitor view

`M` in the task list opens it; a sketch, one task expanded:

```
 TOTAL  5 tasks · 9 containers (4 running)   CPU 38% of 8   MEM 3.2G of 16G   DISK ≥4.1G ?
 TASK                          STATUS  STATE                      CPU    MEM   SIZE
 ▾ atelier-resource-management  active  running                    12%   1.4G    ?
     atl-atelier-resource-man…  task ctr  running                   9%   1.1G    ?
     atl_4a2f21-db-1            container running                   3%   280M    ?
     postgres:16                image     pulled                               438M
     atelier                    worktree                                         ?
 ▸ shop-checkout                review  suspended · 1.8G freeable                0.9G
 ── Finished · P prunes ──
 ▸ old-spike                    done
 ── Shared ──
 ▸ images                                                                        2.9G
```

Every task, finished task and the Shared images row starts collapsed, showing its totals;
`enter` expands one. The expanded set is kept across rescans while the view is open and
forgotten when it closes. Collapsing is display only. A task row's STATE is `running`,
`stopped` or its marker; object rows show their kind and state (container state, `anonymous`,
`built`/`pulled`/`used`, `also <slug>`). A size not measured yet is `?`; the TOTAL then shows
`≥` and `?`.

| key | does | on |
|---|---|---|
| `j`/`k`, `↑`/`↓`, `pgup`/`pgdn`, `home`/`end` | move | |
| `enter`, `space` | expand or collapse | a task, the Shared images |
| `s` | suspend (asks when something runs) | an open task or any of its objects |
| `f` | free disk: a disk pass, then the plan and the dialog, with an optional box "Also remove its volumes (their data is lost)" (ticking it plans again with the volumes) | an open task or any of its objects |
| `o` | start a stopped task-created container, or stop a running one | container |
| `x` | remove (asks) | container, network, volume, image |
| `P` | prune (asks, listing what goes) | anywhere |
| `l` | logs: `atl res logs -f`'s docker command on the terminal | container |
| `!` | shell: `atl res shell`'s docker command on the terminal | running container |
| `tab` | the tree ↔ a flat images list | |
| `d` | measure sizes now | |
| `esc`, `q`, `M` | close | |
| `?` | the view's keys | |

On the task container `o` and `x` point to `s`/`f` (and `S` in the task list for a restart).
The actions plan and run in the background, one at a time.

## CLI

Subcommands win over a task name: a task slugged `stop` is listed with `atl res ls stop`. All
of these are refused inside a task container and are not on the assistant's allowlist.
Destructive ones follow `atl status`: the plan and a question on stderr; off a terminal they
need `--yes`; declined, nothing changes and they exit 1.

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

- `<ref>`: a full or 12+ character ID, a name, or an image ref. Only objects of the inventory
  resolve; `--kind` settles a name two kinds share.
- `ls`: a TOTAL line (`TOTAL  5 tasks · 9 containers (4 running) · CPU 38% of 8 · MEM 3.2G
  of 16G · DISK ≥4.1G ?`), then the table, which fits the terminal (piped, nothing is cut).
  Without `--disk`, container, volume and worktree sizes are `?` and the total is a lower
  bound. With `<task>` only that task, and the shared images it runs, without the TOTAL line.
  Docker unreachable: what can be shown is shown, the error goes to stderr, exit 0.
- `stop`, `start`: task-created containers only, no question; `start` not a finished task's,
  the task's gate started first when the sandbox is on. A task container is refused: `use atl
  suspend <task>, atl res free <task> or atl restart <task>`.
- `rm`: always asks. A running container is stopped first, then `rm -v`; a network has the task
  container disconnected first; an image loses only the tags the task pulled or ran it by, or built
  in its namespace (Docker deletes it with its last tag). Docker's in-use refusal is reported as
  `in use, kept`. The task container, shared images and worktrees are refused.
- `prune`: see [Prune](#prune). Asks when there is anything to do; `--dry-run` only lists.
- `free`: level 2, suspending first if anything runs. `--volumes` adds the volumes, after a
  disk pass for their sizes. Prints `freed 1.8G from shop-checkout: 3 containers removed;
  volumes, worktrees, conversations and images kept`.
- `suspend`: level 1. It asks when something runs, as a move to backlog does, and the plan lists
  what is busy (a session mid-turn or waiting for a permission answer, background work, one
  with no conversation id, processes or `docker exec` shells). On a task where nothing runs it
  says so and exits 0. Prints `suspended shop-checkout: 1 session ended (resumable), 3
  containers stopped (kept)`. `atl resume` is its way back.
- `logs`: `docker logs [--follow] --tail N <full ID>`, 200 lines by default.
- `shell`: in the task container as your user, in the task dir, bash if it has it, else sh; in
  a task-created container `docker exec -it <id> sh -c …`; `--root` adds `-u 0`. Needs a
  terminal.

`--json` is stable snake_case, as `atl show --json`; sizes in bytes, `null` when unknown; times
RFC 3339:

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
  "shared": [{"kind": "image", "…": "…"}]
}
```

`total` is always the whole workspace, also with `<task>`. `cpu_percent` and `mem_bytes` of
`total` and of a `summary` are `null` when a running container they add up has no stats
sample or Docker cannot be reached. A use names its task by slug and `task_id`, any task of the
workspace.

`prune --json` and `free --json`: `{"dry_run": bool, "removed": [object], "kept": [{"object":
object, "reason": "…"}], "skipped": [{"task": "…", "reason": "…"}], "failed": [{"task": "…",
"object": object, "error": "…"}], "freed_bytes": n}`. A kept image's reason is `in use`, `other
tags` (it lost the workspace's tags and keeps others), `tagged since` (untagged at the plan,
tagged now) or `tag gone`; a container or volume `free` kept is `in use` or `not in the plan`.
A failed task has `object` null, a failed object `task` "". In `free --json`, `skipped` is
always empty and `dry_run` false.

## Prune

One action, whose only choice is `--dry-run` (it lists, nothing more). In order:

1. **Finished tasks.** Each closed task, and each backlog task with no live session, whose
   level 3 would remove something (by `sandbox.Cleanup`'s rules: a container, a network, a
   labelled volume, or a built image with a tag in its namespace or none) is released at level
   3 with `EndTmux`, under its locks, its status unchanged: its containers, networks, volumes,
   built images, run dir and gate log go, and its tmux session is killed, exactly what its
   status change would have done. Level 3 forces (`rm -f -v`, `volume rm -f`), so a finished
   task with a running container is skipped (`running container <name> carries its Docker tag;
   stop or remove it first`), and so is one with a live session, a running gate, or, with
   `ATL_SANDBOX=off`, no run dir. Open tasks are never touched. Running containers are checked
   again under the locks.
2. **Images.** Each image a task of the workspace pulled or built, Shared excluded: the refs the
   ledger recorded as `pulled`, and each built image's tags in its task's namespace (its ID when
   untagged). Each gets a plain `docker image rm`: a pulled image loses only the refs a task
   pulled it by and goes with its last tag. Docker refuses an image a container uses: kept, not
   an error. An image an active task pulled that no container uses right now is removed, and
   pulled again when needed. An image a task only ran (`used`) is left: it was on the daemon
   before, maybe as your own build, which nothing could pull again. `atl res rm <image>`
   removes it.

The plan names, per finished task, each container (with its state), network, volume and built
image, its run dir and gate log, and its tmux session; then the tasks skipped and why, and the
images tried. Prune plans again first and acts only on what the confirmed plan listed: it
refuses, with nothing done, a task or object the plan did not have, or an image the workspace
no longer ties its refs to. A plan is made only from a scan that read everything. The result
says `pruned 2 tasks (3.4G), removed 5 images, 3 in use kept`.

## Safety rules

1. **Only objects of the inventory**, and only labelled containers are ever listed. Shared
   images refuse every action. Levels 1 and 2 act only on what live listings by the task's own
   label find at action time, the task container as `sandbox.Agent` checks it, and the volumes
   its volume ledger names.
2. **Checked again by full ID right before acting.** `docker inspect` of the full ID (not a
   name, which the daemon resolves and which can change) must still map to a task of the
   workspace in the same role, else the action is refused. Every volume is inspected by name
   just before its removal: only one still with the task's label, or unlabelled with a name
   Docker made up, goes.
3. **No `-f`**, but at level 3 (a move to backlog, a close, prune's finished tasks), which runs
   the status change's steps unchanged. Everything else (levels 1 and 2, stop, start, rm,
   prune's images) uses plain `stop`, `rm -v`, `volume rm`, `network rm` and `image rm`, so
   Docker keeps whatever is in use.
4. **Files**: only level 3 touches any (run dir, gate log), and the next launch makes both
   again.
5. **Plan, show, ask** before anything destructive.

## ATL_SANDBOX=off

Worktree disk works as usual. Docker objects show if Docker is reachable, since a task that ran
with the sandbox on may have some; every level acts on Docker only for a task with a run dir:
for one without, suspend only closes the session windows. Docker unreachable is not an error.
No gate runs, so nothing new is ledgered.

## Failure modes

| failure | behaviour |
|---|---|
| Docker down, socket missing, permission denied | the scan fails fast and holds docker's message; Docker data is dropped, worktree sizes stay. CLI: stderr, exit 0. Seeding waits. Actions fail with the message |
| a docker call hangs | timeouts; the TUI's chain arms again |
| `df -v` slow or unreadable | on demand only, 90s; sizes stay unknown, one log line |
| `du` errors | partial, shown `≥` |
| database busy | gate ledger writes are logged and dropped; the next scan reads again |
| level 1: closing the sessions fails | what was closed is resumed; nothing else changes |
| level 1: a container or the gate does not stop | reported; the sessions stay stopped; suspending again retries; the next launch replaces a gate that does not answer |
| level 2: Docker refuses a removal | "in use, kept" or the error, per object; the rest goes on |
| level 3 fails | the status does not change, and `atl status` again goes on. In a prune the task is listed as failed and the prune goes on |
| a launch races a release | both hold the launch lock; the launch waits, then sees the new state |
| the daemon restarts while a task is suspended | `restart: always` containers come back without the gate until the next launch; the marker goes off |
| an object changes or goes between scan and action | the check by full ID refuses; "No such" is `already gone` |

## Known limits

- **Label inheritance.** A container made from a task's image, and an image built `FROM` one,
  carry its `atelier.task` label (Docker copies an image's labels). A move to backlog or a close
  runs `sandbox.Cleanup`, which removes by label: containers you ran on the host from such an
  image go with the task (`rm -f -v`); an image built on one keeps its tags outside the task's
  namespace (an untagged one goes). Prune skips a finished task with any running container for
  this reason, and its image step untags only the task's namespace.
- **Images from before the ledger.** Pulled images no container uses, and anonymous volumes
  whose container is already gone, cannot be seeded: atl does not know which task they belong
  to, and they are not shown.
- **`docker image rm <tag>` race.** Docker has no "remove this tag from this image": between
  the inspect and the removal the tag may move to another image (a pull or a build elsewhere),
  which would then be untagged instead. The window is that of one call.

## Defaults

| | |
|---|---|
| object scan + stats (TUI) | 4s with the view open, 8s otherwise, after the previous run |
| disk pass | the view opens (not within 30s), `d`, `f` (if none in 60s), `--disk`, `free --volumes`; never periodic |
| timeouts | 10s per call, df 90s, du 5 min, gate stop 15s, `docker stop` docker's own 10s |
| gate ledger | 64 queued jobs, 5s lookups, 2s writes |
| seeding | 10s per call; `atl res` 5s, the TUI 2 min |
| `docker info` after a failure | not again for a minute |
| `atl res logs` tail | 200 |
| log | `<StateDir>/resource.log` |

## Tests

`internal/resource` (attribution, totals, parsers, scanner, against a fake docker),
`internal/store/ledger_test.go`, `internal/sandbox/ledger_test.go` (the gate's ledger),
`internal/app` (`release*_test.go`, `resources*_test.go`, `resaction_test.go`), `internal/cli`
(`res_test.go`, `resact_test.go`, `suspend_test.go`) and `internal/tui` (`resources_test.go`,
`monitor*_test.go`). The e2e (`test/e2e.sh`, "resources") runs `atl res` (table and `--json`),
a refusal, `atl res prune --dry-run`, `atl suspend` and `atl resume`, `atl res free`, `atl res
rm` of an image and the closes against a stub `docker` (`test/stubs/docker`) whose daemon is a
directory of objects.
