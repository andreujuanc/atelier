# Sandbox

Each task gets its own Docker container (`atl-<slug>-<hash>`); its sessions run there.
The assistant gets one per workspace ([assistant.md](assistant.md)). atl stays on the host
and is the only thing that talks to the Docker daemon. Claude Code runs from the image, so
the host needs no `claude`. On by default. `ATL_SANDBOX=off` runs sessions (and the
assistant) next to atl instead, with the host's `claude`: a temporary escape hatch that is
going away.

```
atl (host) ── docker exec ──▶ task container: claude, your tools, the task dir
   │
   └─ atl gate <slug> ◀── /run/atl/docker.sock ── docker / docker compose in the task
          │  │        ◀── /run/atl/atl.sock ───── hooks, status line, note(s), push, fetch, wl-copy
          │  └──▶ atelier's database (this task's rows only)
          ▼
     Docker daemon
```

On a Mac the container reaches the two sockets through a relay of its own, in
`/run/atl-relay`, which carries each connection to the gate over TCP
([The gate's transport](#the-gates-transport)).

## Switching it off (`ATL_SANDBOX=off`)

With `ATL_SANDBOX=off`, Claude on the host reads what containers could write:

- The assistant dir, if the assistant ran in its container since the last host launch (a
  marker in `<workspace>/state/`, which no container sees). Before the assistant starts on
  the host, atl removes that container (if Docker cannot confirm it is gone, the assistant
  does not start), stops its gate, then moves everything in the dir except `CLAUDE.md` and
  `.claude/settings.json` (only if it is what atl writes fresh, for the host or for the
  container) to
  `<workspace>/data/assistant-quarantine/<time>/`, symlinks as they are, and prints one
  warning naming what moved: a `.git` with `core.fsmonitor` would run on any git there.
  Nothing is deleted; move back what you trust. Once per container run: your own files there
  stay on later host launches.
- Task dirs: no such step. A task's `CLAUDE.md`, `.claude/`, `.mcp.json`, `AGENTS.md`, `.agents/`
  (Antigravity's hooks, `.agents/hooks.json`, run commands) and worktrees were writable by its
  container; read them before you run a task's sessions on the host. atl does not pre-trust a
  task dir in your own `~/.gemini`: agy asks, as Claude Code does.

## What the container sees

At the same paths as on the host:

- the task dir (rw worktrees inside it);
- the `.git` of each rw repo's canonical clone (shared with every task that has that repo rw);
- each ro repo, read-only;
- the task's own Claude config dir (`<workspace>/run/claude/<hash>`, as `CLAUDE_CONFIG_DIR`);
- the task's own Antigravity config dir (`<workspace>/run/agy/<hash>`) at the container user's
  `~/.gemini`, only when the task image has agy ([harness.md](harness.md)), and on top of it,
  read-only, the token file of the Antigravity login `atl harness login antigravity` stored
  (`<workspace>/run/agy/auth/antigravity-oauth-token` at
  `~/.gemini/antigravity-cli/antigravity-oauth-token`), only while there is one;
- the paths in `[sandbox] mounts`, read-only;
- the run dir at `/run/atl`, read-only (atl, the gate's sockets) and, with the tcp
  transport, its relay's sockets in `/run/atl-relay` ([The gate's
  transport](#the-gates-transport)).

It does not see: the Docker socket, your SSH agent, other repos, other tasks' files, your Claude
or Antigravity config dir, atelier's database, state dir (logs) or config dir (projects).
Other containers on Docker's default bridge, other tasks' included, are reachable on the network
([What the sandbox does not do yet](#what-the-sandbox-does-not-do-yet)).

## Lifecycle

- Created on the task's first session; reused by later ones (installed tools persist);
  restarted after a reboot; removed when the task moves to backlog or is closed.
- Suspended or freed without a status change ([resources.md](resources.md#release-levels)):
  `atl suspend <task>` (monitor `s`) ends the sessions (resumable) and stops the container and
  the containers the task created, kept; `atl res free <task>` (monitor `f`) then removes them
  (`docker rm -v`, never forced), and the next session start makes a new container from the
  image as it is now. A move to backlog does both and more: it also removes the volumes,
  networks and built images, and kills the task's tmux session.
- Replaced when the task's repos, image, mounts or environment change (or, with the tcp
  transport, the version of its relay's protocol: [The gate's
  transport](#the-gates-transport)), at the next session start while no other session runs
  in it. A rebuilt image (`atl image build`, with or without `--update`) counts: the
  container's image ID (`docker inspect`) is compared with the one its image name has now,
  so containers made by any atl version are caught; so does a workspace's move from the
  shared `atelier-task` to its own image. Every rebuild makes them stale, so when the image
  is all that changed the container is replaced only once nothing at all runs in it (the
  check `atl restart` makes: a dev server a closed session left running counts). One kept
  gets a warning naming `atl restart <task>`.
- `atl restart <task>... [--force-restart]` (TUI `S`, which asks first) moves tasks onto a
  new container now: live sessions are closed, the container removed and the same
  conversations resumed, each in its own harness; a task with no live session only loses its
  container, and one with neither is left alone (it says so). A current container is
  replaced all the same. `--stale` restarts every open task whose container is on an older
  image than its image name has now. It never waits: a task where things run (as for `atl repo add`
  below) is listed with the command to run later, unless `--force-restart`; the TUI waits in
  its "Restart task" dialog (checks every 2s, or a ticked "Force restart"). A task that cannot
  be found or restarted does not stop the others (exit 1). What was installed in the old
  container is lost. With the sandbox off there is no container: refused.
- A running container cannot get a new mount, so adding a repo
  (`atl repo add`, TUI `a`) to a task with live sessions restarts them: their windows close, the
  container is removed and the same conversations are resumed (`claude --resume`) in a new
  one that has the repo. While things run in the task (Claude mid-turn, background work an
  idle Claude still has in flight: subagents, shells, monitors, as its Stop hook reports
  them; Bash tool commands in the foreground or background, processes they left running,
  `docker exec` shells) nothing is added: the TUI shows what runs, checks again every 2s (read-only) and adds once it is
  idle (or on a ticked "Force restart"); `atl repo add` refuses unless `--force-restart`. A
  session that has not reported its Claude id, or whose Claude is not found in the
  container, also counts as busy. Repos are checked and fetched before anything is
  closed (a bad repo restarts nothing), and once the sessions are closed an interrupt no
  longer stops the add and resume. A repo is never added under sessions that would not see
  it. Not seen as busy: with the sandbox off, processes an idle session left running on the
  host; and the background work of a Claude Code too old to report it to its Stop hook.
  Background work Claude ends without starting a turn (one you stop from its task list)
  may still show until its next turn: force it then.
  Removing a repo (`atl repo rm`, TUI `a`) restarts live sessions the same way (the container keeps
  the repo's mount until it is replaced). With no live session, the next session start
  replaces the container, whose spec no longer has the repo.
- When a session ends, what it left running in the container (a background dev server) is
  killed. What should outlive a session belongs in a `docker compose` service.
- atl only touches a container named like the task's if it carries atl's `atelier.agent`
  label and no `atelier.task` label. Anything else under that name makes the session start
  fail; remove or rename it yourself.

## Backlog and close

Moving a task to backlog or closing it (see [tasks.md](tasks.md#status)) removes everything
that carries the task's Docker tag `atelier.task=<id>`: its containers, the images it built
(pulled images stay), networks and volumes (their data included), and its gate. Then the
anonymous volumes of containers the task created that an earlier removal without `-v` left
behind, as its volume ledger knows them ([resources.md](resources.md#the-ledger)): a plain
`docker volume rm`, so one a container still uses is kept, with a warning. A compose project
a session started needs no `docker compose down -v`. Docker not answering fails the change,
and the task keeps its status: run it again once Docker answers. With the sandbox off, a task
that ran while it was on is cleaned up the same way. To give back a task's CPU, memory or disk
without moving it to backlog, suspend it or free its disk ([Lifecycle](#lifecycle)).

What a closed task, or a backlog task none of whose sessions runs, still has on Docker (an
older atl left it, say) is the Finished group of `atl res` and the monitor (`M`), and `atl res
prune` (`P`) removes it as the status change would have; pulled images stay until prune's
image step finds no container using them. `atl doctor` lists it too, with the `docker`
commands that list it. A container you run on the host from a task's image carries the task's
Docker tag as well, and goes with it; an image built on one keeps its own tags
([resources.md](resources.md#known-limits)).

## Image and tools

Image: the project's `image`, else `ATL_SANDBOX_IMAGE` / `[sandbox] image`, else the
workspace's own `atelier-task-<workspace>`. That tag holds the workspace name as is when the
workspace is a directory of the workspaces root (`$ATL_WORKSPACES`) and the name is a valid
Docker path component (lowercase letters and digits, single `.`, `_`, `__` or `-` runs
between them); otherwise (`foo-`, `My_WS`, a workspace by path) it is
`atelier-task-<name sanitised>-<6 hex digits of the directory's hash>`, so two workspaces
never share a tag. A workspace whose own image is not built yet runs on the shared
`atelier-task` (legacy: `atl doctor`, `atl image status`, `atl harness ls` and the setup
checklist say "shared legacy image, rebuild to move"); atl without a workspace uses
`atelier-task`. A missing atl-built image fails with the build
command (`atl image build`); another missing image is pulled for a task, never for the
assistant or `atl harness login` (`--pull=never`: they run the image's `claude` with your token).

The task image is two layers:

- the **base**, `ghcr.io/andreujuanc/atelier-base` (linux/amd64 and linux/arm64, the
  `Dockerfile`'s `base` stage, rebuilt by a release only when that stage changes): git, the Docker CLI with compose,
  Node.js LTS with npm and corepack, curl, jq, ripgrep, zip/unzip, xz, procps, ssh client,
  `LANG=C.UTF-8`. No user, no agent CLI. No other language, no compiler, no `atl` (mounted
  in), no tmux, no `gh`.
- the **task layer**, `internal/image/task.Dockerfile`, built into atl: your user (name, UID,
  GID from the host, so that paths and file owners match) and the agent CLIs you pick (Claude
  Code with Anthropic's installer, as your user, in `~/.local`; the Antigravity CLI from
  Google's release manifest, checked by SHA-512, in `/usr/local/bin`). `~/.local/bin` is on
  `PATH`, `npm install -g` goes there, corepack fetches pnpm and yarn without asking.

`atl image build [--agents claude,antigravity|all] [--base REF] [--update] [--force] [--yes]`
builds the workspace's task image: its `[sandbox] image` (`$ATL_SANDBOX_IMAGE`), else its own
`atelier-task-<workspace>`, with the harnesses its `[harnesses.*]` tables enable
([harness.md](harness.md#workspace-harnesses-atl-harness)); this fixes hand edits of them. The
first build of a workspace still on the shared `atelier-task` moves it: with no table at all it
first adds one for each harness that image has (tables are the user's choice: never extended),
then builds its own image; the old
containers are then on another image name, so they are replaced like after any rebuild. With
no table and nothing to move from, it asks which harnesses on a terminal (else the default
harness, else Claude Code). `--agents` enables those harnesses too (it never disables one;
without tables, after the move's).
The workspace name goes in as `--build-arg WORKSPACE`, a label at the end of the task layer,
so workspaces with the same harnesses share Docker's layer cache. Without a workspace it builds
the shared `atelier-task`, and a `[sandbox] image` is built with what `--agents` says. It
refuses an image of that name that it did not build (no `dev.atelier.task-layer` label: a
custom image) unless `--force`; an `atelier-task` from before the label is replaced. It
refuses to build for root (UID 0) or for a user name the image's
`useradd` would not take; a name or UID the base already has for someone else (a host user
named `daemon`) fails in the first layer, before the downloads. It pulls the base (a release of
atl names the one built with it by digest; a local build uses `atelier-base` from
`./build-images`, or `--base`; never a floating tag no one asked for), then runs `docker build`
of the task layer from stdin with no context (Docker's legacy builder works too), its output
shown as it comes, and checks that the image is on the daemon afterwards (a buildx
`docker-container` builder keeps it to itself: `docker buildx use default`). For the shared
image without a workspace or a `[sandbox] image`, without `--agents` it asks on a terminal (1
Claude Code, 2 Antigravity, 3 both), its default (and the choice without a terminal or with
`--yes`) the agent CLIs the image has plus the default harness, Claude Code when neither says
anything. Docker caches each layer: `--update` passes
`CLAUDE_REFRESH` so that Claude Code is fetched again (the Antigravity CLI's layer is keyed by
its current version, looked up on every build); `atl harness update` is that build of the
workspace's own image, then the versions and the restart offer ([harness.md](harness.md#updates)).
A harness's settings (`model`, `args`, `env` in its `[harnesses.<name>]` table) need no
rebuild: they apply at each session launch, `env` passed by name like the token
([harness.md](harness.md#settings)). Existing task containers move onto the new
image at a session start once nothing runs in them, or with `atl restart`
([Lifecycle](#lifecycle)); the build ends with what is left: `Next: atl harness login <name>`
for a harness not logged in, `atl restart --stale` for the tasks on an older image.

After a build of a workspace's own image, and after atl replaces a task container (`atl
restart`, or a session start that replaces a stale one; not a first container), atl removes
the workspace's old images: only untagged (dangling) ones with atl's
`dev.atelier.task-layer=1` and the workspace's `dev.atelier.workspace` label (the suffix of
its image tag) that no container (running or not) was made from, with `docker
image rm` (no `-f`). Never a tagged image (the shared `atelier-task`, a custom one), nor
another workspace's, nor a foreign image.

`atl image status [--json]` shows the image's name, whether it is there, its ID, whether atl
built it (`atl_built`), the agent CLIs on a session's PATH in it (a throwaway container of it, no
network), the base atl would use, the harnesses the workspace enables, and whether it still
runs on the shared legacy image.

From a clone, `./build-images` builds the base `atelier-base` from source (the Dockerfile's
`base` stage; docker build arguments are passed on), the path for changing the base; then
`atl image build` builds the task layer on it. `--build-arg NODE_MAJOR=<n>` picks another
Node.js line. `ATL_BASE_IMAGE=<name>` names the base otherwise; atl does not read it (build
on it with `atl image build --base <name>`).

A custom image needs `claude` (or `agy`) and `sh`, and should have your user (same name, UID,
home) so files the task writes stay yours. An image built `FROM atelier-task` has both.

Where tools come from, in order:

1. The repo's own container setup (`.devcontainer`, compose files), run through the gate.
   If it needs something the gate refuses, the session overrides that part with a file in
   the task dir (e.g. a compose override passed with `-f`), never by editing the repo, and
   tells you.
2. The project's `image`.
3. Installed in the session: `npm install -g` as the user, or as root:
   `docker exec -u 0 $ATL_CONTAINER apt-get install -y <pkg>`. Lost when the container is
   replaced.

The session's start context tells Claude all of this.

## The Docker gate

`docker` and `docker compose` in a task talk to the gate, not the daemon. Log:
`<workspace>/state/gate-<slug>.log`.

| rule | why |
|---|---|
| everything the task creates gets the task's Docker tag `atelier.task=<id>` (by which atl finds and removes it); it sees, stops and removes only its own containers, networks, volumes | isolation between tasks |
| bind mounts only from the task dir, or read-only from `[sandbox] mounts`; the daemon gets the path with its symlinks resolved, and a path with a symlink to nothing in it is refused, as is one that resolves to a name the daemon would read differently (not UTF-8, or with a colon in `Binds`) | no host access: a daemon in a VM (the tcp transport) would resolve a symlink in the VM, where an absolute target can name its root, its Docker socket or its mount of the host |
| a mount of `/var/run/docker.sock`, `/run/docker.sock` or the task's `$DOCKER_HOST` (`/run/atl/docker.sock`, `/run/atl-relay/docker.sock`) becomes the gate's socket (with the tcp transport, the relay's: [The gate's transport](#the-gates-transport)) | testcontainers/localstack stay under the same rules |
| refused: privileged, host network/PID/IPC, added capabilities, devices, security options (also a build's), other runtimes, volume driver options, log drivers other than `json-file`/`local`/`none`, unknown container settings | each is a way out of the container |
| images: pull and build allowed, remove refused; build from a remote URL refused; a pull (also `/distribution`) only from an [allowed registry](#registries-tasks-may-pull-from) | images are shared; the daemon fetches from the host's network, with host credentials |
| a pull or build may not name a tag atl's own containers run from (`atelier-task`, every `atelier-task-<workspace>`, `atelier`, `atelier-base`, the workspace's and every project's image, in any spelling); a build may only tag in the task's namespace (`atl_4a2f21`, `atl_4a2f21-api`, `atl_4a2f21_x`, `atl_4a2f21/x`, with any `:tag`; no registry, no digest: compose's `<project>-<service>` names are in it), nor pull (`--pull`, `--platform`: pull the base image first); builds get the task's label, on every image they commit (each step of each stage: the gate adds it after each `FROM` and at the end of each stage), and the builder's containers are removed even when a build fails; pulling all tags, tag, import, load, commit refused | a task could swap what later tasks, the assistant and `atl harness login` run, or what a host-side `docker run` or compose project runs (`shop-api`, an unpulled `postgres:16`), or another task's images |
| BuildKit refused (`DOCKER_BUILDKIT=0` is set) | the gate cannot inspect BuildKit sessions |
| a build's Dockerfile may not have `ONBUILD`, nor `ADD` from a URL or with a variable in a source (use `COPY`, or download in a `RUN` step); it must be a regular file in the context, which may have no entry under a symlink or hard link, sent uncompressed or gzipped | the daemon fetches an `ADD` URL from the host's network (its loopback services, a cloud's metadata address) |
| a build's base images (each `FROM` image, each `COPY --from` that is no earlier stage) must be here already (`docker pull` them first), from an allowed registry, without `ONBUILD` triggers; the daemon gets the Dockerfile naming each by its ID | the builder would pull a missing one from any registry; triggers run in the build, unchecked (an `ADD` URL in one is fetched from the host's network); a tag moved during the build changes nothing |
| the gate reads `FROM` as the classic builder does: build args and the `ARG`s before the first `FROM`, as `$V`, `${V}`, `${V:-x}`, `${V-x}`, `${V:+x}`, `${V+x}` (any other form refused); `COPY --from` is not expanded; `FROM --platform` only empty (the builder then fails) or the daemon's own platform. Refused where it could read otherwise: a `FROM`/`COPY --from` on a line that continues another instruction or in a heredoc, past a heredoc it cannot delimit, an escape directive not on the first lines, an image name across lines | where the gate and the builder could differ on a stage name, the builder could pull |
| the task's container is joined to every network the task creates; the task cannot stop, remove, or impersonate (`atl-<slug>-<hash>` names) it | services answer by compose service name |
| new network and volume names (also a volume a mount names, if it does not exist yet) must be the task's namespace `atl_<6 hex>` or start with it and `_` or `-` (a network may also be a lower-case UUID, as testcontainers names them); so must a `com.docker.compose.project` label; a container name that starts with any `atl_<6 hex>` must be in the task's; a container without that label gets it empty | tasks' compose names do not collide; a task cannot squat another's names, nor plant a network or volume that a compose project on the host would adopt; an image's labels cannot put a container in a host project |
| form-encoded request bodies refused | Docker would read values the gate did not check |
| JSON request bodies over 4 MiB refused; build contexts over 4 GiB refused, also a compressed one that is over 4 GiB uncompressed when the gate writes it again with its Dockerfile rewritten (base images pinned, labels added) | the gate holds them on the host (in memory, in `$TMPDIR`) until the daemon gets them |

The namespace is `atl_` and the hash in the task's container name. atl sets `COMPOSE_PROJECT_NAME` to
it in the container and in sessions, over a project's `[env]` value (with a warning), so compose names
everything in it (`atl_4a2f21-db-1`, `atl_4a2f21_default`). A second compose project in one task (two
repos) needs `-p $COMPOSE_PROJECT_NAME-<repo>`. Volumes the task made before keep their names. A
refusal names what to use instead.

## Host files for every task

For files a build needs from the host, such as a private registry's `.npmrc`:

```toml
[sandbox]
mounts = ["~/.work.npmrc"]
```

or `ATL_SANDBOX_MOUNTS=~/.work.npmrc` (`:`-separated). Every task's container gets each path
read-only at the same path, and containers the task creates may bind-mount them (or paths
inside a listed directory) read-only only: a read-write request is made read-only, `z`/`Z`
are dropped.

Every task can read what is listed, whatever the file permissions (a task can be root in its
container). List only what you would hand to any task.

atl refuses to start when a path is not absolute, does not exist, is not a file or
directory, contains a comma or quote, is `/`, or overlaps what the sandbox keeps from tasks:
the workspace, its run dir, the repos dir, the tasks dir, your Claude config dir, your git
config (`GIT_CONFIG_GLOBAL`, `~/.gitconfig`, `~/.config/git`), your Google logins (`~/.gemini`,
`~/.config/antigravity`, `~/.config/gcloud`), your Docker CLI config (`~/.docker`, `DOCKER_CONFIG`:
registry credentials), the Docker socket (also a rootless one, `$XDG_RUNTIME_DIR/docker.sock`, when it exists), the SSH agent socket, `/proc`, `/sys`, `/dev`. `atl doctor` lists each path and why it is refused.

## Registries tasks may pull from

The daemon pulls from the host's network, not the task's: a registry on the host's loopback,
the LAN or a cloud's metadata address is reached though the task's container cannot reach
it, and so is wherever a registry's auth realm or redirects point. So a task may pull
(`docker pull`, a build's base images) only from Docker Hub (`docker.io`, also as
`index.docker.io` and `registry-1.docker.io`), `ghcr.io`, `quay.io`, `mcr.microsoft.com`,
`gcr.io`, `registry.k8s.io` and `public.ecr.aws`, and those you add:

```toml
[sandbox]
registries = ["localhost:5000", "*.pkg.dev"]
```

or `ATL_SANDBOX_REGISTRIES=localhost:5000,*.pkg.dev` (commas or blanks). An entry is a
domain, with its port if the image names one (`localhost:5000` for kind or k3d), in any
case; `*.pkg.dev` covers every domain under `pkg.dev`. The gate reads the setting at each
pull (the variable as it was when the gate started). Every task can then have the daemon
reach what you list, and follow its auth realm and redirects: list only registries you trust.

## atl inside the container

Only hooks, the status line, `atl note`, `atl notes` (own task only), `atl push` and
`atl fetch` work; they ask the gate, which runs them on the host for this task only. At most
2 pushes or fetches of a task run at once, and its gate answers at most 64 requests at once;
one more is refused at once (exit 2): try again once one has finished. Every
other command fails with one line (the assistant's container forwards an allowlist instead,
see [assistant.md](assistant.md#its-gate)). A hook whose gate is unreachable fails open,
error on stderr, except that an oversized PreToolUse input is still refused and the
assistant's guard fails closed.

A gate started by an older `atl`, with other mounts, or for a deleted task is replaced at the
next session start.

## The gate's transport

How task containers (and the assistant's) reach their gate, `ATL_GATE_TRANSPORT`:

- `unix`, the default on Linux: the gate's unix sockets in the run dir, which the container has
  at `/run/atl`.
- `tcp`, the default on a Mac. Docker Desktop, OrbStack and Colima run containers in a Linux
  VM, where a unix socket of the Mac, bind-mounted, is a file nothing can connect to. The
  gate keeps its unix sockets (atl on the host finds and stops it by them) and also listens
  on a TCP port of `ATL_GATE_LISTEN` (an IP address and port 0, default `127.0.0.1:0`: the
  Mac's loopback; each gate takes a free port of its own, so another port is an error). Each
  gate makes a key of its own (32 random bytes) when it starts and writes port and key to
  `gate.tcp` in its run dir (mode 0600; only the task's own
  container mounts that dir). The container's main command is `atl relay` (instead of
  `sleep infinity`): it serves the gate's two sockets in `/run/atl-relay`, where
  `$DOCKER_HOST` and `$ATL_CONTROL_SOCK` point, and carries each connection to the gate's
  port at `ATL_GATE_HOST` (default `host.docker.internal`, which Docker Desktop and OrbStack
  route to the Mac's loopback; with Colima `host.lima.internal`, see below), opened with the
  key. The gate answers a connection that
  does with one byte and an ID of the connection (16 random bytes), and drops one that does
  not within a second, unanswered, with a line in
  its log (at most one a minute); it awaits at most 256 such openings at once, and one more
  drops the oldest: whoever floods the port with connections that send nothing pushes out
  mostly its own, as a relay sends the key at once. The relay carries a connection only once
  the gate has answered, and reads `gate.tcp` for each: a replaced gate (atl upgraded) is
  reached at its new port, and a connection the gate does not take (it restarts, or a flood
  pushed it out) is tried again, up to 10 seconds. An input a client has finished sending,
  and a client hanging up, reach the gate as they would on its socket (`docker run` without
  `-i` still gets the output; a `docker attach` that is killed ends its stream). The relay
  passes the end of input on as such (a FIN). A client that hangs up while the gate still
  holds its connection (an attach or exec stream: anything else the gate ends by itself)
  gets that connection reset, and a hang-up message to the gate, a connection of its own
  with the key that names the first by its ID (tried for up to 3 seconds): the port
  forwarders of Docker Desktop and Colima (user-mode networking: they end the container's
  connection and open their own to the Mac) pass a reset on as a mere end of input, or not
  at all. The gate drops the connection the message names, and with it the daemon's end of
  the stream; an ID it does not know (the connection has ended) does nothing.
  - The relay is the atl the container was made with; an update of atl replaces the gate at
    the task's next session start. Relay and gate speak a protocol (the opening, the answer,
    the hang-up message) of a version, `3`, which the container carries as its label
    `atelier.relay` and which is part of its spec: an atl that speaks another version makes
    the container stale, so it is replaced at the next session start while no session runs
    in it, or now by `atl restart <task>` (its sessions are resumed; see
    [Lifecycle](#lifecycle)). The assistant's is replaced when the assistant starts with its
    window closed. A gate refuses a relay of a version it does not speak, and its log says
    so; Docker and atl in that container fail. `atl doctor` names each container whose relay
    is of another version (or from before the label). Rule for a change to the protocol: a
    new version, and the gate keeps serving relays of the version before, so that a
    container kept for its live sessions works on until it is replaced. Version 3 is the
    first released; no earlier one is served.
  - The task container's `/run/atl-relay` is a tmpfs volume of its user, `atl-<slug>-<hash>-relay`,
    which atl makes before the container, with the task's Docker tag: it goes with the task's
    other volumes (backlog, close, `atl res free --volumes`), and is made again for the next
    container. A container the task starts that mounts the Docker socket gets the relay's
    socket, mounted from that volume as a subpath (Docker Engine 26, API 1.45, or later): the
    gate asks the daemon for API 1.45 when the client asked for an older one, and refuses the
    container on an older daemon, saying so.
  - The assistant's container has a tmpfs of its own there, with the control socket only.
  - Colima: its containers reach the Mac's loopback at `host.lima.internal` (Lima's name), and
    atl detects Colima to make that the default. It goes by the daemon socket tasks reach
    (`$DOCKER_HOST`'s, else the current docker context's, else `/var/run/docker.sock`),
    symlinks resolved: Colima's is `<home>/<profile>/docker.sock`, the home `$COLIMA_HOME`,
    `~/.colima` or `$XDG_CONFIG_HOME/colima` (`~/.config/colima`); plain Lima's,
    `<$LIMA_HOME or ~/.lima>/<instance>/sock/docker.sock`, counts too. The daemon is not
    asked. An `ATL_GATE_HOST` that is set wins; `atl doctor` shows the host and the VM it
    was picked for.
  - Linux (not the default there): containers do not reach the host's loopback, so set
    `ATL_GATE_LISTEN` to the address of the Docker bridge's gateway (`172.17.0.1:0`, say, as
    `docker network inspect bridge` shows it); atl maps `host.docker.internal` to the host
    (`--add-host host.docker.internal:host-gateway`). A firewall must let containers reach
    the port.
  - Whatever can reach the port (on loopback, every process of the Mac and the Docker VM; on
    a bridge address, every container on that bridge) can connect; without the gate's key it
    gets nothing.
  - Not verified on a Mac yet: how a forwarder answers a connection to a gate port nothing
    listens on (the relay tries again either way).
- Another transport or `ATL_GATE_LISTEN` replaces each gate at its task's next session start;
  another transport or gate host (`ATL_GATE_HOST`, or Colima detected or no longer) makes
  task containers stale, as any change to their environment does ([Lifecycle](#lifecycle)).
- `atl doctor` shows the tcp transport (nothing for unix on Linux; unix on a Mac fails), and
  warns of a gate on the loopback on Linux, of a daemon older than Docker Engine 26 and of
  containers whose relay speaks another version of the protocol than this atl.

## Claude Code login: the token

Your Claude login, if any, stays on the host. Task sessions and the assistant log in with a
token:

```bash
atl harness login claude        # claude setup-token in a tmux window
atl harness login antigravity   # agy's Google (or Google Cloud) login in a throwaway container; /quit when signed in
atl harness login claude --paste  # store a token you already have (no echo, or from stdin)
```

`atl token [--agent X] [--paste]` is the older name (without `--agent`: the default harness's
login). `atl harness login claude` checks that the task image has `claude` (else it names
`atl harness add claude`), then runs `claude setup-token` in a throwaway container of the
task image (`docker run --rm -it --pull=never`, as your user, no mounts, only `TERM`, `LANG` and
`HOME=/tmp`); with `ATL_SANDBOX=off`, on the host. The token is minted by that image's own
`claude`, so the image is never pulled for it: a missing image (also a custom
`[sandbox] image`) is an error.

It is stored in `<workspace>/run/claude-token.json` (mode 0600), which no container sees.
`CLAUDE_CODE_OAUTH_TOKEN` or `ANTHROPIC_API_KEY` in atl's environment win over the stored token.

- It lasts a year: `atl doctor` and the TUI's setup checklist warn from 30 days before, and after.
  Run `atl harness login claude` again. An old token still counts as logged in (only Anthropic
  knows whether it expired): `atl harness ls` and each session start warn too, and nothing
  blocks on it ([harness.md](harness.md#selection)).
- Passed to each session by name (`docker exec -e`): never on a command line or in the
  container's config. A new token reaches the next session without a new container.
- Token sessions can only make model requests: no claude.ai connectors, no Remote Control.

Antigravity sessions need no Claude token. They log in with your Google login, kept by
`atl harness login antigravity` (agy in a throwaway container of the task image with a scratch
home: sign in with Google for a personal account, or use a Google Cloud project for a work
account (then a Gemini Enterprise licence or pay-as-you-go through Vertex AI, billed to that
project, its ID and location; the token then carries the project and region), paste the code
back, `/quit`; atl keeps agy's OAuth token and default project in
`<workspace>/run/agy/auth/`, which no container sees, and mounts the token file read-only into
each task container); or with `GEMINI_API_KEY`, or `AGY_ADC_AUTH` with
`GOOGLE_CLOUD_QUOTA_PROJECT`, `GOOGLE_CLOUD_LOCATION` and `GOOGLE_APPLICATION_CREDENTIALS` (a
file in a `[sandbox] mounts` path), from atl's environment and passed by name the same way.
Without any of these Antigravity is not ready: new sessions neither offer nor start it until it
is logged in (`atl harness login antigravity`, or `l` on the TUI's Harnesses screen `H`), even
if you used to log agy in once per task in its window.
Whatever agy logs in with is readable by the task's agent: the stored token can act as your
Google account within its scope (`cloud-platform` included, either way) in every task
([harness.md](harness.md#authentication)).
Your agy look-and-behaviour settings (an allow-list: no permissions, modes, proxies or scripts),
rules and `AGENTS.md`/`GEMINI.md` are copied from your `~/.gemini` at each launch, never your MCP
servers (put a task's in its repo's `.agents/`, or add them inside the task;
[harness.md](harness.md#config-dir)); when the task closes only agy's
conversation logs are kept.

## The task's Claude config dir

Each task has its own `CLAUDE_CONFIG_DIR` (state, transcripts, history), so `claude --resume`
works across new containers. On each new container atl copies in, from your config dir:
`settings.json`, `CLAUDE.md`, `keybindings.json`, `skills/`, `agents/`, `commands/`.
In its `.claude.json` it marks onboarding done and the task dir and its ro repos trusted
(each also by its resolved path), so Claude Code asks about none of them.

- Stripped from `settings.json`: `apiKeyHelper` and other credential-running settings, and
  `env` entries whose name contains `KEY`, `TOKEN`, `SECRET`, `PASSWORD`, `PASSWD`,
  `CREDENTIAL`, `AUTH`, `HEADERS`, `COOKIE` or `DSN`, ends in `_PASS`, `_PWD` or
  `_DATABASE_URL`, is `DATABASE_URL` or starts with `AWS_`, and those whose value is a URL
  with a password in it (`http://user:pass@proxy:3128`). So `ANTHROPIC_CUSTOM_HEADERS`, OTEL
  exporter headers or a proxy that takes a password set there do not reach the task: give
  it those another way if it needs them. Everything else copied is readable by the task.
- Symlinks in these are followed: what they point to (a skill kept in a dotfiles repo, say)
  is copied and readable by the task, wherever it is, except anything else in your config
  dir (`history.jsonl`, `ide/`, `todos/` and the like).
- Not copied: your login, `.claude.json` (account, your MCP servers), transcripts,
  plugins, scripts your settings point to (a status line script must exist in the image).
  Put MCP servers a task needs in the repo's `.mcp.json`.
- Sessions started with the sandbox off keep transcripts in your own config dir and cannot
  be resumed in a container.

## Copying to your clipboard

Claude Code's mouse selection copies via `wl-copy`. In the container `wl-copy` is atl, which
sends the text to the gate, which puts it in a tmux buffer and your terminal's clipboard
(OSC 52) via the task's attached tmux client.

- Needs a terminal that accepts OSC 52 and that tmux knows does (`xterm*` by default; add
  others to `terminal-features`).
- On macOS the gate also puts it in the clipboard with `pbcopy`, so Terminal.app (no OSC 52) works.
- Nothing is copied when no terminal is attached to the task's tmux session.
- At most 1 MiB per copy. `wl-copy --primary` copies nothing; `--type` takes text types only.
- Write-only: `wl-paste` is refused; pasting an image into a sandboxed Claude does not work
  (pasting text through your terminal does).
- Sessions run with `WAYLAND_DISPLAY=atl-copy-relay`, so Claude Code tries `xdg-open` for
  links and sign-ins, fails, and shows the URL.

## Start context

A sandboxed session's start context explains the sandbox (repo setup first, what the gate
refuses, `atl push`/`atl fetch`), names the mounted host paths and, before the notes, gives the
complete list of atl commands the session may run (`atl note`, `atl notes`, `atl push`, `atl fetch`). `context` /
`ATL_CONTEXT` is not passed to task containers (it describes the host); use
`[sandbox] context` / `ATL_SANDBOX_CONTEXT`. The assistant gets `ATL_CONTEXT`, also in its container.

## What the sandbox does not do yet

- Tasks sharing an rw repo are not isolated: both mount its `.git` read-write, so a hook,
  `core.hooksPath`, `core.fsmonitor` or filter written by one runs in the other, reaching its
  worktree, transcripts, token and gate.
- The task can read the Claude token (or API key) and use it elsewhere until you revoke it.
- The git database of rw repos (other branches, hooks, config) is writable from the task.
  Only atl's own git on the host is guarded ([git.md](git.md#how-atl-runs-git-safely)).
  A repo with no origin is the sharper case: new tasks branch from its local branches and
  `HEAD` ([git.md](git.md#repos-with-no-origin)), which such a task can move, where other repos
  start from the commit the pinned origin names (not with `--no-fetch`). Its content is read from
  the clone's objects, which such a task can replace ([git.md](git.md#base-branch)).
- A task can swap a checked mount path, or a missing part of it the daemon would create, for
  a symlink between the gate's check and the daemon's mount (the gate passes the path it
  resolved). The daemon, as root, then mounts what the symlink names: on Linux any host path;
  with a daemon in a VM (the tcp transport) a path of the VM: its root, its Docker socket, or
  its mount of the files the Mac shares with it (Docker Desktop: all of `/Users`).
- After a gate restart (atl upgraded), services that mounted the Docker socket must be
  recreated. With the tcp transport they hold the relay's socket, which outlives a gate
  restart; after a restart or replacement of the task container they must be recreated too.
- Notes and transcripts a task writes reach the assistant as prompt input. Claude Code's
  permission prompt runs in the assistant's container, so a hostile one skips it: the gate's
  allowlist is the only real limit ([assistant.md](assistant.md#permissions)).
- Image names: rules are checked when the request arrives (a tag created while a build runs
  is overwritten); an image built `FROM` a task's carries its label.
- The assistant's container can read the token too; it has no repo, task dir or Docker.
- A task can write (never read) your clipboard while your terminal is on its tmux session.
  Read what you paste into a shell.
- No BuildKit.
- Tasks can bind any free host port; no network egress policy.
- Tasks share Docker's default bridge network: a task's container (and the containers it
  starts with default networking) can reach any port that a container on the default bridge
  listens on: other tasks' containers, the assistant's, and your own started without
  `--network` (such as a dev server or database on `0.0.0.0`). A task's compose networks are
  its own: other tasks reach their services only through ports published on the host.
- Bind mounts keep setuid and device files: a task, as root in its container, can leave a
  setuid-root program or a device node in its task dir, on your file system. Whoever runs such
  a program, you included, runs it as root, and whoever can open such a node gets that device.
  Keep the workspace closed to other users (`chmod 700`), put it on a file system mounted
  `nosuid,nodev`, and do not run programs from a task dir you have not checked.
- Container names outside the `atl_<6 hex>` pattern are free: a task can take the name a compose project
  on the host would give a container (`shop-db-1`), so that project's `up` fails. Denial of service
  only: compose finds its containers by label, not name.
- No git credentials or `gh` in the task: use `atl push`/`atl fetch`; `atl pr` runs on the
  host.

## Requirements and troubleshooting

- A static Linux `atl` (on a Mac, its companion: the Linux build of the same release or
  checkout, `~/.local/lib/atl/atl-linux-arm64` beside `~/.local/bin/atl`, or
  `$ATL_CONTAINER_BIN`), a token, Claude Code in the task image, and Docker reachable.
  `atl doctor` checks each and says what to do.
- On a Mac, the tcp transport ([The gate's transport](#the-gates-transport)): a Docker whose
  containers reach the Mac's loopback at `host.docker.internal` (Docker Desktop, OrbStack)
  or, Colima detected, `host.lima.internal`, and Docker Engine 26 or later for
  containers a task starts that mount the Docker socket.
- The workspace, repos and mount paths must exist at the same paths for atl and the daemon.
- The gate socket `<workspace>/run/<12 chars>/docker.sock` must fit in a unix socket path
  (107 bytes on Linux, 103 on macOS): keep workspace paths short.
- Docker unreachable: start it, fix your access, or set `ATL_SANDBOX=off` temporarily.
- A file `atl` reads or writes that the task can also write (`CLAUDE.md`, `.claude/`,
  transcripts) is opened without following symlinks; a `.claude` symlink makes the launch
  fail.
