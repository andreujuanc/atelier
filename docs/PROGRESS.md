# atelier — progress

Resume point for the orchestrator. Spec: `SPEC.md`. Plan: `docs/PLAN.md`.

## Status

| Milestone | State |
|---|---|
| Phase 0 — PLAN.md | done, approved 2026-11-04 with 5 changes (applied) |
| M1 models + store + migrations | done (reviewed, 1 fix round) |
| M2 git worktree management | done (reviewed, 1 fix round) |
| M3 tmux + session launch/resume/attach | done (reviewed, 1 fix round) |
| M4 hook, state machine, ro guard, CLAUDE.md/settings.json | done (reviewed, 2 fix rounds + guard re-review) |
| M5 CLI | done (reviewed, 1 fix round) |
| M6 TUI | done (reviewed, 1 fix round) |
| M7 projects, scripts, ports, diff, pr | done (approved + 1 fix round) |
| M8 crash recovery + e2e | done (reviewed, 1 fix round) |

## Decisions

- Module path `github.com/andreujuanc/atelier`; cobra for CLI (interspersed flags), BurntSushi/toml, bubbletea v1.
- tmux windows tagged with `@atl_session=<instance token>:<sessions.id>` (token: random per database, `instance` table, migration v14; bare ids from older atl count only on the workspace's own default server); liveness checks use the tag (window ids get reused).
- Hook ↔ session mapping via `ATL_SESSION`/`ATL_TASK` env set on the tmux window; fallback by claude session id, then cwd.
- Extra `PostToolUse` hook clears `waiting` → `running` after a permission prompt is answered. (2026-12) `PermissionRequest` records the asking agent's prompt (migration v15, `session_prompts`); a `PostToolUse`/`PostToolUseFailure` of that agent answers it, and `waiting` ends only once no agent of the session has one open (parallel subagents).
- ro guard fails open on internal errors (spec: never block on errors except the guard itself).
- Worktrees created even for `--backlog` tasks; branches kept on done/cancel; task dir removed only if empty.
- Port offset = lowest free multiple of 100 among open (backlog/active/review) tasks.
- (user) New tasks: `git fetch origin` per rw repo (`--no-fetch` skips); branch from origin/<default>; that sha = base_commit.
- (user) atelier never pushes; `atl pr` skips unpushed branches with "push atl/<slug> first".
- (user) Notification → waiting only for permission prompts; idle notifications leave state.
- (user) doctor warns (not fails) if $ATL_REPOS missing (superseded 2026-12-02: the repos dir has no default and doctor fails it, see "Repos dir"). CLAUDE.md forbids modifying ro repos by any means incl. Bash.
- (M1) modernc.org/sqlite pinned v1.46.1 (last version supporting go 1.24). DSN `_pragma=` + `_txlock=immediate`.
- (M1) Extra API: AllSessionStates, ParseSessionState, Valid() on enums. UniqueSlug keeps ≤40 chars. Relative XDG_* ignored.
- (M1, open) NextPortOffset is not race-safe across concurrent `atl new`; M5 should allocate offset + insert in one store tx (e.g. retry, or CreateTask assigning offset).
- (M2) gitx: exported *gitx.Error (Args, Stderr, ExitCode, Err; Unwrap → ctx errors). GIT_OPTIONAL_LOCKS=0 everywhere; repo-local GIT_* env stripped. Diff returns nil on SIGPIPE/EPIPE.
- (M2→M5) NewTask must RevParse("refs/remotes/origin/"+base_branch) (PLAN updated). IsRepo false on git "dubious ownership" — app should surface rev-parse stderr in its error.
- (M3) Recover implemented in M3 (Resume needs it); M8 keeps startup wiring + e2e.
- (M3) needs tmux ≥ 3.2. Liveness = tagged window with ≥1 non-dead pane. Store gained MarkStoppedIfLive / ClaimStopped / SetSessionLaunch.
- (M3, known) tiny residual race Recover-vs-Resume; remain-on-exit dead windows are not killed on resume (M8 could kill dead tagged windows).
- (M4) hook latency ~5ms. stdin cap 64 MiB; oversized PreToolUse fails closed. Guard: kernel-style path walk (cleaned + uncleaned), ~ expansion, exact-key file_path/notebook_path.
- (M4) ATL_SESSION trusted for SessionStart only if row's claude id empty or source ∈ {clear,resume,compact}; nested `claude` (startup) gets its own row. compact doesn't change state.
- (M4) settings.json merged (user keys/hooks kept; atl* `hook <Event>` entries replaced), atomic write. Guard compares clone roots ignoring case (case-insensitive FS: casefold ext4, vfat/exFAT, CIFS); Unicode normalisation is not handled.
- (M5) NewTask inserts the row first (CreateTaskAutoPort: atomic slug+port), then worktrees/gen; full rollback incl. branches it created. Existing task dir on disk → error (not a new slug).
- (M5) doctor: Warn = OK&&Warn; tmux < 3.2 FAIL. Project TOML rejects unknown keys. Repo names .claude/CLAUDE.md/./.. rejected.
- (M5) Done/Cancel prune hand-deleted worktrees; tmux errors (other than not installed) abort unless --force.
- (M6) bubbletea v1.3.10 / lipgloss v1.1.0 / bubbles v0.21.0 (newer bubbles bumps go directive). Root `atl` runs TUI only on a TTY. TUI Backend interface + adapter over *app.App; App.Out → status line while running.
- (M6) q with ops in flight waits for them (second ctrl+c forces). D runs `atl diff <slug>` via ExecProcess. Titles are whitespace-collapsed at creation.
- (M7) Scripts: `sh -c` in worktree, own process group (SIGTERM then SIGKILL after 5s on cancel), stdin /dev/null, output streamed to App.Out prefixed. Env: inherited < project env < ATL_*; ATL_SESSION dropped.
- (M7) setup failure = warning; teardown failure aborts done/cancel unless --force. `atl pr` never pushes; exit 1 only if gh failed. gitx.Untracked added.
- (M7, fixed in M8) flaky TestResumeConcurrent ("resumed 4, want 3") under -race → duplicate window; M3 Resume/Recover race. Assigned to M8.
- (M8) Race fix: Recover's stale snapshot could stop a session relaunched by a concurrent Resume (window ids reused after server restart) → migration v2 `launch_seq` + MarkStoppedIfLaunch CAS.
- (M8) Startup Recover on every App command except hook/doctor (TUI recovers in Init + every 5s). Open attaches only if a live tagged window exists, else resume → new. Resume launches first, then kills stale same-tag windows.
- (M8) `test/e2e.sh` (+ stubs, Go wrapper test/e2e_test.go) covers new → session → hook states → ro guard → crash/resume → diff → pr (no push) → done/cancel. README.md added.

## All milestones complete. Branch `impl` (not merged to main).

## Follow-ups
| Item | State |
|---|---|
| Dockerfile (atl + claude + tmux + git + gh + ssh; build args USERNAME/UID/GID; tmux conf: no status, Ctrl-q detach) | done |
| Repo picker in TUI + add repo to existing task (`a`, `atl add`, `atl repos`) | done (reviewed, 1 fix round) |
| SessionEnd on container shutdown marks sessions `ended` (should be `stopped`, resumable) | todo |
| atelier assistant — Part A (transcript_path, notes, show, transcript) | done (reviewed, 1 fix round) |
| atelier assistant — Part B (assistant session, `atl assistant`, TUI `A`) | done (reviewed, 1 fix round) |
| done/cancel delete the local atl/<slug> branch when nothing would be lost (no own commits, or all pushed); keep + report otherwise | done (reviewed + safety nits fixed) |
| Base branch per task: auto (origin/dev → develop → default), production (:default), or explicit; migration v4 (old tasks = :default); TUI Base toggle (space/←/→) | done (reviewed, 1 fix round) |
| Task context injected at SessionStart (hookSpecificOutput.additionalContext: task, repos+base, ro warning, port, 5 latest notes) instead of CLAUDE.md | done (reviewed) |
| TUI list: status dot per task (waiting>running>idle>stopped) + `*` for dirty open tasks (App.DirtyTasks, 5s async) | done (reviewed + nits) |
| Dockerfile: UTF-8 + tmux 256/RGB (rendering artifacts) | done |
| `ATL_CONTEXT` env var: per-environment text appended to every task session's SessionStart context (sanitised, ≤1000 bytes, notes dropped first) | done |
| TUI `enter` asks instead of assuming: session picker (New session, live, resumable past sessions with transcript titles); `atl open --session ID` / `--new`; Store.ClaimFrom, tmux SelectWindow; `atl show` session titles | done |
| TUI list rows show the task title only (slug in the details pane; `/` still matches slug + title); `atl rename <task> <title...>` / TUI `t` (title only: slug, branch, tmux, dirs unchanged; model.NormalizeTitle, Store.UpdateTaskTitle, App.Rename rewrites an open task's CLAUDE.md); assistant: `atl rename` in ask + command reference | done |
| One notes text per task, edited in place in the TUI: migration v5 (`tasks.notes`, task_notes folded in as `- YYYY-MM-DD [author] body` lines, table kept); Store GetNotes/SetNotes (CAS)/ReplaceNotes/AppendNote, 64 KiB cap, SanitizeNotes; `atl note` appends, `atl notes` prints, `atl notes --set` replaces from stdin, `atl show --notes`; TUI notes area under the details + `m` textarea editor (ctrl+s CAS save, conflict → ctrl+s overwrite / ctrl+r reload, esc/quit ask if unsaved, bound to its task); SessionStart "Notes:" keeps the end; `atl show --json` notes → string; assistant: all of `atl notes` in ask, reads via `atl show --notes` | done |
| Review fixes (rename + notes): 200-rune title cap shared by `atl new`/`atl rename`/TUI inputs, `t` unchanged submit compares against the prefilled value; rename's CLAUDE.md rewrite never recreates a removed task dir (gen.RewriteClaudeMD, warning); notes editor: unsaved = beyond the save in flight, questions never closed under the user (no key leaks), `m` loading mode swallows keys (esc cancels), help says `y` quits on the quit question; TUI saves turn tabs into 4 spaces / drop U+FFFD (documented + status hint; the textarea sanitiser can't be replaced); `atl notes`: real terminal check for the stdin hint, task resolved before reading stdin, empty `--set` is an error, `--clear` added | done |
| Claude status line shows the task title: hidden `atl statusline` (stdin JSON → session id → task, else ATL_TASK / cwd via the hook's resolveTask; `● <title>`, dot in the TUI's state colour via internal/palette, 80 cols, silent on failure); task settings.json gains `statusLine` (user's own kept, atelier's updated in place; rewritten on every launch) | done (reviewed, 1 fix round: read-only DB open via store.OpenReadOnly, no migration, other schema versions print nothing; atelier's entry deferred to / removed for a global `statusLine` in `${CLAUDE_CONFIG_DIR:-~/.claude}/settings.json`, config.ClaudeConfigDir shared) |
| Adding a repo restarts live sessions: never added under sessions that would not see it (sandboxed: no new mount in a running container; ro: --add-dir at launch). `App.AddRepos` closes the windows, removes the container, adds, resumes the same conversations (`claude --resume`); refused with `BusyError` (nothing changed) while things run (session mid-turn; an idle session's background work in flight: subagents, shells, monitors, from the Stop hook's `background_tasks`, kept in `sessions.background`; container processes: Bash tool shells under a session's Claude, orphans under init, docker exec roots; `sandbox.ParseActivity`), unless forced. The add itself (`addRepoLocked`) still refuses under such sessions (`errRestartNeeded`), a guard should that ever fail. TUI `a`: "Restart needed" dialog lists what runs, re-checks every 2s and adds once idle, ticked "Force restart" + enter forces; `atl add` takes several repos and `--force-restart`; TUI checks via read-only `App.AddCheck` | done (adversarial review, 1 fix round: interrupt-safe after stop, read-only checks, validate+fetch before stop, task lock across the restart, fail closed on unknown sessions, newline-safe probe, container-based need with the sandbox off) |
| idea: Claude on the right pane of the TUI (tmux join-pane) instead of full-screen attach | idea (user wants it later) |
| optional: skip-fetch toggle in TUI new-task form / SSH ControlMaster (avoid a hardware-key touch per fetch) | idea |

- (follow-up) NewTaskOpts.ExactRepos for the picker; runSetup takes a repo filter; validRepoArg shared; store.ErrDuplicate; Backend gained ProjectRepos/AvailableRepos/AddRepo.
- (user, 2026-11-04) Assistant: one for all tasks; asks before mutating actions; never edits repos. Design in PLAN §7.
- (follow-up) Part A: migration v3 (sessions.transcript_path, task_notes); `atl show/transcript/note/notes`; TUI `m`. Transcript parser collapses injected entries, caps turns at 3000 runes.
- (follow-up) Branch cleanup: gitx.UniqueCommits (commits not reachable from any other local branch or remote-tracking ref; local refs only). Done/Cancel force-delete when 0, else keep + report.
- (follow-up) Assistant: never types into a live session (paste buffer + hint instead); `--continue` only if a conversation exists; flock-serialised launch; deny rules for common repo mutators. Known: TUI hint barely visible because attach starts immediately (could chain `display-message` into the attach cmd).
- (user) Team branches features from dev/develop, production patches from main → task base selection (PLAN §3 NewTask). PRs target each repo's base_branch.
- (user, 2026-11-04) Open picker: "ask instead of assuming". TUI enter → App.OpenOrChoose: no openable sessions → new session + attach; else picker (New session, live sessions, ended/stopped with claude id + existing transcript; live first, newest activity first). Live → select-window + attach; past → Store.ClaimFrom (CAS on the observed state, launch_seq+1) + `claude --resume`, failed launch restores ended/stopped; others untouched (`r` unchanged). Plain `atl open` unchanged; `--session`/`--new` mutually exclusive.
- (user) Session titles read from the transcript when the picker opens (no DB column): newest `{"type":"custom-title","customTitle"}` (/rename) wins over newest `{"type":"ai-title","aiTitle"}` / legacy `{"type":"summary"}` (formats checked against real transcripts: ai-title is re-appended often, also after a rename), else first user prompt, else window name. Only the first and last 1 MiB of a >2 MiB transcript are scanned. Rows with no recorded transcript path are kept (pre-v3 rows); a recorded but missing file is dropped.
- (user, 2026-11-04) Notes: ONE free-form text per task (the user read "note" in the TUI as a single note), edited in place under the details (`m` → bubbles/textarea; ctrl+s save, esc leave). Migration v5 adds `tasks.notes` and folds the dated task_notes rows into it (oldest first, `- YYYY-MM-DD [author] body`, local date); task_notes is kept, unused. `atl note` now appends such a line atomically (agents/assistant add without clobbering the user's text); saves from the TUI are a compare-and-set against the text the editor started from (conflict → keep the editor, ctrl+s overwrites, ctrl+r reloads). Cap 64 KiB; control chars except \n \t dropped; trailing whitespace trimmed.
- (breaking) `atl show --json`: `notes` is now the notes text, a string (`""` when empty, never null), instead of an array of `{id, author, body, created_at}`. `atl note` prints `note added` (was `note <id> added`); `atl notes` prints the raw text (was dated blocks, newest first).
- Assistant permissions: Claude Code Bash patterns can't safely tell `atl notes X` from `atl notes X --set` (an allow rule `Bash(atl notes *)` also matches `"--set"`, `--set=true`, other spacing/flag orders), so all of `atl notes` is in ask (ask beats allow, also a user's global `Bash(atl *)`), and the read-only spelling `atl show <task> --notes` (covered by the existing `Bash(atl show *)` allow; `atl show` has no writing flag) is what the generated CLAUDE.md tells the assistant to use. The old allow rule is removed on rewrite (it is an atelier-owned rule).
- SessionStart context: "Notes:" section with the notes text, cut from the start when it doesn't fit (end kept, line boundary, marker line); needs ≥40 bytes of room, else left out.
- (review) Notes tabs in the TUI: the bubbles textarea sanitiser (unexported, tabs → 4 spaces, U+FFFD dropped) can't be swapped, and mapping tabs to a placeholder rune would collide with real text and render oddly, so the behaviour is documented instead (README Notes, PLAN §5) and opening notes containing a tab or U+FFFD shows a status hint; `atl notes --set` keeps tabs.
- (review) `atl notes --set` with an empty (after sanitising) stdin is an error; `--clear` clears without reading stdin; `--set --clear` accepts an empty stdin. Breaking for scripts that cleared with `--set < /dev/null`.
- (status line) Format checked against the installed Claude Code 2.1.317 binary: settings `statusLine: {type:"command", command, padding?, refreshInterval?}`; stdin = the base hook input (`session_id`, `transcript_path`, `cwd`, ...) + `session_name`, `model`, `workspace.{current_dir,project_dir,added_dirs}`, `version`, ...; skipped without workspace trust or with `disableAllHooks`. The dot shows the session's own state when its claude id is known, else the task's aggregate (like the list). Colours are 24-bit ANSI (no terminal query from the subprocess): dark variant unless `$COLORFGBG` says the background is light; `NO_COLOR` → plain.
- (user, 2026-11-25) Releases are automatic: every merge to main (code, not docs-only) runs `.github/workflows/release.yml` → tests (ci.yml) → static linux/amd64+arm64 binaries, SHA256SUMS, build provenance attestation → GitHub release `v<VERSION>.<n>` (`.github/next-version.sh`; `VERSION` holds MAJOR.MINOR). `atl update` / TUI `U` install the latest release only after the checksum matches and `gh attestation verify --signer-workflow …/release.yml --source-ref refs/heads/main` passes: a task can push branches whose workflows may publish releases, but none of those verify. The TUI checks GitHub at most every 6 h (cache `$XDG_STATE_HOME/atelier/update-check.json`), only for release builds, off with `ATL_UPDATE_CHECK=off`; after `U` it re-executes itself on the new binary once in normal mode with nothing running.
- (user, 2026-11-25) Update verification no longer needs `gh` on the host (it was only an `atl pr` requirement, which `atl update` made mandatory). Releases are signed instead: release.yml (job in the `release` environment, deployment branches = main only) signs `"atelier release <tag>\n" + SHA256SUMS` with Ed25519 (`.github/sign-release.sh`, openssl; the private key is the environment secret RELEASE_SIGNING_KEY) and checks the signature against `internal/update/release-key.pub` before publishing. atl embeds that file (several keys allowed, for rotation) and verifies with crypto/ed25519: no new dependency. The tag is in the signed message so a signature cannot vouch for another release. sigstore-go (verify the existing attestation in-process) was rejected: a large dependency tree in a security tool. The build provenance attestation is still published, for manual `gh attestation verify`.
- (2026-11-25) atl update finds the latest release from github.com's `/releases/latest` redirect and downloads `/releases/download/<tag>/<asset>`, not through api.github.com: the API allows 60 unauthenticated requests an hour per IP, shared by everything behind it, and v0.1.1 hit that (403) in real use. No JSON, no API at all.
- (2026-12-09) Not every merge to main is a release: besides `**.md`, `docs/**` and `LICENSE`, release.yml's `paths-ignore` now lists `site/**`, `test/**`, `build-images`, `.github/workflows/pages.yml` and `.github/workflows/image.yml`. A merge that changes only these publishes no release (v0.1.7 was such a merge: binary-identical, yet offered to every TUI with `U`); the next release ships it. cmd/, internal/, go.*, VERSION, the Dockerfile, `.github/*.sh`, ci.yml and release.yml still release. `TestReleaseTriggers` (test/build_test.go) guards both sides.

## Learning module (`docs/learning.md`)

| Phase | State |
|---|---|
| L0 notes provenance (`agent` author, `notes_line_authors`, `NotesBlame`) | done (reviewed, 3 fix rounds) |
| L1 static extract, `atl learn --dry-run` | done (reviewed, 4 fix rounds) |
| L2 pre-clean (learner container, per-task `claude -p`, quote check, cache) | done (reviewed, 2 fix rounds; no real model run yet: claude not logged in inside the task container) |
| L3 analyse, scoring, `learnings` tables, `atl learnings` | done (reviewed, 2 fix rounds) |
| L4 delivery in SessionStart (tasks + assistant) | done (reviewed, 1 fix round) |
| L5 TUI run key + review list | done (reviewed, 2 fix rounds) |
| L6 Antigravity as the analysis agent (`atl learn --agent`, same rule as `atl token`; agy runner in the learner, `agy_preclean_model`/`agy_analyse_model`) | done (unit + stub tests; agy's JSON result of a successful run unverified: no real login here) |

Decisions:
- (user, 2026-11-27) Manual trigger only; per workspace only; no repo-specific learnings (tasks are multi-repo); cheap models at low/medium effort; nothing injected without the user accepting it; scores weighted by strength, repetition and time decay.
- (L0) Line authors kept as sha256 of a FROZEN canonical form (`canonLineV1`: no control/format chars or U+FFFD, tabs → spaces, whitespace collapsed), first writer wins, never deleted. Task gate forces `agent`; assistant `note` forced `assistant` in code too. Cap 10000 rows per (task, author); while another author is at its cap, user whole-text writes record nothing (fail closed). Migration v7 backfills existing notes as `unknown` via a new Go-step hook (`migrationSteps`). Known, accepted: an agent flood can make a task's editor-written user lines `unknown`; external-editor rewrites (NFC, wrapping) of agent lines count as the user's (review is the final defence).
- (L1) Human prompts: `origin.kind:"human"` first (Claude Code 2.1.33x), field markers (isMeta, isSidechain, isCompactSummary, toolUseResult, sdk promptSource/entrypoint…) then tag-based drops for old transcripts. Tool-rejection feedback kept as kind `rejection` (plain interactive form only; BRt/channel/permission-prompt-tool forms dropped). Free-text AskUserQuestion answers skipped (format not distinguishable). Pastes restored to `[pasted]` via history.jsonl, paired per session in order; hash-only bodies matched by line count + ≥1024 UTF-16 units. Bounded memory (Collector keeps newest within task_cap), uuid dedup, notes_cap 16 KiB (non-user lines dropped first). Migration v8 `session_transcripts` (triggers + hook) so transcripts before /clear are read. input_hash = prompts + notes only.
- (L2) Learner container `atl-_learner-<hash>` per run, `--pull=never`, one mount (`run/claude/learner`, seeded with atl's `.claude.json` only), no gate/atl/docker socket; stdin in, stdout out. claude flags: `-p --model --effort --tools "" --strict-mcp-config --disable-slash-commands --safe-mode --setting-sources "" --no-session-persistence --output-format json --json-schema --system-prompt --max-budget-usd`, under `timeout -k 10` inside the container (fallback without timeout). Verified by a capture server: no user CLAUDE.md/hooks/settings env reach it. Occurrences cite items by explicit `index`; quotes ≥12 bytes and ≥3 words (no `[pasted]`), only in prompt/note body, notes by `user` only. Cache `learn_digests` (migration v9) keyed on version+prompt+schema+input_hash+model+effort; failures not cached, stale rows deleted. Runs serialised by `state/learn.lock`.
- (L3) Occurrence key = sha256(version, task, source kind, item id (prompt uuid / session+time; note line hash), normalised quote); stored with `item_id`, `min(at, now)`. A new occurrence whose quote contains/is contained in a stored one of the same (task, item) joins that learning without a model call. Analyse (no task/repo names in its input) only sees unseen occurrences, chunks of ~200, one follow-up pass; under-half answers fail (chunks >3); leftovers skipped after 2 runs (`learning_skips.tries`, cleared on version change or `atl learn --retry-skipped`). Statuses candidate/proposed/accepted/rejected; scoring collapses per (learning, task, item, polarity), 1/k per (learning, task, session) for both polarities; propose ≥3 and ≥2 tasks, fade below 0.75×; outdated = contradictions after decided_at from ≥2 tasks. Writes (accept/reject/edit/rm) host-only, take learn.lock. Known residual: a crafted quote can steer Analyse to group other tasks' real occurrences; `show` marks unrelated quotes (`?`), review is the gate.
- (L4) Snapshot `learn_injection` (migration v11), accepted learnings only, by score, cut at `inject_budget` (800, max 4000), rewritten in the same tx as accept/reject/edit/rm and at the end of `atl learn`; the hook only reads it. Task sessions: section after the task block, own budget on top of 2500 (total 6502). Assistant: new `AssistantStart` hook (section alone), answered by its gate. Assistant gate allows `learnings [ls|show]` only; its settings deny accept/reject/edit/rm. Known, pre-existing: `context`/`ATL_CONTEXT` is not in the assistant's start context despite the README (it had no start hook before L4).
- (L5) TUI: `l` runs `atl learn` (asks first; on the terminal like `D`, "press enter" wrapper, failure's last stderr line in the status line); `L` opens the learnings view (a accept, x reject, e edit, d delete, h hidden statuses, r refresh, ? keys); top bar `N learning(s) to review (L)`. Ctrl+C during any terminal exec (learn, D, open, assistant) now only stops the child: `signalGuard` + `execState` in internal/tui/run.go (fixes a latent bug in `D`); after PR review: a SIGINT (or atl's cancelled signal context) atl reads after the child exited is still the child's: `end` drains the waiting signals and a 500 ms quiet window (`execQuiet`) follows, in which the terminal is raw again so ctrl+c is a key. Known, pre-existing: an external `kill -INT` outside an exec sometimes hangs the TUI (Bubble Tea's own signal handler, ~1 in 3).
- (Pre-PR adversarial review) Fixed: with the sandbox off, `atl note` / `atl notes --set` from a task session or script (`ATL_SESSION`/`ATL_TASK`) are recorded as `agent`, from the assistant (`ATL_ASSISTANT`) as `assistant`, whatever `--author` says (`hostWriter`); closing a task keeps `history.jsonl` (`pruneClaudeDir`), so closed tasks' pastes stay `[pasted]` and their input_hash does not change; history reading bounded in total (`maxDisplays` 32 MiB of displays, `maxFitWork` 256 MiB of fallback scanning per task); quotes of capBytes' cut mark don't count as words; stderr cut on a rune boundary. Documented, accepted (no host-side record exists to check against): transcripts and history.jsonl are in the task's Claude dir, which its container mounts rw, so an agent can forge "your prompts"; only the user's review stops a forged rule (docs/learning.md, Safety).

- (L6) The analysis agent is chosen by `App.LearnAgent`, which shares `TokenAgent`'s rule (`chooseAgent`: `--agent` > workspace default harness > the one in the task image / on PATH > error), once per run before the cache is read; the TUI runs `atl learn` without a flag. agy: `agy --output-format json --json-schema <schema> --settings {"agentMode":"","toolPermission":"strict"} --disable-slash-commands [--model] --effort`, the prompt (system prompt + input) on stdin, never `--dangerously-skip-permissions`; learner mounts `run/agy/learner` (fresh each run) at `~/.gemini` + the stored token read-only; no login → "run `atl token --agent antigravity`". Config: claude keeps `preclean_model`/`analyse_model` (haiku), agy gets `agy_preclean_model`/`agy_analyse_model` (empty: no `--model`), efforts shared, `max_call_usd` claude only. agy cache keys `antigravity/agy-v1:<model>`; claude keys unchanged. `readAgy` is a tolerant, isolated reader (status/error/finished_reason; structured_output, else response/result/text; else all of stdout).
## Learning module: next
- First real `atl learn --agent antigravity` run: check agy's JSON result shape (`readAgy`), that `--json-schema`, `--settings` strict and `--effort` behave in print mode, and that a stdin prompt is taken.
- First real run on the host (`atl learn --task <slug>`): prompt quality, `structured_output` with `--json-schema`, haiku with `--effort`, cost per task. Not possible inside a task container (claude not logged in there).
- Open question for the user: wire `context`/`ATL_CONTEXT` into the assistant's start context (README claims it; never wired).
- Future: incremental pre-clean (only items without a digest).

## Harnesses (`docs/harness.md`)

| Phase | State |
|---|---|
| H1 `internal/harness`, selection (flag > `harness` in atelier.toml / `$ATL_HARNESS` > detection: none → error, one → use, several → ask), `sessions.harness` (migration v12), resume reuses it | done |
| H2 Antigravity (`agy`): `.agents/hooks.json`, hook adapter, ro guard, per-task `~/.gemini`, `.atl-ro` links, auth by name, `atl image build --agents antigravity` | done (verified against real agy 1.5.21 with the sandbox off; the sandboxed path in a built image, but not yet in a full sandboxed atl run) |
| H3 TUI picker (`w` saves the workspace default), CLI TTY prompt, harness in `ls`/`show --json` | done |
| H4 agy's Google Cloud login (work accounts) through `atl harness login antigravity`: instructions offer both choices; onboarding seeds the enterprise screens done (atl's older record migrated) | done (the files agy saves and the onboarding record checked against real agy 1.5.25 by hand; not yet through a full `atl harness login antigravity`) |
| Reviews | 3 rounds, all findings fixed or documented (harness.md "Known limitations") |

Decisions:
- (user, 2026-12-01) Support more agent CLIs than Claude Code; first other one: Antigravity CLI `agy` (Google replaced Gemini CLI with it). Assistant, `atl learn`, `atl token`, status line and transcript titles stay Claude-only (since then `atl token` and `atl learn` support agy too).
- agy has no Notification/SessionEnd hooks: no `waiting` state; a synthetic SessionEnd runs when agy exits 0 (crash → stopped, resumable).
- `~/.gemini` is mounted only for images that contain agy (probed per image ID and session PATH), so Claude-only containers keep their exact spec.
- agy's Google Cloud login keeps the same three files (the token also carries `auth_method` `gcp`, `project_id`, `region`): agy reads the project and region from it, so `settings.json`'s `gcp` is not copied.

Next: a full sandboxed `atl session --harness antigravity` run against real agy; an Antigravity assistant.

## Repos dir

| Piece | State |
|---|---|
| No default (was `~/repos`, then `<workspace>/repos`): set by `repos` in `atelier.toml` or `$ATL_REPOS` (a box's `devcontainer.json` adopted writes it) | done |
| `workspace.ValidateReposDir` (`~` expanded, absolute, an existing readable directory with a git repo by `gitx.ReposIn`, the scan `atl repos` uses; not the workspace dir nor in its `tasks/ data/ config/ state/ run/` or `$ATL_TASKS`), `CheckReposDir` (stops at the first repo), `CheckRepos` (the startup check, naming where to fix it) | done |
| CLI: one check in the root's `PersistentPreRunE` (`requireRepos`) with an explicit exempt list; `atl workspace new` asks on a terminal, refuses elsewhere; doctor fails it | done |
| TUI: the repos prompt alone before the TUI (`tui.RunReposPrompt`), `R` in the setup checklist (atl restarts on the new one, as after `U`); the selector's `n` requires it | done |

Decisions:
- (user, 2026-12-02) The repos dir must be configured explicitly; no defaults, no placeholder or prefilled value in the prompts, not even `$ATL_REPOS` in the selector's `n`.
- Exempt from the check: `hook`, `statusline`, `gate` (internal, must never fail or block), `workspace`, `doctor`, `version`, `update`, `help`, `completion`, and `note`, `notes`, `push`, `fetch` (task containers run them through the gate; on the host `push`/`fetch` refuse a repos dir that is not set rather than use a relative path). No check inside a task container, nor when no workspace can be applied (the command says why).
- `R` restarts atl (`tui.ErrRestart`) rather than change `App.Paths.Repos` under the goroutines reading it; with `$ATL_REPOS` from the user's environment (which wins) it says so instead.
- `workspace.SetKey` generalises `SetHarness`'s line editing to the top-level string keys; `SetRepos` writes the absolute path.

## Task image and onboarding

| Piece | State |
|---|---|
| Published base `ghcr.io/andreujuanc/atelier-base` (Dockerfile `base` stage, amd64 + arm64): `release.yml` job `base-image` (no signing key), rebuilt only when the stage's content key changes (`.github/base-key.sh`, tag `key-<sha>`), must pull anonymously; `tag-base` adds `:<tag>`/`:latest` after the release is published | done |
| `atl image build` / `atl image status`: the embedded task layer (`internal/image/task.Dockerfile`) on the release's base by digest, `--agents`, label `dev.atelier.task-layer`, `--force`, default agents = image's ∪ workspace harness | done |
| Onboarding: `atl workspace new` next steps, TUI workspace creation with agents, setup checklist (`g`/`I`/`T`/`H`), build offer when the image is missing | done (docs/workspaces.md) |

Decisions:
- The release job holds the signing key and runs no third-party action; every workflow's actions (GitHub's and docker's) are pinned by commit, QEMU and BuildKit images by digest.
- The base is reused while its stage is unchanged: a release does not make every user pull ~600 MB and rebuild. Upstream updates (Debian, Node.js) need a change to the stage.
- Task containers keep the image they were made from (the spec names the image, not its ID); a rebuild reaches a task once its container is replaced (docs/sandbox.md, Lifecycle).

## Status changes

- `atl status` is the only status command (`atl done`/`atl cancel` are gone): plan (`App.PlanStatus`: sessions, containers, per rw repo counts of uncommitted files and unpushed commits) → confirm (`--yes` off a terminal) → `App.ChangeStatus`. A close deletes worktrees, branch, task dir and Docker objects (work that would be lost only with `--force`); backlog ends sessions and removes Docker objects; a reopen starts anew from the base at a free port offset. The assistant changes no status.
- Project `setup`/`teardown` scripts are gone (the keys still parse, ignored). `atl doctor` lists Docker leftovers of backlog and closed tasks.

## Resource management (`docs/resources.md`)

| Piece | State |
|---|---|
| Release levels (`internal/app/release.go`): 1 runtime (`docker stop`, sessions resumable), 2 containers (`rm -v`, volumes on request), 3 a move to backlog's; `park`, `closeTask` and prune on level 3, `PlanStatus` through `PlanRelease` | done |
| Ledger: migration v18 (`image_ledger`, `volume_ledger`, `ledger_seed`), the gate records pulls and container creates (`Gate.Ledger`, best effort, 64-job queue), seeding from existing containers | done |
| `internal/resource`: attribution by label, ledger and mounts (Task, Finished, Shared groups; `suspended`/`freed` markers), scanner (objects + stats, disk on demand, host), `Total` | done |
| CLI: `atl res [ls]` (table with a TOTAL line, `--json`, `--disk`), `stop`, `start`, `rm`, `prune`, `free`, `logs`, `shell`; `atl suspend` | done |
| TUI: the task panel's Resources line (scan chain, 8s; 4s with the view open), the `M` monitor view (`s`, `f` with an optional volumes box, `o`, `x`, `P`, `l`, `!`, `tab`, `d`) | done |
| Level 3 removes the anonymous volumes the task's volume ledger knows (`sandbox.RemoveVolumes`, warnings only) | done |
| e2e: `atl res` (table, `--json`), a refusal, `prune --dry-run`, `suspend`/`resume`, `free`, `rm` of an image, against a stub `docker` (`test/stubs/docker`) | done |

Decisions:
- (user) Only the workspace's refs of an image are untagged; no "in use" pre-check (Docker's refusal is "in use, kept"); one prune, no `--images`; one stats sample per `atl res`; `s`/`f` in the view; level 3 keeps `rm -f`; prune removes the run dir and gate log; `atl doctor` unchanged; volumes and busy work are asked about, never forced.
- Suspend and free keep the status; `suspended` and `freed` are derived at every scan, never stored.
- Below level 3 a release plans again under the locks and acts only on what the confirmed plan had; anything new refuses it with nothing done (but for what a session that was mid-turn in the plan runs by then).
- Known limits (docs/resources.md): a host container or image built `FROM` a task's image inherits `atelier.task`, and a backlog/close (`sandbox.Cleanup`) removes such containers by label; pulled images no container uses and anonymous volumes whose container was gone before the upgrade cannot be seeded; `docker image rm <tag>` can untag another image if the tag moves between the inspect and the call.
