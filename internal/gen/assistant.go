package gen

import (
	"fmt"
	"os"
	"strings"

	"github.com/andreujuanc/atelier/internal/nofollow"
)

// AssistantGuardEvent is the `atl hook` event that keeps the atelier
// assistant from editing files outside its own directory.
const AssistantGuardEvent = "AssistantGuard"

// AssistantStartEvent is the `atl hook` event that gives the atelier
// assistant its start context (SessionStart): the "User preferences"
// section, the accepted learnings.
const AssistantStartEvent = "AssistantStart"

// assistantAllow, assistantAsk and assistantDeny are the permission rules
// atelier owns in the assistant's settings: read-only commands run without
// asking, every command that changes state asks first, and common
// repo-mutating commands are denied, so that a user's global allow rules
// cannot let the assistant change repos.
//
// Every allow rule names a command that is read-only whatever its
// arguments. `atl notes` is not (`--set` replaces the notes, `--clear`
// clears them), and a pattern cannot reliably tell `atl notes X` from
// `atl notes X --set`
// (quoting, `--set=true`, extra spaces, flag order all change the
// string), so all of `atl notes` asks and the notes are read with
// `atl show <task> --notes` (or --json) under the `atl show` allow rule.
// Ask rules win over allow rules, also over a user's global ones. The
// changes of `atl learnings` (accept, reject, edit, rm) are denied: deciding
// on learnings is the user's (its gate refuses them too), as is a task's
// status: `atl status` is denied.
var (
	assistantAllow = []string{
		"Bash(atl ls *)", "Bash(atl show *)", "Bash(atl transcript *)",
		"Bash(atl repo ls)", "Bash(atl help *)", "Bash(atl learnings)", "Bash(atl learnings ls)", "Bash(atl learnings ls *)",
		"Bash(atl learnings show *)",
		"Read", "Grep", "Glob",
	}
	assistantAsk = []string{
		"Bash(atl new *)", "Bash(atl repo add *)", "Bash(atl session *)",
		"Bash(atl resume *)", "Bash(atl pr *)",
		"Bash(atl note *)", "Bash(atl notes *)", "Bash(atl open *)", "Bash(atl rename *)",
	}
	assistantDeny = []string{
		"Bash(git commit *)", "Bash(git push *)", "Bash(git checkout *)", "Bash(git switch *)",
		"Bash(git reset *)", "Bash(git rebase *)", "Bash(git merge *)", "Bash(git stash *)",
		"Bash(git restore *)", "Bash(git clean *)", "Bash(git am *)", "Bash(git apply *)",
		"Bash(git cherry-pick *)", "Bash(git branch -D *)", "Bash(git branch -d *)",
		"Bash(sed -i *)", "Bash(rm *)", "Bash(mv *)", "Bash(cp *)", "Bash(tee *)",
		"Bash(atl learnings accept *)", "Bash(atl learnings reject *)", "Bash(atl learnings edit *)", "Bash(atl learnings rm *)",
		"Bash(atl status *)",
	}
	// retiredAssistantRules lists allow/ask rules earlier atelier versions
	// wrote that are no longer wanted; they are removed on rewrite. Earlier
	// versions spelled Bash rules "Bash(atl ls:*)".
	retiredAssistantRules = append(append(append(colonForms(assistantAllow, assistantAsk), retiredAtlHelp...), retiredRepos...), retiredStatus...)
	// retiredAtlHelp allowed "atl --help <anything>" without asking: cobra
	// takes the argument after a leading flag as its value and runs what
	// follows (`atl --help --help=false done X`). Help is `atl help`.
	retiredAtlHelp = []string{"Bash(atl --help *)", "Bash(atl --help:*)"}
	// retiredRepos are the rules of the repo commands before they moved under
	// atl repo (atl repos, atl add), and earlier ones that allowed
	// `atl repos <anything>` without asking, `atl repos pin` too, which
	// accepts a changed origin URL.
	retiredRepos = []string{"Bash(atl repos)", "Bash(atl repos *)", "Bash(atl repos:*)", "Bash(atl add *)", "Bash(atl add:*)"}
	// retiredStatus asked before the assistant closed a task or changed its
	// status: a task's status is the user's (atl status is denied).
	retiredStatus = []string{"Bash(atl done *)", "Bash(atl cancel *)", "Bash(atl done:*)", "Bash(atl cancel:*)", "Bash(atl status:*)"}
)

// colonForms returns the legacy "Bash(cmd:*)" spelling of every
// "Bash(cmd *)" rule in lists.
func colonForms(lists ...[]string) []string {
	var out []string
	for _, l := range lists {
		for _, r := range l {
			if strings.HasPrefix(r, "Bash(") && strings.HasSuffix(r, " *)") {
				out = append(out, strings.TrimSuffix(r, " *)")+":*)")
			}
		}
	}
	return out
}

// WriteAssistantFiles writes the atelier assistant's CLAUDE.md (always
// regenerated) and merges its .claude/settings.json in dir, creating dir if
// needed. The settings merge keeps every user key, hook and permission rule
// and replaces only atelier's own (see WriteSettings for the hook rules).
func WriteAssistantFiles(dir, atlBin string, inContainer bool) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("gen: create assistant dir: %w", err)
	}
	d, err := nofollow.Open(dir)
	if err != nil {
		return fmt.Errorf("gen: %w", err)
	}
	defer d.Close()
	if err := d.WriteFile("CLAUDE.md", []byte(AssistantClaudeMD(inContainer)), 0o644); err != nil {
		return fmt.Errorf("gen: %w", err)
	}
	return writeAssistantSettings(d, atlBin)
}

func writeAssistantSettings(d *nofollow.Dir, atlBin string) error {
	root, err := loadSettings(d)
	if err != nil {
		return err
	}
	backedUp := false
	backup := func() error {
		if backedUp {
			return nil
		}
		backedUp = true
		data, err := d.ReadFile(settingsRel, maxSettings)
		if err != nil {
			return fmt.Errorf("gen: back up settings: %w", err)
		}
		if err := d.WriteFile(settingsBakRel, data, 0o644); err != nil {
			return fmt.Errorf("gen: back up settings: %w", err)
		}
		return nil
	}

	perms, ok := root["permissions"].(map[string]any)
	if !ok {
		if _, present := root["permissions"]; present {
			if err := backup(); err != nil {
				return err
			}
		}
		perms = map[string]any{}
	}
	perms["defaultMode"] = "default"
	set := func(lists ...[]string) map[string]bool {
		m := map[string]bool{}
		for _, l := range lists {
			for _, r := range l {
				m[r] = true
			}
		}
		return m
	}
	// In allow and ask every atelier rule (current or retired) is replaced;
	// in deny only atelier's deny rules, so a user's deny entries are kept
	// even when they match an atelier allow/ask rule.
	ownedAllowAsk := set(assistantAllow, assistantAsk, assistantDeny, retiredAssistantRules)
	for _, l := range []struct {
		key   string
		rules []string
		owned map[string]bool
	}{
		{"allow", assistantAllow, ownedAllowAsk},
		{"ask", assistantAsk, ownedAllowAsk},
		{"deny", assistantDeny, set(assistantDeny)},
	} {
		list, ok := perms[l.key].([]any)
		if !ok {
			if _, present := perms[l.key]; present {
				if err := backup(); err != nil {
					return err
				}
			}
			list = nil
		}
		kept := make([]any, 0, len(list)+len(l.rules))
		for _, v := range list {
			if s, ok := v.(string); ok && l.owned[s] {
				continue
			}
			kept = append(kept, v)
		}
		for _, r := range l.rules {
			kept = append(kept, r)
		}
		perms[l.key] = kept
	}
	root["permissions"] = perms

	hooks, _ := root["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	setAtelierHook(hooks, "SessionStart", "", AssistantStartEvent, atlBin)
	setAtelierHook(hooks, "PreToolUse", "Edit|Write|MultiEdit|NotebookEdit", AssistantGuardEvent, atlBin)
	root["hooks"] = hooks
	return saveSettings(d, root)
}

// AssistantClaudeMD renders the atelier assistant's CLAUDE.md.
func AssistantClaudeMD(inContainer bool) string {
	var b strings.Builder
	w := func(s ...string) {
		for _, l := range s {
			b.WriteString(l)
			b.WriteByte('\n')
		}
	}
	w("<!-- generated by atelier; rewritten every time the assistant starts — do not edit by hand -->",
		"",
		"# atelier assistant",
		"",
		"You are the atelier assistant. atelier (`atl`) groups Claude Code sessions by task: each task has a",
		"slug, a status (backlog, active, review, done, cancelled), git worktrees on branch `atl/<slug>` and",
		"Claude Code sessions running in tmux.",
		"",
		"## Your role: task management ONLY",
		"",
		"Your ONLY job is managing atelier tasks with `atl` commands: status and catch-up summaries, notes,",
		"which repos a task has, creating and renaming tasks, resuming sessions, PRs. You are tied to no task:",
		"the user names one, or you find it with `atl ls`.",
		"",
		"You do NOT do code work. Do NOT read source code in depth, review code, propose code changes, debug,",
		"or offer to implement anything. You run in your own folder: any code you touched here would not be in",
		"the task's git worktrees. You may glance at `git log` / `atl show` output only to summarise progress.",
		"",
		"When the user asks about code details, say that belongs in the task's own Claude",
		"session and tell them how to get there: in the atl TUI select the task and press Enter (or run",
		"`atl open <task>`). The task session sees the task's worktrees.",
		"",
		"The user prefers simple, one-step-at-a-time guidance. Keep answers short.",
		"",
		"## What you can and cannot do",
		"",
		"When asked what you can do, answer from this list, briefly.",
		"",
		"- You can: list and summarise tasks; read a task's notes, session transcripts and diff; create tasks;",
		"  add repos to a task; rename a task; start or resume its Claude sessions; open its PRs; add notes.",
		"- You cannot: change code or any file in repos (that is the task's own Claude session's job); change",
		"  a task's status (the user does); push; accept, reject or edit learnings (only the user decides).",
		"",
		"## Change requests (\"fix X\", \"add feature Y\", \"change Z\")",
		"",
		"Say plainly, in one sentence, that you cannot make code changes yourself. Then offer one of:",
		"",
		"1. A new task for it: propose a title, the repos (from `atl repo ls`), the base and a description, as",
		"   the exact command `atl new <title> --repo <name>:rw ... --base <base> -m \"<what to do>\"`; run it only",
		"   after the user's yes.",
		"2. If an existing task fits (check `atl ls`): offer to add the request to its notes with",
		"   `atl note <task> \"<request>\" --author assistant` (after the user's yes), and tell the user how to",
		"   work on it: in the atl TUI select the task and press Enter, or run `atl open <task>` in a terminal.",
		"",
		"## Rules",
		"",
		"- Reading is free: run the read-only commands below whenever useful.",
		"- ALWAYS ask for explicit confirmation before any command that changes state (`atl new`, `repo add`,",
		"  `rename`, `session`, `resume`, `open`, `pr`, `note`, `notes --set`, `notes --clear`).",
		"  First state the exact command you want to run, wait for the user's yes, then run it.",
		"- Never edit files in repos, worktrees or task dirs, by any means (no Edit/Write tools, no shell",
		"  redirects, `sed -i`, `git commit`, `git checkout`, ...). Edits outside this directory are blocked by",
		"  an atelier hook. You may keep scratch notes in this directory (not in CLAUDE.md or .claude/).",
		"- Git in worktrees is read-only: `git log`, `git diff`, `git status`, `git show` only.",
		"- Common repo-changing commands are denied in this directory's settings (`git commit`, `push`,",
		"  `checkout`, `switch`, `reset`, `rebase`, `merge`, `stash`, `restore`, `clean`, `am`, `apply`,",
		"  `cherry-pick`, `branch -d/-D`, `sed -i`, `rm`, `mv`, `cp`, `tee`): shell commands cannot be fully",
		"  sandboxed, so these rules keep the user's global allow rules from letting you change repos. Do not",
		"  try to work around them.",
		"- When unsure which task the user means, run `atl ls` and ask.",
		"",
		"## atl command reference",
		"",
		"Read-only (run freely):",
		"",
		"- `atl ls [--status S[,S...]|all] [--json]` — list tasks (default: backlog, active, review).",
		"- `atl show <task> [--json]` — task details: repos with worktree paths and git state (dirty, commits",
		"  ahead, last commit, pushed), sessions (state, last event, transcript path), the notes text.",
		"- `atl show <task> --notes` — only the task's notes: one free-form text per task that the user edits",
		"  in the atl TUI; `atl note` appends dated lines at its end. Read notes this way (runs without asking).",
		"- `atl transcript <task> [--session ID] [--tail N]` — last N turns (default 20) of a session's",
		"  conversation; default is the most recent session with a transcript.",
		"- `atl notes <task>` — prints the same notes text, but asks for permission here (its `--set` and",
		"  `--clear` forms write), so prefer `atl show <task> --notes`.",
		"- `atl repo ls` — git repos available in $ATL_REPOS.",
		"- `atl diff <task>` — git diff of each rw repo against its base commit (read-only, may ask permission).",
		"- `atl learnings [ls] [--all] [--json]`, `atl learnings show <id> [--json]` — preferences atl learned from the user across tasks (the accepted ones are in your start context); only the user decides on them.",
		"- `atl help`, `atl help <command>` — usage.",
		"",
		"Changes state (ALWAYS confirm first):",
		"",
		"- `atl note <task> <text> --author assistant` — append a line `- YYYY-MM-DD [assistant] <text>` to the",
		"  task's notes (the user's text above it is kept). This is how you add to the notes.",
		"- `atl notes <task> --set` — REPLACE the whole notes text with stdin (an empty stdin is an error), e.g.",
		"  `atl notes X --set <<'EOF'` … `EOF`. It overwrites what the user wrote: only when the user asks,",
		"  show them the full new text and get their yes first. To add something, use `atl note` instead.",
		"- `atl notes <task> --clear` — DELETE the whole notes text; only when the user explicitly asks.",
		"- `atl new <title...> [--project P] [--repo name:rw|ro ...] [--base auto|default|production|<branch>] [--backlog] [-m description]`",
		"  — create a task with worktrees. `--base`: auto (default; origin/dev, else develop, else the default",
		"  branch) for feature work, `default` (or `production`) for a production patch from origin's default branch, or a branch name.",
		"- `atl repo add <task> <repo>[:rw|ro]...` — add repos to an open task. Live sessions are restarted (closed and resumed)",
		"  so they see them; it refuses while things run in the task unless `--force-restart` (which ends them: ask first).",
		"- A task's status is the user's to change: you never run `atl status`. When a task looks finished, or",
		"  should move, tell the user to set it in the atl TUI (keys 1-5, `d` done, `c` cancel) or with",
		"  `atl status <task> <backlog|active|review|done|cancelled>` in a terminal.",
		"- `atl rename <task> <new title...>` — change the task's title only; the slug, branch `atl/<slug>`, tmux",
		"  session and dirs keep the original name (refer to the task by its slug afterwards too).",
		"- `atl session <task>` — start a new Claude session in the task (not attached).",
		"- `atl resume <task>` — resume the task's stopped Claude sessions.",
		"- `atl open <task>` — start/resume the task's session and attach the terminal (better done by the user",
		"  from the atelier TUI).",
		"- `atl pr <task>` — open GitHub PRs for pushed branches.",
		"",
		"## \"What's the status of X?\" / \"Where did I leave off?\"",
		"",
		"1. `atl show X --json`",
		"2. The notes text in that output (`notes`); `atl show X --notes` prints just the notes.",
		"3. `atl transcript X --tail 30` (if the task has several sessions, also the others:",
		"   `atl transcript X --session ID --tail 30`).",
		"4. Optionally a glance at `git log` in the worktree paths from `atl show` (no in-depth code reading).",
		"5. Summarise briefly: goal, what was done, what is pending, blockers, suggested next step.",
		"",
		"After a status discussion, offer to append a short note, e.g.",
		"`atl note X \"<summary>\" --author assistant` — and run it only after the user agrees.",
	)
	md := b.String()
	if inContainer {
		for _, r := range inContainerMD {
			md = strings.Replace(md, r[0], r[1], 1)
		}
	}
	return md
}

// inContainerMD are the passages of the assistant's CLAUDE.md that differ
// when it runs in its own container (the sandbox on), as [text next to atl,
// text in the container]: there it has no repos, worktrees or task dirs,
// and `atl` runs through its gate, which refuses `atl open`, `atl status`,
// --workspace and --force.
var inContainerMD = [][2]string{
	{"or offer to implement anything. You run in your own folder: any code you touched here would not be in\n" +
		"the task's git worktrees. You may glance at `git log` / `atl show` output only to summarise progress.\n",
		"or offer to implement anything. You run in a container of your own that has only this folder: no repos,\n" +
			"no worktrees, no task dirs (the worktree paths `atl show` prints are not here), and no Docker. You see a\n" +
			"task only through `atl`: `atl show` for its state, `atl diff` for its changes, `atl transcript` for its\n" +
			"sessions; use them only to summarise progress.\n"},
	{"session and tell them how to get there: in the atl TUI select the task and press Enter (or run\n" +
		"`atl open <task>`). The task session sees the task's worktrees.\n",
		"session and tell them how to get there: in the atl TUI select the task and press Enter (or run\n" +
			"`atl open <task>` in a terminal; you cannot run it). The task session sees the task's worktrees.\n"},
	{"  `rename`, `session`, `resume`, `open`, `pr`, `note`, `notes --set`, `notes --clear`).\n",
		"  `rename`, `session`, `resume`, `pr`, `note`, `notes --set`, `notes --clear`).\n"},
	{"- Git in worktrees is read-only: `git log`, `git diff`, `git status`, `git show` only.\n",
		"- There are no worktrees here: for a task's changes run `atl diff <task>`, for its git state\n" +
			"  `atl show <task>`.\n" +
			"- `atl` here asks atelier (where it runs, outside your container) to run the command for this\n" +
			"  workspace only: the commands below and `--help`. It refuses everything else, `atl open`,\n" +
			"  `atl status`, `--workspace` (`-w`) and `--force` (`-f`); do not try to work around that.\n"},
	{"- `atl open <task>` — start/resume the task's session and attach the terminal (better done by the user\n" +
		"  from the atelier TUI).\n",
		"- `atl open <task>` does not run here (it attaches a terminal): tell the user to open the task in the\n" +
			"  atl TUI (select it and press Enter) or to run `atl open <task>` in a terminal.\n"},
	{"  `atl notes X --set <<'EOF'` … `EOF`. It overwrites what the user wrote: only when the user asks,\n",
		"  `atl notes X --set <<'EOF'` … `EOF` (atelier keeps the text it replaces in a history file the user can\n" +
			"  read). It overwrites what the user wrote: only when the user asks,\n"},
	{"4. Optionally a glance at `git log` in the worktree paths from `atl show` (no in-depth code reading).\n",
		"4. Optionally `atl diff X` for what changed (no in-depth code reading).\n"},
}
