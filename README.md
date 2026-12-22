# atelier (`atl`)

A terminal task studio for parallel coding-agent work: Claude Code, or Google's Antigravity CLI
([Harnesses](#harnesses)). Each task gets its own git worktrees (branch `atl/<slug>` in every
read-write repo), runs the agent's real TUI in tmux (one window per session), and runs those
sessions in the task's own Docker container behind a gate that limits what the task can do.
Session state is tracked in SQLite through the agent's hooks.

## Install on the host

atl runs on a Linux host, or on a Mac with Apple Silicon (with Docker Desktop, or another
Docker that runs Linux in a VM, such as OrbStack or Colima; there task containers reach their
gate over TCP, and containers a task starts that mount the Docker socket need Docker Engine
26 or later: [docs/sandbox.md](docs/sandbox.md#the-gates-transport)). Requirements, on `PATH`:

- tmux ≥ 3.2, git
- `gh` (logged in), for `atl pr`, which runs on the host
- Docker CLI with access to the system daemon (your user in the `docker` group). Rootless
  Docker and Podman are not supported: a rootless daemon maps your UID to another one, so
  tasks could not write their worktrees. Tasks reach the daemon at `DOCKER_HOST`'s unix
  socket, else `/var/run/docker.sock`, never through a docker context on Linux; on a Mac the
  unix socket of the Docker CLI's current context comes before `/var/run/docker.sock` (Docker
  Desktop, OrbStack and Colima each set one). `atl doctor` warns when the Docker CLI talks to
  another daemon.

Not needed: Go (atl builds in Docker), and Claude Code: task sessions, the assistant and
`atl harness login` run `claude` (Antigravity sessions `agy`) from the task image. Only
`ATL_SANDBOX=off` needs `claude` (or `agy`) on the host, logged in.

Pushing and fetching use your own SSH agent, `~/.ssh` and git credentials.

Clone atelier once, outside your repos dir, which no task ever writes (a task with atelier rw
can write its canonical clone's `.git`: hooks, `core.fsmonitor`, which your git there would
run). Step 1 checks the release against the release key in it, and it is where you build atl
or custom images from source:

```bash
git clone https://github.com/andreujuanc/atelier ~/src/atelier-build && cd ~/src/atelier-build
```

Later, `atl update` keeps atl current ([Updating](#updating)), and `atl image build` the task
image: no clone needed for either.

**1. Get `atl`** (on Linux a static binary, which also runs inside containers; on a Mac a
macOS binary plus its companion, the static Linux build of the same atl that task containers
run, in `lib/atl` beside atl's directory: `~/.local/lib/atl/atl-linux-arm64`).

The quick way, the installer ([`site/install.sh`](site/install.sh), served by the project's
site). It runs the same checks as the manual steps below, but against the release key
it fetches from GitHub at that release's tag instead of the one in your clone. It installs
into `~/.local/bin` (`ATL_INSTALL_DIR` overrides; `ATL_VERSION` picks a release), on a Mac the
companion too, and stops at the first failed check. Needs curl and openssl ≥ 3. On a Mac,
whose `openssl` is LibreSSL, that is OpenSSL 3 from Homebrew (`brew install openssl@3`) or,
without Homebrew, the Xcode Command Line Tools (`xcode-select --install`): the installer then
checks the signature with their Swift and Apple's CryptoKit.

```bash
curl -fsSL https://andreujuanc.github.io/atelier/install.sh | sh
```

Or by hand, from the latest release (every merge to `main` that changes atl is one), checked as `atl update` checks it:
the signature of `SHA256SUMS` against the release key in your clone, then the checksum.
Needs curl and openssl ≥ 3.

```bash
src=~/src/atelier-build
arch=$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')
gh=https://github.com/andreujuanc/atelier/releases
tag=$(curl -fsS -o /dev/null -w '%{redirect_url}' "$gh/latest" | sed 's|.*/tag/||'); echo "$tag"
cd "$(mktemp -d)"
for f in "atl-linux-$arch" SHA256SUMS SHA256SUMS.sig; do curl -fsSLO "$gh/download/$tag/$f"; done
{ printf 'atelier release %s\n' "$tag"; cat SHA256SUMS; } > signed
openssl pkeyutl -verify -pubin -inkey "$src/internal/update/release-key.pub" -rawin -in signed -sigfile SHA256SUMS.sig
sha256sum --check --ignore-missing SHA256SUMS
mkdir -p ~/.local/bin && install -m 0755 "atl-linux-$arch" ~/.local/bin/atl && atl version
```

On a Mac, the same with both binaries, Homebrew's OpenSSL 3 and `shasum`:

```bash
src=~/src/atelier-build
gh=https://github.com/andreujuanc/atelier/releases
tag=$(curl -fsS -o /dev/null -w '%{redirect_url}' "$gh/latest" | sed 's|.*/tag/||'); echo "$tag"
cd "$(mktemp -d)"
for f in atl-darwin-arm64 atl-linux-arm64 SHA256SUMS SHA256SUMS.sig; do curl -fsSLO "$gh/download/$tag/$f"; done
{ printf 'atelier release %s\n' "$tag"; cat SHA256SUMS; } > signed
"$(brew --prefix openssl@3)/bin/openssl" pkeyutl -verify -pubin -inkey "$src/internal/update/release-key.pub" -rawin -in signed -sigfile SHA256SUMS.sig
grep -E ' [ *]?atl-(darwin|linux)-arm64$' SHA256SUMS | shasum -a 256 --check
mkdir -p ~/.local/bin ~/.local/lib/atl && install -m 0755 atl-linux-arm64 ~/.local/lib/atl/atl-linux-arm64
install -m 0755 atl-darwin-arm64 ~/.local/bin/atl && atl version
```

Run it line by line: stop if `openssl` does not say `Signature Verified Successfully` or
`sha256sum` (`shasum`) does not say `OK` for each binary.

Or, on Linux, build it without Go (the Dockerfile's `build` stage writes `/out/atl`):

```bash
mkdir -p ~/.local/bin \
  && docker build --pull --target build -t atl-build . \
  && id=$(docker create atl-build) \
  && docker cp "$id:/out/atl" ~/.local/bin/atl \
  && docker rm "$id"
```

With Go:

```bash
CGO_ENABLED=0 go build -buildmode=exe -o ~/.local/bin/atl ./cmd/atl
```

`CGO_ENABLED=0` and `-buildmode=exe` are required: a dynamically linked or PIE binary
fails in containers; `atl doctor` and session starts reject it.

On a Mac, build atl and its companion from the same checkout, with the same Go (atl refuses
a companion that is not the same build: Go, modules, commit):

```bash
CGO_ENABLED=0 go build -o ~/.local/bin/atl ./cmd/atl
mkdir -p ~/.local/lib/atl \
  && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -buildmode=exe -o ~/.local/lib/atl/atl-linux-arm64 ./cmd/atl
```

**2. Create a workspace.**

```bash
atl workspace new work --repos ~/src/work   # ~/atelier/workspaces/work/atelier.toml
cd ~/atelier/workspaces/work                # or: atl -w work …, or ATL_WORKSPACE=work
```

`--repos` is the directory that holds your canonical clones (`~/src/work/api`,
`~/src/work/web`, …). atl never edits them; tasks get worktrees. It has **no default**: it must
exist and hold at least one git repo, and must not be the workspace dir or inside what atl
keeps there (`tasks/`, `data/`, `config/`, `state/`, `run/`). Without `--repos` (or
`$ATL_REPOS`, or a box's `devcontainer.json`) `atl workspace new` asks for it on a terminal and
refuses elsewhere. Every atl command but `workspace`, `doctor`, `version`, `update`, `help` and
the internal or in-task ones (`hook`, `statusline`, `gate`, `note`, `notes`, `push`, `fetch`)
refuses to run until it is set and usable: `repos dir not set: set repos in
<workspace>/atelier.toml or $ATL_REPOS`; `atl` (the TUI) asks for it instead.

**3. Build the task image** (what task and assistant containers run), with the harnesses (agent
CLIs) the workspace enables:

```bash
atl harness add claude     # enable one: [harnesses.claude] in atelier.toml, build, log in
atl image build            # or build what [harnesses.*] says (asks when it says nothing)
atl image status           # the image, its ID, the agent CLIs in it (--json)
```

Each workspace has its own image, `atelier-task-<workspace>`, with the harnesses its
`[harnesses.<name>]` tables enable ([Harnesses](#harnesses)). A workspace from before runs on
the shared `atelier-task` until its first build, which moves it (enabling what that image has
when the workspace has no table yet). With a `[sandbox] image` atl builds that one instead (`--agents` picks its agent CLIs), and
refuses to replace an image of that name it did not build (a custom image) unless `--force`.
No clone needed: atl has the task layer's Dockerfile built in
([`internal/image/task.Dockerfile`](internal/image/task.Dockerfile)) and builds it, for your
user (your name, UID and GID, so that paths match the host; not root), on atelier's published
base image `ghcr.io/andreujuanc/atelier-base` (git, Docker CLI and compose, Node.js, everyday
tools; no user, no agent CLI), which it pulls first. A release of atl uses the base image of
that release, pinned by digest; a local build of atl uses `atelier-base`, which
`./build-images` builds (or pass `--base <image>`). `--update` fetches the
current Claude Code even if Docker has one cached (the Antigravity CLI's current version is
looked up on every build). Task containers move onto the rebuilt image at a session start once
nothing runs in them; `atl restart --stale` moves them now ([docs/sandbox.md](docs/sandbox.md#lifecycle)).
The workspace's old images no container uses are removed after each build.

atl builds with Docker's current builder and expects the image on the daemon afterwards. A
buildx `docker-container` builder (`docker buildx create --use`) neither sees local images
(`atelier-base`) nor keeps its result there unless told to: atl then fails with "left no
image". Switch back with `docker buildx use default`.

**4. Log in and check.**

```bash
atl harness login claude        # Claude Code's token for task sessions (once per workspace)
atl harness login antigravity   # Antigravity's Google login
atl harness ls                  # each harness: ready, not installed, not logged in, ...
atl doctor   # tools, settings, atl binary, Docker, image, token
atl          # the TUI
```

For Antigravity, `atl harness login antigravity` runs agy in a throwaway container: sign in with
Google (a personal account) or use a Google Cloud project (a work account), paste the code
back, `/quit`; every task container then gets that login read-only.
`GEMINI_API_KEY` or ADC in atl's environment work too ([Antigravity's login](#harnesses)).
`atl token [--agent NAME]` is the older name of `atl harness login`.

#### Custom and development images

From a clone, `./build-images` builds the base image `atelier-base` from the source (the
[`Dockerfile`](Dockerfile)'s `base` stage), the local stand-in for
`ghcr.io/andreujuanc/atelier-base`; docker build arguments such as `--no-cache` or `--pull`
are passed on. Then build the task image with `atl image build`: a local build
of atl builds on `atelier-base`. `ATL_BASE_IMAGE=<name>` names the base something else, which
atl does not read: build on it with `atl image build --base <name>`. A project can also run in
an image of its own (`image = "…"` in its project file, typically `FROM atelier-task`).

### Updating

Every merge to `main` that changes atl is released automatically (`v0.1.<n>`, see [Releases](#releases)).
When a newer release exists, the TUI's top bar says so (`↑ atl v0.1.7 U update`): press
**U**. atl downloads it, checks it, replaces itself and restarts the TUI once nothing
runs. From the command line:

```bash
atl update --check   # is there a newer release?
atl update           # install it
```

An update is installed only when the release's `SHA256SUMS.sig` is a valid signature of its
`SHA256SUMS` and tag, made with the release key (atl has its public half built in), and the
binaries' SHA-256 are the ones listed. On a Mac it replaces the companion too, once both are
checked (the companion as the same build as the new atl, which cannot run it): atl first, so
that if the companion cannot be replaced the new atl is there to try again (`atl update --force`,
as the error says). A companion `ATL_CONTAINER_BIN` names is yours and left alone; the one
installed beside atl is updated all the same, for when you unset the variable, and the update
notes that task containers run yours (sessions refuse it until it matches atl). Nothing else
is needed on the host: no `gh`, no login.
Only the release workflow on `main` can sign (see [Releases](#releases)). A task can push
branches, and a workflow on such a branch could publish a release, but it could not sign it,
so atl refuses it. Without the sandbox, hooks and the status line run the new binary at
once; the TUI and running gates keep the old one until they restart (the TUI restarts itself
when you update from it with `U`). Sandboxed tasks get it the next time a session starts in
them. A local build (`atl version` says `dev`)
is replaced only with `atl update --force`. When a release changes the task image, its notes
say so: run `atl image build` again (it builds the harnesses the workspace enables; on a local build
of atl, `git pull` and `./build-images` first for the new base).

The TUI asks GitHub at most every 6 hours (cached in
`~/.local/state/atelier/update-check.json`); `ATL_UPDATE_CHECK=off` stops it.

Legacy: the box image (atl itself in a container) is no longer built or shipped. If you run
atl in a box, move it to the host:
[docs/workspaces.md](docs/workspaces.md#moving-from-a-devcontainer-box).

## Concepts

| term | meaning |
|---|---|
| workspace | one directory (`~/atelier/workspaces/<name>`) with its tasks, database, projects, settings and its own tmux server |
| repo | a canonical clone in the workspace's `repos` dir |
| project | a named set of repos plus env and image (`config/projects/<name>.toml`) |
| task | a unit of work: title, slug, status (`backlog`, `active`, `review`, `done`, `cancelled`), repos, port offset |
| rw repo | a git worktree at `<task dir>/<repo>` on branch `atl/<slug>` |
| ro repo | the canonical clone, given to Claude read-only (`--add-dir`; edits blocked) |
| session | one Claude Code process in a tmux window of the task's tmux session `atl-<slug>`; state `running`, `waiting`, `idle`, `ended` or `stopped` |
| sandbox | the Docker container a task's sessions run in (the assistant has one per workspace) |
| gate | `atl gate`, one per container: its only way to Docker, atl's database, git credentials and your clipboard |

Details: [docs/tasks.md](docs/tasks.md), [docs/sandbox.md](docs/sandbox.md).

## TUI

Run `atl` in a plain terminal or inside your own tmux. Opening a task attaches to the
task's tmux session; **Ctrl-q** returns to the TUI (Claude keeps running).

The top bar shows the workspace and what the sessions are doing (waiting for you,
running, idle, stopped). Colours follow the terminal's light or dark background.

**First run.** `atl` with no workspace shows the workspace selector: `n` creates one step by
step: its name; its repos dir (required, no default: it must exist and hold a git repo); the agents of its task image (Claude Code, Antigravity or both) and, for both, the
default agent. It then offers to build that image on the spot and opens the workspace; a
failed build stays in the selector with its error; the image gets only the agents chosen. With `ATL_SANDBOX=off`, `n` asks which agents you will use (install them
on this machine) and offers no build. The chosen agents are written as `[harnesses.<name>]`
tables in its `atelier.toml`. Opening a workspace without a usable repos dir (none set, or one
that is missing or has no git repo) shows only a prompt, "Where are your git repos?", empty:
`enter` checks the path and asks again with the reason, or shows the repos found and saves
`repos = "<absolute path>"` in `atelier.toml`, then the TUI starts; `esc` or `ctrl+c` quits
atl. In a workspace, while sessions cannot start yet, the details pane
starts with a **Set up** checklist (with tasks, the top bar says `setup incomplete (g)`
instead): the repos dir, Docker, the task image and the harnesses in it, the default harness, Claude Code's token,
Antigravity's login, each with its fix. The image, default and login items point to the **Harnesses screen** (`H`), `R`
changes the repos dir (the same prompt; atl restarts on the new one once nothing runs), `g` ("get started") shows every
item. When the task image is not built yet (Docker answering, the sandbox on), entering the workspace opens the
Harnesses screen by itself, once per start or switch, if no other dialog or the filter is open when the check ends
(`esc` dismisses it; the checklist and `H` stay). The checklist is checked in the background, every 30 s and after
each change made there. `atl workspace new` prints the same steps as commands
([docs/workspaces.md](docs/workspaces.md#commands)).

| key | action |
|---|---|
| `n` | new task (title, project, repos, base branch) |
| `enter` | open: new session if none, else a picker of new / live / resumable sessions |
| `s` | new session in the task (several harnesses ready: a picker asks which, the default preselected; [Harnesses](#harnesses)) |
| `r` | resume stopped sessions |
| `S` | restart the task onto a new container (its image as it is now: after a rebuild), resuming its sessions (asks first; not with the sandbox off); waits in a dialog while things run (or force) ([Lifecycle](docs/sandbox.md#lifecycle)) |
| `a` | add or remove repos: `space` cycles a new repo none → rw → ro, a task repo keep → rw (ro only) → remove; `enter` applies (removing an rw repo asks first); live sessions are restarted ([removing a repo](docs/tasks.md#removing-a-repo)) |
| `m` | edit the task's notes (`ctrl+s` save, `esc` leave) |
| `t` | rename (title only) |
| `d` / `c` | close the task as done / cancelled (asks first) |
| `p` | open PRs (`atl pr`) |
| `D` | diff |
| `A` | the atelier assistant (not tied to a task) |
| `L` | the learnings: review what `atl learn` proposes (the top bar says `2 learnings to review (L)` when some wait) |
| `l` | run `atl learn` (asks first: it calls a model) on the terminal; `enter` at its end comes back |
| `M` | the monitor: what each task holds on Docker and on disk, and what it costs; suspend, free disk, prune ([Resources](#resources)) |
| `1`-`5` | set status: backlog, active, review, done, cancelled (asks first when it stops or deletes anything: [status](docs/tasks.md#status)) |
| `/` | filter by slug or title |
| `w` | switch workspace |
| `U` | update atl (shown in the top bar when a newer release exists) |
| `g` | get started: the setup checklist, what is missing before sessions can start and how to fix it |
| `H` | the Harnesses screen: each harness's status, version, login and the default, the image, the tasks on an older image; `a` add, `x` remove, `l` log in, `u` update (`atl harness add/rm/login/update` on the terminal), `c` its settings (model, args, env) in a form, `d` set or unset the default, `b` build the image, `S` restart the stale tasks ([docs/harness.md](docs/harness.md#the-harnesses-screen-tui-h)) |
| `R` | the repos dir: where your git repos are (checked, saved as `repos` in `atelier.toml`; atl restarts on it) |
| `?` | every key, with what it does (any key closes it) |
| `q` | quit (waits for running operations; `ctrl+c` again forces) |

Learnings (`L`): proposed first, then accepted, by score; the selected one's quotes below,
newest first (`?`: a quote that shares no word with the text). `a` accept, `x` reject (asks;
it is not proposed again), `e` edit (`enter` or `ctrl+s` save, `esc` cancel), `d` delete (asks; the next
`atl learn` may propose it again: reject stops it), `h` also candidates and rejected, `r`
refresh, `l` run `atl learn`, `?` keys, `esc`/`q` back. Changes are refused while `atl learn` runs.

Repo picker: type to filter, `↑`/`↓` move, `space` cycles none → rw → ro, `enter`
confirms, `esc` clears the filter, else cancels.

Harness picker (a new session with several harnesses ready): the default preselected, those not
ready greyed out; `↑`/`↓` move, `enter` starts it with the highlighted one, `esc` cancels. It
saves nothing: the default is set on the Harnesses screen (`d`) or with `atl harness default`.

## CLI

`<task>` is a slug, numeric id or unique slug prefix. `-w <workspace>` works on every command.

```sh
atl                                  # TUI (workspace selector if no workspace is selected)
atl new "Fix login" --project shop   # create a task; prints "<slug>\t<dir>"
atl new "Spike" --repo api:rw --repo docs:ro -m "why" [--backlog] [--no-fetch]
atl new "Hotfix" --project shop --base default   # base: auto (default) | default | production | <branch>
atl repo add <task> web[:rw|ro]... [--no-fetch] [--force-restart]   # add repos (restarts live sessions); docs:rw upgrades ro → rw
atl repo rm <task> web... [--yes] [--force] [--force-restart]   # remove repos (rw: worktree, branch; asks after the uncommitted/unpushed counts, --force deletes them); restarts live sessions
atl repo ls                          # git repos in the repos dir
atl repo pin <repo>...               # accept a changed (or first) origin URL
atl ls [--status active,review|all] [--json]
atl show <task> [--json | --notes]   # repos (dirty, ahead, pushed), sessions, notes
atl open <task> [--session ID | --new] [--harness NAME]   # attach (resume or start a session)
atl session <task> [--harness NAME]  # start another session (NAME: claude, antigravity)
atl resume <task>                    # relaunch stopped sessions (after a crash/reboot)
atl repair <task>                    # register worktrees again whose git registration was lost
atl restart <task>... | --stale [--force-restart]   # onto a new container (rebuilt image); resumes live sessions
atl status <task> <backlog|active|review|done|cancelled> [--yes] [--force]   # done/cancelled delete the task's worktrees, branch, dir and Docker objects; --force: also uncommitted/unpushed work
atl suspend <task> [--yes]           # end its sessions (resumable), stop its containers (kept); status unchanged
atl res [ls] [<task>] [--disk] [--json]   # what each task holds on Docker and on disk: containers, CPU, memory, sizes
atl res free <task> [--volumes] [--yes] [--json]   # suspend it, then remove its containers (--volumes: its volumes too)
atl res stop|start <ref> [--kind K]  # a container a task created
atl res rm <ref>... [--kind K] [--yes]   # remove containers, networks, volumes or images of the tasks (never forced)
atl res prune [--dry-run] [--yes] [--json]   # what finished tasks left on Docker, then the images no container uses
atl res logs <ref> [-f] [--tail N]   # docker logs of a task's container
atl res shell <ref> [--root]         # a shell in a task's running container
atl rename <task> <new title...>
atl diff <task>                      # each rw repo vs the commit it branched from
atl push [task] [--repo R] [--force] # push atl/<slug> to origin (--force: with lease)
atl fetch [task] [--repo R]          # git fetch origin in each repo of the task
atl pr <task>                        # gh pr create per rw repo with pushed commits; status → review
atl note <task> <text...> [--author user|assistant|agent]   # append a dated line to the notes
atl notes <task> [--set < file | --clear]
atl transcript <task> [--session ID] [--tail N]       # condensed session transcript (Claude or Antigravity)
atl learn [--task T] [--agent claude|antigravity] [--retry-skipped]   # pre-clean each task, group what you said into learnings, score them (cheap model of the analysis agent: --agent, else the default agent, else the one installed; own container; docs/learning.md)
atl learn --dry-run [--task T] [--json]   # what learning reads per task: your prompts, notes; no model
atl learnings [ls] [--all] [--json]  # proposed and accepted learnings (--all: candidates, rejected)
atl learnings show <id> [--json]     # a learning and its occurrences (your quotes)
atl learnings accept|reject <id>
atl learnings edit <id> < file       # reword it (one line)
atl learnings rm <id>                # forget it and its occurrences
atl assistant                        # the atelier assistant: tied to no task (own container per workspace)
atl harness ls [--json]              # each harness: status, version, login, default; tasks on an older image
atl harness add <name>               # enable it ([harnesses.<name>]), rebuild, log in, offer default and restart
atl harness rm <name> [--yes]        # disable it and rebuild (refused while live sessions run it)
atl harness login <name> [--paste]   # log in for task sessions (claude: setup-token; antigravity: Google login)
atl harness config <name> [model=X] [env.KEY=VAL]... [--arg=A]... [--unset model|args|env|env.KEY]...   # show or set its settings (applied at launch)
atl harness default [<name>|--unset] # the default harness (harness in atelier.toml)
atl harness update                   # rebuild the image with the latest releases, offer the restart
atl token [--agent NAME] [--paste]   # older name of atl harness login
atl image build [--agents LIST] [--base REF] [--update] [--force] [--yes]   # build the workspace's task image from [harnesses.*] (--agents: enables those)
atl image status [--json]            # the task image: present, ID, agent CLIs in it, base image
atl doctor                           # check everything; says what to fix
atl version                          # the release (v0.1.7), or dev for a local build
atl update [--check] [--force]       # install the latest release (see "Updating")
atl workspace list [--json]
atl workspace new <name> [--repos DIR] [--mount PATH]... [--image IMAGE] [--agents LIST] [--harness NAME]
atl workspace open [<name>]          # TUI in that workspace, or the selector
```

`push`/`fetch` default to `$ATL_TASK`, so a session can run them with no argument. Inside a
task container only `note`, `notes`, `push`, `fetch` (and the hooks and status line) work; the
assistant's container forwards an allowlist ([docs/assistant.md](docs/assistant.md)).

## Resources

`atl res` and the TUI's monitor (`M`) show, per task of the workspace, its containers (state,
CPU, memory), networks, volumes, the images it pulled, built or ran, and the disk of its rw
worktrees; then the shared images atl runs its own containers from. A TOTAL line sums up the
workspace. Sizes are measured on demand only (`--disk`, `d` in the monitor); until then they
show as `?`. Only what atl made for the workspace's tasks is shown or touched.

To give resources back without changing a task's status:

- **Suspend** (`atl suspend`, `s`): its sessions end (resumable) and its containers stop
  (kept). CPU and memory come back; nothing is lost but work in flight, which it asks about.
- **Free disk** (`atl res free`, `f`): suspend, then remove its containers (what was installed
  in them goes; worktrees, conversations, volumes and images stay; `--volumes`, or the dialog's
  box, removes the volumes and their data too).

`atl resume` (`r`) brings either back: the same container after a suspend, a new one from the
image after a free. **Prune** (`atl res prune`, `P`) removes what finished tasks (closed, or in
the backlog with no live session) still have on Docker, as their status change would have,
then the images the workspace's tasks pulled or built that no container uses (one a task only
ran stays). Nothing is forced but what a status change forces; each asks first. The panel of a
task shows a Resources line from the last scan.

Monitor (`M`): every task collapsed to its totals, `enter` expands one; `s` suspend, `f` free
disk, `o` start/stop a container a task created, `x` remove (asks), `P` prune (asks), `l` logs,
`!` shell, `tab` the images list, `d` measure sizes now, `?` keys, `esc`/`q`/`M` back. Details:
[docs/resources.md](docs/resources.md).

## Harnesses

A session runs one agent CLI (a *harness*) in its tmux window: Claude Code (`claude`, the
default) or Google's Antigravity CLI (`antigravity`, binary `agy`). Design:
[docs/harness.md](docs/harness.md).

| harness | binary | instructions | hooks |
|---|---|---|---|
| `claude` (alias `claude-code`) | `claude` | `CLAUDE.md` | `.claude/settings.json` |
| `antigravity` (alias `agy`) | `agy` | `AGENTS.md` | `.agents/hooks.json` |

A new session runs in one of the **ready** harnesses: installed where sessions run (in the task
image with the sandbox on, on `PATH` with it off) and logged in (`atl harness login`, or the
login variable in your environment; with the sandbox off your own login). `--harness X`
(`atl session`, `atl open` when it starts a session) picks it directly. Otherwise, with two or
more ready, the TUI's picker (on `enter`, `s` or the session picker's "New session") and, on a
terminal, `atl session`/`atl open` ask which, the default preselected (`enter` takes it); those
not ready are shown greyed out with why. With one ready nobody is asked. With nobody to ask
(no terminal), atl takes the default (`$ATL_HARNESS` in your environment, else `harness` in
`atelier.toml`), else the only ready one, else fails naming `--harness` and
`atl harness default`. A harness asked for that is not ready is an error, never a fallback; a
default that is not ready is one too with nobody to ask, but the picker and the prompt instead
open (even for one ready harness), say so and let you pick a ready one. The default only
preselects; it is set with `atl harness default` or `d` on the TUI's Harnesses screen (`H`),
never by the picker. A session is always resumed in the
harness it started in (`atl open --harness` that attaches to or resumes sessions says the flag
was ignored). `atl ls --json` and `atl show --json` give each session's `harness`; `atl show`
and the TUI's details name it when it is not `claude`.

**The agent CLIs in the task image** are the harnesses the workspace enables, one
`[harnesses.<name>]` table each in `atelier.toml` (Antigravity is about 265 MB, the latest
release, checked against Google's manifest):

```bash
atl harness ls                 # status, version, login, default; tasks still on an older image
atl harness add antigravity    # add the table, rebuild, log in, offer default and restart
atl harness rm antigravity     # refused while live sessions run it; asks about stopped ones (--yes)
atl harness default claude     # or --unset; $ATL_HARNESS in your environment wins (it warns)
atl harness config claude model=opus env.DISABLE_TELEMETRY=1 --arg=--verbose   # settings, no rebuild
atl harness update             # latest Claude Code and agy; shows the versions; offers the restart
```

A harness's settings, `model`, `args` and `env` in its table, apply when a session launches, new
or resumed (running sessions on their next resume or restart): `--model=<model>` and `args` come
after atl's own options (agy takes no positional argument: its `args` must be options), `env`
goes into the session's environment. `env` holds plain settings: secrets (login variables,
known credentials, names ending in `_API_KEY`, `_PASSWORD`, ...) and the variables atl sets
itself are refused, and so are the options that pick the conversation
([docs/harness.md](docs/harness.md#settings)). A refused setting written by hand stops atl
until it is removed: the error says how (`atl harness config <name> --unset <setting>` works
then). `atl harness update` says "no new release" when the versions and the image are the same.

Editing the tables by hand works too: `atl image build` applies them. `state/agents` is no
longer used. A session whose harness was removed resumes only after `atl harness add` again.
`atl harness add`/`rm` refuse a `[sandbox] image` (user-managed); without a workspace,
`atl image build --agents claude,antigravity` picks the shared image's.

`atl image status` lists the ones an image has. `atl image build` looks up the manifest's
current version first and passes it as the build arg `ANTIGRAVITY_VERSION`, the cache key of
the install layer: a new release rebuilds it, the same one keeps the cache. The SHA-512 it
checks comes from the same server as the download: it guards against corruption in transit, not against that
server. Task containers of an image with agy get the task's Antigravity config dir at
`~/.gemini` (which hides the image's own); atl asks each image once (per image ID and session
PATH) whether it has agy, so containers of a Claude-only image keep exactly the spec they had
(and are not recreated on upgrade).

**Antigravity's login.** Log in once per workspace with `atl harness login antigravity` (plain
`atl token` when Antigravity is the default agent or the only one in the image; it checks first
that the image has agy): atl runs agy
in a throwaway container of the task image with a scratch home (file token storage, no
self-update); choose "Sign in with Google" (a personal account, Google AI plans) or "Use a
Google Cloud project" (a work, Google Workspace, account), open the URL, paste the code back,
and `/quit` agy once its prompt shows. With a Google Cloud project agy first asks how to bill
(a Gemini Enterprise licence, or pay-as-you-go through Vertex AI), the project ID and the
location (`global`, `us`, `eu`): sessions then use Vertex AI in that project and bill it, and
the token atl keeps also carries that project and region, which agy reads from it. atl then
keeps agy's OAuth token and its default project (the two
project files agy needs, else it answers "Model unavailable") in `<workspace>/run/agy/auth/`
(mode 0700, files 0600, read without following symlinks, the token's shape checked without
printing it) and deletes the scratch home. Every task container whose image has agy gets the
token file **read-only** at `~/.gemini/antigravity-cli/antigravity-oauth-token`: the task cannot
change or replace it, agy refreshes the access token in memory (it only logs that it cannot
save it), and atl never reads the task's copy. A container made before the login is replaced
once its sessions end. **Scope warning:** that token is your Google login with its scope
(`cloud-platform` included), whichever way you logged in: any task's agent can read it and act
as you within that scope (with a work account, on all the Google Cloud projects you can reach).
Use a dedicated Google account if that is too much.

Each task has its own Antigravity config dir (`run/agy/<hash>` in the workspace, at
`~/.gemini` in the task container when its image has agy), seeded at each launch so that agy
starts without its first-run screens and trusts the task dir and its ro repos, with copies
of your own `~/.gemini` setup: from `antigravity-cli/settings.json` only how agy looks and behaves (an
allow-list of plain keys such as `colorScheme`, `model`, `editorMode`, `notifications`: never
permissions, `agentMode`, `toolPermission`, proxies, scripts or custom models; see
[docs/harness.md](docs/harness.md#config-dir)), `config/rules/*.md`, `AGENTS.md` and `GEMINI.md`;
never your MCP servers (a task's go in its repo's `.agents/`, e.g. `.agents/mcp_config.json` or a
plugin's `mcp_config.json`, or are added inside the task), login, hooks, skills, plugins, conversations or caches. Everything copied is readable
by the task. When the task closes, the dir is emptied but for agy's conversation logs
(`antigravity-cli/brain/<id>/.system_generated/logs/transcript_full.jsonl` and
`antigravity-cli/history.jsonl`).

Alternatives: `GEMINI_API_KEY` in atl's environment (passed to sessions by name, never on a
command line; atl then sets agy's `modelProvider` to `gemini` unless the settings name one, and
takes it out again once the key is gone): a key you can restrict to the Gemini API.
`AGY_ADC_AUTH` (Application Default Credentials, with `GOOGLE_CLOUD_QUOTA_PROJECT` and
`GOOGLE_CLOUD_LOCATION`) needs a credentials file in the container: put it in a `[sandbox]
mounts` path and set `GOOGLE_APPLICATION_CREDENTIALS` to it (also passed by name). Every task's
agent can read that file, so make it the key of a dedicated service account with the least
privilege agy needs. Do not mount your own gcloud ADC
(`~/.config/gcloud/application_default_credentials.json`): it holds a refresh token for all your
Google Cloud access. `atl doctor` says which login sessions use and warns whenever
`AGY_ADC_AUTH` is set. With none of these Antigravity is not ready, so new sessions neither offer
nor start it until you run `atl harness login antigravity` (or `l` on the TUI's Harnesses screen)
or set one of them, even if you used to log agy in once per task in its window. Claude Code's
token (`atl harness login claude`) is needed only for Claude Code
sessions. With `ATL_SANDBOX=off` agy uses your own `~/.gemini` and login, which atl leaves
alone (`atl harness login antigravity` says so): agy asks whether to trust the task dir, as
Claude Code does on the host (see [docs/sandbox.md](docs/sandbox.md) for what to read first).

agy is given the task's ro repos as links in the task dir (`.atl-ro/<name>`, made before each
Antigravity launch, removed when the task closes): it runs its commands in the first of its
workspace dirs in sorted order, and the task dir must be that one.

What Antigravity sessions get: state tracking (running, idle, stopped, ended: quitting agy
ends the session, a crash leaves it stopped and resumable), the start context, the read-only
repo guard (every tool call that writes to a path in the canonical clone of one of the task's
repos is denied; reads are not), resume (`agy --resume <conversation id>`), conversation
titles (`atl show`, the session picker), `atl learn` (it reads agy's conversation logs, and runs its model calls with agy when Antigravity is the analysis agent; see
[docs/learning.md](docs/learning.md)). agy asks its own approvals (file creation, commands) in
its window, as Claude Code does. Not (yet): the `waiting` state (agy has no hook for a
permission prompt), the status line. The assistant is Claude Code only.

## Configuration

### `<workspace>/atelier.toml`

Strict TOML: every key optional, unknown keys are an error. `~/` expands in `repos`,
`git_config` and `mounts`; relative `repos` and `git_config` paths are relative to the workspace
(`mounts` must be absolute). No secrets here.

| key | default | meaning |
|---|---|---|
| `repos` | none: required (asked by `atl`) | directory of canonical clones; must exist and hold a git repo |
| `git_config` | `"gitconfig"` if that file exists, else git's own | global git config for atl and everything it runs (`GIT_CONFIG_GLOBAL`) |
| `context` | none | text added to the start context of the assistant and of unsandboxed sessions (max 1000 bytes) |
| `tmux_socket` | `"atl-<name>"` | `tmux -L` name of the workspace's tmux server |
| `harness` | none: the one installed (asked when several are) | agent CLI new sessions run in: `claude` or `antigravity` ([docs/harness.md](docs/harness.md)); `--harness` on `atl session`/`atl open` wins |
| `[sandbox] image` | unset: the workspace's own image `atelier-task-<name>`, built by atl from `[harnesses.*]` | task container image (a project's `image` wins) |
| `[harnesses.<name>]` | none | enables harness `claude` or `antigravity` in the workspace's own image (`atl harness add`/`rm`; [docs/harness.md](docs/harness.md#workspace-harnesses-atl-harness)) |
| `[harnesses.<name>] model`, `args`, `env` | none: the harness's own | its settings, applied when a session launches: `--model=<model>`, more arguments, variables for its sessions (no secrets; `atl harness config`, [docs/harness.md](docs/harness.md#settings)) |
| `[sandbox] mounts` | none | host paths every task gets read-only ([docs/sandbox.md](docs/sandbox.md#host-files-for-every-task)) |
| `[sandbox] context` | none | text added to sandboxed sessions' start context (max 1000 bytes) |
| `[sandbox] registries` | none | registries tasks may pull from besides Docker Hub, ghcr.io, quay.io, mcr.microsoft.com, gcr.io, registry.k8s.io, public.ecr.aws (`"localhost:5000"`, `"*.pkg.dev"`; [docs/sandbox.md](docs/sandbox.md#registries-tasks-may-pull-from)) |
| `[learn] ...` | [docs/learning.md](docs/learning.md#defaults-to-tune) | `prompt_cap` 2048 (bytes), `reply_snippet` 200 (chars), `task_cap` 65536 (bytes; oldest prompts dropped past it), `notes_cap` 16384 (bytes; others' lines dropped before yours), `weight_strong`/`_normal`/`_mild`, `half_life_proposed`/`_accepted` (days), `propose_score`, `propose_tasks`, `fade_ratio` (0.75: a proposal fades below this × `propose_score`), `outdated_score`, `inject_budget` (800 bytes: the accepted learnings in the start context), `parallelism`, `preclean_model`/`_effort`, `analyse_model`/`_effort` (haiku; the efforts also go to agy), `agy_preclean_model`/`agy_analyse_model` (empty: agy's default model; used when Antigravity is the [analysis agent](docs/learning.md#analysis-agent)), `max_call_usd` (0.25: what one Claude Code call may spend) |

```toml
repos = "~/src/work"

[sandbox]
mounts = ["~/.work.npmrc"]
```

More: [docs/workspaces.md](docs/workspaces.md).

### Projects: `<workspace>/config/projects/<name>.toml`

```toml
image = "shop-dev"                    # task container image, e.g. built FROM atelier-task

[env]                                 # added to sessions
NODE_ENV = "development"

[[repos]]
name = "api"
mode = "rw"

[[repos]]
name = "docs"
mode = "ro"
```

### Environment variables

A variable set in the environment wins over `atelier.toml`.

| variable | default | meaning |
|---|---|---|
| `ATL_WORKSPACES` | `~/atelier/workspaces` | the workspaces root |
| `ATL_WORKSPACE` | from the current directory | the workspace: name or absolute path |
| `ATL_REPOS` | `repos` (no default) | canonical clones |
| `ATL_TASKS` | `<workspace>/tasks` | task dirs |
| `ATL_TMUX_SOCKET` | `tmux_socket` | tmux server name |
| `ATL_HARNESS` | `harness` | agent CLI of new sessions |
| `ATL_CONTEXT` | `context` | see `context` |
| `ATL_SANDBOX` | on | `off` runs sessions next to atl, unsandboxed (temporary escape hatch; going away). Anything but unset, empty, `docker` or `off` is an error |
| `ATL_SANDBOX_IMAGE` | `[sandbox] image` | task image (built by `atl image build`) |
| `ATL_SANDBOX_MOUNTS` | `[sandbox] mounts` | `:`-separated absolute paths |
| `ATL_SANDBOX_CONTEXT` | `[sandbox] context` | see `[sandbox] context` |
| `ATL_SANDBOX_REGISTRIES` | `[sandbox] registries` | separated by commas or blanks |
| `ATL_CONTAINER_BIN` | `lib/atl/atl-linux-<arch>` beside atl's dir | on a Mac, atl's companion: the static Linux build of the same atl that task containers run (yours: `atl update` and the installer leave one named here alone, and update the installed one) |
| `ATL_GATE_TRANSPORT` | `tcp` on a Mac, `unix` on Linux | how task containers reach their gate: its unix sockets, bind-mounted, or TCP through a relay in the container ([docs/sandbox.md](docs/sandbox.md#the-gates-transport)). Anything else is an error |
| `ATL_GATE_LISTEN` | `127.0.0.1:0` | with `tcp`: the IP address gates listen on, with port 0 (each gate takes a free port of its own; another port is an error) |
| `ATL_GATE_HOST` | `host.docker.internal`; `host.lima.internal` with Colima | with `tcp`: the host name or address task containers dial for their gate. Colima (or Lima) is detected by the daemon's socket, such as `~/.colima/default/docker.sock` |
| `ATL_UPDATE_CHECK` | on | `off`: the TUI does not check for newer releases (`atl update` still works) |
| `CLAUDE_CODE_OAUTH_TOKEN` | the token from `atl harness login claude` | token for sandboxed sessions and the assistant; wins over the stored one |
| `ANTHROPIC_API_KEY` | none | API key instead of a token (also wins) |
| `GEMINI_API_KEY`, `AGY_ADC_AUTH`, `GOOGLE_CLOUD_QUOTA_PROJECT`, `GOOGLE_CLOUD_LOCATION`, `GOOGLE_APPLICATION_CREDENTIALS` | none | Antigravity's login in sandboxed sessions ([Harnesses](#harnesses)) |

Sessions get `ATL_TASK`, `ATL_TASK_DIR` and `ATL_PORT_OFFSET` (0, 100, 200…, chosen to avoid
other open tasks in every workspace: add it to every port you bind) plus the project's `env`.
Sandboxed sessions get `COMPOSE_PROJECT_NAME` set to the task's Docker namespace, over the
project's ([docs/sandbox.md](docs/sandbox.md#the-docker-gate)).

## Docs

| doc | covers |
|---|---|
| [docs/tasks.md](docs/tasks.md) | slugs, opening sessions, notes, rename, status, closing, reopening, show/transcript |
| [docs/sandbox.md](docs/sandbox.md) | the task container, the gate's Docker rules, mounts, the token, copying, limits |
| [docs/git.md](docs/git.md) | base branches, push/fetch through the gate, `atl pr`, how atl runs git safely |
| [docs/workspaces.md](docs/workspaces.md) | workspace selection, settings, tmux, port offsets, moving from a devcontainer box |
| [docs/hooks.md](docs/hooks.md) | hooks, session state, start context, status line |
| [docs/assistant.md](docs/assistant.md) | the atelier assistant |
| [docs/resources.md](docs/resources.md) | `atl res`, suspend, free disk, prune, the monitor view: what each task holds and costs |

Design notes: [docs/WORKSPACES.md](docs/WORKSPACES.md), [docs/PLAN.md](docs/PLAN.md),
[docs/PROGRESS.md](docs/PROGRESS.md).

## Releases

Every merge to `main` that changes atl (not only docs, `site/`, `test/`, `build-images` or the
pages, image and macOS workflows) is released automatically by
`.github/workflows/release.yml`:

1. `test`: `ci.yml`.
2. `base-image`: the base image of the task image (the `Dockerfile`'s `base` stage, for
   linux/amd64 and linux/arm64), pushed to `ghcr.io/andreujuanc/atelier-base` as
   `:key-<key>` with a provenance attestation. The key is the SHA-256 of the base stage
   (`.github/base-key.sh`, comments aside): while the stage does not change, releases reuse
   the image already pushed for its key, so users neither pull a new base nor rebuild their
   task image. What the stage downloads (Debian packages, Node.js) is refreshed only by a
   change to the stage. The job fails unless the image can be pulled without credentials, and
   unless a reused image has the attestation of `release.yml` on `main`.
3. `release` (the only job with the signing key; it runs no third-party action): builds static
   `atl-linux-amd64` and `atl-linux-arm64`, and `atl-darwin-arm64` for Macs (whose task
   containers run `atl-linux-arm64`), with the version and that image's digest built in
   (`atl image build` builds on exactly that image, and the signed `SHA256SUMS` covers the
   choice), writes `SHA256SUMS`, signs it (`SHA256SUMS.sig`, `.github/sign-release.sh`),
   attests the build's provenance and publishes GitHub release `v<VERSION>.<n>`. Its notes
   say when the task image changed (a new base digest or a changed task layer).
4. `tag-base`: tags the base image `:<tag>` and `:latest`, once the release is out.

`VERSION` holds MAJOR.MINOR (`0.1`), and each release takes the next patch number. To start
`v0.2.0`, raise `VERSION` in a PR. The workflows' actions run pinned by commit, and the QEMU
and BuildKit images they start by digest: update them deliberately.

**Once, at the first release:** GHCR makes a new package private, so the first run fails at
"Pullable anonymously". Make it public, then re-run the workflow (it reuses the pushed image):
on GitHub, your profile → **Packages** → `atelier-base` → **Package settings** → **Change
visibility** → **Public**. (Check that it is linked to this repository there, so the workflow
keeps write access.)

**If `base-image` stops at "Reuse the base of the same key"**, the image tagged `key-<key>` was not
attested by `release.yml` on `main`. A run that died between pushing and attesting it leaves such an
image, but so does anything else that can push packages (a workflow on any branch can). Look in the
package's versions at who pushed it and when, delete that version, then re-run the workflow: it
builds the image again.

**Protect `main`** (Settings → Rules): the checks here trust what runs on `main`, and a workflow on
another branch with `contents: write` could otherwise push to it.

### The release key

Releases are signed with an Ed25519 key. Its public half is
`internal/update/release-key.pub`, built into atl. Its private half exists only as the
secret `RELEASE_SIGNING_KEY` of the repository's `release` environment, which only `main`
may use. Workflows on other branches, PRs included, never see it. The release job checks
each signature against `release-key.pub` before it publishes.

Set it up once, on your host (never in a task container, which a task could read):

1. `openssl genpkey -algorithm ed25519 -out atl-release.pem && chmod 600 atl-release.pem`
2. `openssl pkey -in atl-release.pem -pubout` prints the public key: it goes into
   `internal/update/release-key.pub`, in a PR.
3. On GitHub, go to Settings → Environments → **New environment** `release`. Under
   **Deployment branches and tags**, choose **Selected branches and tags** and add `main`.
   Under **Environment secrets**, add `RELEASE_SIGNING_KEY` with the whole contents of
   `atl-release.pem`. It must be an environment secret, not a repository secret: workflows
   on any branch can read repository secrets.
4. Keep `atl-release.pem` in your password manager, then delete the file.

If the key is lost or leaks, make a new one. Put both public keys in `release-key.pub`
(atl accepts either) and swap the secret. Copies of atl from before the change trust only the
old key, so they refuse releases signed with the new one: reinstall those by hand (step 1 of
the install).

Pull requests run `ci.yml` (gofmt, `go mod tidy -diff` and `go mod verify`, vet, staticcheck,
govulncheck, shellcheck on every shell script, `go test -race ./...` including e2e, the static
build, vet and build for macOS; `TestCIChecks` in `test/build_test.go` keeps them there) and,
when they change the images or the atl code that builds or runs them (`Dockerfile`,
`build-images`, `internal/image`, `internal/sandbox`, `internal/harness`, …), `image.yml`
(builds the base with `build-images`, then the task image on it with
`atl image build`; the base for linux/arm64 too, under QEMU, when the `Dockerfile` changed).
Pull requests and pushes to `main` also run `macos.yml` on an Apple Silicon runner: vet, the
build, the tests of `internal/nofollow`, `internal/sandbox`, `internal/update`, `internal/gitx`
and `internal/atomicfile` (code or file-system behaviour of their own on macOS; none needs
Docker or tmux), and `sh -n site/install.sh`. It is not part of `ci.yml`, so a failure there
does not hold a release up.

## Tests

```bash
go test ./...          # unit tests + test/e2e.sh (skip e2e with -short)
```

## License

MIT, see [LICENSE](LICENSE).
