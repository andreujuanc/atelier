# Workspaces

A workspace is `$ATL_WORKSPACES/<name>/` (default root `~/atelier/workspaces`). It is a
workspace only if it has `atelier.toml`. Names: lowercase letters, digits, `-`, `_`; start
with a letter or digit; at most 32 characters.

```
<workspace>/
  atelier.toml  settings (see README)
  tasks/        task dirs and worktrees (unless ATL_TASKS is set)
  data/         atelier.db, assistant/
  config/       projects/<name>.toml
  state/        hook.log, gate-<slug>.log, refused.log, tmux.conf (generated)
  run/          gate sockets, task and assistant Claude dirs, origin pins, claude-token.json
  repos/        canonical clones (unless `repos` points elsewhere)
  gitconfig     optional: global git config for atl and all it runs
  tmux.conf     optional: your settings for the workspace's tmux server
```

atl creates `data/`, `config/`, `state/` and `run/` readable by you only (0700), and the
database and logs in them 0600. It does not change the mode of ones that already exist.

## Which workspace

First match wins:

1. `-w` / `--workspace <name|path>`
2. `$ATL_WORKSPACE` (name or absolute path)
3. the current directory, if it is in `$ATL_WORKSPACES/<name>` (no search up for
   `atelier.toml`)

With none, `atl` on a terminal shows the workspace selector; other commands fail and list
the workspaces. `atl workspace …` needs no workspace.

## How settings apply

atl exports each `atelier.toml` setting as its environment variable (`repos` → `ATL_REPOS`,
`git_config` → `GIT_CONFIG_GLOBAL`, `context` → `ATL_CONTEXT`, `tmux_socket` →
`ATL_TMUX_SOCKET`, `harness` → `ATL_HARNESS`, `[sandbox]` → `ATL_SANDBOX_IMAGE`,
`ATL_SANDBOX_MOUNTS`, `ATL_SANDBOX_REGISTRIES`, `ATL_SANDBOX_CONTEXT`), so everything it starts
inherits them.

- A variable you set wins over the file.
- A variable atl set itself (recorded in `ATL_WORKSPACE_VARS`) does not: `atl -w other` run
  from a window of this workspace gets `other`'s settings.
- `atl doctor` shows each setting, its value and its source (`env`, `atelier.toml`,
  `default`).

`[harnesses.<name>]` tables are not exported: each enables a harness in the workspace's own
image, and its keys `model` (a string), `args` (an array of strings) and `env` (a table of
strings) are that harness's settings, read from the file at each session launch (`atl harness
config` edits them; [harness.md](harness.md#settings)). `env` holds plain settings, never
secrets: atl refuses a harness's login variables there, as it refuses the variables it sets
itself (`ATL_*`, `HOME`, `PATH`, ...). An unknown key in a table, a value of the wrong type, or
two tables for one harness (by its aliases) make the file unreadable, as any unknown key does.

`repos` has **no default**: it is the directory that holds your git repos, each a
subdirectory (`<repos>/<repo>/.git`). It is set when `atelier.toml` has `repos` (written by
`atl workspace new --repos`, the TUI's prompt or `R`, or a box's `devcontainer.json` adopted)
or `$ATL_REPOS` is set. Wherever it comes from it must be usable: `~` expanded and made
absolute, an existing, readable directory with at least one git repo directly in it (as
`atl repo ls` finds them), not the workspace dir itself nor inside `tasks/`, `data/`, `config/`,
`state/`, `run/` or `$ATL_TASKS`. Until it is, atl commands refuse with the reason (`repos dir
not set: set repos in <workspace>/atelier.toml or $ATL_REPOS`), except `atl workspace …`,
`atl doctor` (which fails its `repos dir` check instead), `version`, `update`, `help`,
`completion`, the internal `hook`, `statusline` and `gate`, and `note`, `notes`, `push` and
`fetch`, which task containers run through their gate. `atl` (the TUI) asks for it instead:
"Where are your git repos?", an empty input; `enter` checks the path and says why not and asks
again, or shows the repos found and saves `repos = "<absolute path>"` in `atelier.toml` (the
rest of the file kept) before the TUI (its setup checklist and image offer) starts; `esc` or
`ctrl+c` quits.

`git_config`: who commits, `insteadOf` rules, credential helpers. Task containers get only
`user.name` and `user.email` from it. `atl doctor` warns if the file is missing.

## tmux

Each workspace has its own tmux server, `tmux -L atl-<name>`; atl never touches your own
server. Attach by hand:

```bash
tmux -L atl-<name> attach -t atl-<slug>
```

atl starts that server with `<workspace>/state/tmux.conf`, which it regenerates (edits there
are lost): no status bar, mouse on, `escape-time 10`, **Ctrl-q** detaches, `tmux-256color`
with RGB; on macOS also `copy-command` `pbcopy`, so a mouse selection reaches the clipboard
in terminals without OSC 52 (Terminal.app). It ends with `source-file -q <workspace>/tmux.conf`: put your settings there (e.g.
`source-file ~/.tmux.conf`), but keep Ctrl-q free. Neither `/etc/tmux.conf` nor
`~/.tmux.conf` is read otherwise.

tmux reads config only at server start; the server restarts after its last session ends.
`atl doctor` warns when the running server lacks the generated file.

`tmux_socket = "default"` uses your default tmux server and your config. Sessions on another
server are invisible to atl, which then marks them stopped and ends them.

Workspaces can share a tmux server (the same `tmux_socket`, or an `ATL_TMUX_SOCKET` you
export). Each session's window carries `@atl_session = <token>:<session id>`, the token being
random per workspace database, so a workspace never takes, resumes over or kills another's
windows. Windows that an atl from before this tag (bare `@atl_session = <session id>`) started
count only on the workspace's own default server (`tmux_socket` not set, nor
`ATL_TMUX_SOCKET`); on a shared server atl treats them as gone, marks their sessions stopped and
resumes those in new windows while the old ones keep running: after upgrading atl, close such
windows (or restart the sessions) yourself.

## Between workspaces

Workspaces share the Docker daemon, the host's ports and, if `repos` is the same directory,
the canonical clones. Each builds its own task image, `atelier-task-<name>` (Docker's layer
cache is shared between those with the same harnesses). Containers and gate sockets are named by a hash of the task dir, so they
never collide.

**Port offset.** A new task gets the lowest multiple of 100 that no open task (backlog,
active, review) in any workspace has. Other workspaces' databases are only read; one that
cannot be read is skipped with a warning. A reopened task gets a free offset the same way, not
necessarily the one it had. Two simultaneous `atl new` in different workspaces can collide:
`atl doctor` warns about duplicate offsets (`personal/fix-login and work/api-docs (+300)`); close one.

## Commands

`atl workspace new <name> [--repos DIR] [--mount PATH]... [--image IMAGE] [--agents LIST] [--harness NAME]`
creates `<name>/` with `atelier.toml` and the subdirectories. On an existing directory without
`atelier.toml` it adopts it, keeping its contents. It refuses when:

- `atelier.toml` already exists;
- the gate socket path would exceed 107 bytes (103 on macOS);
- no repos dir is given (`--repos`, `$ATL_REPOS` or, adopting, the box's
  `devcontainer.json`): there is no default. On a terminal it asks for it first ("Where are your
  git repos?", asking again after an empty or refused answer; ctrl-c or the end of input
  creates nothing); elsewhere it refuses, pointing to `--repos`. A directory with a database (a
  box's workspace) without one is refused in any case, naming `--repos` and `--mount`;
- the repos dir given is not usable (missing, not a directory, no git repo in it, the
  workspace dir or inside it `tasks/`, `data/`, `config/`, `state/`, `run/`): it says why.

Each setting comes from the flag, else `.devcontainer/devcontainer.json`, else an `ATL_*`
variable you set. It prints each setting written with its source, and each value skipped.

`--harness` (`claude` or `antigravity`) writes `harness`, the default harness (preselected when a new session asks which).
`--agents` (`claude`, `antigravity`, `claude,antigravity` or `all`) says which agents the
workspace uses: it writes a `[harnesses.<name>]` table for each (what its own image installs;
`state/agents` is no longer used) and shapes the
next steps (default: the `--harness` one, else asked on a terminal, else the agents the task
image has, else `claude`; `--harness` must be one of them). What would refuse the workspace is
checked before any question. On a terminal, with neither flag, it asks both by number (enter
takes the default: the agents the task image has, else Claude Code, then "no default";
ctrl-c or the end of input creates nothing):

```console
$ atl workspace new work --repos ~/src/work
Workspace work: task sessions run in containers made from its own task image atelier-task-work (once built; until then the shared atelier-task).
Which agent CLIs should the task image have?
  1) Claude Code (claude)
  2) Antigravity (agy)
  3) both
Choose 1, 2 or 3 [1]: 3
Default harness, preselected when a new session asks which (harness in atelier.toml):
  1. Claude Code (claude)
  2. Antigravity (agy)
  3. no default
Choice [1-3, default 3]:
atl: repos = ~/src/work (from --repos)
work	/home/you/atelier/workspaces/work

Next steps:
  1. atl -w work image build                # its own task image atelier-task-work, with claude,antigravity
  2. atl -w work harness login claude       # Claude Code's login for task sessions (once)
  3. atl -w work harness login antigravity  # Antigravity's Google login for task sessions (once)
  4. atl -w work                            # the TUI; g shows what is left to set up
```

A workspace gets its own task image, `atelier-task-<name>`, built from its tables by `atl image
build`. Until that first build it runs on the shared `atelier-task`, whose agents the question
preselects. The agents chosen are written as its tables, and its image gets only those; with
none chosen (no `--agents`, no terminal) the first build enables what the shared image has. A custom image (not built by atl) is not offered a build.

The next steps go to stderr (stdout stays `<name>\t<dir>`). Without a terminal it never asks.
With `ATL_SANDBOX=off` it asks which agents you will use (install them on this machine) and the
steps are to install the agent CLIs on `PATH` instead.

`atl workspace list [--json]`: every valid-named directory, `*` on the selected one,
"not adopted" for those without `atelier.toml`.

`atl workspace open [<name>]`: the TUI in that workspace; without a name, the selector.

**Selector keys:** `↑`/`↓` (`k`/`j`) move, `enter` open, `n` new, `/` filter, `r` reload,
`q` quit. `enter` on a "not adopted" directory previews what adopting writes; `y` adopts.
It starts on the last opened workspace (`$ATL_WORKSPACES/.last`). TUI `w` returns to it.

`n` asks, one step at a time: the name; the repos dir (required, no default, even with
`$ATL_REPOS` set; `~` and a relative path are made absolute, and it is checked as `atl workspace
new` checks it, saying why not; the agents step shows the repos found); the agents (Claude Code, Antigravity, both: those of its task image,
preselecting what the image has; with `ATL_SANDBOX=off`, those you will run on this machine);
with both, the default harness (Claude Code, Antigravity, no default). `esc` at any step
cancels; nothing is written before the last. Then it writes `atelier.toml` (with `repos` and
`harness` when given, and a `[harnesses.<name>]` table for each agent; a "not adopted" directory of
that name shows the adopt preview first), and asks whether to build the task image now: `y`/`enter` runs `atl -w <name>
image build --agents <agents> --yes` on the terminal (`enter` at its end comes back) and opens
the workspace (a failed build stays in the selector with its last error line), `n` opens it
without, `esc` stays in the selector. A refusal (a box's workspace without its repos) returns
to the repos dir; so does `enter` on a "not adopted" directory whose repos dir is not known
(none in its `devcontainer.json`, no `$ATL_REPOS`).

## Setting up

In the TUI, until sessions can start, the details pane starts with a **Set up** checklist
(with tasks, the top bar says `setup incomplete (g)`). Each item is ✓ done, ✗ missing or !
a warning, with its fix:

| item | checked | fix |
|---|---|---|
| Repos dir | set (no default) and usable: a directory with a git repo in it | `R` (the repos prompt; atl restarts on the new one once nothing runs) |
| Docker | the daemon answers (sandbox on) | start it, or `ATL_SANDBOX=off` |
| Task image | built, and which agent CLIs it has (`atl image status`); a warning while the workspace still runs on the shared legacy image, or when it enables a harness the image lacks ("rebuild needed"); a custom image (not built by atl) is only reported | `H`: the Harnesses screen (`b` builds it) |
| Agent CLIs | with `ATL_SANDBOX=off`: `claude`/`agy` on `PATH`, in place of the image | install them |
| Default harness | `harness` (or `$ATL_HARNESS`), and that the image has it | `H`: the Harnesses screen (`a` adds it, `d` changes the default) |
| Claude token | when Claude Code is in the image or the default: the token `atl harness login claude` stored, or `CLAUDE_CODE_OAUTH_TOKEN`/`ANTHROPIC_API_KEY` | `H`: the Harnesses screen (`l` on Claude Code) |
| Antigravity login | when Antigravity is in the image or the default: the login `atl harness login antigravity` stored, `GEMINI_API_KEY` or `AGY_ADC_AUTH`; required when Antigravity is the default harness, or there is none and Claude Code is not installed, else a warning (a session can start only in a harness that is logged in) | `H`: the Harnesses screen (`l` on Antigravity) |

`g` ("get started") shows every item with its command (`atl -w <workspace> …`), what is missing
first. `H` opens the Harnesses screen ([harness.md](harness.md#the-harnesses-screen-tui-h)):
each harness's status, version, login and the default, the image and the tasks on an older
image, with keys that run `atl harness add`/`rm`/`login`/`update` and `atl image build` on the terminal,
edit a harness's settings in a form (as `atl harness config`),
set or unset the default (`harness` in `atelier.toml`, its other lines and comments kept; when
`$ATL_HARNESS` comes from your environment it wins, so change or unset it) and restart the
stale tasks. `R` asks for the repos dir as at start and saves `repos` the same way (when
`$ATL_REPOS` comes from your environment it wins, and atl says so instead of restarting). After
each change, the items it may change show "checking…" until the next check. The checklist is
computed in the background (docker calls under 10 s; an image's agents are probed once per
image ID), every 30 s and after each change. `atl doctor` checks the rest.

When the TUI starts in a workspace (or `w` switches to one) and its first check finds the task
image not built (the sandbox on, Docker answering, an image atl builds), the Harnesses screen
opens by itself; if another dialog, the filter or an editor has the keyboard it waits for it
to close (until the next check). `esc` dismisses it until the next start or switch; the
checklist and `H` stay. With Docker down or `ATL_SANDBOX=off` only the checklist shows.

## Moving from a devcontainer box

The box used the host's paths, Docker daemon and user, so tasks, worktrees, the database and
containers stay where they are. Move all workspaces of a host together: a box sees only its
own workspace, so port offsets can collide while some still run in a box.

1. In the box: let sessions reach a stopping point, quit `atl`, stop the box.
2. On the host: `atl workspace new <name>` (or `enter` on it in the selector). It reads
   `.devcontainer/devcontainer.json` and writes `atelier.toml`; flags override.
3. `atl -w <name>`; resume sessions with `enter`, `atl open` or `atl resume`. `atl doctor`
   should show `$ATL_TMUX_SOCKET = atl-<name> (default)`.

What carries over:

| in `devcontainer.json` | in `atelier.toml` |
|---|---|
| `ATL_REPOS` | `repos` |
| `ATL_SANDBOX_MOUNTS` | `[sandbox] mounts` |
| `ATL_SANDBOX_IMAGE`, `ATL_SANDBOX_CONTEXT`, `ATL_SANDBOX_REGISTRIES`, `ATL_CONTEXT`, `ATL_TMUX_SOCKET` | `[sandbox] image`, `[sandbox] context`, `[sandbox] registries`, `context`, `tmux_socket` |
| a file mounted as `~/.gitconfig` | `git_config` (omitted for `<workspace>/gitconfig`, the default) |
| `ATL_SANDBOX=off` | not carried over (warning) |
| tokens, keys, secrets | never written: use `atl harness login` (the stored one is still in `run/`) or the environment |
| workspace/repo/`~/.claude`/Docker socket mounts, `--group-add`, `--security-opt` | not needed on the host |

Variables come from `containerEnv` and `remoteEnv` (wins). `${localEnv:VAR}` is expanded;
other `${…}` values are skipped. `.devcontainer/` is left in place.

Example, a box with an extra npm config:

```console
$ atl workspace new work
atl: repos = ~/src/work (from .devcontainer/devcontainer.json)
atl: sandbox.mounts = ~/.work.npmrc (from .devcontainer/devcontainer.json)
atl: skipped the mount on /home/you/.gitconfig: its source is /home/you/atelier/workspaces/work/gitconfig, which git_config already defaults to
work	/home/you/atelier/workspaces/work
```

writes (with absolute paths):

```toml
repos = "~/src/work"

[sandbox]
mounts = ["~/.work.npmrc"]
```

Upgrading a box in place instead: run `atl workspace new <name>` inside the box. Because the
box's sessions run on tmux's default server, it writes `tmux_socket = "default"`. Delete that
line when moving to the host. Never run atl for one workspace in the box and on the host at
the same time.

## Legacy: the box

The box image (atl, tmux and gh on the task image, to run atl itself in a container) is no
longer built or shipped. A box you already have still runs (start `atl` in its plain shell,
not inside tmux; Ctrl-q returns to the TUI), but nothing rebuilds it: move to the host
([Moving from a devcontainer box](#moving-from-a-devcontainer-box)).
