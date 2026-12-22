# Harness setup and selection — design

Status: implemented in a56a304..4513c7e (task `atelier-harnesses-switch`), one commit per
phase; this plan is updated to match what was built. High level only.

## Goal

Make it simple to **add and configure a supported harness** (Claude Code, Antigravity) in a
workspace, so it can be **chosen when starting a new session**. Out of scope: new harness
kinds, and moving a session or conversation to another harness — a session always stays in
the harness it was started in.

## Friction today

1. **Enabling a harness takes four separate steps:** `atl image build --agents …`,
   `atl token --agent …`, setting the default (TUI `H`, the CLI's remember prompt, or editing
   `atelier.toml`), and waiting until existing containers are replaced. Nothing ties them
   together; the build's "Next:" hint skips the default and ignores existing logins.
2. **A rebuilt image does not reach existing tasks.** The container spec holds the image
   *name*, not its ID. Only adding or removing agy (or its login) triggers a replacement, and
   only once the task has no live windows. The `not available` error then suggests
   rebuilding the image again; the real fix (`docker rm -f`) is only in `docs/sandbox.md`.
3. **One `atelier-task` image is shared by every workspace**, and nothing records which
   harnesses a workspace has (`state/agents` is written only by `workspace new`; the CLI and
   TUI builds pick their defaults differently).
4. **No per-harness settings:** no model, args or env. Installed versions are not shown
   anywhere.
5. **The picker only appears when nothing is set.** Once a default exists, new sessions
   (TUI `s`/enter) never offer the other harness.
6. **Missing setup is not caught up front:** `atl token` does not check that the image has
   the binary, a missing agy login only shows up inside the session window, and
   `atl doctor` does not show the image's harnesses.

## Design

One term everywhere: **harness** (`atl harness`, `--harness`, `$ATL_HARNESS`, `harness =`,
`[harnesses.*]`, the Harnesses screen, `internal/harness`).

### 1. Ready = selectable

A harness is **ready**, and can be selected for new sessions, when it is:

- **installed** in the workspace's image (found by checking the image), and
- **logged in**: a stored token or login (`atl harness login`), or the matching variable in
  the user's environment. `env` in `atelier.toml` does not count (§5).
  - agy too: it is offered only with a stored login (`atl harness login antigravity`) or
    `$GEMINI_API_KEY`/`$AGY_ADC_AUTH`, not left to ask for a Google login in its window.
  - A stored Claude Code token over a year old (probably expired; only Anthropic knows)
    still counts as logged in, with a warning in `atl harness ls`, at the session start, in the
    setup checklist and in `atl doctor`.

Settings are optional, with defaults. Every surface shows the same status per harness:

- ready
- not installed
- not logged in
- enabled, rebuild needed: in `[harnesses.*]` but not in the image
- in image, not enabled: in the image but not in `[harnesses.*]`
- shared legacy image, rebuild to move (§3)

### 2. New-session picker (TUI and CLI)

- **TUI:** with two or more ready harnesses, every new session opens the picker with the
  workspace default **preselected** (enter accepts it). With one ready harness the picker
  is skipped (unless the default is not ready, below). Harnesses that aren't ready are shown
  greyed out, with why, and a hint pointing to the Harnesses screen.
- **CLI:** `--harness X` picks directly; otherwise the same choice as a numbered prompt with
  the default preselected.
- **Default not ready:** when the user can be asked, it does not fail: the picker (or the
  prompt) opens even for a single ready harness, with the default greyed out among those not
  ready and the reason shown, and nothing preselected.
- **No terminal to ask:** the default is used (one that is not ready is an error). With no default: one ready harness is used;
  two or more is an error naming `--harness` and `atl harness default`. This is what
  `harness.Select` already does, not a separate code path.
- **Default:** set only on the Harnesses screen or with `atl harness default`. It only
  preselects; it never hides the other ready harnesses. The picker no longer saves a
  default: its `w` key and the CLI's "from now on?" question are removed.
- **Precedence:** `--harness` > `$ATL_HARNESS` set in the user's environment >
  `harness` in `atelier.toml`.
- Resuming a session always uses that session's own harness (unchanged).

### 3. One image per workspace

- Each workspace builds and uses its own image, `atelier-task-<workspace>`.
  - That name is used when the workspace is directly under `Root()` (one directory per name)
    and its name is a valid Docker name. Otherwise (a workspace given by path, a name like
    `foo-`) it is `atelier-task-<sanitised>-<6 hex of sha256(dir)>`: the name lowercased,
    alphanumeric runs joined by `-` (at most 32 characters, `ws` if empty), plus a short hash
    of the directory, so it neither breaks the tag nor shares another's.
- Its harness set comes from `[harnesses.*]` in `atelier.toml` (§5), replacing
  `state/agents`.
- **Shared layer cache:** the build inputs stay identical across workspaces with the same
  harnesses. `LABEL dev.atelier.task-layer=1` (top of `task.Dockerfile`) is static; any
  per-workspace label goes at the bottom.
- **Legacy migration:** a workspace is in legacy mode while `atelier-task-<workspace>` does
  not exist (not while `[harnesses.*]` is missing).
  - Until then it keeps using the shared `atelier-task` image, checked for installed
    harnesses, and shows "shared legacy image, rebuild to move".
  - A workspace copies the shared legacy image's harnesses into `[harnesses.*]` only while it
    has no `[harnesses.*]` tables: tables are the user's choice, never extended.
  - The first build copies them. Writers running in legacy mode (`atl harness add`/`rm`/
    `config`, `atl image build --agents`) migrate first, then make their own change: their
    table would otherwise stop the migration and drop the shared image's other harnesses.
  - `atl workspace new` writes the chosen tables and never migrates.
  - The task containers are then updated as in §6.
- **Cleanup:** after each rebuild and after each container replacement (`atl restart`, the
  TUI restart, the automatic replacement), atl removes the workspace's images that no
  container uses. There is no workspace delete command, so nothing to clean up there.
- **Custom images:** a `[sandbox] image` is user-managed.
  - `atl harness add`/`rm`/`update` refuse with "user-managed image" only for a
    `[sandbox] image`; a project's image is not touched and is no reason to refuse.
  - `config`, `login` and `default` work.
  - Installed harnesses are found by checking the image, so `config` can write
    `[harnesses.*]` without atl claiming to manage the image.

### 4. CLI

| Command | Does |
|---|---|
| `atl harness ls` | Table: status (§1), installed version, login, default, tasks still on an older image |
| `atl harness add <name>` | Enable it: add `[harnesses.<name>]`, rebuild the workspace image, log in if needed, offer to make it the default, offer to restart affected tasks (§6). Steps already done are skipped, so running it twice is safe. |
| `atl harness rm <name>` | Disable it and rebuild without it. Refused while live sessions use it. Lists the stopped sessions it would orphan and asks for confirmation (`--yes`). Removing the default clears it; removing the last enabled harness is refused. |
| `atl harness login <name>` | Replaces `atl token`; checks the image has the binary first |
| `atl harness config <name> [...]` | Show (no arguments) or set its settings (§5) |
| `atl harness default [<name>\|--unset]` | Set or unset the default; warns when `$ATL_HARNESS` overrides it |
| `atl harness update` | Rebuild the workspace image with the latest releases, then offer to restart affected tasks. Not `--no-cache`: only the harness install layers are cache-busted (`--update`, as `atl image build --update`); the base and user layers stay cached. When the image ID is unchanged it reports "no new release" and stops. No harness name: agy installs before Claude in `task.Dockerfile`, so updating agy rebuilds Claude too. |
| `atl image build` | Build what `[harnesses.*]` says, keeping Docker's cache: fixes hand-edits to `atelier.toml` ("enabled, rebuild needed", "in image, not enabled") |
| `atl restart [<task>…] [--stale] [--force-restart]` | Restart tasks onto their current image (§6). `--stale` picks only image-stale tasks: those whose container is on an old image (one that only predates another spec change is not picked). |

`atl token` stays as an alias of `atl harness login`.

**`config` syntax:**

- `model=X` sets the model.
- `env.KEY=VAL` sets one variable.
- `--arg` (repeatable) replaces the args list.
- `--unset model|args|env|env.KEY` removes a setting (`env` removes every variable). It is
  also the repair path when a hand-edited setting is refused (§5): `config` still works on
  the file as it is.
- Values starting with a dash: `--arg --verbose` works, since pflag takes the next argument
  as the value whatever it starts with (tested). The help still shows the unambiguous
  `--arg=--verbose`.

### 5. Settings in `atelier.toml`

```toml
harness = "claude"            # default: preselected in the picker

[harnesses.claude]            # presence = enabled (built into this workspace's image)
model = "..."
args = ["..."]
env = { KEY = "value" }

[harnesses.antigravity]
```

- `model`, `args` and `env` are applied when a session launches (through the harness's argv
  and env); no rebuild needed.
- argv order: atl's own options, then `--model=<m>`, then the user's `args`. Claude's
  `--add-dir` uses the joined form `--add-dir=<path>`, so it cannot take an arg as a value.
- Options atl's sessions own are refused in `args` (`Harness.ReservedArgs`): `--model` (use
  `model`), those that pick, fork or don't save the conversation, those that run a
  prompt and exit (Claude's `print`, `p`; agy's `print`, `prompt`, `p`), and those that
  would turn off atl's hooks (Claude's `settings`, `setting-sources`, `bare`, `safe-mode`).
- `ReadConfig` is strict: a refused setting written by hand stops every command that reads
  `atelier.toml`, and the error names `atl harness config <name> --unset <setting>` to repair
  it.
- **Secrets are never written to `atelier.toml`** (`docs/workspaces.md`). `env` holds plain
  settings only. Secrets come from `atl harness login` or the user's environment, and `env`
  in `atelier.toml` never counts as logged in.
- Enabling or disabling needs an image rebuild (`atl harness add`/`rm`, `atl image build`, or
  the Harnesses screen).
- No version pin: agy can only install its newest release and Claude has no version input.
  The installed version is shown; `atl harness update` gets the latest.
- `[harnesses.*]`, not `[harness.*]`: TOML can't use `harness` for both the default string
  and a table.

### 6. Updating tasks after a rebuild

- **Detect:** compare the task container's real image ID (from `docker inspect`) with the
  current image ID of its tag. A mismatch means stale. This also catches containers made
  before this ships; the container spec is unchanged.
- **Restart:** generalise the restart steps of `atl repo add`/`atl repo rm` (`taskActivity`,
  `stopSessions`, `resumeSessions` in `internal/app/restart.go`) into one task restart
  operation: check activity, stop sessions, replace the container, and resume each session
  in its own harness.
- **CLI (`atl restart`):** never waits. It restarts idle tasks now and lists busy ones with
  the command to run later (or `--force-restart`).
- **TUI:** the existing restart dialog (wait until idle, or force).
- **Offer it:** `atl harness add`/`rm`/`update` and the Harnesses screen end by listing the
  affected tasks and offering to restart them.
- **Error:** when a task's container predates the image, the `not available` error says so
  and names `atl restart <task>` (or the TUI key), instead of suggesting a rebuild.

### 7. TUI: Harnesses screen

- One screen that replaces the `H` (default), `I` (image) and `T` (token) keys.
- A row per supported harness with its status (§1), version, and whether it is the default.
- Keys: `a` add, `x` rm, `l` login, `d` default, `b` build image, `c` config, `u` update,
  `S` restart stale tasks, `r` refresh, `esc` back.
- The `g` setup checklist links into it.

### 8. Internal clean-up

- Today, per-harness behaviour is hard-coded switches across packages: image build args,
  login, mounts and env, generated files, hooks, version probe, doctor and setup rows.
- Move it behind the `Harness` interface (`internal/harness`). Start with a minimal
  interface and extend it in later phases (settings → args/env, version probe).
- The picker, Harnesses screen, `atl harness ls`, doctor and the setup checklist then list
  harnesses from `harness.All()` instead of fixed menus.

## Phases

1. **Registry clean-up:** a minimal `Harness` interface (§8).
2. **Stale containers:** detect them by real image ID, `atl restart` (`--stale`: image-stale
   tasks only), and a clear `not available` error (§6).
3. **Per-workspace image:** image names (with a dir hash when needed), legacy migration
   (only while there are no tables), `[harnesses.*]`, and the `atl harness` CLI (`ls`, `add`,
   `rm`, `login`, `default`) (§3, §4).
4. **Picker and Harnesses screen:** ready = installed and logged in (agy needs a login; an
   expired Claude token warns); the picker shows all ready harnesses with the default
   preselected, or greyed out with why when it is not ready; the TUI Harnesses screen
   (`a`, `x`, `l`, `d`, `b`, `S`, `r`) (§1, §2, §7).
5. **Settings and update:** `atl harness config` (`model`, `args`, `env`), applied at launch
   in the argv order of §5, with reserved args refused and `--unset` as the repair path;
   installed versions shown; `atl harness update` (`--update`, "no new release"); the
   screen's `c` and `u` (§5, §7).

Each phase updates `docs/harness.md`, `docs/sandbox.md` and `docs/workspaces.md`.

## Decisions

- Only supported harnesses (Claude Code, Antigravity); no new kinds.
- A session or conversation never changes harness.
- Each workspace has its own image: `atelier-task-<workspace>`, or a sanitised name plus a
  dir hash when the workspace is outside `Root()` or its name is no valid Docker name.
- The shared legacy image's harnesses are copied only while a workspace has no
  `[harnesses.*]` tables; legacy-mode writers migrate first; `atl workspace new` never does.
- The default only preselects in the picker; every ready harness is offered. A default that
  is not ready does not fail when the user can be asked: it is greyed out with why.
- With no terminal to ask, the CLI uses the default (or the only ready harness), else
  errors: `harness.Select` as it is, no extra code path.
- The picker does not save a default; that is done only on the Harnesses screen or with
  `atl harness default`.
- Settings: `model`, `args`, `env`, passed after atl's own options and `--model=<m>`. No
  version pin; the installed version is shown and `atl harness update` gets the latest by
  cache-busting the harness layers only (no `--no-cache`).
- One term: harness, everywhere.
