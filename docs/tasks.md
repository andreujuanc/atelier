# Tasks and sessions

## Slugs

`atl new` derives the slug from the title: lowercase, each run of characters outside
`a-z0-9` becomes `-`, at most 40 characters (`task` if empty). If taken, it becomes
`<slug>-2`, `<slug>-3`, … A slug is taken when:

- a task of the workspace has it (open or closed);
- something exists at `$ATL_TASKS/<slug>` (left alone);
- branch `atl/<slug>` or `atl/<slug>/…` exists, locally or under `origin/`, in the
  canonical clone of one of the task's rw repos. atl never takes over a branch it did not
  create.

The slug never changes, also after `atl rename`. `atl repo add` of an rw repo whose clone already
has `atl/<slug>` (or `atl/<slug>/…`), locally or under `origin/`, fails and keeps that branch.
One exception: what an `atl repo add` of that repo killed before it recorded the repo left behind
(a worktree of the clone at `<task dir>/<repo>`, on `atl/<slug>`, with no uncommitted changes
and no commit that another branch or remote-tracking ref lacks) is removed, worktree and
branch, and the add goes on. If that worktree holds work, the add fails and keeps it.

Titles: trimmed, spaces collapsed, at most 200 characters, no control characters.
`atl rename` (TUI `t`) changes only the title and rewrites the task's `CLAUDE.md` (and
`AGENTS.md`, if atl wrote one). It, `atl repo add` and `atl repo rm` rewrite these files only where they
are: a deleted one is not made again until the next session starts.

## Opening sessions

TUI `enter`:

- no openable session: starts a new one and attaches;
- otherwise a picker: "New session", then live sessions, then resumable past ones, newest
  first. The most recent is highlighted, so `enter` continues it.

A past session is offered only if its transcript still exists in Claude's project dir for
the task dir (so a `claude` you ran in a subdirectory is not offered). Closed tasks offer no
past sessions. A live session is attached to, never resumed over; a past one is resumed with
`claude --resume <id>`. A conversation you `/resume` inside a session's Claude is that
session's from then on: the past session it was of is no longer offered.

If the open finishes after you moved on (editor, form, filter), atl does not steal your
keys: the status line says "ready — press enter again".

`atl open <task>` with no flags: attach if a window is live, else resume stopped sessions,
else start a new one. `--session ID` opens that session (as the picker would); `--new`
starts a new one. They are mutually exclusive.

A task is listed while `atl new` still checks out its worktrees. Opening or closing it then waits
until they are there, up to 30 s, and after that fails: try again.

## Crash recovery

Every `atl` command (except `hook`, `statusline`, `doctor`) marks sessions whose tmux window
is gone as `stopped`; the TUI does so every few seconds. In a sandboxed task, atl also ends
what that session left running in the container. `atl resume <task>` (TUI `r`) relaunches
stopped sessions with `claude --resume`.

## Notes

One free-form text per task, shown under the task's details in the TUI. Agents and the
assistant append with `atl note`; you edit with `m`. A note from a task session is tagged
`[agent]`, whatever `--author` says, and atl records who wrote each line (you, an agent or the
assistant) apart from the text, so a `[user]` tag an agent writes does not make it yours.

Editor keys:

| key | action |
|---|---|
| `ctrl+s` | save and leave. If the notes changed meanwhile (an agent ran `atl note`), the editor stays open: `ctrl+s` again overwrites, `ctrl+r` reloads theirs |
| `esc` | leave (asks before discarding unsaved changes) |
| `ctrl+r` | reload the stored text, dropping your edits |

The TUI editor turns tabs into 4 spaces; `atl notes --set` keeps them.

CLI:

```sh
atl note <task> waiting on design review   # appends "- YYYY-MM-DD [user] waiting on design review"
atl notes <task>                           # print
atl notes <task> --set < notes.md          # replace; an empty stdin is an error
atl notes <task> --clear                   # clear
atl show <task> --notes                    # print (read-only spelling)
```

Limits: 64 KiB; control characters other than newline and tab are dropped. Notes work on
closed tasks.

## Status

A task's status is one of backlog, active, review, done and cancelled. `atl status <task>
<status> [--yes] [--force]` (TUI `1`–`5`, `d` done, `c` cancel) changes it. Done and
cancelled are closed; moving a task to one of them closes it.

| change | what atl does |
|---|---|
| active ↔ review, backlog → active or review, done ↔ cancelled | only the status changes |
| active or review → backlog | ends its sessions (they can be resumed) and removes what it has on Docker; its worktrees, branch and task dir stay |
| open → done or cancelled (close) | deletes all of the task but its record and its sessions' transcripts (below) |
| done or cancelled → open (reopen) | makes the task anew (below) |

Starting a session in a backlog task moves it to active. The assistant changes no task's
status: its gate refuses `atl status`, it cannot start a session in a backlog task, and its
`atl pr` leaves the status as it is.

atl first shows what the change stops or deletes, and asks to confirm when it stops or
deletes anything: a close always, a move to backlog when sessions or containers run. The CLI
prints it on stderr and asks there; with stdin not a terminal it needs `--yes`. Declined,
nothing changes and `atl status` exits 1. The TUI asks in a dialog (`enter` confirms, `esc`
declines; if you pressed other keys before it opened, the first `enter` only says so and the
next confirms); the change then runs in the background, its steps and warnings, then how it
ended, shown in the task's details pane, and the task takes no other change meanwhile.

## Suspending and freeing disk

A task you will not work on for a while (any but a closed one) can give back what it holds
and keep its status ([resources.md](resources.md)):

- `atl suspend <task> [--yes]` (monitor `M`, then `s`) ends its sessions (resumable) and stops
  its container and the containers it created (kept). Its volumes, worktrees and images stay,
  and its tmux session is not killed: your other windows in it stay.
- `atl res free <task> [--volumes] [--yes]` (monitor `f`) suspends it if anything runs, then
  removes its containers (what was installed in them goes). `--volumes` (in the TUI, the
  dialog's box) also removes its volumes, with their data.

Both ask as a move to backlog does: when something runs, listing what ending it loses (`free`
also when it removes something); off a terminal they need `--yes`. `atl resume <task>` (TUI
`r`) brings the sessions back: in the same container after a suspend, in a new one from the
image after a free. Moving to backlog does more: it also removes the volumes, networks and
built images and kills the task's tmux session. The TUI shows `suspended` or `freed` in the
task's Resources line.

## Closing

A close shows the sessions it ends, that it removes the task's Docker containers, volumes,
networks and images (what carries its Docker tag `atelier.task=<id>`), and a line per rw repo
with what deleting its worktree and branch loses, as counts:

```
api   12 uncommitted files · 3 unpushed commits
web   nothing uncommitted or unpushed
```

Uncommitted files are the worktree's files with changes, untracked ones included; files git
ignores are not counted (they go with the worktree). Unpushed commits are the commits of
`atl/<slug>` no other branch or remote-tracking ref has (local refs only; no fetch), and those
only the worktree's HEAD reaches (detached HEAD, rebase in progress), and in each checked-out
submodule those of its HEAD and branches that neither its remote-tracking refs nor the commit
the worktree records for it reach. If any repo loses something, the close needs `--force` (TUI: tick
`[ ] Delete these changes`).

Then, in this order: the task's sessions are stopped; what each repo loses is counted again
(work that appeared since the confirmation stops the close, and nothing is deleted: `atl
resume` resumes the sessions); what the task has on Docker is removed; each rw worktree is
removed and `atl/<slug>` deleted; the task dir goes, with what atl generated there; the
task's Claude dir is emptied but for its transcripts, and its Antigravity dir but for its
conversation logs (kept whole when atl cannot tell its conversations); its port offset is
free again; the status is set last, and then the sessions are ended.

A worktree git cannot check (not a directory, no `.git`, its registration lost, another
repo's) stops the close, even with `--force`, naming the repo and its path; an empty
directory with no `.git` (what a close killed while it deleted the worktree leaves)
counts as gone, and the close removes it. A repo whose clone is gone from the repos directory
stops the close too while its worktree is there; with both gone it has nothing to lose, and is
skipped. Any failure
(Docker not answering, say) leaves the task with the status it had; run the same command
again and it goes on from where it stopped.

The task's Claude dir keeps its transcripts after closing; delete
`<workspace>/run/claude/<hash>` yourself when no longer needed.

## Reopening

Setting a done or cancelled task to `backlog`, `active` or `review` makes it anew: each rw
repo gets a new `atl/<slug>` from the repo's base (a repo with no origin is not fetched and
starts from a local branch, see [git.md](git.md#repos-with-no-origin)), the task dir,
`CLAUDE.md` and settings come back, and the task gets a free port offset. Its next session
starts a new container. Nothing is resumed automatically. A worktree or branch a reopen
killed part way left is taken over. If a step fails, the task stays closed and what was made
is removed.

## Removing a repo

`atl repo rm <task> <repo>... [--yes] [--force] [--force-restart]` (TUI `a`) is the reverse of
`atl repo add`, on open tasks only. An ro repo just leaves the task. An rw repo has its worktree
deleted and `atl/<slug>` deleted there, as a close does. Then `CLAUDE.md` (and, as far as atl
wrote them, `AGENTS.md` and the `.atl-ro` links) is rewritten without it, and its row goes last.

- Removing an rw repo asks first, as `atl status` does for a close: atl shows a line per rw
  repo with its uncommitted files and unpushed commits, counted the same way, and asks on
  stderr (a no removes nothing, exit 1). `--yes` does not ask; off a terminal it is needed.
- Deleting uncommitted changes or unpushed commits needs `--force`, and deletes only what was
  shown: if the count is higher once the sessions are stopped, nothing is removed. A worktree
  git cannot check (a leftover with no `.git` and files in it, say) refuses the removal, as it
  does a close (an empty one counts as gone and is removed),
  naming its repo and path: `atl repair` it if git lost its registration, else move what you
  need out of it and delete it, then run it again.
- A task keeps at least one repo (`atl new` makes none without): removing its last one is
  refused; close the task instead.
- Live sessions are restarted around it, as for `atl repo add` (sandboxed: their container keeps
  its mounts; ro: the agent got it at launch). The new container is made without the repo.
- Killed part way, `atl repo rm` again finishes it: the row stays until the end, a worktree
  already gone is only pruned, a branch already gone skipped. `atl repo add` of the repo works
  again afterwards, unless `origin` has `atl/<slug>` (pushed): add never takes over a branch.

TUI: in the `a` picker, `space` cycles a task repo keep → rw (ro only: the upgrade) →
remove → keep; a repo not in the task none → rw → ro → none. Typing filters, task repos
included. `enter` asks first when an rw repo goes, before anything changes: the status dialog's way,
the counts per rw repo and `enter` to confirm (`esc` changes nothing); when that deletes work,
tick `[ ] Delete these changes` with `space` first. Only ro repos going: no question. Then it
adds and upgrades, then removes (one `atl repo rm`); a failed add removes nothing. Removing
every repo is refused there, unless another is added.

## show and transcript

`atl show` never touches the network: "pushed" means `origin/atl/<slug>` exists locally (as
of your last push or fetch). `--json` is a stable snake_case object (see
`internal/cli/info.go`).

`atl transcript` condenses a session's Claude Code transcript to user/assistant text; tool
calls become one-line `[tool: Name] …` summaries, tool results are skipped. `--tail N` (default
20, 0 = all). Without `--session` it reads the newest session that has one recorded, of
either harness. For an Antigravity session it reads the transcript of the session's current
conversation (found by its id, as [learning.md](learning.md#antigravity-sessions) describes;
not the conversations it left with `/clear`): what you typed (without agy's own blocks) and
the model's replies, its tool calls as the same summaries; tool runs, system messages and
errors are skipped. Like `atl learn`, it reads only as far as `transcript_full.jsonl` holds.
