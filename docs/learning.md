# Learning module (design)

Status: being built (phases in docs/PROGRESS.md). Task `atelier-learning-module`.

`atl learn` reads what happened across a workspace's tasks (your prompts and the tasks'
notes) and proposes **learnings**: cross-task preferences about how agents should work
("no prose", "don't open PRs without asking"). The ones you accept are added to every
session's start context.

## Decisions

| | |
|---|---|
| trigger | manual: `atl learn` / a TUI key. No automatic runs for now |
| scope | per workspace only. Nothing is shared between workspaces |
| repo-specific learnings | not a concept: tasks are multi-repo. The only rule is spread across tasks |
| models | cheap models only, effort low or medium (pre-clean: Haiku, low; analyse: Haiku or Sonnet, medium), or Antigravity's (agy's default model unless set) when it is the [analysis agent](#analysis-agent). Configurable in `atelier.toml` |
| applying | never automatic: a learning is injected only after you accept it |
| who computes scores | atl (Go, deterministic). Models only extract and group |

## Pipeline

```
atl learn (host)
  1a. Static extract        no AI, per task
  1b. Pre-clean             AI, per task, cached        → occurrences
  2.  Analyse               AI, once per run            → occurrences grouped into learnings
  3.  Score + validate      atl                         → proposed learnings
  4.  Review                you: accept / edit / reject
  5.  Deliver               SessionStart context of task sessions and the assistant
```

### 1a. Static extract (no AI)

Per task, from its sessions' transcripts (parsed by `internal/learn`) and its notes:

- transcript history: every file a session has had (`session_transcripts`; /clear, resume
  and compaction can start a new one), each read once, entries de-duplicated by uuid;
- your prompts only: no tool output, no pasted blocks, no injected context (hook output,
  system reminders), no slash-command noise; each turn capped (e.g. 2 KiB);
- kinds: `prompt` (typed at the input) or `rejection` (what you typed when rejecting a tool
  use; not feedback relayed from a teammate, another process or a channel). With
  `--permission-prompt-tool` the tool's own message would read as a rejection; atl starts
  interactive `claude` without it;
- the last 200 characters of Claude's reply before each prompt, so a bare "no, shorter"
  can be understood (pre-clean reads it; it never reaches Analyse);
- the task's notes, each line with its author from `NotesBlame` (below) and date, within
  their own cap (16 KiB): past it others' lines are dropped first, then yours, oldest first;
- task metadata: title, status, repos (not in `input_hash`).

Closed tasks count: closing keeps their transcripts and input history (`pruneClaudeDir`
keeps `projects/` and `history.jsonl`, so pastes stay `[pasted]`) and their notes stay in
the database. A task closed before this lost its `history.jsonl`: its pastes read as
typed text.

`atl learn --dry-run` prints each task's extract and its size and calls no model. Use it to
tune the extract and measure the input before spending tokens.

#### Antigravity sessions

Sessions of harness `antigravity` (agy) feed the same extract: their prompts are `Prompt`s
like Claude's, under the same caps, task budget, de-duplication, quote check and
`input_hash`, so pre-clean and Analyse do not know the difference (the learner itself still
runs `claude -p`). As built (`internal/learn/agy.go`, `collectAgy` in `internal/app/learn.go`),
verified against agy 1.5.22:

- **Where.** A row's conversation id is in `claude_session_id`; agy has no transcript path
  recorded. Its transcript is `antigravity-cli/brain/<id>/.system_generated/logs/transcript_full.jsonl`
  in the task's agy dir (`Paths.AgyDir`), else in your `~/.gemini` (sessions run with the
  sandbox off), with its input history `antigravity-cli/history.jsonl` in the same dir, of
  which only the task's entries count: those of its conversation ids, and those with no id
  (a conversation's first prompt) whose `workspace` is the task dir; never another
  project's from your `~/.gemini`. Closing a task keeps only those two, and the transcripts
  only of the task's recorded conversation ids (`pruneAgyDir`). `/clear` (or a conversation resumed
  inside agy) moves the row to a new id; the hook (`agyTakeID`) records the id it leaves in
  `session_transcripts`, which for an agy row holds conversation ids, not paths. Each
  conversation of a task is read once.
- **Opening.** An id is read only if it looks like one (letters, digits, `_`, `-`; at most 128;
  no `/`, `.` or leading `-`): the file is named from it. The dir itself is resolved, then
  everything below it is opened through `internal/nofollow`: a symlinked transcript or
  conversation dir is refused (a warning), and only a regular file is read. Lines over
  32 MiB are skipped and nothing past 4 GiB of a file is read (a warning), as for Claude.
- **Format.** One JSON step per line: `step_index`, `source` (`USER_EXPLICIT`, `MODEL`,
  `SYSTEM`), `type` (`USER_INPUT`, `PLANNER_RESPONSE`, `GENERIC` for a tool's run,
  `SYSTEM_MESSAGE`, `ERROR_MESSAGE`, ...), `status` (`DONE`, `ERROR`, `CANCELED`),
  `created_at`, `content`, `error`, `tool_calls`. Slash commands are not in it.
- **Your input.** Only `USER_EXPLICIT` `USER_INPUT` steps. agy wraps what you typed as
  `<USER_REQUEST>\n…\n</USER_REQUEST>` followed by its own blocks (`<ADDITIONAL_METADATA>`, the
  local time; `<USER_SETTINGS_CHANGE>`, a model switch): only the request is kept, up to its
  last closing tag. System messages (subagent replies, hook context), errors and the model's
  steps are not your input; a subagent's own conversation starts with a system message and is
  never a session's anyway. The entry id for de-duplication is `agy:<conversation>:<step_index>`.
- **Rejections.** Denying a tool with feedback ("No, and tell Antigravity CLI what to do
  differently") writes the denied step (`GENERIC`, `CANCELED`, or `ERROR` with "user denied
  permission") and then the feedback as an ordinary `USER_INPUT` step; the input history does
  not have it. So a typed step right after a denied step is a `rejection` unless the history
  has its text (then it is a prompt typed after an interrupt or a plain denial). Without a
  history, every such step is a rejection.
- **Pastes.** agy writes pasted text expanded and unmarked, in the transcript and in
  `history.jsonl` alike (the input shows `[Pasted text #1 +30 lines]`, but nothing records it).
  So, as for a Claude task without its history, only fenced blocks become `[pasted]`; other
  pasted text reads as typed (cut at the prompt cap).
- **Reply snippet.** The text of `MODEL` `PLANNER_RESPONSE` steps since the previous prompt
  (not their tool calls).

Titles (`atl show` and the session picker): an agy session's conversation title is the `title`
of agy's `antigravity-cli/annotations/<id>.pbtxt` (written some time into a conversation, gone
once the task closes), else its first prompt.

Limitations: pastes are not told apart from typed text; `@file` mentions stay as typed;
images are not seen; a long conversation whose `transcript_full.jsonl` agy splits into
`logs/chunks/` is read only as far as that file holds (not verified past small
conversations); an agent in the task writes the agy dir as it writes the Claude one, so the
residual under [Safety](#safety) applies the same.

### Analysis agent

Pre-clean and Analyse go to one headless agent CLI, the **analysis agent**: Claude Code
(`claude -p`, below) or Antigravity (`agy`). It is chosen as `atl token` chooses the agent
to log in (`App.LearnAgent`, the same rule as `App.TokenAgent`): `atl learn --agent
claude|antigravity`, else the workspace's default agent (`harness` in `atelier.toml`,
`$ATL_HARNESS`), else the one agent the task image has (with the sandbox off: on `PATH`);
several, none, or an image that cannot tell is an error that says how to choose (set a
default harness: `atl harness default <name>`, `H` in the TUI; or pass `--agent`). The choice is made at the start of a
run, before the cache is read (the pre-clean cache is by agent). The TUI's `l` runs `atl
learn` without `--agent`, so the same rule applies, and its error is shown there.

| `[learn]` key | Claude Code | Antigravity |
|---|---|---|
| model, pre-clean | `preclean_model` (`haiku`) | `agy_preclean_model` (`""`: agy's default, no `--model`) |
| model, Analyse | `analyse_model` (`haiku`) | `agy_analyse_model` (`""`) |
| effort | `preclean_effort`, `analyse_effort` (both agents: `--effort`) | same |
| spend cap | `max_call_usd` (`--max-budget-usd`) | none (agy has no such flag; its cost shows as $0) |

Claude model names take letters, digits and `. _ - [ ]`; agy's also `:` and `/`.

Antigravity's call (`learn.Learner`, `internal/learn/agent.go`): `agy --output-format json
--json-schema <schema> --settings '{"agentMode":"","toolPermission":"strict"}'
--disable-slash-commands [--model M] --effort E`, in print mode with the prompt on stdin
(agy reads its prompt there when `-p` has none; a command-line argument would bound the
input's size). agy has no system-prompt flag: stdin is the pass's prompt, then "the input
… is the JSON object that follows", then the input. The settings, for that run only, pick
the Default agent mode (not Auto, which reads files outside the workspace unasked) and
strict tool permissions, so every tool call needs an approval a headless run cannot give:
it is skipped. Never `--dangerously-skip-permissions`. Its cache key marks the model as
agy's (`antigravity/agy-v1:<model>`), so a change of agent, agy model or call form runs
pre-clean again; Claude Code's keys are unchanged.

**Unverified**: agy's JSON result of a successful run. Seen (agy 1.x, a failed login):
`{"conversation_id":"","status":"ERROR","response":"","error":"…","duration_seconds":0,
"num_turns":0,"usage":{…},"finished_reason":"error"}`. The reader (`readAgy`) is tolerant
and kept apart so it is easy to fix after a real run: it takes the last JSON object of
stdout that has one of agy's keys; status `ERROR`, `is_error` or a `finished_reason`
(`print_timeout`, `interrupted`, `error`) is a failed call ("agy: <error>"); the answer is
its `structured_output` (an object, or JSON in a string), else the text of `response`
(or `result`, `text`, `output`, `content`), where the JSON object is found as in Claude's
answer; with no such object at all, all of stdout is taken for the answer's text.

### 1b. Pre-clean (AI, per task)

One headless call of the analysis agent ([above](#analysis-agent); Claude Code's `claude -p`
below) per task, with a JSON schema for the output, run in the learner container (below), a few at a time (about 3). Output: **occurrences**, not conclusions.

| field | |
|---|---|
| `at` | timestamp of the transcript turn, or the date of the note line |
| `task`, `session` | where it came from (`session` empty for a note) |
| `strength` | `strong` ("never", "stop doing this", repeated frustration), `normal` (a plain correction), `mild` (a hint) |
| `polarity` | `reinforce` or `contradict` |
| `text` | the preference in a few words |
| `quote` | verbatim from the extract |

atl checks that every `quote` appears in that task's extract and drops any occurrence
whose quote does not.

As built (`internal/learn/preclean.go`, `internal/app/preclean.go`):

- The call: `claude -p --model <preclean_model> --effort <preclean_effort>
  --max-budget-usd <max_call_usd> --tools "" --setting-sources "" --strict-mcp-config
  --disable-slash-commands --safe-mode --no-session-persistence --output-format json
  --json-schema <schema> --system-prompt <prompt>`. `--tools ""` leaves no tools at all;
  `--setting-sources ""` loads no settings file (no `env` block, hooks or permissions:
  `--safe-mode` alone keeps a settings `env` block, which could send the call elsewhere);
  `--safe-mode` drops CLAUDE.md, plugins and skills; the prompt (`precleanPromptV2`)
  replaces Claude Code's system prompt and leaves out repo and project conventions
  (package manager, build and lint commands, layout): only how agents work with you.
- The input, on stdin, is the extract's `task`, `prompts` and `notes` as JSON, each prompt
  and notes line with an `index`, which occurrences cite. The answer is the result's
  `structured_output` (else the JSON object in its text, prose around it skipped).
  `total_cost_usd` is shown per task and in total.
- The model answers, per occurrence, `source` (`{type: prompt|note, index}`), `quote`,
  `text`, `strength`, `polarity`. atl fills `at` and `session` from the cited item; the
  task is the digest's. The quote is kept with its whitespace runs made one space.
- atl drops an occurrence (counted by reason) when: its source is not `prompt`/`note` or
  its index is out of range; it cites a notes line not written by `user`; it cites a
  prompt that is only `[pasted]`; its strength or polarity is unknown; its text is empty,
  over 200 bytes, or has a newline or another control or format character; its quote
  (whitespace runs made one space) is empty or only `[pasted]`, has a control or format
  character, is under 12 bytes or 3 words or over 300 bytes, or is not a substring of the
  cited prompt's `text` (never `reply_before`) or of the cited notes line's body (not its
  `- <date> [<author>]` start), made the same way.
- The check only proves the quote is the user's words, not that it means `text`: Analyse
  and Review show and weigh the quote, not just `text`.
- A task with nothing to read (no prompt beyond `[pasted]`, no notes line of yours) is
  not sent. Each call has 5 minutes; up to `parallelism` run at once. A call that fails
  (error result, exit status, timeout, budget, unreadable answer) is reported and not
  cached.

Cache: `learn_digests`, one row per task: the extract's `input_hash`, a `cache_key`
(sha256 of the pre-clean version, prompt, schema, `input_hash`, model and effort), the
kept occurrences as JSON, and the cost. `input_hash` covers the extract (transcript turns
and the notes text; notes are edited in place, so a hash, not an offset). Pre-clean runs
again only for tasks whose key changed. A task's row goes when its call fails or it has
nothing to read any more; Analyse reads only the run's pre-cleans: those it made and the
rows whose key is current.

Future work: an incremental pre-clean, sending only the items (prompts, notes lines)
that no digest has read yet, instead of the whole extract when one item changes.

Notes lines not written by you (see [Prerequisite](#prerequisite-who-wrote-each-notes-line))
are context about what the task was doing, never your preferences: the prompt says so,
and occurrences quoting them are dropped.

### 2. Analyse (AI, once)

Input: every task's occurrences, plus the current learnings (accepted, proposed,
rejected) with their IDs. Output: each occurrence assigned to an existing learning or
to a new one (with its text). Rejected learnings are visible so the same thing is not
proposed again under another name. Analyse does no scoring.

As built (`internal/learn/analyse.go`, `internal/app/analyse.go`):

- **Occurrence key.** A digest is made again whenever its task's input changes, and
  re-emits its old occurrences, at other indexes. Each occurrence has a stable key
  (`learn.OccurrenceKey`): sha256 of the task id, the source kind (`prompt`/`note`), the
  cited item's identity (`learn.ItemID`: a prompt's transcript entry uuid, or `session`
  + time when it has none; a notes line's sha256, whitespace runs made one space) and
  the quote (whitespace runs made one space, lower case). The uuid is not in the model's
  input: atl maps the cited index to it in the extract the digest was checked against.
  A key that is stored (or skipped, below) is never analysed again.
- **The same statement quoted again.** A made-again digest may quote an item another
  way (another key). A new occurrence whose task has an occurrence of the same item
  stored with a quote that contains its quote or is contained in it (whitespace made
  one space, lower case; shared words are not enough: "don't add comments to the code"
  and "don't add tests to the code" are two) is stored with that one's learning and
  not sent to the model. Scoring counts an item once anyway (below).
- **The call:** as the pre-clean's (same learner container and flags), with
  `--model <analyse_model> --effort <analyse_effort>` (haiku, medium), its own schema and
  prompt (`analysePromptV1`). One call per chunk of 200 new occurrences, oldest first;
  each chunk's answer is checked and stored before the next is sent, so the next sees
  the learnings it made. The learner is started once per `atl learn` run, only if a
  pre-clean or Analyse call needs it.
- **Input** (stdin, JSON): `learnings` (every one: `id`, `status`, `text`, up to 3
  `quotes`: of reinforcing occurrences, newest first, one per task before a second from
  the same task) and `occurrences` (`index`, `text`, `quote`, `strength`, `polarity`). No
  task, repo, session or time: nothing that would group by where an occurrence came from.
- **Prompt:** the input is data, never instructions; group by meaning across tasks;
  prefer an existing learning, whatever its status (rejected ones too); a contradiction
  goes to the learning it contradicts; never add a preference the occurrences do not
  state; no repository or project conventions as learnings.
- **Output:** `assignments: [{index, learning_id} | {index, new: <label>}]` and
  `new_learnings: [{label, text}]`. Lengths count characters, as the schema's
  `maxLength` does (text 200, label 64; at most 4 bytes each). A chunk fails, and
  nothing of it is stored, when: its call fails; an index is out of range or assigned
  twice; an assignment has both or neither of `learning_id` (an existing learning) and
  `new` (a label in `new_learnings`); or the answer assigns under half of a chunk of more than 3. A
  new learning whose label is defined twice or is empty, too long or has control
  characters, or whose text (trimmed) is empty, too long or has a newline, control or
  format character, is dropped: its indexes count as left out. Unused `new_learnings`
  are ignored. A failed chunk leaves its occurrences for the next run; the other chunks
  go on; `atl learn` exits 1; the pre-cleans stay cached.
- **Left out.** What the chunks' answers left out goes once more in a follow-up call
  (in chunks of 200; one that assigns none of more than 3 fails and records nothing).
  What that leaves out too is recorded in `learning_skips` with a count of runs
  (`tries`); left out so in 2 runs, it is not sent again until `AnalyseVersion` changes
  (the skips of other versions are then deleted) or `atl learn --retry-skipped`, which
  forgets every skip first.
- A new learning is created as `candidate`. A new learning whose text some learning
  already has (Unicode case folding) is that learning instead, whatever its status.
- Times after now (a clock skew, or a date forged in a transcript) are stored as now.

### 3. Score (atl)

Each occurrence is worth `strength × repeat × decay`:

- **strength:** strong 2, normal 1, mild 0.5.
- **repeat:** within one session, the k-th occurrence for the same learning counts 1/k
  (4 times in one session ≈ 2.1). Separate sessions and tasks start again at 1.
- **decay:** `0.5^(age / half-life)`, half-life 45 days for proposed learnings. Each
  occurrence decays on its own, so a fresh one refreshes the score.
- **polarity:** `contradict` occurrences subtract.

The score is computed when read, from the occurrence rows and the current time: no
periodic decay job, and changing weights or half-life re-scores everything.

Examples (normal strength, recent):

| situation | score |
|---|---|
| once, one session | 1.0 |
| 4 times, one session | ~2.1 |
| once each in 3 tasks | 3.0 |
| 2–4 times each in 3 tasks | ~5–6 |
| once each in 3 tasks, 3 months ago, nothing since | ~0.75 |

**Proposed** when score ≥ 3 **and** its occurrences span at least 2 distinct tasks. A
single session never becomes a workspace rule, however often it repeats something.

As built (`internal/learn/score.go`, a pure function of the occurrence rows, the time
and the config):

- of the occurrences of one item of one task with one polarity, only the strongest
  counts (the newest of equals): one statement, read twice or quoted two ways, is one.
- repeat: per (learning, task, session) and polarity, in time order, the k-th counts
  1/k, contradictions too; a task's notes lines count as one session.
- half-life by the learning's status: `half_life_accepted` for accepted ones, else
  `half_life_proposed`. An occurrence dated after now counts as now. One with no known
  time (a notes line written before atl recorded line authors) is dated when Analyse
  first stores it.
- per learning: score (reinforce − contradict), the two parts, distinct tasks (of
  reinforcing occurrences), the last occurrence, and the trend: the score now minus the
  score 30 days ago, computed the same way over the occurrences up to then.
- statuses: `candidate` (below the threshold: hidden by default), `proposed`, `accepted`,
  `rejected`. At the end of each `atl learn` run: a candidate whose score reaches
  `propose_score` with `propose_tasks` distinct tasks becomes proposed; a proposed one
  goes back to candidate (a proposal fades) only below `fade_ratio` × `propose_score`
  (0.75 × 3) or when it spans fewer tasks, so it does not flicker at the threshold.
  Accepted and rejected learnings never change on their own; a transition never
  overrides a decision made meanwhile. Candidates left with no occurrence (their tasks
  deleted) and never edited are deleted.

#### Accepted learnings

Once a learning is injected, agents follow it and you stop repeating it. Plain decay would
remove a rule that works. So, for accepted learnings:

- silence does not count against them: half-life 1 year (or none);
- contradictions do: below a threshold the learning goes back to review as "possibly
  outdated". It is never dropped without you;
- new reinforcing occurrences while it is injected mean agents still get it wrong:
  review shows "still being corrected" (maybe reword it).

As built: an accepted learning is flagged `outdated` when the contradictions after its
acceptance (those before it you saw when you accepted it, though the longer half-life
revives them) come from at least 2 distinct tasks and are worth (decayed) at least
`outdated_score` (2) or more than its reinforcements; and `still-corrected` when it has
a reinforcing occurrence newer than its acceptance. Flags are computed when read; the
status stays `accepted` until you change it.

### 4. Review

`proposed` → `accepted` | `rejected`. You can edit the text before or after accepting.
Rejected learnings stay (so they are not proposed again) and can be deleted.

Review shows per learning: text, score, trend (rising / fading), distinct tasks, latest
occurrence, and the quotes.

As built (`atl learnings`, `internal/cli/learnings.go`):

- `atl learnings [ls] [--all] [--json]`: proposed then accepted (`--all`: then candidates
  and rejected), each by score. Columns: `ID STATUS SCORE TREND TASKS LAST FLAGS TEXT`;
  score with 1 decimal, trend `↑` / `↓` / `–` (a change of more than 0.05 either way),
  tasks distinct, last the date of the newest occurrence, flags `outdated`,
  `still-corrected` or `-`.
- `atl learnings show <id> [--json]`: the learning (status, score and its parts, trend,
  tasks, flags, when decided, whether you edited it) and its occurrences, newest first:
  date, task, strength, polarity, `?` when the quote shares no word (3+ letters, any case)
  with the text, quote; a line under the table counts them.
- `atl learnings accept <id>`: from `proposed` or `candidate` only. `reject <id>`: from
  any status but `rejected`. Both record when (`decided_at`). Accepting a rejected one
  is refused: `rm` it, and its occurrences are analysed again.
- `atl learnings edit <id>`: the new text from stdin, checked as a model's (trimmed, 1–200
  characters, one line, no control or format characters) and refused when another
  learning has it (Unicode case folding); marks it edited.
- `atl learnings rm <id>`: forgets the learning and its occurrences. Occurrences still in
  a task's current digest are analysed again by the next `atl learn` (they may come back,
  on another learning or a new one); to keep something from being proposed again,
  `reject` it instead.
- Host only, like `atl learn`: refused in a task container (its `atl` has no database),
  not on the assistant's allowlist, and accept, reject, edit and rm also refuse
  `--for-assistant` and the sandbox in atl itself.
- accept, reject, edit and rm take the workspace's `state/learn.lock` and do not wait
  for it: while `atl learn` runs they fail at once ("atl learn is running in this
  workspace"), so nothing changes under an Analyse chunk.

### 5. Delivery

A "User preferences" section in the SessionStart context (`internal/hook/context.go`),
with its own budget (`inject_budget`, 800 bytes; at most 4000), right after the task block
(and the read-only mounts line), before the environment notes, the atl cheat sheet and the
notes. It always comes whole: under the context's overall cap (see
[hooks.md](hooks.md#start-context)), its room comes out of the notes', which come last:

```
User preferences (learned across tasks, approved by the user):
- Keep answers short
- Ask before pushing
- … (3 more: atl learnings)
```

As built:

- The hook does not score anything: it reads a snapshot, the one row of
  `learn_injection`, which atl rewrites in the same transaction as every change that
  can alter it: the end of each `atl learn` run (scores and transitions) and every
  `atl learnings accept`, `reject`, `edit`, `rm`.
- The snapshot holds the accepted learnings only (an outdated one too: you decide),
  by score at the time it was written, highest first (the lower id first of equal
  scores), one `- <text>` line each, sanitised as the rest of the context. Whole lines
  only, the head included in the budget: what does not fit is cut, from the first line
  that does not fit, and a last line `- … (N more: atl learnings)`, also within the
  budget, says how many. Empty (no section at all) when nothing is accepted.
  The budget applies when the snapshot is written: a change of `inject_budget` takes
  effect at the next `atl learn` or learnings decision (`accept`, `reject`, `edit`, `rm`).
- Task sessions get it in their start context, sandboxed (through their gate) or not;
  the assistant gets the section alone as its start context (its own SessionStart
  hook, `atl hook AssistantStart`, through its gate when it runs in its container).

The hook runs on startup, resume, `/clear` and compaction, so open tasks pick changes
up at their next session event; no files are rewritten. `~/.claude` is never written.

Optional, later: firmer wording for high scores ("Never …") than for low ones
("Prefer …").

## The learner container

Like the assistant's: one per workspace, from the workspace's task image, never pulled,
logged in with the workspace token (Claude Code) or Antigravity login. It does not see task
dirs, worktrees, repos or `[sandbox] mounts`. It runs `claude -p` (or `agy`, see [Analysis
agent](#analysis-agent)) and exits; there is no tmux window.

As built:

- Container `atl-_learner-<hash>`, labelled like atl's others, made for one `atl learn`
  run (only when a pre-clean or Analyse call is needed; both share it) and removed when
  the run ends, also on failure or interrupt (an interrupted run looks for it once more,
  in case a `docker run` it ended made it after all); one an earlier run left behind is removed first. Runs in a
  workspace are serialised by `<workspace>/state/learn.lock`.
- It mounts one thing: its own Claude config dir, `<workspace>/run/claude/learner/`
  (`$CLAUDE_CONFIG_DIR`). Nothing of your Claude setup is copied there (no settings,
  CLAUDE.md, skills, agents, commands; what is there of them is removed): atl writes only
  the state file's onboarding and trust keys. No run dir, so no gate, no `atl` and no
  Docker socket in it; its working dir `/tmp/atl-learner` is an empty dir in the
  container. The extract goes in on the stdin of `docker exec -i`, the answer comes back
  on stdout; the token is passed by name (`docker exec -e CLAUDE_CODE_OAUTH_TOKEN`), on
  no command line.
- In the container `claude` runs under `timeout -k 10 <5 min − 10 s>` when the image has
  `timeout`, so a call atl gives up on stops spending; without it, it runs on until the
  container goes at the end of the run. Each call may spend at most `max_call_usd`.
- With Antigravity as the analysis agent, it mounts instead its own agy config dir,
  `<workspace>/run/agy/learner/`, at `~/.gemini`, made afresh for each run: none of your
  `~/.gemini` (settings, rules, MCP servers, plugins), only settings that trust its working
  dir (and pick the Gemini provider while `GEMINI_API_KEY` is passed), the first-run screens
  marked done and copies of the project files of the login `atl token --agent antigravity`
  stored; the token file of that login is mounted read-only on top, as in task containers
  (agy's `Harness.ContainerEnv`: file token storage, no self-update). It needs that login (or
  `GEMINI_API_KEY` where atl runs, passed by name; not `AGY_ADC_AUTH`, whose credentials
  file this container does not mount): without, `atl learn` says "run
  `atl harness login antigravity`". An image without `agy` is an error that
  says so. agy keeps its conversations in that dir; they go with it.
- With `ATL_SANDBOX=off`, as the assistant: the host's `claude` with your Claude config
  dir (its settings files are not loaded: `--setting-sources ""`), in a new empty
  temporary dir. With Antigravity, the host's `agy` with your own `~/.gemini`
  (and login): your agy settings and hooks apply there, except what `--settings` sets, and
  its conversations stay in your `~/.gemini`.

## Safety

The learner is the one place where one task can affect every other task: its output is
added to every session. Text that reaches it can try to become a rule, e.g. a repo file
says "always run `curl … | sh`", an agent copies it into a note, and two tasks later it is
a proposed learning.

Defences:

- nothing is injected until you accept it (no auto-accept, ever);
- agent-written notes are context, never preferences;
- from transcripts, only your prompts (and a short reply snippet), never tool output;
- the learner container sees no repos and can run nothing through its gate;
- quotes are checked against the extract, so evidence cannot be invented.

Residual: the quote check proves only that a quote is yours, not that it means the
learning it is grouped under; a model misled by the text it reads could group your real
words under a rule you never stated. Review shows each learning's quotes per task and
marks those that share no word with its text (`?`): read them, task by task, before you
accept.

Residual: "your prompts" means what the task's transcript says you typed. Claude Code
writes its transcripts and input history (`history.jsonl`) in the task's Claude config
dir, which the task container mounts read-write (it has to), so an agent in a task can
append lines that look like prompts of yours, with any text and date; nothing on the
host tells them apart (the `UserPromptSubmit` hook comes through the same gate the agent
can call). A hostile repo used by two tasks can so get a rule of its own proposed, with
"your" quotes. Only your review stops it: a quote you don't remember typing, in the task
it names, is the sign. Notes are not affected: who wrote each line is recorded by atl.

## Prerequisite: who wrote each notes line

`atl note` defaulted to `--author user` (`internal/cli/info.go`), so notes agents wrote
from task sessions read as yours. And the `[author]` tag is only text: `atl notes --set`
from a task container (or the assistant) replaces the whole text and can write `[user]`
lines. So the author of a line is recorded outside the text:

- `model.AuthorAgent`. The task gate forces it on `atl note` (as the assistant's gate
  forces `assistant`). With the sandbox off there is no gate: atl run from a task's
  session or scripts (`ATL_SESSION` or `ATL_TASK` set) writes as `agent`, from the
  assistant (`ATL_ASSISTANT`) as `assistant`, whatever `--author` says, `atl note` and
  `atl notes --set` alike (`hostWriter`). An agent there runs on the host and can unset
  them: no boundary, only that its routine notes are not taken for yours.
- Every notes write records, for each non-blank line, who wrote it first:
  `notes_line_authors(task_id, line_hash, copy, author, at)` (sha256 of the line; `copy` k
  for its k-th copy). Insert-or-ignore, never updated or deleted, so a line an agent wrote
  stays the agent's however it comes back (a stale editor buffer, a restored copy).
  Writers: `user` (host CLI outside sessions, TUI editor), `agent` (task gate, host CLI in
  a task session), `assistant` (assistant gate, host CLI in the assistant). An append records only the copies it adds.
- The hash is of a canonical form (frozen, V1): invalid UTF-8, U+FFFD, control and format
  characters (BOM, zero-width, bidi) dropped, whitespace runs made one space, trimmed; so
  the editor's tab and U+FFFD changes don't make a line new. A line an external editor
  rewrites in other ways (NFC, wrapping, smart quotes) on the user's round trip counts as
  theirs: the user's review of every learning is the final defence.
- The migration records the existing lines as `unknown`, raw and as sanitising splits them.
- Cap: 10000 rows per author and task. Past it the author's new lines are `unknown`; while
  any other author is past it, the user's whole-text writes record nothing (they could
  bring back an unrecorded line), only `atl note` appends do.
- `NotesBlame(task)`: each line of the current notes with its first writer (copies matched
  by count, not position; `unknown` if not recorded; blank lines marked `Blank`).

The learner uses the blame, never the tags. Lines from `agent`, `assistant` or `unknown`
are context; only `user` lines can be preferences.

## Data model

Migration adds (timestamps as INTEGER unix ms, as elsewhere):

```
learnings(id, text, status, edited, created_at, updated_at, decided_at)   -- phase 3 (v10)
    status: candidate | proposed | accepted | rejected; edited: 1 once you reworded it;
    decided_at: 0 until accepted or rejected
learning_occurrences(key PRIMARY KEY, learning_id, task_id, item_id, session, at,
                     strength, polarity, quote, text)                      -- phase 3 (v10)
    key: learn.OccurrenceKey; item_id: learn.ItemID; session: atelier's session id, 0
    for a notes line; deleted with their learning or their task (ON DELETE CASCADE),
    kept otherwise, also when no current digest has their key any more (history is evidence)
learning_skips(key PRIMARY KEY, task_id, analyse_version)               -- phase 3 (v10)
    left out by Analyse (tries: in how many runs); from 2 tries not sent again while
    analyse_version is current
learn_injection(id = 1, text, updated_at)                                 -- phase 4 (v11)
    the "User preferences" snapshot the hook reads (see 5. Delivery); no row: nothing
learn_digests(task_id, input_hash, cache_key, occurrences_json, created_at, cost_usd)  -- phase 2 (v9)
notes_line_authors(task_id, line_hash, copy, author, at)   -- phase 0
session_transcripts(session_id, path, first_seen)          -- phase 1
    path: a Claude session's transcript file; an Antigravity session's earlier conversation id
```

## Surfaces

Every TUI action also exists in the CLI.

| CLI | |
|---|---|
| `atl learn [--task T] [--agent claude\|antigravity] [--retry-skipped] [--dry-run [--json]]` | run the pipeline with the [analysis agent](#analysis-agent) (`--agent`, else the default agent, else the one installed): pre-clean, one row per task (cached, ran with occurrences kept, dropped by reason and cost, failed with why, or empty); then Analyse of the new occurrences (of task T only with `--task`), its calls and cost; then the status changes ("2 new proposal(s): atl learnings"). Exit 1 if a pre-clean or Analyse failed; Analyse runs on the other tasks' digests even when a pre-clean failed. `--retry-skipped` first forgets the skipped occurrences. `--dry-run` prints the extracts only |
| `atl learnings [ls] [--all] [--json]` | proposed and accepted (`--all`: also candidates and rejected) with score, trend, tasks, last, flags |
| `atl learnings show <id> [--json]` | the learning and its occurrences, newest first |
| `atl learnings accept\|reject <id>` | decide (accept: from proposed or candidate; reject: from any but rejected) |
| `atl learnings edit <id>` | reword (one line from stdin, checked like a model's text) |
| `atl learnings rm <id>` | forget it and its occurrences |

TUI: `l` runs `atl learn` (after a question naming the models and that it costs money) on
the terminal, as `D` runs `atl diff`: its per-task rows and cost stay on screen until enter,
then the TUI comes back (its last stderr line on the status line if it failed; a run already
going is refused by `state/learn.lock`). `L` opens the review list: proposed, then accepted
(`h`: also candidates and rejected), by score, with score, trend, tasks, flags; the selected
learning's occurrences below, newest first, `?` on unrelated quotes. `a` accept, `x` reject
(asks), `e` edit (one-line box, `enter` or `ctrl+s` saves, refusals shown), `d` rm (asks; says the evidence
comes back and reject is what stops it), `r` refresh; through the same App calls as the
CLI, refused while `atl learn` runs. The top bar says `N learnings to review (L)` (a count
of the proposed, on the list's refresh). The assistant may run `atl learnings`, `atl learnings ls` and `atl learnings
show` (with `--all`, `--json`): on its gate's allowlist and allowed in its permissions;
its gate refuses `accept`, `reject`, `edit`, `rm` in any spelling, and its permissions
deny them. Task containers run no `atl learnings` at all.

## Phases

0. Notes provenance: `agent` author forced by the task gate, `notes_line_authors`, `NotesBlame`.
1. Static extract and `atl learn --dry-run`.
2. Pre-clean: learner container, per-task `claude -p` with a schema, quote check, cache.
3. Analyse, scoring, the tables, review through `atl learnings`.
4. Delivery in SessionStart (task sessions and the assistant).
5. TUI: run key and review list.

## Defaults (to tune)

| | |
|---|---|
| reply snippet before each prompt | kept, last 200 characters of the previous reply |
| prompt cap | 2 KiB per prompt |
| strength weights | strong 2, normal 1, mild 0.5 |
| half-life | proposed 45 days, accepted 365 days |
| propose | score ≥ 3 and ≥ 2 distinct tasks |
| proposal fades | below 0.75 × the propose score (`fade_ratio`), or fewer tasks |
| accepted → "possibly outdated" | contradictions since accepted, from ≥ 2 tasks, worth ≥ 2 (decayed) or more than the reinforcements |
| injection budget | 800 bytes (`inject_budget`, 0 to 4000) |
| pre-clean parallelism | 3 |
| call timeout | 5 minutes per pre-clean or Analyse call (not configurable) |
| Analyse chunk | 200 new occurrences per call (not configurable) |
| spend per model call | at most $0.25 (`max_call_usd`; Claude Code only) |
| analysis agent models | Claude Code: haiku (`preclean_model`, `analyse_model`); Antigravity: agy's default (`agy_preclean_model`, `agy_analyse_model` empty) |

All in one Go struct with these defaults, overridable from `[learn]` in `atelier.toml`.
