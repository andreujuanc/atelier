# atelier — task studio for parallel Claude Code work

## Your role
You are the ORCHESTRATOR. Keep your own context small.
- You do NOT write implementation code yourself.
- Phase 0: write docs/PLAN.md (package layout, data model, interfaces between packages, CLI surface). Stop and show me PLAN.md before Phase 1.
- Phase 1+: for each milestone below, spawn ONE subagent (Task tool) with a self-contained brief:
  goal, files it owns, interfaces from PLAN.md it must respect, acceptance criteria.
  Subagents don't share your context — the brief must contain everything they need.
- Each implementer subagent must: write code + tests, run `go build ./... && go test ./...`, and reply with a ≤10-line summary (files touched, decisions, open issues). No code in the reply.
- After each milestone, spawn a REVIEWER subagent: review the diff against this spec and PLAN.md, report problems only. If problems, spawn a fix subagent.
- Keep docs/PROGRESS.md updated after every milestone (done / in progress / decisions). If you crash or restart, resume from PROGRESS.md.
- Commit after each milestone that passes review.

## What it is
A terminal tool that groups Claude Code sessions by task. Each task has its own git worktrees across one or more repos. No web UI, no browser, no custom chat rendering — the real Claude Code TUI runs inside tmux; atelier only orchestrates and tracks state.

## Stack
- Go, single static binary `atl`
- TUI: Bubble Tea + Lip Gloss
- SQLite via modernc.org/sqlite (no cgo)
- Shells out to: git, tmux, claude, gh

## Concepts
- Repo: a canonical clone in $ATL_REPOS/<name> (the workspace's repos dir; no default, it must be set). Never edited directly.
- Project: named group of repos, env and image. Config: <workspace>/config/projects/<name>.toml
- Task: title, slug, status (backlog | active | review | done | cancelled), project, repos each with mode rw|ro, branch name `atl/<slug>`, port offset, created/updated.
- Session: belongs to a task. claude_session_id, tmux target, state (running | waiting | idle | ended | stopped), last_event_at.

## Filesystem
atl's commands run in a workspace (`$ATL_WORKSPACE`, docs/workspaces.md); `<workspace>` below is its dir.
- Task dir: $ATL_TASKS (default <workspace>/tasks)/<slug>/
- rw repo → a worktree of $ATL_REPOS/<repo> at <taskdir>/<repo> on a new branch `atl/<slug>` from the task's base branch (docs/git.md). atl registers the worktree itself, not with `git worktree add` (gitx addWorktree says why)
- ro repo → NOT a worktree; passed to claude via `--add-dir $ATL_REPOS/<repo>`
- atelier generates <taskdir>/CLAUDE.md: task title, description, list of repos with paths and rw/ro mode, port offset.
- atelier generates <taskdir>/.claude/settings.json with hooks (below).
- DB: <workspace>/data/atelier.db

## Claude Code hooks (state tracking)
Every hook runs `atl hook <event>`, which reads the hook JSON from stdin (session_id, cwd, hook_event_name, tool input when present) and updates the DB:
- SessionStart → create/attach session row, state=idle, store session_id
- UserPromptSubmit → running
- Notification → waiting (needs my input) only for a permission prompt (notification_type `permission_prompt`; without a type, a message that mentions permission), until any tool call (PostToolUse / PostToolUseFailure); other notifications leave the state as it is
- PermissionRequest → waiting until the agent that asked (main agent or a subagent) runs a tool again (PostToolUse / PostToolUseFailure); tools of other agents leave it waiting
- Stop, StopFailure (API error), Interrupt (Esc; Claude Code 2.1.335 or later) → idle (turn finished)
- SessionEnd → ended, for a live session of the Claude atl last launched for it (`ATL_LAUNCH`); a session atl stopped or ended itself, or launched again since, keeps its state (its old Claude, killed, ending late)
- Every event but SessionStart changes the state of such a session only: one atl stopped or ended itself, or launched again since, keeps its state (its old Claude, finishing a turn late); only a SessionStart (its resume) makes it live again. A row the hooks made for a Claude atl did not launch is the exception: Recover ends it once stale, and its next event sets it live again
- PreToolUse on Edit|Write|MultiEdit|NotebookEdit → block (exit code 2 + message) if the target path is inside any ro repo path. This enforces read-only.
`atl hook` must be fast (<50ms), never block on errors except the ro guard, and log failures to <workspace>/state/hook.log.

## Sessions / tmux
- One tmux session per task: `atl-<slug>`. One tmux window per Claude session.
- New session: window runs `claude` in <taskdir> with `--add-dir` for each ro repo. By default it runs in the task's own Docker container (`docker exec`; README "Sandbox"); `ATL_SANDBOX=off` runs it next to atl (a way out, going away).
- Resume: window runs `claude --resume <claude_session_id>` with the same flags.
- Attach: if inside tmux → switch-client, else → attach.

## Projects / ports
- Project toml: repos list (default modes), env, image.
- Each task gets a unique port offset (0, 100, 200...). Exported to sessions and written into CLAUDE.md as ATL_PORT_OFFSET so docker compose files can use ${ATL_PORT_OFFSET}.

## Crash recovery
On any atl start: sessions whose tmux window no longer exists → state=stopped. `atl resume <task>` recreates the tmux session and resumes every non-ended session with `claude --resume`.

## CLI (every TUI action must also exist as CLI, for scripting from sway/fuzzel)
atl new <title> --project P [--repo name:rw|ro ...] [--backlog]
atl repo add <task> <repo>[:rw|ro]...    # add repos to an open task
atl repo rm <task> <repo>... [--yes] [--force]   # remove repos; rw: delete worktree and branch (shows uncommitted files and unpushed commits as counts and asks; deleting them needs --force)
atl ls [--status S] [--json]
atl open <task>            # ensure tmux session, attach
atl session <task>         # new Claude session in task
atl resume <task>
atl repair <task>          # register worktrees again whose git registration was lost
atl status <task> <status> [--yes] [--force]   # backlog: end sessions, remove Docker objects; done/cancelled (close): delete worktrees, branch, task dir, Docker objects (uncommitted or unpushed work only with --force); out of done/cancelled: anew from the base
atl suspend <task> [--yes]     # end sessions (resumable), stop containers (kept); status unchanged
atl res [ls|free|stop|start|rm|prune|logs|shell] ...   # what each task holds on Docker and on disk; free a task's disk, prune what finished tasks left (docs/resources.md)
atl diff <task>            # git diff per rw repo, paged
atl pr <task>              # gh pr create per rw repo that has commits; status → review
atl hook <event>           # internal
atl doctor                 # check git, tmux, claude, gh, dirs, DB

## TUI (`atl` with no args)
- Left: tasks grouped by status. Right: selected task's repos (rw/ro, dirty?) and sessions with state + age.
- Highlight sessions in `waiting` state.
- Keys: n new, enter open, s new session, r resume, a add or remove repos (picker: space cycles), d close as done, c close as cancelled, p pr, D diff, M monitor (resources: suspend, free disk, prune), 1-5 set status, / filter, q quit.
- Refresh from DB every 1s (hooks write there).

## Milestones
M1 models + SQLite store + migrations
M2 git worktree management
M3 tmux + session launch/resume/attach
M4 hook command, state machine, ro guard, CLAUDE.md + settings.json generation
M5 CLI
M6 TUI
M7 projects, scripts, port offsets, diff, pr
M8 crash recovery + an end-to-end test script that builds fake repos in a temp dir and exercises new → session → done (claude/gh/agy mocked with stub scripts on PATH)

## Non-goals
Web UI, custom chat rendering, agents other than Claude Code and Google's Antigravity CLI (docs/harness.md), sway integration (later, via CLI).
