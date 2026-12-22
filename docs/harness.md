# Harnesses (agent CLIs)

A *harness* is the agent CLI a task session runs in its tmux window: Claude Code or Google's
Antigravity CLI (`agy`). Each session runs one, recorded with it; the rest of atl (tasks,
worktrees, the sandbox, the gate, crash recovery) is the same for both.

| name          | binary   | instructions file | hooks file                        | config dir in the container           |
|---------------|----------|-------------------|-----------------------------------|---------------------------------------|
| `claude`      | `claude` | `CLAUDE.md`       | `<taskdir>/.claude/settings.json` | `run/claude/<hash>` (`CLAUDE_CONFIG_DIR`) |
| `antigravity` | `agy`    | `AGENTS.md`       | `<taskdir>/.agents/hooks.json`    | `run/agy/<hash>` at `~/.gemini` (login: `run/agy/auth`, read-only) |

Aliases accepted on input: `claude-code` → `claude`; `agy` → `antigravity`. Window names are
`<prefix>-<session id>`: `claude-12`, `agy-13`.

## Package `internal/harness`

```go
type Name string // "claude", "antigravity"

type Harness interface {
    Name() Name
    Product() string                                 // "Claude Code", "Antigravity"
    Binary() string                                  // "claude", "agy"
    Argv(s Settings, roPaths []string, resumeID string) []string // atl's own options, then --model=<s.Model>, then s.Args
    ReservedArgs() []string                          // options Settings.Args may not have: the conversation's, the model's
    InstructionsFile() string                        // "CLAUDE.md", "AGENTS.md"
    WindowPrefix() string                            // "claude", "agy"
    BuildArg() string                                // task.Dockerfile's install switch: "INSTALL_CLAUDE", "INSTALL_ANTIGRAVITY"
    VersionArgv() []string                           // ["claude", "--version"], ["agy", "--version"]
    AuthEnv() []string                               // variables passed by name into a task container to authenticate it
    LoginEnv() []string                              // those of AuthEnv that log it in on their own
    ContainerEnv() map[string]string                 // fixed settings in a container atl makes (agy: no self-update, file token storage)
}

func Get(name string) (Harness, error) // aliases, any case; unknown: an error listing the known names
func MustGet(n Name) Harness           // Get for a Name constant; panics on any other
func Of(name string) (Harness, error)  // a session row's harness: "" (rows from before the choice) is claude
func All() []Harness                   // claude, antigravity
func Product(n Name) string            // "Claude Code"; Label(n): "Claude Code (claude)"
func Select(o Options) (Harness, error) // the harness of a new session among the ready ones (Selection)
func CheckSettings(h Harness, s Settings) error // refuses settings atl would not apply (Settings)
```

Callers that treat every harness alike iterate `All()`: the task image's build arguments
(`image.BuildArgs`), the CLI's agent menus (`image.AgentChoices`: each harness, then both),
doctor's version rows (with the sandbox off), and the variables passed into containers
(`AuthEnv`, `ContainerEnv`). The TUI's picker and Harnesses screen list `All()` too. What
differs per harness beyond that (generated files, config dirs and their mounts, logins, hook
input) lives in
`internal/gen`, `internal/app` and `internal/hook`, switched on the name: it needs atl's paths
and state, which `internal/harness` does not import.

## Selection

A resumed session always runs in the harness it ran in. A new one runs in one of the **ready**
harnesses: installed where the session runs and logged in (the same "logged in" as `atl harness
ls`: a login variable where atl runs, else what `atl harness login` stored; with the sandbox off
your own login always counts; a stored Claude Code token over a year old still counts, with a
warning in `atl harness ls` and at the session start, since only Anthropic knows whether it
expired). Installed means:

- sandbox on: one `docker exec` in the task's container (started first if needed) running
  `command -v` for each binary, with a session's PATH (the project's `PATH` if it sets one, else
  the image's, after `/run/atl/bin`), bounded by a timeout;
- sandbox off: the window's PATH: the project's `PATH` if it sets one (the window looks only
  there), else atl's own. A window atl creates gets the PATH of the tmux client that creates it
  (atl's), not the tmux server's, so without a project `PATH` atl's PATH is the window's.

The login check only reads the environment and atl's files; no version probe runs at a session
start. `harness.Select` picks among them (`harness.Options`):

1. the explicit choice: `--harness` (`atl session`, `atl open`), or the answer of the TUI picker
   or of the CLI prompt;
2. else, when someone can be asked (the TUI; the CLI with stdin on a terminal:
   `App.AskHarness`) and two or more are ready, a `*harness.ChoiceError`: the TUI opens its
   picker, the CLI its numbered prompt, both with the default preselected (enter takes it);
3. else the default: `$ATL_HARNESS` set in your environment, else `harness` in `atelier.toml`
   (`atl harness default`; the variable alone without a workspace);
4. else the only ready one; several ready and no default (nobody to ask) is the
   `*harness.ChoiceError` as an error that lists them and names `--harness` and `atl harness
   default <name>` (`$ATL_HARNESS` without a workspace).

The default only preselects: it never hides another ready harness. With one ready harness
nobody is asked (unless the default is not ready, below). In the TUI picker, harnesses that are
not ready are listed greyed out after the ready ones, with why (`not installed`, `not logged
in`), and cannot be chosen; it points to the Harnesses screen (`H`). The CLI prompt lists them
the same way, under the numbered ones.

A default that is not ready does not block whoever can be asked: the picker or the prompt opens
even for a single ready harness, says the default is not ready, lists it among those not ready
with why, and preselects nothing (`harness.ChoiceError.Unavailable`). Otherwise (nobody to ask,
or an explicit `--harness`) a choice or default that is not ready is an error (no fallback): not
installed wraps `harness.ErrNotAvailable`, not logged in `harness.ErrNotLoggedIn` (with how to
log in: `atl harness login <name>`, or the login variables). None installed is
`harness.ErrNone`; some but none logged in an `ErrNotLoggedIn` error naming each. The TUI adds "(H: the Harnesses screen)"
to these. An unknown name is refused before any container starts, naming `$ATL_HARNESS` when the
value is the user's variable rather than `atelier.toml`'s. Both "not found" errors say where
atl looked (the task's container and its image, or PATH) and what to do: install it (the
workspace's own image: `atl -w <workspace> harness add <name>`; the shared image without a
workspace, or a `[sandbox] image`: `atl image build --agents <what it has plus the one asked>`;
nothing offered for a project's image), or choose another `--harness`. When the container
predates the image its name has now (another image ID) and that image has the harness, it says
so and names `atl restart <task>` (TUI `S`) instead of a rebuild.

With the sandbox on, atl checks the Docker daemon and its own binary for the container first.
Claude Code's login is checked before the container starts when Claude is asked for (with
`--harness`, or as the default when nobody can be asked) or the task image has no agy (`imageHasAgy`, no container needed); otherwise with the others after the
probe. An agy-only setup needs no Claude token.

A resume, sandboxed, checks that its harness is still in the container; it is refused only on
a clean "not there" (a probe that fails or times out lets the resume go ahead), naming
`atl restart <task>` when the container predates an image that has it, and naming
`atl harness add <name>` when the workspace's own image no longer has it (`atl harness rm`).
With the sandbox off it does not look: the window runs the binary, or fails and is then stopped.

`atl open <task> --harness X` that attaches to a live session or resumes stopped ones starts
nothing new: it warns that `--harness` was ignored.

### The default

Neither the picker nor the prompt saves a choice (their old `w` key and "from now on?" question
are gone). The default is set only with `atl harness default <name>|--unset` or `d` on the TUI's
Harnesses screen; `atl harness add` and `atl workspace new` offer to set it. Both write `harness
= "<x>"` into `atelier.toml` (`workspace.SetHarness`). The rest of the file is kept: a top-level
`harness` line has its value replaced (its comment kept), else one is added before the first key
or table, above the comment lines right before it but below the header line `atl workspace new`
writes. Line endings (CRLF) and a byte order mark are kept, `"""` and `'''` strings are skipped,
the result must read back, and the file is replaced atomically. The TUI also sets `ATL_HARNESS`
in its own process, recorded in `ATL_WORKSPACE_VARS` (`workspace.Applied.SetSetting`), so its
next sessions preselect it and an atl run in a window it creates still takes the value as the
workspace's, following later edits of `atelier.toml`; after an `atl harness add` it ran, it
takes the default `atelier.toml` has then (unless your `$ATL_HARNESS` overrides it).

### The Harnesses screen (TUI `H`)

One screen for what the keys `H` (default), `I` (image) and `T` (token) did before: a row per
supported harness (`harness.All()`) with its status, installed version (asked second, from
`App.HarnessReport`: one throwaway container per harness), login and whether it is the default;
the workspace's image (its own, the shared legacy one, user-managed, or not built); the open
tasks on an older image. Keys:

| key | does |
|---|---|
| `a` | `atl harness add <name>` on the terminal (its rebuild, login, default and restart offers) |
| `x` | `atl harness rm <name>` on the terminal (its refusals and question) |
| `l` | `atl harness login <name>` on the terminal |
| `c` | a form of its [settings](#settings) (the model, the args as one shell-quoted line, env as `KEY=VALUE` words quoted the same way): saved with `App.SetHarnessSettings`, as `atl harness config` saves them, its refusals shown in the form. A field left as it opened saves what the file has; one a single-line input cannot hold (a newline, tab or other control character, or over 4000 characters) is shown as kept, not edited (`atl harness config` or the file changes it) |
| `d` | makes it the default, or removes the default when it is it already |
| `u` | `atl harness update` on the terminal (rebuild with the latest releases, versions, restart offer) |
| `b` | `atl image build` on the terminal: applies `[harnesses.*]` as edited, moves a legacy workspace |
| `S` | restarts the tasks on an older image: one through `S`'s own question and wait/force dialog, several (after a question) with `atl restart --stale` on the terminal (busy ones are listed, not waited for) |
| `r`, `esc` | refresh, close |

`a`, `x`, `u` and `b` are refused on the screen, without the terminal, when the app refuses
what only the workspace's own image allows (`App.CheckManagedImage`: the sandbox off, a
`[sandbox] image`, no workspace). With the sandbox off only `l`, `c`, `d`, `r` and `esc` are
offered. At 80 columns the keys take two lines, in the box and in the help under the status
line. While a refresh probes the versions anew, the rows keep the last ones only when the
image ID is the same (after an update they would be the old image's). When the
first setup check of a run finds the task image not built, the screen opens by itself (once).
The `g` checklist's image, default and login items point to it.

## Workspace harnesses (`atl harness`)

A workspace enables a harness with a table in its `atelier.toml`; its own task image
`atelier-task-<workspace>` (see [sandbox.md](sandbox.md#image-and-tools)) installs exactly
those:

```toml
harness = "claude"        # the default (optional)

[harnesses.claude]        # enabled
[harnesses.antigravity]
```

Table names take the aliases (`[harnesses.agy]`); an unknown one is refused when the file is
read. A file without tables enables none. `state/agents` is no longer used (`atl workspace
new` and the TUI's new-workspace steps write the tables instead). atl's edits
(`workspace.EnableHarness`, `DisableHarness`) keep the rest of the file as `SetHarness` does:
a table is appended at the end after a blank line; removing one takes its header line, the
comment lines right above it (unless they open the file) and its keys up to the next table
(the comment lines right before that table stay). A harness that is no header line of its own
(`[harnesses]` with `claude = {}`, dotted `harnesses.claude = {}`), or two tables for one
harness by its aliases, are left to edit by hand; so is adding a table when `harnesses` is
set that way (a table after it is not valid TOML 1.0). Removing the default harness's table
removes the `harness` line in the same rewrite: when either cannot go, the file is left as it
was. atl's edits of the file (these, `SetHarness`, a harness's settings) lock its directory
while they read and replace it, so the TUI and `atl harness` in a terminal never lose one
another's. Older atl binaries do not know
`[harnesses.*]`: they refuse an `atelier.toml` that has it (unknown keys are an error), so
update atl everywhere that uses the workspace.

Each harness has one status, the same on every surface (`app.HarnessState`): `ready`, `not
installed`, `not logged in`, `enabled, rebuild needed` (a table, not in the image), `in image,
not enabled`, or `shared legacy image, rebuild to move` (the workspace still runs on the
shared `atelier-task`). "Logged in" is a login variable (`LoginEnv`) where atl runs, else what
`atl harness login` stored; with the sandbox off, your own.

| command | does |
|---|---|
| `atl harness ls [--json]` | each harness: status, version in the image (one throwaway container per harness, no network), login (a stored Claude Code token over a year old: `expired?` and a warning, still logged in), default; the image; the open tasks on an older image (`atl restart --stale`) |
| `atl harness add <name>` | adds the table, rebuilds the image (skipped when it has the harness already and the workspace is moved), logs in if needed, offers to make it the default, offers to restart the tasks on the old image; running it twice does nothing more |
| `atl harness rm <name> [--yes]` | refused while live sessions run it, and for the last enabled harness; stopped sessions with a conversation (which only resume in it) are listed and it asks first (`--yes`); removes the table, clears the default when it was this one, rebuilds without it, offers the restart. A harness not enabled but in the image is rebuilt away; neither is nothing to do |
| `atl harness login <name> [--paste]` | `atl token`'s flows (`atl token` stays as its older name); with the sandbox on it first checks that the task image has the binary |
| `atl harness config <name> [model=X] [env.KEY=VAL]... [--arg=A]... [--unset model\|args\|env\|env.KEY]...` | shows (nothing given) or sets its [settings](#settings) |
| `atl harness default [<name>\|--unset]` | shows, sets or unsets `harness` in `atelier.toml`; warns when `$ATL_HARNESS` in your environment overrides it, and when the harness is not enabled |
| `atl harness update` | rebuilds the workspace's own image with the latest release of each harness it enables, shows the versions installed, removes the old image once no container uses it, and offers to restart the tasks on it (without a terminal it prints `atl restart --stale`); see [Updates](#updates) |

Questions are asked only on a terminal; otherwise add and rm print what is left to run (the
login, `atl harness default <name>`, `atl restart --stale`), and rm needs `--yes` to orphan
stopped sessions. A resume of a session whose harness was removed fails with `re-add <name>
... atl harness add <name>`. add and rm need the workspace's own image: they are refused with
the sandbox off, without a workspace, and for a `[sandbox] image` ("user-managed image"); a
project's `image` is not touched by either. The move from the shared image enables what that
image has only when the workspace has no table at all: tables are your choice, never extended.
So on a workspace not yet moved and without tables, add, rm and `atl image build --agents` first
write the tables for what the shared image has, then make their own change (otherwise their
table would drop the shared image's other harnesses). `atl workspace new` and the TUI selector
write the chosen tables and never migrate.

### Settings

A harness's table holds its settings, all optional:

```toml
[harnesses.claude]
model = "opus"                                  # passed as --model=opus
args = ["--append-system-prompt", "Be brief."]  # more arguments
env = { DISABLE_TELEMETRY = "1" }               # added to its sessions' environment
```

They apply when a session launches, new or resumed (`App.HarnessSettings` reads
`atelier.toml` at each launch): no rebuild. New sessions use an edit at once, running ones on
their next resume or restart (`atl restart <task>`). The command line is the harness's own
options first, then the model's, then `args` (`Harness.Argv`):

- `claude [--resume=<id>] [--add-dir=<ro repo>]... [--model=<model>] [args]...`
- `agy [--resume <id>] [--add-dir <ro repo>]... [--model=<model>] [args]...`

atl's options come first and complete, so nothing in `args` can take one of them as its value
(an option of yours left waiting for a value gets the next of yours, or nothing) or stop the
option parsing before them. That is why Claude Code's `--add-dir`, which takes any number of
values, is joined to its value. agy (1.5.25) refuses any positional argument (a prompt goes
with `-p` or `-i`): its `args` must all be options and their values. Both harnesses take
`--model` (agy since at least 1.5.25: `agy models` lists its models). `env` goes into the
session's environment over the project's `env` and under atl's own variables: with the
sandbox off into the window; with it on into the window's environment on the host too, where
its command (`docker exec`) runs, which passes each to the task container by name (`-e KEY`:
no value on the window's command line).

Refused when written (`atl harness config`, the screen's `c`) and when `atelier.toml` is read
(`harness.CheckSettings`; an unknown key or a value of the wrong type is refused too, and so
are two tables for one harness by its aliases), naming the setting:

- `model` over several lines;
- an empty argument, or one of the options atl's sessions cannot take (`Harness.ReservedArgs`):
  those that pick the conversation (atl starts a new one, or resumes the session's own: Claude
  Code's `--resume`, `-r`, `--continue`, `-c`, `--session-id`, `--from-pr`, `--teleport`;
  agy's `--resume`, `--conversation`, `-r`, `--continue`, `-c`), fork it or keep it from being
  saved (Claude Code's `--fork-session`, `--no-session-persistence`), run a prompt and exit
  (`--print`, `-p`; agy's `--prompt` too: a session is interactive), turn off atl's hooks in
  the task's `.claude/settings.json`, and with them task state and the ro guard (Claude Code's
  `--settings`, whose settings can have `disableAllHooks`, and `--setting-sources`, which can
  leave out the project's: put settings in your user settings or in the task's
  `.claude/settings.local.json` instead; `--bare` and `--safe-mode`, which run no hooks), or
  the model's `--model` (use `model`); with one dash
  or two, the value joined or not (combined short options are not looked into);
- a variable that is not a name, or that atl sets itself (`ATL_*`, `DOCKER_*`, `HOME`, `PATH`,
  `SHELL`, `TERM`, `CLAUDE_CONFIG_DIR`, `COMPOSE_PROJECT_NAME`, `GIT_CONFIG_GLOBAL`,
  `WAYLAND_DISPLAY`, a harness's `ContainerEnv`);
- `CLAUDE_CODE_SIMPLE` and `CLAUDE_CODE_SAFE_MODE` for Claude Code, whatever the value: they do
  what `--bare` and `--safe-mode` do;
- a secret, whichever harness's table it is in: any harness's login variable (`LoginEnv`:
  `CLAUDE_CODE_OAUTH_TOKEN`, `ANTHROPIC_API_KEY`, `GEMINI_API_KEY`, `AGY_ADC_AUTH`), a
  well-known credential (`ANTHROPIC_AUTH_TOKEN`, `AWS_BEARER_TOKEN_BEDROCK`,
  `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`, `GOOGLE_API_KEY`), or a name ending in
  `_API_KEY`, `_AUTH_TOKEN`, `_SECRET`, `_SECRET_KEY`, `_PASSWORD` or `_ACCESS_TOKEN` (not
  `_TOKENS`: `MAX_THINKING_TOKENS` is a setting). `atelier.toml` never holds secrets: `atl
  harness login`, or the variable set where atl runs. `env` never counts as logged in;
- one of the harness's own `AuthEnv` (agy's `GOOGLE_CLOUD_LOCATION`, ...): atl passes those
  by name from where it runs, and the message says to set it there. Another harness's that is
  no secret is a setting like any other (`GOOGLE_CLOUD_LOCATION` for Claude Code on Vertex AI).

A refused setting written in `atelier.toml` by hand stops every command that reads the file;
the error (`workspace.SettingsError`) says first to remove it from the file, by hand or with
`atl harness config <name> --unset <setting>`, then why. `atl harness config` still works
then: it shows the settings as written, and sets or unsets on the file as it is
(`workspace.UncheckedSettings`, then the same edit), the harness's new settings having to
pass; the table must already be there.

`atl harness config <name>` with no settings shows them. `model=X` and `env.KEY=VAL` set one;
`--arg` (repeatable) replaces the args list (`--arg --verbose` works too: the next argument is
`--arg`'s value whatever it starts with; the help writes `--arg=--verbose`); `--unset model`,
`args`, `env` (all of it) or `env.KEY` removes one; a setting both set and unset is a usage
error. The harness must be enabled; a workspace still on the shared image with no table first
gets the tables of what that image has (as add does). With a user-managed image or the sandbox
off, whose tables build nothing, the table is added when the harness is installed there (on
PATH). Such a table counts as any other: should the workspace later run on the shared image,
it has tables, so its first build migrates nothing and enables only what they name. The edit
(`workspace.SetHarnessSettings`) keeps the rest of the file as the other
edits do: a key that changes is replaced where it is (over several lines too; a comment on its
last line kept), a new one goes after the table's last key, an unset one goes with the comment
on its line; values are written on one line. A table that is no header line of its own, or
`env` set as a `[harnesses.<name>.env]` table or as dotted keys, are left to edit by hand.

### Updates

`atl harness update` takes no name: it is a build of the workspace's own image, with
`image.Options.Update` (as `atl image build --update`) when it has Claude Code. Its new
`CLAUDE_REFRESH` makes Docker run Claude Code's installer again; agy's current release is
looked up as on every build (`ANTIGRAVITY_VERSION`, its layer's cache key), and since agy
installs first, a new one rebuilds Claude Code's layer too. The base image is pulled as on
every build (a release pins it by digest: it changes with atl), and the user layer stays
cached: no `--no-cache`. The versions it then shows, like `atl harness ls` and the Harnesses
screen, are probed in the new image by its ID, never remembered across images. It probes them
in the image before the build too: the same versions and the same image ID is "no new
release", and it stops there. The same versions in a new image (a layer rebuilt all the same)
says so, without a new release; then, as after any new image, it lists the tasks still on the
old one and offers to restart them.

## Storage

`sessions.harness TEXT NOT NULL DEFAULT 'claude'` (`model.Session.Harness`). `ClaudeSessionID`
keeps its column name but holds the harness's conversation id (Antigravity's
`conversationId`). `atl ls --json` and `atl show --json` give each session's `harness`
(`claude` for old rows); `atl show` and the TUI details pane name it when it is not `claude`.

## Antigravity

Verified against agy 1.5.21 (the login and its read-only mount: 1.5.22).

### Launch

`agy [--resume <conversationId>] [--add-dir <path>]... [--model=<model>] [args]...` (the last two
from its [settings](#settings)), wrapped (see Session end). In a task
container `AGY_CLI_DISABLE_AUTO_UPDATE=true` and `AGY_CLI_FORCE_FILE_TOKEN_STORAGE=true`. A
resume id starting with `-` is refused (it would be an option). `AGENTS.md` has CLAUDE.md's
content, with neutral tool wording and the links below.

The ro repos are given as links: `<taskdir>/.atl-ro/<repo>` → the canonical clone, made before
each agy launch (anything in their way replaced, nothing in the task dir followed), kept
current when repos are added, removed when the task closes. agy uses the first of its
workspace dirs in sorted order as its cwd (for commands and hooks), and repos commonly sort
before tasks (`<workspace>/repos`), so `--add-dir <clone>` would run its commands in a
canonical clone; the links sort after the task dir. The container mounts each ro repo at its
own path, so the links resolve there too, and the ro guard resolves them.

### Hooks

atl owns the `"atelier"` definition in `.agents/hooks.json` (others are kept; a file that is
not a JSON object is backed up to `hooks.json.bak` and replaced; reached through
`internal/nofollow`). Handler:
`{"type":"command","command":"'<atl>' hook --harness antigravity <Event>","timeout":30}`.
Tool events take matcher groups (`PreToolUse` and `PostToolUse`, matcher `*`), the others a
plain handler list (agy ignores their matcher). Input is camelCase JSON, keys matched in any
case; agy's `transcriptPath` is not recorded: atl finds a conversation's log by its id
(`antigravity-cli/brain/<id>/.system_generated/logs/transcript_full.jsonl`), for `atl learn`,
`atl transcript`, conversation titles and the session picker; the ids a row leaves (`/clear`)
are recorded in `session_transcripts` ([learning.md](learning.md#antigravity-sessions)).

| agy event       | atl event        | effect |
|-----------------|------------------|--------|
| `SessionStart`  | SessionStart     | records the conversation id; prints the start context as `{"injectSteps":[{"systemMessage":{"systemMessage":"..."}}]}` (agy parses it strictly). Fires for a new conversation at its first prompt (also after `/clear`), not at launch nor on `--resume` |
| `PreInvocation` | UserPromptSubmit | running; records the conversation id if the row has none (a resume reports no SessionStart) |
| `Stop`          | Stop             | idle; `fullyIdle: false` is kept as background work |
| `PostToolUse`   | PostToolUse      | |
| `PreToolUse`    | PreToolUse       | the ro guard (below) |
| none            | SessionEnd       | atl's own, from the window's wrapper |

There is no Notification hook (no `waiting` state) and no SessionEnd. agy asks its own
approvals in its window; atl's guard decides first.

### Which row an event changes (`agyTransition`)

agy runs its hooks per conversation, and several conversations report through the same hooks:
the window's agy moving to another one, its subagents (`invoke_subagent`), and any agy a tool
of it starts (which inherits the window's `ATL_SESSION`). So:

- an agy event never creates a row and only ever touches the window's own row
  (`ATL_SESSION`, which must be an antigravity row); without one it changes nothing (a
  SessionStart still gets the context). Claude Code's events leave antigravity rows alone;
- a nested agy's events change nothing. The wrapper exports `ATL_AGY_WRAPPER_PID` (its pid);
  the hook walks `/proc` up to the wrapper's child, the window's agy, and is nested when it is
  not under it or another agy runs in between. It fails open (the window's agy) without the
  variable or `/proc`. Through the gate the hook sends this as `ControlRequest.Nested`;
- an event with the row's conversation id, or none, applies to the row; so does any event
  while the row has no id yet, recording it;
- an event with another id is a subagent's when its `lastUserInput` is empty (the agent drives
  that conversation): it changes nothing. (agy ends the parent's turn before the subagent's
  first event, so the row's state cannot tell; without the field, it is a subagent's while the
  row is mid-turn or its last Stop reported background work.) Otherwise it is the window's agy
  in another conversation of the user's (`/clear`, a conversation resumed inside agy): the row
  takes the id, with protections like those of Claude's `clear`/`resume`: an id with a control
  character, a leading `-` or over 256 bytes is not recorded, another task's id is refused, and another row
  of the task's id is moved from it if that row is over (stopped, ended) and refused while it
  is live, so two rows never share an id.

Recover ends the live antigravity rows no window ever ran (made by an earlier atl's hooks:
`store.EndHookAgySessions`).

### Session end

The window runs `/bin/sh -c '<script>' atl-agy <atl> agy ...` (sandboxed, inside
`sandbox.ExecArgv`'s wrapper, `<atl>` being `/run/atl/bin/atl`). agy runs as the script's
child; when it exits 0 (`/quit`, ctrl-c twice) the script pipes
`{"hookEventName":"SessionEnd"}` into `<atl> hook --harness antigravity SessionEnd`: the
session ends and is not resumed. The window's `ATL_SESSION` picks the row, and `ATL_LAUNCH`
keeps an old launch's end from ending a resumed session. A killed or crashed agy (non-zero, a
signal) or a closed window leaves the session to crash recovery (stopped, resumable). Through
the gate the end also stops what the session left running in the container.

### Read-only guard

`PreToolUse` runs for every tool (matcher `*`), so a tool atl does not know is guarded too.
agy blocks the tool call unless stdout is exactly `{"decision":"allow"}` or
`{"decision":"deny","reason":"..."}` and the exit 0, so the hook always prints one decision
and exits 0: allow on internal errors (no database, no gate, a panic, an unreadable
`--harness`), as Claude Code's guard does, but deny for an input too large to check. Checked
are the args `Path`, `TargetFile`, `File`, `FilePath`, `AbsolutePath` and `NotebookPath` (any
case, `_` and `-` ignored: `target_file` too), each with its percent-decoded form too. A `file:` URI is taken as its local path; another scheme, or a
`file:` URI that is not a local absolute path, is denied (atl cannot tell where it writes).
Tools that only read (`read_file`, `list_dir`, ...: `agyReadOnlyTools`) and those with no path
argument (`run_command`, ...) are let through without a word. In a task container the request
to the gate carries the harness (`ControlRequest.Harness`) and the gate answers in agy's format.

### Config dir

agy keeps settings, login and conversations in `~/.gemini`, which only `$HOME` moves.

- Sandbox on: each task has `run/agy/<hash>`, mounted at the container user's `~/.gemini`
  only when the task image has agy. Whether it has is asked once per image ID and session
  PATH (`docker run --rm --pull=never --network=none --entrypoint sh <image ID> -c ...`,
  printing `yes` or `no`) and remembered in memory and in `<state dir>/agy-images`, by image
  ID and by image name. An image not on the daemon is pulled first (not the default image:
  the usual "build it" error). When docker cannot answer, the answer last remembered for the
  image's name is used, else the launch fails: the spec is never guessed, so a container is
  never created without the mount and replaced later (losing its conversations). Containers
  of an image without agy keep the spec they had. A container that predates agy in its image
  and is kept for sessions still running in it lacks the mount: an agy session there is
  refused until those sessions quit and the container is replaced, or `atl restart <task>`.
  When the task closes the dir is emptied but for its conversation logs (see Kept after close
  below).
- Before each launch the dir is seeded through `internal/nofollow` (the container writes it):
  some of the user's settings copied from their own `~/.gemini/antigravity-cli/settings.json`
  over what agy wrote there: only an allow-list of keys (`agyUserSettingKeys`) for how agy
  looks and behaves, each only with a plain value (string, number, bool): `colorScheme`,
  `altScreenMode`, `artifactReviewPolicy`, `notifications`, `showTips`, `showFeedbackSurvey`,
  `editorMode`, `vimInsertFirst`, `useG1Credits`, `verbosity`, `runningLightSpeed`,
  `copyOnSelect`, `hideActiveItems`, `pickerGrouping`, `queuedMessages`,
  `clearScrollbackOnResize`, `disableSlashCommands`, `historySize`, `model`,
  `useTerminalCursor`. Never copied: what decides what the agent may do unasked
  (`permissions`, whose rules can also hold command lines with secrets, `agentMode`,
  `toolPermission`, `allowNonWorkspaceAccess`, `enableTerminalSandbox`: a task starts from
  agy's defaults, and keeps what is set inside it), what atl sets (`trustedWorkspaces`,
  `modelProvider`), host commands and paths (`editor`, `statusLine`, `title`), what can hold
  credentials or endpoints (`sandboxProxy`, `customModelsConfig`, `gcp`), and any key not
  listed. The keys copied are listed in `.atl-user-settings`, so one the user removes goes
  from the task's too. Then the task
  dir in `trustedWorkspaces`, with each ro repo both at its link in the task dir (what agy
  is given) and at its own path, the first-run screens
  marked done in `antigravity-cli/cache/onboarding.json`, the enterprise ones too (else agy
  shows them, its color scheme first, with a Google Cloud login; unless agy recorded them
  itself: atl's older record, without the enterprise ones, is replaced), and
  `"modelProvider":"gemini"` while `GEMINI_API_KEY` is set and the settings name no provider
  (a marker file, `.atl-model-provider`, records that atl set it, so it is taken out again
  once the key is gone; a provider agy or the task chose is never touched). Copied too, each
  replaced or removed with its source: `config/rules/*.md`, `AGENTS.md` and `GEMINI.md`
  (symlinks in the user's dir followed, but never into agy's login, `brain/`,
  `conversations/` or `cache/`, nor `~/.config/antigravity` or `~/.config/gcloud`; at most
  1 MiB a file, 256 rules). Never copied: `config/mcp_config.json` (an MCP server's `env` or
  `headers` often hold a token: a task's MCP servers go in its repo's `.agents/`, e.g.
  `.agents/mcp_config.json` or a plugin's `mcp_config.json`, or are added inside the task,
  where they stay), `hooks.json`, skills, plugins (which may bundle MCP servers and hooks),
  the login, conversations, caches. With a stored login (see Authentication), its project
  files go to `antigravity-cli/cache/default_project_id.txt` and
  `config/projects/default-cli-project.json`.
- Sandbox off: agy uses the user's own `~/.gemini`, which atl does not touch. agy asks there
  whether to trust the task dir, so hooks a task wrote into its `.agents/hooks.json` while
  sandboxed never run on the host unasked.

A past session is resumable when `<config dir>/antigravity-cli/conversations/<id>.db` is a
regular file (walked without following symlinks). Its `brain/<id>` alone is not enough: a
closed task keeps transcripts there (see below) but not its conversations.

### Kept after close

When the task closes (`removeSandbox`, after its containers are gone) `pruneAgyDir` empties
`Paths.AgyDir(slug)` (`<workspace>/run/agy/<hash>`) but for exactly these plain files, which
`atl learn` reads for closed tasks (as `pruneClaudeDir` keeps Claude Code's `projects/` and
`history.jsonl`):

- `antigravity-cli/brain/<conversationId>/.system_generated/logs/transcript_full.jsonl`, only
  for the conversation ids atl recorded for the task's Antigravity sessions (each session's
  current id and its earlier ones in `session_transcripts`) that look like agy's (letters,
  digits, `-`, `_`)
- `antigravity-cli/history.jsonl`

Everything else goes: settings, caches, the copies of the login's project files, the token's
mount point, `conversations/` (so a closed task's sessions are not offered for resume),
other files in `brain/` and the brain dirs of conversations atl does not know, any kept file
over 64 MiB, and anything in a kept place that is not a plain file (a symlink, a FIFO, a
directory); directories left empty go too, and the dir itself when
nothing is kept. The walk goes through `internal/nofollow`. atl has no command that deletes
a closed task; like the task Claude dirs, these stay until the workspace's run dir is removed.

### Authentication

Three ways, which can be combined (the variables win in agy over the stored login):

- **`atl harness login antigravity`** (`atl token --agent antigravity`; the default `atl token`
  when the workspace's agent is Antigravity, or the task image has only agy). With the sandbox
  on it first checks that the task image has agy (else it names `atl harness add antigravity`),
  then runs, in the tmux
  window `agy-login` of `atl_token`, agy in a throwaway container of the task image (`docker
  run --rm -it --pull=never`, as the user, `HOME` a scratch dir
  `<workspace>/run/agy-login-*` mounted at its own path and nothing else,
  `AGY_CLI_FORCE_FILE_TOKEN_STORAGE=true`, `AGY_CLI_DISABLE_AUTO_UPDATE=true`, only `TERM` and
  `LANG` besides). The window says what to do first: choose "Sign in with Google" (a personal
  account, Google AI plans) or "Use a Google Cloud project" (a work, Google Workspace,
  account: the only way for one), open the URL, paste the code back, for Google Cloud choose a
  Gemini Enterprise licence or pay-as-you-go and enter the project ID and location (`global`,
  `us`, `eu`), then `/quit`. A Google Cloud login bills the chosen project (the licence, or
  Vertex AI pay-as-you-go: agy then calls Vertex AI in that project) and saves the same three
  files: its token, of the same shape, also carries `"auth_method":"gcp"`, `project_id`,
  `region` and `id_token_email`, which agy reads from it (the `gcp` block agy also writes in
  its settings is not needed, and not copied). atl then copies, through `internal/nofollow` (no symlink followed,
  regular files only, at most 64 KiB each), `.gemini/antigravity-cli/antigravity-oauth-token`
  (must be a JSON object with `token.refresh_token`; checked without logging any value),
  `.gemini/antigravity-cli/cache/default_project_id.txt` and
  `.gemini/config/projects/default-cli-project.json` (without these two agy answers "Model
  unavailable") into `<workspace>/run/agy/auth/` (`Paths.AgyAuthDir`, mode 0700, files 0600,
  the token written last); nothing is stored unless all three pass. The scratch home is
  removed afterwards, whatever happened (and those an earlier run left, first). Closing the
  terminal (SIGHUP) cancels the login as ctrl-c does; should atl die anyway, the next
  recovery (any atl command that recovers sessions, the TUI) removes the `atl_token` session,
  the container (named in the lock `<run root>/token-login.lock`, which a login holds while
  it runs; a second login meanwhile is refused) and the scratch homes. With the
  sandbox off, agy uses your own `~/.gemini`: log in there; `atl harness login antigravity`
  says so and exits 0.
  Each task container whose image has agy then gets the token file bind-mounted **read-only**
  at `~/.gemini/antigravity-cli/antigravity-oauth-token` (over the task's own config dir; the
  mount is in the spec only while the file exists, so the container is replaced, once idle,
  when it appears or goes). A new login replaces the stored file, which a running container
  never sees through its mount of the old one: the container's label `atelier.agy-login` (a
  short SHA-256 of the token, part of the spec) changes with it, so the container is replaced
  too, once idle (until then the stale warning names `atl restart`).
  Before the mount, whatever the task left at that path (a symlink, a
  directory, a FIFO, `antigravity-cli` itself as a symlink) is removed without following it
  and an empty file made for the mount; a regular file is left (hidden under the mount, never
  read). agy refreshes an expired access token in memory and only logs that it cannot save
  it (read-only file system). atl never reads the task's copy back. The project files are
  copied into the task's dir at each launch.
- `GEMINI_API_KEY` from atl's environment, passed to sessions by name (never on a command line):
  a key you can restrict to the Gemini API.
- `AGY_ADC_AUTH` (Application Default Credentials) with `GOOGLE_CLOUD_QUOTA_PROJECT`,
  `GOOGLE_CLOUD_LOCATION` and `GOOGLE_APPLICATION_CREDENTIALS`, which must name a file in a
  `[sandbox] mounts` path. The ADC companions are passed whenever set but count only with
  `AGY_ADC_AUTH`.

With none of them Antigravity is not ready: new sessions neither offer nor start it until you
run `atl harness login antigravity` (TUI: `l` on the Harnesses screen, `H`) or set one of the
variables. This holds for setups that used to log agy in once per task, in its window: such a
per-task login no longer makes Antigravity ready for new sessions.

Whatever agy logs in with is readable by the task's agent (same container), as Claude Code's
token is: the stored OAuth token is mounted into every task container whose image has agy and
can act as your Google account within its scope (it includes `cloud-platform`, whichever way
you logged in: with a work account, on every Google Cloud project it can reach); an ADC file in
a mount is readable by every task. For ADC use a dedicated least-privilege service account's
key, never your own gcloud ADC (a refresh token for all your Google Cloud access). The setup
checklist's Antigravity item is OK with a stored login or either variable, else "not logged
in — press H" (required when the workspace's agent is Antigravity, or it has none and Claude
Code is not installed). `atl doctor` shows Antigravity rows only when relevant (`ATL_HARNESS`
is antigravity, agy credentials are set or stored, agy is on PATH, or the task image is known
to have it), says where the stored login is (warns without any login), warns whenever
`AGY_ADC_AUTH` is set, and downgrades a missing Claude token to a warning only when
`ATL_HARNESS` is antigravity.

### Image

The agent CLIs of the task image are the task layer's (`internal/image/task.Dockerfile`, built
into atl; see [sandbox.md](sandbox.md#image-and-tools)): build args `INSTALL_CLAUDE` and
`INSTALL_ANTIGRAVITY`. A workspace's own image installs the harnesses its `[harnesses.*]`
tables enable (see [Workspace harnesses](#workspace-harnesses-atl-harness)); the shared image
without a workspace and a `[sandbox] image` atl builds get `atl image build --agents
claude|antigravity|claude,antigravity|all` (without it atl asks on a terminal, preselecting
what the image has plus the default harness, which is also what it builds without a terminal
or with `--yes`: a rebuild never drops agy by itself). agy is about 265 MB. atl looks up the manifest's current version first (for the daemon's architecture) and
passes it as `ANTIGRAVITY_VERSION`, the install layer's cache key: a new release rebuilds the
layer, the same one keeps the cache. The manifest offers only its latest release; the build
fails if it no longer names that version. atl reads the version as the task layer does, by
a Go port of its pipeline (`image.AgyVersion`; `test/build_test.go` checks
the two agree). The SHA-512 comes from the same server as the download: integrity in transit
only. Claude Code's layer is about 400 MB: its one binary (the installer deletes its download,
no second copy is left); `atl image build --update` fetches it again. `atl image status
[--json]` lists the agent CLIs an image has (a throwaway container of it looks for each
binary; its agy answer is remembered as `imageHasAgy`'s is).

## Known limitations

- Every agy tool call spawns a hook process, read-only tools included (matcher `*`).
- A hook input over 64 MiB is not decoded and its tool call is denied, even for a tool that
  only reads.
- Nested detection reads `/proc`; without it (or for a session launched before atl exported
  `ATL_AGY_WRAPPER_PID`) a nested agy's events can move the window's row.
- Without `lastUserInput` (another agy version), a subagent's event after the parent's Stop
  with no background work reported is taken for the user's own conversation.

## Out of scope

The assistant (`atl assistant`) and the status line stay Claude Code features. `atl harness
login` logs in either (see Authentication); `atl learn` reads agy's conversation logs too (see
[learning.md](learning.md#antigravity-sessions)) and can run its model calls with agy
(the [analysis agent](learning.md#analysis-agent), chosen as `atl token` chooses). An
Antigravity session's title is agy's own for the conversation, else its first prompt, else its
window name.
