# atelier — implementation plan

Source of truth for requirements: `SPEC.md`. This file fixes the package layout, data model,
inter-package interfaces and CLI surface so milestones can be built independently.

## 0. Basics

- Module: `github.com/andreujuanc/atelier`, Go 1.25, binary `atl` from `./cmd/atl`.
- Deps (only these unless a reviewer approves more):
  - `modernc.org/sqlite` (no cgo)
  - `github.com/spf13/cobra` (interspersed flags: `atl new "title" --project P`)
  - `github.com/BurntSushi/toml`
  - `github.com/charmbracelet/bubbletea` (v1), `github.com/charmbracelet/lipgloss`, `github.com/charmbracelet/bubbles`
- External tools are invoked with `os/exec`, never via a shell.
- Tests use real `git` and real `tmux` on an isolated socket (`ATL_TMUX_SOCKET`); `claude`, `gh` and `agy` are stub scripts on `PATH`. Tests that need tmux skip if it is not installed.
- All timestamps stored as INTEGER unix milliseconds (UTC); Go side uses `time.Time`.
- `go build ./... && go test ./...` must pass after every milestone.

## 1. Package layout

```
cmd/atl/main.go          fast path: os.Args[1]=="hook" → hook.Main(), =="statusline" → hook.StatusLineMain(); else cli.Execute()
internal/model           pure types + enums + validation + Slugify            (M1)
internal/config          Paths (env/XDG resolution)                            (M1)
internal/store           SQLite open, migrations, CRUD                         (M1)
internal/gitx            git fetch / worktree / status / diff wrappers          (M2)
internal/tmux            tmux client wrapper (socket-aware)                     (M3)
internal/app             service layer used by CLI and TUI                      (M3 session.go, M5 task.go, M7 diff.go/pr.go, M8 recover.go)
internal/hook            `atl hook <event>` handler, state machine, ro guard    (M4); `atl statusline`
internal/palette         session-state colours shared by tui and `atl statusline`
internal/gen             CLAUDE.md + .claude/settings.json generation           (M4)
internal/project         project TOML load (M5)
internal/learn           learning: config, static extract (prompts typed, notes blame), input hash (L1)
internal/cli             cobra commands                                         (M5)
internal/tui             Bubble Tea UI                                          (M6)
test/e2e.sh              end-to-end script (+ test/stubs/claude, gh, antigravity/agy) (M8)
```

Dependency direction (no cycles): `model ← config ← store`; `gitx`, `tmux` depend on nothing internal;
`gen ← model`; `palette ← model`; `learn ← model`; `workspace ← learn`; `hook ← store, config, model, palette`; `project ← config`; `app ← everything above`;
`tui ← app, palette`; `cli ← app, hook, tui`.

## 2. Data model

### Go types (`internal/model`)

```go
type Status string        // "backlog" | "active" | "review" | "done" | "cancelled"
type Mode string          // "rw" | "ro"
type SessionState string  // "running" | "waiting" | "idle" | "ended" | "stopped"

var AllStatuses = []Status{StatusBacklog, StatusActive, StatusReview, StatusDone, StatusCancelled} // order = TUI keys 1-5
func ParseStatus(string) (Status, error)
func ParseMode(string) (Mode, error)
func (s Status) Open() bool            // backlog|active|review
func (s SessionState) Live() bool      // running|waiting|idle

type Task struct {
    ID          int64
    Slug        string   // unique, [a-z0-9-], ≤40 chars
    Title       string
    Description string
    Status      Status
    Project     string   // "" allowed
    Branch      string   // "atl/" + Slug
    PortOffset  int      // 0,100,200...
    Repos       []TaskRepo
    CreatedAt, UpdatedAt time.Time
}

type TaskRepo struct {
    Name       string // dir name under $ATL_REPOS
    Mode       Mode
    BaseBranch string // origin's default branch at task creation, e.g. "main" ("" for ro)
    BaseCommit string // sha of origin/<BaseBranch> the task branch was created from ("" for ro)
}

type Session struct {
    ID              int64
    TaskID          int64
    ClaudeSessionID string // "" until SessionStart hook fires
    TmuxTarget      string // tmux window id, e.g. "@12" ("" if none)
    Name            string // tmux window name, e.g. "claude-3"
    State           SessionState
    CreatedAt, LastEventAt time.Time
}

func Slugify(title string) string // lowercase, non-alnum runs → "-", trim "-", cut to 40, "" → "task"
func NormalizeTitle(s string) (string, error) // rename: invalid UTF-8 / any control char (\t, \n incl.) → error; trim + collapse space runs; "" → ErrTitleEmpty; > MaxTitleLen runes → ErrTitleTooLong
const MaxTitleLen = 200                        // runes, after trim/collapse; atl new, atl rename and the TUI title inputs (CharLimit)
func CheckTitleLen(title string) error         // ErrTitleTooLong (wrapped, with the length) if over MaxTitleLen
func TaskState(ss []Session) SessionState      // list dot: highest of waiting > running > idle > stopped; "" if none (TUI + statusline)
```

### SQLite schema (`internal/store`, migration v1; versioning via `PRAGMA user_version`)

```sql
CREATE TABLE tasks (
  id INTEGER PRIMARY KEY,
  slug TEXT NOT NULL UNIQUE,
  title TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL CHECK (status IN ('backlog','active','review','done','cancelled')),
  project TEXT NOT NULL DEFAULT '',
  branch TEXT NOT NULL,
  port_offset INTEGER NOT NULL,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE TABLE task_repos (
  task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  name TEXT NOT NULL,
  mode TEXT NOT NULL CHECK (mode IN ('rw','ro')),
  base_branch TEXT NOT NULL DEFAULT '',
  base_commit TEXT NOT NULL DEFAULT '',
  position INTEGER NOT NULL,
  PRIMARY KEY (task_id, name)
);
CREATE TABLE sessions (
  id INTEGER PRIMARY KEY,
  task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  claude_session_id TEXT NOT NULL DEFAULT '',
  tmux_target TEXT NOT NULL DEFAULT '',
  name TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL CHECK (state IN ('running','waiting','idle','ended','stopped')),
  created_at INTEGER NOT NULL,
  last_event_at INTEGER NOT NULL
);
CREATE INDEX sessions_task ON sessions(task_id);
-- migration v2: ALTER TABLE sessions ADD COLUMN launch_seq INTEGER NOT NULL DEFAULT 0 (bumped by ClaimStopped / SetSessionLaunch)
-- migration v5: ALTER TABLE tasks ADD COLUMN notes TEXT NOT NULL DEFAULT '' (one notes text per task; see §7)
-- migration v7: notes_line_authors(task_id FK ON DELETE CASCADE, line_hash BLOB, copy, author, at, PK (task_id, line_hash, copy)): who first wrote each notes line (see §7)
-- migration v8: session_transcripts(session_id FK ON DELETE CASCADE, path, first_seen, PK (session_id, path)): every transcript file a session had (triggers on sessions.transcript_path + AddSessionTranscript; max 100 per session)
-- migration v14: instance(id = 1, token): a random token naming the database; session windows are tagged @atl_session = <token>:<sessions.id> (Store.InstanceToken)
-- migration v16: CREATE INDEX sessions_live ON sessions(id) WHERE state IN ('running', 'waiting', 'idle') (partial: live sessions only; queries spell the WHERE as store.liveState) and CREATE INDEX tasks_status ON tasks(status), for Recover's and task creation's lookups
CREATE INDEX sessions_claude ON sessions(claude_session_id);
```

Connection pragmas: `journal_mode=WAL`, `busy_timeout=3000`, `foreign_keys=ON`, `synchronous=NORMAL`.
Migrations are an ordered `[]string`; `Open` applies those with index ≥ user_version inside a tx, each followed by its Go step
(`migrationSteps`, by index) if it has one.

## 3. Interfaces between packages

### `internal/config`

```go
type Paths struct {
    Repos     string // $ATL_REPOS            default ~/repos
    Tasks     string // $ATL_TASKS            default ~/tasks
    DB        string // $XDG_DATA_HOME/atelier/atelier.db   default ~/.local/share/atelier/atelier.db
    StateDir  string // $XDG_STATE_HOME/atelier             default ~/.local/state/atelier
    ConfigDir string // $XDG_CONFIG_HOME/atelier            default ~/.config/atelier
}
func Resolve() (Paths, error)                 // reads env each call; ~ expanded; paths absolute
func (p Paths) TaskDir(slug string) string    // Tasks/slug
func (p Paths) RepoPath(name string) string   // Repos/name
func (p Paths) WorktreePath(slug, repo string) string // Tasks/slug/repo
func (p Paths) HookLog() string               // StateDir/hook.log
func (p Paths) ProjectFile(name string) string // ConfigDir/projects/<name>.toml
func ClaudeConfigDir() string                 // Claude Code's config dir: $CLAUDE_CONFIG_DIR, else ~/.claude ("" if unknown)
func ClaudeUserSettings() string              // <ClaudeConfigDir>/settings.json, the user's global Claude settings
```

Other env vars honoured across packages: `ATL_TMUX_SOCKET` (tmux `-L` name, tests), `ATL_BIN` (path written into
hook commands; default `os.Executable()`), `PAGER` (default `less -R`).

### `internal/store`

```go
var ErrNotFound, ErrAmbiguous error
func Open(path string) (*Store, error)   // mkdir parent, pragmas, migrate
func OpenReadOnly(path string, busy time.Duration) (*Store, error) // statusline only: existing file, mode=ro + query_only, no migrate/journal_mode; user_version != current → ErrSchemaVersion
func (s *Store) Close() error
// tasks
func (s *Store) CreateTask(ctx, t *model.Task) error            // inserts task + repos in one tx; sets t.ID, timestamps
func (s *Store) GetTask(ctx, id int64) (*model.Task, error)      // with Repos (ordered by position)
func (s *Store) GetTaskBySlug(ctx, slug string) (*model.Task, error)
func (s *Store) GetTaskBrief(ctx, id int64) / GetTaskBriefBySlug(ctx, slug) (*model.Task, error) // one query, Repos nil (statusline)
func (s *Store) ResolveTask(ctx, ref string) (*model.Task, error) // exact slug, else numeric id, else unique slug prefix
func (s *Store) ListTasks(ctx, statuses ...model.Status) ([]model.Task, error) // none = all; order: status order, updated_at desc
func (s *Store) CreateTaskAutoPort(ctx, t *model.Task) error   // one tx: unique slug (base, base-2, base-3 ...) + free port + insert (used by NewTask)
func (s *Store) DeleteTask(ctx, id int64) error
func (s *Store) AddTaskRepo(ctx, taskID int64, r model.TaskRepo) error // position = max+1; ErrDuplicate; ErrTaskClosed if task closed
func (s *Store) SetTaskStatus(ctx, id int64, st model.Status) error // bumps updated_at
func (s *Store) UpdateTaskTitle(ctx, id int64, title string) error  // title only (must be NormalizeTitle's output); bumps updated_at
func (s *Store) NextPortOffset(ctx) (int, error)               // lowest multiple of 100 not used by an Open() task
// sessions
func (s *Store) CreateSession(ctx, sess *model.Session) error  // sets ID, timestamps
func (s *Store) GetSession(ctx, id int64) (*model.Session, error)
func (s *Store) GetSessionByClaudeID(ctx, cid string) (*model.Session, error) // most recent match
func (s *Store) ListSessions(ctx, taskID int64) ([]model.Session, error)      // created_at asc
func (s *Store) ListSessionsByState(ctx, states ...model.SessionState) ([]model.Session, error)
func (s *Store) UpdateSession(ctx, sess *model.Session) error  // writes all mutable fields
func (s *Store) SetSessionState(ctx, id int64, st model.SessionState, at time.Time) error
func (s *Store) ListLaunchedLive(ctx) ([]model.Session, ...)                  // live rows with tmux_target != '' + launch_seq snapshot (Recover)
func (s *Store) MarkStoppedIfLaunch(ctx, id, target, launchSeq, at) (bool, error) // CAS on target + launch_seq (Recover)
func (s *Store) ClaimStopped(ctx, id int64, at time.Time) (bool, error)      // stopped → idle, clears tmux_target (Resume claim) = ClaimFrom(stopped)
func (s *Store) ClaimFrom(ctx, id int64, from SessionState, at time.Time) (bool, error) // from ∈ {stopped, ended}: CAS on the state the caller saw → idle, clears target, launch_seq+1 (OpenSession claim)
func (s *Store) SetSessionLaunch(ctx, id int64, tmuxTarget, name string) error // only those two columns
func (s *Store) SetClaudeSession(ctx, id int64, cid string, at time.Time) error   // claude id + state idle (hook SessionStart); both clear cid from the task's other sessions that are over
func (s *Store) SetClaudeSessionID(ctx, id int64, cid string, at time.Time) error // claude id only (SessionStart source=compact)
func (s *Store) SetStateIf(ctx, id int64, from, to model.SessionState, at time.Time) (bool, error)
func (s *Store) TouchSession(ctx, id int64, at time.Time) error
func OpenWithTimeout(path string, busy time.Duration) (*Store, error)        // hook uses 500ms; Open = 3s
```

### `internal/gitx` (all take a context; errors include git's stderr)

```go
func IsRepo(path string) bool
func CurrentBranch(ctx, repo string) (string, error)   // "" if detached
func Fetch(ctx, repo string) error                     // git -C repo fetch origin
func DefaultBranch(ctx, repo string) (string, error)   // origin's default: refs/remotes/origin/HEAD, else origin/main, else origin/master; error if no origin
func RevParse(ctx, repo, rev string) (string, error)   // full sha
func AddWorktree(ctx, repo, path, branch, startPoint string) error // git -C repo worktree add -b branch path startPoint
func RemoveWorktree(ctx, repo, path string, force bool) error // worktree remove [--force], then worktree prune
func IsDirty(ctx, worktree string) (bool, error)       // status --porcelain non-empty (untracked counts)
func CommitsAhead(ctx, worktree, base string) (int, error) // rev-list --count base..HEAD
func Diff(ctx, worktree, base string, color bool, w io.Writer) error // git diff [--color=always] base
func DeleteBranch(ctx, repo, branch string) error      // branch -D (NewTask rollback only)
func RemoteBranchExists(ctx, worktree, branch string) (bool, error) // git ls-remote --heads origin branch (atelier never pushes)
```

### `internal/tmux`

```go
type Client struct{ Socket string }            // Socket=="" → default server; else `tmux -L Socket`
func New() *Client                             // Socket from $ATL_TMUX_SOCKET
func SessionName(slug string) string           // "atl-" + slug
func (c *Client) HasSession(ctx, name string) bool
type WindowSpec struct {
    Session string            // tmux session name; created detached if missing
    Name    string            // window name
    Dir     string            // start dir
    Env     map[string]string // passed with -e
    Argv    []string          // command
    Tag     string            // stored as window user option @atl_session
}
func (c *Client) NewWindow(ctx, spec WindowSpec) (windowID string, err error) // returns "@N"
func (c *Client) TaggedWindows(ctx) (map[string]string, error) // tag → window id, all sessions; no server → empty map, nil
func (c *Client) KillTaggedWindows(ctx, tag, except string) error // exact @atl_session match; Resume kills stale windows after launching
func (c *Client) KillSession(ctx, name string) error           // missing session is not an error
func (c *Client) AttachCmd(name string) *exec.Cmd               // $TMUX set → switch-client -t, else attach-session -t
func (c *Client) SelectWindow(ctx, window string) error         // select-window -t @N (open a chosen session's window)
```

Windows are identified by tag `@atl_session=<instance token>:<sessions.id>` (window ids are reused after a server restart, so
liveness checks use the tag, never the id alone; the token, random per database, keeps workspaces that share a tmux server
apart; a bare `<sessions.id>` from an older atl counts only on the workspace's own default server).

### `internal/gen`

```go
type RepoInfo struct { Name string; Mode model.Mode; Path string } // Path = worktree (rw) or canonical (ro)
func WriteClaudeMD(taskDir string, t model.Task, repos []RepoInfo) error // <taskDir>/CLAUDE.md
func WriteSettings(taskDir, atlBin, claudeVersion string) error         // <taskDir>/.claude/settings.json
func StatusLineCommand(atlBin string) string                           // "<atl quoted> statusline"
```

CLAUDE.md contents: "generated by atelier" comment, `# <title>`, description, branch, a repo table/list with
absolute path + rw/ro, an explicit rule that ro repos must not be modified by any means — not with
Edit/Write tools, not via Bash (no redirects, `sed -i`, `git commit`/`checkout`/`stash`, formatters, package
installs, etc.) — and that Edit/Write into them is blocked by a hook; and `ATL_PORT_OFFSET=<n>` with a note
that docker compose files can use `${ATL_PORT_OFFSET}`.

settings.json (atlBin quoted for shell):
```json
{ "hooks": {
  "SessionStart":     [{"hooks":[{"type":"command","command":"<atl> hook SessionStart"}]}],
  "UserPromptSubmit": [{"hooks":[{"type":"command","command":"<atl> hook UserPromptSubmit"}]}],
  "Notification":     [{"hooks":[{"type":"command","command":"<atl> hook Notification"}]}],
  "Stop":             [{"hooks":[{"type":"command","command":"<atl> hook Stop"}]}],
  "StopFailure":      [{"hooks":[{"type":"command","command":"<atl> hook StopFailure"}]}],
  "Interrupt":        [{"hooks":[{"type":"command","command":"<atl> hook Interrupt"}]}], // claudeVersion known to be >= 2.1.335 only
  "SessionEnd":       [{"hooks":[{"type":"command","command":"<atl> hook SessionEnd"}]}],
  "PreToolUse":  [{"matcher":"Edit|Write|MultiEdit|NotebookEdit","hooks":[{"type":"command","command":"<atl> hook PreToolUse"}]}],
  "PostToolUse": [{"hooks":[{"type":"command","command":"<atl> hook PostToolUse"}]}],
  "PostToolUseFailure": [{"hooks":[{"type":"command","command":"<atl> hook PostToolUseFailure"}]}],
  "PermissionRequest":  [{"hooks":[{"type":"command","command":"<atl> hook PermissionRequest"}]}]
},
  "statusLine": {"type":"command","command":"<atl> statusline"}
}
```

Merge: other top-level keys and non-atelier hook entries are kept; atelier's hook entries (`<atl binary> hook <Event>`,
the binary = atlBin or a basename `atl`/`atl<non-letter>…`) are replaced. `statusLine` is set only if absent or
atelier's own (an object, `type` absent or "command", `command` exactly `<atl binary> statusline` by the same binary
rule), which is updated in place (its other keys, e.g. `padding`, kept); any other `statusLine` (a user's) is left
alone. Project settings take precedence over the user's global ones, so if `${CLAUDE_CONFIG_DIR:-~/.claude}/settings.json`
(`config.ClaudeUserSettings()`) has a non-null `statusLine`, atelier's entry is not added and an existing atelier entry
is removed (a user's task-level one is still kept); a missing, unreadable or unparsable global file counts as "no
statusLine" (not logged). So atelier's status line appears only for users without a global one; they can remove theirs
or call `atl statusline` from their own script. Rewritten before every Claude launch (prepareTaskDir), so existing
tasks get it on their next session or resume. The user's global settings (only read) and the assistant's settings are
never touched.

### `internal/hook`

```go
type Input struct {
    SessionID     string          `json:"session_id"`
    Cwd           string          `json:"cwd"`
    HookEventName string          `json:"hook_event_name"`
    Source        string          `json:"source"`      // SessionStart
    Message       string          `json:"message"`           // Notification
    NotificationType string       `json:"notification_type"` // Notification: permission_prompt | idle_prompt | ...
    ToolName      string          `json:"tool_name"`
    AgentID       string          `json:"agent_id"`    // tool events: the subagent making the call ("" for the main agent)
    ToolInput     json.RawMessage `json:"tool_input"`  // file_path / notebook_path
}
func Main(args []string) int  // args = events after "hook"; reads os.Stdin, os.Getenv; returns exit code
func Handle(ctx, event string, in Input, env func(string) string, st *store.Store, p config.Paths, now time.Time) (exit int, msg string, err error) // testable core
```

Session resolution order: `ATL_SESSION` env (sessions.id, set by atelier on the tmux window) → row by
`claude_session_id` → task from `ATL_TASK` env or from `cwd` under `Paths.Tasks/<slug>` (SessionStart with a session id creates a new row; through a sandboxed task's gate only the task's latest 16 such rows stay live, older ones are ended) →
otherwise no-op.

State machine:

| event | effect |
|---|---|
| SessionStart | attach/create row, set `claude_session_id` (overwrite: `/clear` and resume may change it; another session of the task that is over loses that id, so it is not resumed twice), state=idle |
| UserPromptSubmit | running |
| Notification | waiting **only for permission prompts**: `notification_type == "permission_prompt"`, or (type empty) message contains "permission" (case-insensitive). Idle notifications (`idle_prompt`, "waiting for your input") and others leave state unchanged (still bump `last_event_at`) |
| PermissionRequest | records a prompt open for the asking agent (`agent_id`, "" for the main agent; table `session_prompts`) and sets waiting; prints nothing, so the prompt shows as usual |
| PostToolUse, PostToolUseFailure | the agent's prompt, if any, is answered; running **only if** current state is waiting and no agent has a prompt open (subagents run in parallel: another agent's tool leaves waiting). A waiting set by a Notification alone (no prompt recorded) clears on any tool |
| Stop, StopFailure (the turn ended on an API error), Interrupt (the user ended it) | idle |
| SessionEnd | ended |
| PreToolUse | ro guard only; no state change |

UserPromptSubmit, Stop, StopFailure, Interrupt, SessionEnd and a SessionStart other than compact also forget the session's open prompts (one
denied with no later tool call of its agent).

Only SessionStart makes a stopped or ended session live again. Every other event changes the state only of a
live session at the launch its Claude was started for (`ATL_LAUNCH`: `launch_seq <= ATL_LAUNCH + 1`; any launch
without one), and its open prompts only at that launch: a session atl stopped or ended itself, or launched again
since (a resume claim), keeps its state, as the event is its old Claude's, late (`store.SetLiveState`, `EndLive`).
Except a row the hooks made (no name, no window, `launch_seq` 0): Recover ends it once stale, and the next event
of its Claude, still running, sets it live again (a SessionEnd leaves it ended).

Every event updates `last_event_at`. Unknown events: no-op, exit 0.

ro guard: take `tool_input.file_path` (or `notebook_path`), make absolute against `cwd`, `filepath.Clean`, resolve
symlinks of the longest existing prefix; compare (path-component-wise, also after EvalSymlinks of the ro root)
against `Paths.RepoPath(name)` of every repo of the resolved task (rw too: a session launched while the repo was ro keeps the
clone as `--add-dir` after an upgrade to rw). Inside → exit 2, stderr
`atelier: <path> is inside read-only repo <name>; edit it in a rw repo instead` (ro) or
`atelier: <path> is inside the original clone of <name>; edit the task's worktree <wt> instead` (rw). Task unresolvable or any error →
exit 0 (fail open) and log.

SessionStart output: for sessions inside a task, after the DB update, print one JSON line
`{"hookSpecificOutput":{"hookEventName":"SessionStart","additionalContext":...}}` (task, repos + base, ro warning, port offset,
"Notes:" section with the task's notes text). If the hook's environment has a non-blank `ATL_CONTEXT`, its sanitised text (newlines
kept, other control/format chars → spaces, ≤1000 bytes; longer makes app.New and doctor fail, the hook only cuts it) is added as an "Environment notes (ATL_CONTEXT)" section after the
port offset. Order: task block (sandbox note and mounts line ≤240 bytes when sandboxed), "User preferences", ATL_CONTEXT,
an atl cheat sheet ("atl in this session (…no need for `atl help`)": `atl note`/`notes`/`push`/`fetch`; sandboxed: "Every
other atl command is refused here"; host: also `show`/`diff`/`transcript`, and `pr`/`status`/`repo add`/`rename`
only when the user asks; ≤1167 bytes), then the notes, last. The whole is ≤9,900 characters (UTF-16 code units, as JavaScript
counts; Claude Code replaces a hook context over 10,000 characters with a file path and a 2,000-character preview; 100
spare). The notes get what the rest leaves; those that don't fit keep their END (appended lines are the newest): cut at a
line start (else a rune boundary when one line is too long), prefixed with "… (earlier notes truncated; `atl notes <slug>`
for all)"; with less than 40 characters of room the section is left out. A task block too big for the rest to fit (very
many repos) is cut at a line end, "…" line, ATL_PORT_OFFSET kept. This is the ONLY stdout output of `atl hook`.

`atl statusline` (hidden; `hook.StatusLineMain()`, before cobra in main.go): Claude Code's status line command
(stdin JSON verified against Claude Code 2.1.317: base hook fields `session_id`, `transcript_path`, `cwd`, plus
`workspace.{current_dir,project_dir,added_dirs}`, `model`, `version`, ...; settings schema `statusLine: {type:"command",
command, padding?, refreshInterval?}`; the first stdout line is shown). Reads ≤1 MiB, decodes defensively (must be an
object; missing/mistyped fields ignored). Task: the row with `session_id` (state = that session's) → else
`resolveTask` as the hook (ATL_TASK, else `cwd`/`workspace.current_dir`/`workspace.project_dir` under
`Paths.Tasks/<slug>`; state = `model.TaskState` of its sessions). Prints `● <title>` + "\n": title through the hook's
`oneLine` (control/format chars → space, collapsed; blank → slug), cut to 80 columns with "…"; the dot wrapped in
24-bit ANSI from `palette.StateLook(state)` (TUI colours; Light variant if `$COLORFGBG` says light bg; plain with
`NO_COLOR`). No task, no DB file (never created), bad/oversized input → prints nothing; always exit 0; errors (not
"no match") → hook.log as `event=statusline`. DB via `store.OpenReadOnly` (busy timeout 500ms): never creates,
migrates or writes the file, journal mode untouched; a `user_version` other than the current one (older, newer, 0 for
an empty file) → prints nothing, not logged (the next hook/atl migrates). Reading a WAL DB may leave empty `-wal`/`-shm`
files (SQLite needs the shm index; avoidable only with `immutable=1`, unsafe, or `readonly_shm=1`, which fails without
an existing `-shm`). One DB open + the version check, 2 queries (3 when a session id is unknown).

Performance/robustness: no cobra on this path; one DB open; total budget <50ms. All errors appended to
`Paths.HookLog()` with timestamp + event; exit 0 except the ro block. Never prints to stdout.

### `internal/project`

```go
type RepoSpec struct { Name string `toml:"name"`; Mode model.Mode `toml:"mode"` } // mode default rw
type Project struct {
    Name     string            `toml:"-"`
    Repos    []RepoSpec        `toml:"repos"`
    Env      map[string]string `toml:"env"`
}
func Load(p config.Paths, name string) (*Project, error)
func List(p config.Paths) ([]string, error)
```

Example `~/.config/atelier/projects/shop.toml`:
```toml
[[repos]]
name = "api"
mode = "rw"
[[repos]]
name = "design-system"
mode = "ro"
[env]
COMPOSE_PROJECT_NAME_PREFIX = "shop"
```

### `internal/app` (service layer; CLI and TUI call only this)

```go
type App struct {
    Paths config.Paths
    Store *store.Store
    Tmux  *tmux.Client
    Out   io.Writer          // progress/warnings
    Now   func() time.Time
    AtlBin string            // for hook commands
}
func New(out io.Writer) (*App, error)  // Resolve paths, open store, tmux.New(), AtlBin from $ATL_BIN or os.Executable
func (a *App) Close() error

type RepoArg struct { Name string; Mode model.Mode }
type NewTaskOpts struct { Title, Description, Project string; Repos []RepoArg; Backlog, NoFetch bool
    ExactRepos bool } // ExactRepos: Repos is the full list (TUI picker); project still used for env
type TaskView struct { Task model.Task; Sessions []model.Session; RepoStatus []RepoStatus }
type RepoStatus struct { Name string; Mode model.Mode; Path string; Dirty bool; Err string }

// M3 session.go
// the session's harness builds its command line: harness.Harness.Argv(settings, roPaths, resumeID),
// ["claude", ("--resume="+id)?, ("--add-dir="+p)..., ("--model="+m)?, args...] or ["agy", ("--resume", id)?, "--add-dir", p..., ("--model="+m)?, args...] (docs/harness.md)
func (a *App) NewSession(ctx, ref, harness string) (*model.Session, error) // select harness → row (state idle) → tmux window → save target
func (a *App) Resume(ctx, ref string) (int, error)  // Recover, then relaunch every stopped session with a conversation id, in its harness; stopped w/o id → ended
func (a *App) Open(ctx, ref, harness string) (*exec.Cmd, error) // ensure tmux session (resume stopped, else NewSession with harness; ignored with a warning otherwise), return AttachCmd (plain `atl open`)
// open.go: choosing a session (TUI enter, `atl open --session/--new`)
type SessionChoice struct { Session model.Session; Live bool; Window string; Title, LastPrompt string }
// sessionChoices(ctx, t) ([]SessionChoice, error): "openable" sessions: live = a live (not dead) tagged window, whatever the DB state (an ended row keeps one across /clear); then (open tasks only) resumable = ended/stopped, no live window, a claude id, and `claude --resume` in the task dir can find it: recorded transcript exists and sits directly in ${CLAUDE_CONFIG_DIR:-~/.claude}/projects/<task dir, non-[A-Za-z0-9] → '-'> (no path recorded: only if atl launched it, i.e. name set); each group last_event_at desc
func (a *App) OpenOrChoose(ctx, ref, harness string) (*exec.Cmd, []SessionChoice, error) // Recover; sessionChoices if any (nothing launched), else OpenNew's attach cmd
func (a *App) OpenSession(ctx, ref string, sessionID int64) (*exec.Cmd, error) // live tagged window (any DB state) → select it, never resume over it; past → refuse unless resumable (as sessionChoices), else ClaimFrom + claude --resume (failed launch restores the state); then AttachCmd. resumeClaimed (also Resume) adopts a still-live tagged window instead of launching
func (a *App) OpenNew(ctx, ref, harness string) (*exec.Cmd, error)             // NewSession, select its window, AttachCmd
// M5 task.go
func (a *App) NewTask(ctx, o NewTaskOpts) (*model.Task, error)
func (a *App) List(ctx, statuses ...model.Status) ([]TaskView, error) // RepoStatus filled (dirty check) only by Get
func (a *App) Get(ctx, ref string) (*TaskView, error)
func (a *App) PlanStatus(ctx, ref string, to model.Status) (*StatusPlan, error) // what the change stops and deletes
func (a *App) ChangeStatus(ctx, p *StatusPlan, force bool) error                // carries it out (see Status change)
func (a *App) Rename(ctx, ref, title string) (*model.Task, error) // any status; NormalizeTitle + UpdateTaskTitle; slug/branch/tmux/dirs never change; open task: rewrites CLAUDE.md if present (under lockTask; failure = warning) with gen.RewriteInstructions, which never creates the task dir: task dir gone → error → warning
func (a *App) RepoPathFor(t *model.Task, repo model.TaskRepo) string // worktree (rw) or canonical (ro)
func (a *App) AvailableRepos(ctx) ([]string, error) // git repos directly under Paths.Repos (symlinks followed)
func (a *App) AddRepos(ctx, ref string, repos []RepoArg, o AddOpts) (*AddResult, error) // open tasks; per-task flock; each repo (addRepoLocked): rw = fetch + worktree on task branch from origin default; rewrites CLAUDE.md (and AGENTS.md if atl wrote it) if present, as rm (writeRepoFiles: never creates them, nor for ro the task dir)
func (a *App) Doctor(ctx) []Check  // type Check struct{ Name string; OK, Warn bool; Detail string }
// M7
func (a *App) Diff(ctx, ref string, w io.Writer, color bool) error
func (a *App) PR(ctx, ref string) ([]PRResult, error) // type PRResult struct{ Repo, URL string; Skipped bool; Reason string }
// M8
func (a *App) Recover(ctx) (int, error) // live sessions whose tagged window is gone → stopped; returns count
```

Tmux window launch details (NewSession/Resume): session `atl-<slug>`, window name `<harness prefix>-<sessions.id>`
(`claude-3`, `agy-4`), dir = task dir, tag = sessions.id, env = project env + `ATL_TASK=<slug>`, `ATL_SESSION=<id>`,
`ATL_PORT_OFFSET=<n>`, `ATL_TASK_DIR=<dir>` (the harness's settings' `env` between the project's and atl's own); argv = the harness's `Argv(settings, roPaths, resumeID)` (settings: `[harnesses.<name>]` read at each launch, `App.HarnessSettings`; atl's own options, then `--model=`, then `args`; roPaths: the ro canonical paths; agy: their `.atl-ro` links). Before launching,
the harness's hooks file is re-written (`gen.WriteSettings`, `gen.WriteAgyHooks`: keeps the atl path current); its
instructions file (`CLAUDE.md`, `AGENTS.md`) is written only if missing.

NewTask flow: validate title (collapse whitespace; non-empty; ≤ model.MaxTitleLen runes, same cap as rename); load project (if given) and merge repos (`--repo` overrides mode of a project repo or adds
one); ≥1 repo required; every repo must be `gitx.IsRepo(Paths.RepoPath(name))`; slug = `Slugify(title)`, else `-2`, `-3` ... until free
(also must not exist on disk); port = `NextPortOffset`; mkdir task dir; for each rw repo: `gitx.Fetch` (skipped with
`--no-fetch`), `base_branch` from the task's base ("" auto = gitx.IntegrationBranch: origin/dev → develop → default; ":default" = DefaultBranch; else explicit branch), `base_commit = RevParse("refs/remotes/origin/"+base_branch)`,
`AddWorktree(repo, wt, "atl/<slug>", base_commit)` → on any failure roll back created worktrees + dir; write CLAUDE.md + settings.json; `CreateTask`
(status active, or backlog with `--backlog`). Worktrees are created even for backlog tasks.

Status change: `App.PlanStatus` → `StatusPlan` (sessions to end, running containers, per rw repo `RepoLoss`: uncommitted
files and unpushed commits, counts only) → shown and confirmed by the caller → `App.ChangeStatus(plan, force)`. A close
(open → done/cancelled), under the task and launch locks: stop sessions; count the losses again (refuse if any appeared);
remove what the task has on Docker; per rw repo remove the worktree and delete `atl/<slug>`; remove the task dir; prune
the Claude and Antigravity dirs; set the status (frees the port offset); end the sessions. Work that would be lost needs
force; a worktree git cannot check stops the close (an empty dir in its place, left by a killed close, counts as gone and is removed with the worktree). A move to backlog ends sessions and removes Docker objects; a reopen
makes the worktrees anew from the base at a free port offset.

Diff: for each rw repo, header `==> <repo> (<branch> vs <base_commit[:8]>)` then `git diff <base_commit>`; CLI pipes
through `$PAGER` when stdout is a TTY.

PR: atelier never pushes. For each rw repo: no commits (`CommitsAhead(base_commit) == 0`) → Skipped "no commits";
`!RemoteBranchExists("atl/<slug>")` → Skipped with reason `push atl/<slug> first` (printed); otherwise in the worktree
`gh pr create --head atl/<slug> --base <base_branch> --title <title> --body <description + "Created by atelier">`;
capture URL from stdout. If ≥1 PR created → status review.

Recover only stops rows with a non-empty tmux_target or a launch under way (rows created by hooks for claude processes atl didn't launch are never stopped; they are ended once they had no event for 24h, or at once without a claude session id, and the next prompt of a claude still running sets them live again). Writes from Recover/launch/hooks use targeted or conditional updates, never read-modify-write of a whole row. atelier assumes one tmux server (`ATL_TMUX_SOCKET` for non-default sockets).

Recover runs at the start of every `atl` invocation except `hook` and `statusline`, and every 5s inside the TUI.

### `internal/image` (the task image, without a checkout)

```go
var TaskDockerfile string // embedded task.Dockerfile: the user first, then agy (root), then Claude Code (as the user); LABEL dev.atelier.task-layer=1
var BaseRef = ""         // set by release builds (-ldflags): ghcr.io/andreujuanc/atelier-base@sha256:…; "" → LocalBase (atelier-base)
func ParseAgents(s string) ([]harness.Name, error)  // names/aliases/all, commas or blanks, harness.All order
func AskAgents(ctx, in, out, preselect []harness.Name) ([]harness.Name, error) // 1/2/3, Enter = preselect, ctx-cancellable
func ResolveBase(ctx, run, override string) (Base, error) // --base > BaseRef > local atelier-base > NoBaseError
func (b *Builder) Build(ctx, o Options) error // user check → label check (no --force) → pull → agy version → docker build - → image present
```

`App.ImageStatus` (present, ID, `AtlBuilt`, agent CLIs by probe, base, legacy) and `App.BuildImage`
(workspace image: its own `atelier-task-<workspace>` from `[harnesses.*]` after `App.MigrateHarnesses`,
`App.BuildImageAsEnabled` without it; then `App.CleanImages`; user from `App.ImageUser`); `App.DefaultImageAgents` is the `--agents` default
(what the image has ∪ the workspace's harness, else Claude Code).

## 4. CLI surface (`internal/cli`, cobra)

Task reference `<task>` = slug, numeric id, or unique slug prefix. Exit codes: 0 ok, 1 error, 2 usage.

| command | behaviour |
|---|---|
| `atl` | TUI |
| `atl new <title...> [--project P] [--repo name:rw\|ro ...] [--backlog] [--no-fetch] [-m/--description D]` | create task; prints slug + task dir |
| `atl ls [--status S[,S...]\|all] [--json]` | default: open statuses. Text columns: `ID SLUG STATUS PROJECT SESSIONS TITLE` (sessions like `2 (1 waiting)`) |
| `atl repo add <task> <name>[:rw\|ro]... [--no-fetch] [--force-restart]` | add repos to an open task (`App.AddRepos`); `:rw` on a repo the task has as ro upgrades it (worktree, same row via `Store.UpgradeTaskRepo`); any other repeat is refused; prints `slug\trepo\tmode\tpath` per repo added. Live sessions that would not see a repo (sandboxed, or ro) are restarted around the adds; refused (`BusyError`, nothing changed) while things run unless `--force-restart`; `addRepoLocked` itself refuses under such sessions (`errRestartNeeded`), a guard should that ever fail |
| `atl repo rm <task> <name>... [--yes] [--force] [--force-restart]` | remove repos from an open task: `App.PlanRemove` → `RemovePlan` (per rw repo `RepoLoss`, as `PlanStatus`), confirmed as `atl status` does (`confirmPlan`: the count lines on stderr, a question when an rw repo goes, `--yes` off a terminal, `--force` when the plan deletes work), then `App.RemoveRepos`: under `lockOpenTask`, sessions restarted around it as `atl repo add`; with them stopped `checkLosses` recounts and refuses, removing nothing, what goes beyond the plan (or, without `--force`, any loss); then per repo ro leaves the task, rw gets `deleteWorktree` (worktree and local `atl/<slug>`, as a close). `CLAUDE.md`/`AGENTS.md`/`.atl-ro` rewritten, then the row deleted (`Store.RemoveTaskRepo`), so a rerun finishes a killed one. Never the last repo. Prints `slug\trepo\tmode` per repo removed |
| `atl restart [<task>...] [--stale] [--force-restart]` | `App.RestartTask` per task (`--stale`: `App.StaleTasks`, open tasks whose container image ID differs from its image name's now): close live sessions, remove the container, resume them in a new one (`restartTask`, shared with add/rm). Never waits: busy tasks (`BusyError`) are listed with the command to rerun, unless `--force-restart`; prints `slug\tcount` per task restarted; bad refs and failures do not stop the rest (exit 1); refs deduped by task ID |
| `atl repo ls` | list repos available under `$ATL_REPOS` |
| `atl repo pin <name>...` | accept the origin URL each repo's config now has (`App.RepinOrigin`) |
| `atl open <task> [--session ID \| --new] [--harness NAME]` | `App.Open` (no flags), `App.OpenSession` (`--session`) or `App.OpenNew` (`--new`), then run attach cmd with stdio attached. `--session` excludes `--new` and `--harness` (the harness of a new session) (usage error) |
| `atl session <task> [--harness NAME]` | new session (does not attach; prints window) |
| `atl resume <task>` | `App.Resume`; prints count |
| `atl repair <task>` | `App.RepairWorktrees`: registers again, on `atl/<slug>` and locked, the rw worktrees whose registration git lost (`gitx.RepairWorktree`; files untouched, index read from the branch); prints the repos repaired. `atl new`, `open`, `session` and `resume` first run `App.LockWorktrees` (locks the open tasks' unlocked worktrees; what is wrong, lost registrations included, are warnings on stderr), as does the TUI at start; doctor's `worktrees` check finds the same problems (`worktreeProblems`, `gitx.CheckWorktreeLock`) and reports unlocked worktrees instead of locking them |
| `atl status <task> <status> [--yes] [--force]` | `App.PlanStatus`, shown on stderr; confirmed on a terminal, or `--yes` (needed off one); `--force` when the close loses work; `App.ChangeStatus`; prints `slug\tstatus` |
| `atl rename <task> <new title...>` | `App.Rename` (words joined with spaces, like `atl note`); prints the new title. Empty/whitespace-only, control characters or over 200 runes → usage error (exit 2; `atl new` rejects an over-long title the same way) |
| `atl note <task> <text...> [--author user\|assistant\|agent]` | `App.AppendNote`: appends `- YYYY-MM-DD [author] text` to the notes; prints `note added` |
| `atl notes <task> [--set] [--clear]` | prints the notes text (nothing when empty); `--set` → `App.ReplaceNotes` from stdin, `--clear` alone → `App.ReplaceNotes(“”)` without reading stdin. The task is resolved before stdin is read. `--set` with stdin empty after `SanitizeNotes` → error (exit 1) unless `--clear` is also given (then it clears). The "reading from stdin; end with ctrl-d" hint goes to stderr only when stdin is a terminal (`isTerminal`: a char device other than /dev/null, /dev/zero, /dev/full, /dev/random, /dev/urandom; ioctl-free). Prints `notes replaced (N bytes)` / `notes cleared` |
| `atl show <task> [--json \| --notes]` | task detail; `--notes` prints only the notes text (read-only spelling of `atl notes <task>`); `--json` + `--notes` → usage error |
| `atl diff <task>` | `App.Diff` through pager |
| `atl pr <task>` | prints one line per repo (URL or skipped reason) |
| `atl hook <event>` | internal; handled before cobra in main.go |
| `atl statusline` | internal (hidden): Claude Code status line for task sessions, see §3 `internal/hook`; handled before cobra |
| `atl doctor` | checks: git, tmux, claude, gh on PATH (+version), Tasks dir, DB opens + migrated, hook log dir writable, `ATL_CONTEXT` (when set) ≤1000 bytes after sanitising. `$ATL_REPOS` (default ~/repos) missing → **warning** (not a failure). Exit 1 if any check fails (warnings don't) |
| `atl image build [--agents LIST] [--base REF] [--update] [--force] [--yes]` | `App.BuildImage`: the workspace's task image on the published base. Own image (`App.ManagedImage`: a workspace, no `[sandbox] image`) `atelier-task-<workspace>` (`--build-arg WORKSPACE`, label last): builds `[harnesses.*]`; first `App.MigrateHarnesses` (legacy: own missing, shared there, and no table at all → tables for what the shared one has; tables are never extended); `--agents` enables; nothing at all → asks on a terminal, else `App.DefaultImageAgents`; then `App.CleanImages`. `[sandbox] image` or no workspace (shared `atelier-task`): `--agents`, else asks / default as before. Refuses an image without the task-layer label unless `--force` (but `atelier-task`). Ends with `Next:` logins not done and `atl restart --stale` |
| `atl image status [--json]` | `App.ImageStatus` (also `legacy`, `own`, `enabled`); exit 1 when missing or on error |
| `atl harness ls [--json]` | `App.HarnessReport`: per harness `app.HarnessState`, version (`VersionArgv` in a throwaway container), login (`App.HarnessLogin`), default; image, legacy, stale tasks |
| `atl harness add <name>` | `App.CheckManagedImage` (refuses sandbox off, no workspace, `[sandbox] image`: "user-managed image"), `App.MigrateHarnesses`, `App.EnableHarness`, rebuild unless the image has it and is the own one, login (terminal) or `Next:`, offer default, offer `App.RestartTask` of `App.StaleTasks` (terminal) or print `atl restart --stale` |
| `atl harness rm <name> [--yes]` | `App.CheckManagedImage`, `App.MigrateHarnesses`, `App.CheckRemovable` (last one refused), `App.HarnessSessions`: live → refused; stopped with a conversation → listed, needs `--yes` or a terminal yes; `App.DisableHarness` (clears the default), `App.BuildImageAsEnabled`, offer restart |
| `atl harness login <name> [--paste]` | `atl token`'s flows (`checkTokenImage`: the image has the binary); `atl token` stays as the older name |
| `atl harness config <name> [model=X] [env.KEY=VAL]... [--arg=A]... [--unset model\|args\|env\|env.KEY]...` | no settings: `App.HarnessSettings` shown; else `App.SetHarnessSettings` (`harness.CheckSettings`: no secrets, none of atl's variables or conversation options; the table: enabled, or migrated in legacy, or added for a custom image / sandbox off when installed; `workspace.SetHarnessSettings` keeps the rest of the file). No rebuild. When the workspace does not load for a refused setting (`workspace.SettingsError`), the file as it is (`workspace.UncheckedSettings`, then `workspace.SetHarnessSettings`), without the app |
| `atl harness default [<name>\|--unset]` | `App.SetDefaultHarness`; warns when `$ATL_HARNESS` from the environment overrides it, and when the harness is not enabled; no argument shows it |
| `atl harness update` | `App.CheckHarnessEdit`, the versions before (`App.HarnessReport`), `App.UpdateHarnesses` (`App.BuildImage`, with `Update` when Claude Code is planned: `CLAUDE_REFRESH`; agy's current version; then `App.CleanImages`), the versions after; the same versions and image ID: "no new release", done; else offer restart as add does |
| `atl workspace new <name> [--repos DIR] [--mount PATH]... [--image IMAGE] [--agents LIST] [--harness NAME]` | creates the workspace (`--agents` → `[harnesses.*]`; `state/agents` no longer used), prints the next steps (build the image, logins); the TUI's selector does the same step by step, then a setup checklist (docs/workspaces.md) |

`atl ls --json` → array of:
```json
{"id":1,"slug":"fix-login","title":"Fix login","description":"","status":"active","project":"shop",
 "branch":"atl/fix-login","port_offset":100,"task_dir":"/home/u/tasks/fix-login",
 "repos":[{"name":"api","mode":"rw","path":"/home/u/tasks/fix-login/api"}],
 "sessions":[{"id":3,"claude_session_id":"…","state":"waiting","tmux_target":"@4","last_event_at":"RFC3339"}],
 "created_at":"RFC3339","updated_at":"RFC3339"}
```

## 5. TUI (`internal/tui`)

- Left pane: tasks grouped under status headers (backlog, active, review, done, cancelled; done/cancelled collapsed
  to last 10). Task row = session-state dot (waiting > running > idle > stopped), the task TITLE only (the slug is in
  the right pane; blank title → slug), truncated to the pane width, then `*` if an open task has uncommitted changes
  (kept when the title is truncated).
- Right pane: title, slug, project, branch, port offset, task dir; repos (`rw`/`ro`, dirty `*`); sessions
  (`<window name>  <state>  <age since last_event_at>`, the harness named when not Claude Code), waiting rendered highlighted (bold + accent colour); then the
  notes area filling the remaining height (≥3 lines; details are cut first on short terminals): `TaskView.Notes` from
  `App.Get`, sanitised, wrapped, from the top, "… N more line(s)" when cut, "(no notes — press m to write)" when empty.
- Notes editor (`m`, refused while the task is busy): `GetNotes` then a bubbles/textarea in the notes area, prefilled,
  cursor at the top; all keys go to it. Until the text arrives the TUI is in `modeNotesLoading`: every key is swallowed
  (a multi-rune burst like "mjs" must not run j/s), esc cancels (the late result is dropped; the task stays busy until it
  returns), ctrl-c cancels and quits; a load error returns to normal mode with the error. ctrl+s → `SetNotes(text, base)` (CAS against the text it started from; task busy
  while saving); success leaves edit mode (stays if the user typed during the save). Conflict
  (`*model.NotesConflictError`) keeps the editor and the user's text, shows the keys on the status/help line; base becomes
  the reported current text, so a second ctrl+s overwrites; ctrl+r reloads (drops the edits). esc leaves (asks "discard?
  y/n" if unsaved); ctrl+c with unsaved changes asks before quitting (help: "y quit atl"). Unsaved = the value differs from
  the text the save in flight sends (while saving) or from the loaded/last saved text: esc/ctrl+c during a save with no
  newer edits leave at once (the save goes on; a later failure says the text was not saved); with newer edits the question
  is about those only. A pending question takes every key and is only cleared by its answer or by closing the editor: a
  save result or ctrl+r reload arriving meanwhile never closes the editor under it (no key leaks into normal mode).
  The textarea's sanitiser turns tabs into 4 spaces and drops U+FFFD (and other control chars), and it can't be replaced:
  saving from the TUI rewrites every tab in the text as 4 spaces and drops U+FFFD (documented; opening notes that
  contain either shows a hint in the status line; leaving unchanged saves nothing). `atl notes --set` keeps them. The editor is bound to its task id (the details pane
  shows that task while editing, whatever the selection/list does); resize refits it; narrow terminals show the details
  pane full width while editing.
- Repo picker (new-task form and `a`): list of `App.AvailableRepos`, type to filter, space cycles none→rw→ro (on a repo already in the task: only ro, toggling an upgrade to rw), enter confirms, esc clears filter then cancels; project repos preselected.
- Keys: `n` new (form: title, project, repos via picker, description, backlog toggle), `enter` open (`App.OpenOrChoose`;
  attach cmd → tea.ExecProcess; choices → session picker), `s` new session, `r` resume, `d` done / `c` cancel (close), `p` pr, `D` diff (ExecProcess `$PAGER`), `1-5` set status (`AllStatuses` order; `PlanStatus`, a confirm dialog when it stops or deletes anything, with a
  "Delete these changes" tick box when the close loses work, then `ChangeStatus` in the background: its steps and warnings
  (`app.WithOut`), then how it ended, in the details pane), `a` add or remove repos of the selected task (picker; space cycles),
  `m` notes editor (below), `t` rename (single-line input prefilled with the title: enter → `App.Rename` (async, task busy),
  esc cancels; empty/too long → error shown, input stays open; CharLimit = model.MaxTitleLen; submitted as prefilled (the
  input's value right after SetValue, i.e. a legacy over-long title as cut by CharLimit) or normalising to the current
  title → nothing saved),
  `/` filter (substring on slug/title), `j/k`/arrows (ctrl+p/n, pgup/pgdown, home/end) move, `q`/ctrl-c quit.
- Session picker (`enter` on a task with openable sessions: live, or resumable as `App.OpenOrChoose` offers them; closed tasks offer
  no past sessions): row 0 "New session" (`App.OpenNew`), then `App.OpenOrChoose` order; the cursor starts on the newest `LastEventAt` (live or
  past; first in list order on a tie); row =
  state, age, title (transcript: newest `custom-title`, else newest `ai-title`/`summary`, else first user prompt, else window
  name; head+tail 1 MiB of a large transcript), window name and last prompt if they fit. ↑/↓ (ctrl+p/n, j/k, shift+tab/tab, pgup/pgdown,
  home/end) move, enter → `App.OpenSession` / `App.OpenNew` then ExecProcess, esc cancels. Same look as the repo picker.
- Harness picker (`App.AskHarness`: a new session with two or more ready harnesses is a `*harness.ChoiceError`): the
  ready ones, the default preselected, those not ready greyed out (a default not ready: shown there, nothing preselected,
  the picker opens even for one ready harness: `ChoiceError.Unavailable`); enter retries the action with the pick; saves
  nothing.
  `H`, the Harnesses screen (`App.HarnessReport`, versions asked second, kept meanwhile only for the same image ID):
  `a`/`x`/`l`/`u` run `atl harness add/rm/login/update`, `b` `atl image build` on the terminal (`a`/`x`/`u`/`b` refused
  first by `App.CheckManagedImage`), `c` a settings form (model, args and env lines, `App.SetHarnessSettings`), `d` sets/unsets the default,
  `S` restarts the stale tasks (one: `S`'s dialog; several: `atl restart --stale`). docs/harness.md.
- Ticks: reload from DB every 1s (`App.List`; the selected task's details via `App.Peek`, store only, at most every 3s;
  its repos' dirty/missing state via `App.Get` on selection, reload and after each `App.DirtyTasks` check, every 5s);
  `App.Recover` every 5s. Errors shown in a status line, never crash.
- Model logic (update/selection/grouping/filter) unit-tested without a terminal.
- Look (charm v2: bubbletea, bubbles, lipgloss): `theme.go` holds every style, light and dark variants picked from
  `tea.BackgroundColorMsg` (session-state colours from `internal/palette`, shared with `atl statusline`). Top bar
  (workspace, session counts of open tasks); list and details in rounded boxes (`layout` decides sizes; `listHeight` is
  the list box's inside), the focused one in the primary colour; the new-task form, pickers, the status dialog and the `?` key
  reference are boxes composited over the dimmed screen (`composite`), the status and help lines stay live. A spinner
  ticks only while operations run. Pastes (`tea.PasteMsg`) go to the input that has the keyboard, never to normal mode.

## 6. Milestone ownership

| M | owns | notes |
|---|---|---|
| M1 | `go.mod`, `cmd/atl/main.go` (stub), `internal/model`, `internal/config`, `internal/store`, `.gitignore` | |
| M2 | `internal/gitx` | tests build temp repos |
| M3 | `internal/tmux`, `internal/app/app.go`, `internal/app/session.go`, `internal/app/recover.go` | Recover implemented here (Resume needs it) |
| M4 | `internal/hook`, `internal/gen` | |
| M5 | `internal/cli`, `internal/project/project.go` (Load/List), `internal/app/task.go`, `internal/app/doctor.go`, `cmd/atl/main.go` | |
| M6 | `internal/tui` | |
| M7 | `internal/project/scripts.go`, `internal/app/diff.go`, `internal/app/pr.go`, edits to `task.go`/`session.go` for scripts + env | |
| M8 | recovery startup wiring in cli/tui, `test/e2e.sh`, `test/stubs/*` | |

## 7. atelier assistant (follow-up feature)

One Claude Code session for atelier operations (not repo work): "what's the status of X?", "add repo Y to X".
User decisions: ONE assistant for all tasks; reads freely, ASKS before any mutating action; never edits repos.

Part A — data the assistant reads:
- Migration v3: `sessions.transcript_path TEXT NOT NULL DEFAULT ''`. Hook input gains `transcript_path`; SessionStart
  (all sources) stores it; any other event fills it if the row's value is empty. Targeted updates only.
- Migration v3 also: `task_notes(id INTEGER PK, task_id FK ON DELETE CASCADE, body TEXT, author TEXT CHECK IN ('user','assistant'), created_at INTEGER)`.
  Superseded by migration v5 (below); the table is kept but no longer used.
- `atl show <task> [--json]`: task fields, task dir, repos (mode, path, dirty, commits ahead of base, last commit sha/subject/date,
  pushed = local ref refs/remotes/origin/atl/<slug> exists — no network), sessions (state, last_event_at, claude id,
  transcript_path, title from the transcript or ""), notes (the notes text; JSON `"notes": "<text>"`, never null).
- `atl transcript <task> [--session ID] [--tail N=20]`: condensed last N user/assistant text turns from the transcript JSONL
  (tool calls/results summarised as one line or skipped); default = most recent session with a transcript.
- Notes (migration v5, replacing the dated list): ONE free-form text per task, `tasks.notes TEXT NOT NULL DEFAULT ''`.
  v5 folds task_notes rows into it, oldest first (created_at, id), one `- YYYY-MM-DD [author] body` line each (local date,
  newlines in a body kept); its UPDATE only fills empty notes (idempotent); task_notes is kept.
  Store: `GetNotes(id)`, `SetNotes(id, author, text, base) (stored, error)` (CAS in a BEGIN IMMEDIATE tx; mismatch →
  `*model.NotesConflictError{Current}`, `errors.Is(err, model.ErrNotesConflict)`), `ReplaceNotes(id, author, text)` (no compare),
  `AppendNote(id, author, body) (line, error)` (atomic; adds "\n" first unless empty or already newline-terminated).
  Text is stored as `model.SanitizeNotes` (invalid UTF-8 → U+FFFD, \r\n/\r → \n, control chars except \n \t dropped,
  trailing whitespace trimmed); writes over `model.MaxNotesLen` (64 KiB) → `model.ErrNotesTooLarge`. App: `Notes`, `SetNotes`,
  `ReplaceNotes`, `AppendNote`; `TaskView.Notes` (Get), `TaskDetail.Notes`.
  Who wrote what (migration v7): each write that changes the notes does, in its tx, `INSERT OR IGNORE` into
  `notes_line_authors` (task, sha256 of the line's frozen canonical form `canonLineV1`, k for its k-th copy, author, at) for
  each non-blank line (an append: only the copies it adds): first writer wins, rows never change or go (only with the task). v7
  records the lines it finds, raw and as sanitising splits them, as `unknown`. Cap: 10000 rows per (task, author); past it the
  author's new lines blame `unknown`, and while another author is past it the user's whole-text writes record nothing.
  Authors: `user` (host CLI, TUI), `agent` (task gate, forced), `assistant` (assistant gate, forced). `NotesBlame(id)
  []model.BlamedLine`: each line with its row's author/at (matched by count, not position), `unknown` if none, `Blank` for
  lines blank in canonical form.
- `atl note <task> <text...> [--author user|assistant|agent]` appends; `atl notes <task>` prints; `atl notes <task> --set` replaces
  from stdin (empty → error unless `--clear`); `atl notes <task> --clear` clears. TUI: notes area under the details, `m` edits in place (§5).

Part B — the assistant:
- Dir `$XDG_DATA_HOME/atelier/assistant/` with generated `CLAUDE.md` (role, atl command
  reference, how to answer status questions: `atl show --json`, `atl transcript`, notes, read-only git in worktrees; always
  confirm before mutating; suggest saving a note after status discussions) and `.claude/settings.json`:
  `permissions.defaultMode = "default"`, allow read-only `atl ls/show/transcript/repos`, ask for
  mutating atl commands (rules in `Bash(atl x *)` form; incl. `note`, `notes`, `status`, `rename` — never in allow). Every allow
  rule names a command that is read-only whatever its arguments; `atl notes` is not (`--set`, `--clear`), and a pattern can't reliably
  separate `atl notes X` from `atl notes X --set` (quotes, `--set=true`, spacing, flag order), so all of `atl notes` is in
  ask and the assistant reads notes with `atl show <task> --notes` (allowed via `atl show`). Ask beats allow, also a
  user's global allow. PreToolUse hook `atl hook AssistantGuard` blocks Edit/Write/MultiEdit/NotebookEdit outside the
  assistant dir. No state-tracking hooks (the assistant is not a task session; untagged window → ignored by Recover).
- tmux session `atl_assistant` (underscore cannot collide with task slugs), window `assistant`, untagged (Recover ignores it).
  Launch `claude --continue` only if a previous conversation exists for the assistant dir
  (`$CLAUDE_CONFIG_DIR|~/.claude/projects/<dir, non-alnum→'-'>/*.jsonl`), else `claude`. Launch is serialised by a flock;
  a missing/dead assistant window is relaunched.
- `atl assistant` (no arguments) / TUI key `A`: tied to no task. No initial prompt; an existing session is NEVER typed into
  (could answer a permission prompt), just attached.
- Project `permissions.deny` covers common repo mutators (git commit/push/checkout/reset/…, sed -i, rm, mv, cp, tee); Bash/MCP
  cannot be fully sandboxed — the Edit/Write guard + deny rules + CLAUDE.md cover the common cases.
