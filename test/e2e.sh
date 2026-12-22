#!/usr/bin/env bash
# End-to-end test for atelier: builds atl, creates fake repos and a project in
# a temp dir, and exercises doctor → new → session → hooks → ro guard → status
# line → copy relay → crash recovery → resume → open --session → diff → pr →
# close (done) → notes → close (cancelled) → reopen → close and repo add from the task's own session →
# resources (atl res, suspend, free, prune --dry-run, rm) → antigravity against
# an isolated tmux server (the copy relay is the real `atl gate`, with a second
# tmux server as the terminal). `claude`, `gh`, `agy` and `docker` are stub
# scripts (test/stubs, test/stubs/antigravity, test/stubs/docker). Requires bash,
# go, git, tmux and jq or python3. Run from anywhere: test/e2e.sh. Prints
# "E2E OK" on success.

# `done` is a status here (atl status <task> done), not the end of a loop.
# shellcheck disable=SC1010
set -euo pipefail

ROOT="$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)"
STUBS="$ROOT/test/stubs"

fail() {
	echo "E2E FAIL: $*" >&2
	exit 1
}
step() { echo "--- $*"; }

for tool in git tmux go; do
	command -v "$tool" >/dev/null || fail "$tool not found on PATH"
done
if command -v jq >/dev/null; then
	JSON=jq
elif command -v python3 >/dev/null; then
	JSON=python3
else
	fail "need jq or python3"
fi

W="$(cd "$(mktemp -d "${TMPDIR:-/tmp}/atl-e2e.XXXXXX")" && pwd -P)"
SOCK="atl-e2e-$$"
export TMUX_TMPDIR="$W/t" # keeps the isolated server's socket inside $W
mkdir -p "$TMUX_TMPDIR"

OUTER="$SOCK-outer" # the copy relay's terminal (see "copy relay")
GATE_PID=

cleanup() {
	local rc=$?
	if [[ -n $GATE_PID ]]; then kill "$GATE_PID" 2>/dev/null || true; fi
	tmux -L "$OUTER" kill-server >/dev/null 2>&1 || true
	tmux -L "$SOCK" kill-server >/dev/null 2>&1 || true
	if [[ $rc -ne 0 && -n "${KEEP_E2E:-}" ]]; then
		echo "keeping $W" >&2
	else
		rm -rf "$W"
	fi
	exit $rc
}
trap cleanup EXIT

# Build with the caller's environment (Go caches live under the real $HOME).
step build
mkdir -p "$W/bin"
(cd "$ROOT" && CGO_ENABLED=0 go build -buildmode=exe -o "$W/bin/atl" ./cmd/atl) || fail "go build"

# Isolated environment.
unset TMUX TMUX_PANE CLAUDE_CONFIG_DIR
# git takes config from the environment too (GIT_CONFIG_PARAMETERS and
# GIT_CONFIG_COUNT, e.g. when run under `git -c`), and GIT_DIR & co. point it
# at the caller's repo: only the config files below may count. Likewise for
# atl's own ATL_* (e.g. ATL_SANDBOX_ID when run inside a task container).
for v in $(compgen -e); do
	if [[ $v == GIT_* || $v == ATL_* ]]; then unset "$v"; fi
done
# atl picks the agent harness by what is on PATH: a claude or agy installed
# here must not count, so the directories that have one are left out.
clean_path=
IFS=: read -r -a path_dirs <<<"$PATH"
for d in "${path_dirs[@]}"; do
	if [[ -z $d || -e $d/claude || -e $d/agy ]]; then continue; fi
	clean_path+="${clean_path:+:}$d"
done
export PATH="$W/bin:$STUBS:$clean_path"
# Sessions that run Antigravity: only the stub agy on PATH.
AGY_PATH="$W/bin:$STUBS/antigravity:$clean_path"
for tool in git tmux "$JSON"; do
	command -v "$tool" >/dev/null || fail "$tool is only in a directory on PATH that has claude or agy too"
done
export HOME="$W/home"
export ATL_REPOS="$W/repos"
export ATL_TASKS="$W/tasks"
export ATL_WORKSPACES="$W/workspaces"
WS="$ATL_WORKSPACES/e2e" # made by `atl workspace new` below
export ATL_TMUX_SOCKET="$SOCK"
export GIT_CONFIG_GLOBAL="$W/gitconfig"
export GIT_CONFIG_NOSYSTEM=1
export SHELL=/bin/sh
# The sandbox is on by default; this test runs sessions next to atl (the
# stub claude records what it gets there), so it switches the sandbox off.
export ATL_SANDBOX=off
export E2E_OUT="$W/out"
export E2E_LOG="$W/out/claude.log"
export E2E_GH_LOG="$W/out/gh.log"
mkdir -p "$HOME" "$ATL_REPOS" "$ATL_TASKS" "$E2E_OUT" "$W/origin" "$W/seed"
touch "$E2E_LOG"
cat >"$GIT_CONFIG_GLOBAL" <<'EOF'
[user]
	name = E2E
	email = e2e@example.com
[init]
	defaultBranch = main
[advice]
	detachedHead = false
EOF

# The repos dir has no default and must hold a git repo: while $ATL_REPOS
# has none, atl workspace new refuses (the workspace is made once the fake
# repos are cloned, below).
if out="$(atl workspace new e2e 2>&1)"; then fail "atl workspace new took a repos dir without git repos: $out"; fi
[[ $out == *"repos (from \$ATL_REPOS): $ATL_REPOS has no git repos in it"* ]] || fail "atl workspace new, no repos: $out"
[[ ! -e $WS ]] || fail "refused atl workspace new made $WS"

# ---- helpers ---------------------------------------------------------------

tm() { tmux -L "$SOCK" "$@"; }

# start_tmux starts the isolated server. After `tm kill-server` the old
# server may still be exiting: a client that reaches it fails with "server
# exited unexpectedly", so it tries again for a few seconds.
start_tmux() {
	local i
	for i in $(seq 50); do
		tm -f /dev/null new-session -d -s placeholder "sleep 86400" 2>/dev/null && return
		sleep 0.1
	done
	tm -f /dev/null new-session -d -s placeholder "sleep 86400" || fail "start tmux server"
}

# ls_json prints `atl ls --status all --json`.
ls_json() { atl ls --status all --json; }

# task_field SLUG FIELD → the task's field.
task_field() {
	if [[ $JSON == jq ]]; then
		ls_json | jq -r --arg s "$1" --arg f "$2" '.[] | select(.slug == $s) | .[$f] // empty'
	else
		ls_json | python3 -c 'import json,sys
for t in json.load(sys.stdin):
    if t["slug"] == sys.argv[1]: print(t.get(sys.argv[2], ""))' "$1" "$2"
	fi
}

# repo_base SLUG REPO → the repo's base_branch from `atl show --json`.
repo_base() {
	if [[ $JSON == jq ]]; then
		atl show "$1" --json | jq -r --arg r "$2" '.repos[] | select(.name == $r) | .base_branch'
	else
		atl show "$1" --json | python3 -c 'import json,sys
for r in json.load(sys.stdin)["repos"]:
    if r["name"] == sys.argv[1]: print(r["base_branch"])' "$2"
	fi
}

# sess_field SLUG FIELD → the field of the task's last session ("" if none).
sess_field() {
	if [[ $JSON == jq ]]; then
		ls_json | jq -r --arg s "$1" --arg f "$2" '.[] | select(.slug == $s) | (.sessions // [])[-1][$f] // empty'
	else
		ls_json | python3 -c 'import json,sys
for t in json.load(sys.stdin):
    if t["slug"] == sys.argv[1] and t.get("sessions"): print(t["sessions"][-1].get(sys.argv[2], ""))' "$1" "$2"
	fi
}

# sess_count SLUG → number of sessions of the task.
sess_count() {
	if [[ $JSON == jq ]]; then
		ls_json | jq -r --arg s "$1" '.[] | select(.slug == $s) | (.sessions // []) | length'
	else
		ls_json | python3 -c 'import json,sys
for t in json.load(sys.stdin):
    if t["slug"] == sys.argv[1]: print(len(t.get("sessions") or []))' "$1"
	fi
}

expect_eq() { # what got want
	[[ "$2" == "$3" ]] || fail "$1: got '$2', want '$3'"
}

expect_state() { # slug state context
	expect_eq "session state ($3)" "$(sess_field "$1" state)" "$2"
}

# wait_for DESC CMD... retries CMD for up to 10s.
wait_for() {
	local desc="$1"
	shift
	local i
	for ((i = 0; i < 100; i++)); do
		if "$@"; then return 0; fi
		sleep 0.1
	done
	fail "timed out waiting for: $desc"
}

# hook EVENT JSON → runs `atl hook EVENT` with JSON on stdin, returns its exit code.
hook() {
	local rc=0
	printf '%s' "$2" | atl hook "$1" || rc=$?
	return $rc
}

# ---- fake repos and project ------------------------------------------------

step "fake repos"
# atl pr hands gh the GitHub repository of the pinned origin, which is the
# literal remote.origin.url, so api's origin is a GitHub URL; the user's own
# (global) rule sends every fetch and push to the local bare repo. docs keeps
# a local path as its origin.
API_URL="https://github.com/example/api.git"
cat >>"$GIT_CONFIG_GLOBAL" <<EOF
[url "$W/origin/api.git"]
	insteadOf = $API_URL
EOF
for r in api docs; do
	git init -q --bare "$W/origin/$r.git"
	git -C "$W/origin/$r.git" symbolic-ref HEAD refs/heads/main
	git init -q "$W/seed/$r"
	echo "# $r" >"$W/seed/$r/README.md"
	git -C "$W/seed/$r" add README.md
	git -C "$W/seed/$r" commit -q -m "init $r"
	git -C "$W/seed/$r" push -q "$W/origin/$r.git" HEAD:main
	url="$W/origin/$r.git"
	if [[ $r == api ]]; then url="$API_URL"; fi
	git clone -q "$url" "$ATL_REPOS/$r"
done
expect_eq "api origin URL" "$(git -C "$ATL_REPOS/api" config remote.origin.url)" "$API_URL"

# The workspace: atelier.toml takes ATL_REPOS from the environment.
out="$(atl workspace new e2e)" || fail "atl workspace new failed: $out"
[[ $out == "e2e	$WS" ]] || fail "atl workspace new output: $out"
grep -qF "repos = \"$ATL_REPOS\"" "$WS/atelier.toml" || fail "atelier.toml lacks repos: $(cat "$WS/atelier.toml")"
export ATL_WORKSPACE="$WS"
# A repos dir that is not usable: atl refuses to run, saying why and where
# it comes from; doctor fails it.
out="$(ATL_REPOS="$W/nope" atl ls 2>&1)" && fail "atl ls ran with a missing repos dir: $out"
[[ $out == "atl: repos dir (\$ATL_REPOS, which overrides repos in $WS/atelier.toml): $W/nope does not exist"* ]] || fail "atl ls, missing repos dir: $out"
out="$(ATL_REPOS="$W/nope" atl doctor 2>&1)" && fail "atl doctor passed with a missing repos dir: $out"
grep -qE "^FAIL +repos dir +$W/nope does not exist" <<<"$out" || fail "doctor lacks the failing repos dir: $out"

# Make the canonical api clone stale and off its default branch: origin's main
# gains a commit the clone has not fetched, and the clone sits on a local-only
# branch with a local-only commit. Tasks must still branch from origin's main
# (production patches) or, by default, from origin's integration branch dev,
# which is one commit ahead of main and also not fetched yet. docs has only
# main: auto falls back to it.
git clone -q "$W/origin/api.git" "$W/seed/api-upstream"
echo "upstream change" >"$W/seed/api-upstream/upstream.txt"
git -C "$W/seed/api-upstream" add upstream.txt
git -C "$W/seed/api-upstream" commit -q -m "upstream change"
git -C "$W/seed/api-upstream" push -q origin HEAD:main
echo "dev work" >"$W/seed/api-upstream/dev.txt"
git -C "$W/seed/api-upstream" add dev.txt
git -C "$W/seed/api-upstream" commit -q -m "dev work"
git -C "$W/seed/api-upstream" push -q origin HEAD:dev
ORIGIN_DEV="$(git -C "$W/origin/api.git" rev-parse dev)"
git -C "$ATL_REPOS/api" checkout -q -b local-work
echo "local only" >"$ATL_REPOS/api/local.txt"
git -C "$ATL_REPOS/api" add local.txt
git -C "$ATL_REPOS/api" commit -q -m "local only"
ORIGIN_MAIN="$(git -C "$W/origin/api.git" rev-parse main)"
CANON_HEAD="$(git -C "$ATL_REPOS/api" rev-parse HEAD)"
[[ "$(git -C "$ATL_REPOS/api" rev-parse main)" != "$ORIGIN_MAIN" ]] || fail "canonical api main is not stale"

mkdir -p "$WS/config/projects"
cat >"$WS/config/projects/shop.toml" <<'EOF'
# An older atl ran these scripts; atl ignores them now.
setup = 'touch "$E2E_OUT/setup-$ATL_TASK"'
teardown = 'touch "$E2E_OUT/teardown-$ATL_TASK"'

[env]
FOO = "bar"

[[repos]]
name = "api"
mode = "rw"

[[repos]]
name = "docs"
mode = "ro"
EOF

start_tmux

# ---- doctor ----------------------------------------------------------------

step doctor
out="$(atl doctor 2>&1)" || fail "atl doctor failed:
$out"
if grep -q FAIL <<<"$out"; then fail "doctor reported FAIL:
$out"; fi
grep -qE "^ok +workspace +e2e: $WS \(from [$]ATL_WORKSPACE\)$" <<<"$out" || fail "doctor lacks the workspace:
$out"
grep -qE "^ok +repos +[$]ATL_REPOS = $ATL_REPOS \(env\)$" <<<"$out" || fail "doctor lacks repos from env:
$out"
grep -qE "^ok +repos dir +$ATL_REPOS \(2 git repos\)$" <<<"$out" || fail "doctor lacks the repos dir's repos:
$out"
out="$(atl workspace list)" || fail "atl workspace list failed: $out"
grep -qE "^\* e2e +$WS$" <<<"$out" || fail "atl workspace list: $out"

# ---- new -------------------------------------------------------------------

step "new task"
T="$ATL_TASKS/fix-login"
out="$(atl new "Fix login" --project shop)" || fail "atl new failed: $out"
expect_eq "atl new output" "$out" "fix-login	$T"
[[ "$(git -C "$T/api" rev-parse --abbrev-ref HEAD)" == "atl/fix-login" ]] || fail "api worktree not on atl/fix-login"
expect_eq "api worktree base (origin dev)" "$(git -C "$T/api" rev-parse HEAD)" "$ORIGIN_DEV"
expect_eq "api base_branch" "$(repo_base fix-login api)" "dev"
# The backticks are the text CLAUDE.md has, not a command.
# shellcheck disable=SC2016
grep -qF 'branched from `origin/dev`' "$T/CLAUDE.md" || fail "CLAUDE.md does not name the base branch:
$(cat "$T/CLAUDE.md")"
expect_eq "canonical api branch after new" "$(git -C "$ATL_REPOS/api" rev-parse --abbrev-ref HEAD)" "local-work"
expect_eq "canonical api HEAD after new" "$(git -C "$ATL_REPOS/api" rev-parse HEAD)" "$CANON_HEAD"
git -C "$ATL_REPOS/api" worktree list --porcelain | grep -qx "worktree $T/api" || fail "api is not a registered worktree"
[[ ! -e "$T/docs" ]] || fail "docs (ro) must not be a worktree in the task dir"
grep -q "docs.*$ATL_REPOS/docs.*READ-ONLY" "$T/CLAUDE.md" || fail "CLAUDE.md does not list docs as read-only:
$(cat "$T/CLAUDE.md")"
grep -q "ATL_PORT_OFFSET=0" "$T/CLAUDE.md" || fail "CLAUDE.md lacks ATL_PORT_OFFSET=0"
grep -q "$W/bin/atl.*hook SessionStart" "$T/.claude/settings.json" || fail "settings.json hooks do not point at $W/bin/atl:
$(cat "$T/.claude/settings.json")"
grep -q "hook PreToolUse" "$T/.claude/settings.json" || fail "settings.json lacks the PreToolUse hook"
grep -qF "\"command\": \"'$W/bin/atl' statusline\"" "$T/.claude/settings.json" || fail "settings.json lacks the statusLine:
$(cat "$T/.claude/settings.json")"
[[ ! -e "$E2E_OUT/setup-fix-login" ]] || fail "the project's setup ran"
expect_eq "task status" "$(task_field fix-login status)" "active"

# docs is rw here (overriding the project's ro): it has no dev/develop on
# origin, so auto falls back to its default branch.
out="$(atl new "Second task" --project shop --repo docs:rw)" || fail "atl new (second) failed: $out"
expect_eq "second port offset" "$(task_field second-task port_offset)" "100"
expect_eq "second api base_branch" "$(repo_base second-task api)" "dev"
expect_eq "docs base_branch (fallback)" "$(repo_base second-task docs)" "main"
expect_eq "docs worktree base (origin main)" "$(git -C "$ATL_TASKS/second-task/docs" rev-parse HEAD)" \
	"$(git -C "$W/origin/docs.git" rev-parse main)"

# A production patch branches from origin's default branch.
out="$(atl new "Hotfix" --repo api --base production)" || fail "atl new --base production failed: $out"
expect_eq "hotfix api base_branch" "$(repo_base hotfix api)" "main"
expect_eq "hotfix worktree base (origin main)" "$(git -C "$ATL_TASKS/hotfix/api" rev-parse HEAD)" "$ORIGIN_MAIN"
if out="$(atl status hotfix cancelled </dev/null 2>&1)"; then fail "a close off a terminal ran without --yes: $out"; fi
[[ "$out" == *"delete its worktrees, branch and task dir"* && "$out" == *"pass --yes"* ]] ||
	fail "atl status hotfix cancelled without --yes: $out"
expect_eq "hotfix status after a close not confirmed" "$(task_field hotfix status)" "active"
out="$(atl status hotfix cancelled --yes 2>&1)" || fail "atl status hotfix cancelled failed: $out"

# ---- session + hooks -------------------------------------------------------

step "session"
out="$(atl session fix-login)" || fail "atl session failed: $out"
tm has-session -t "=atl-fix-login" 2>/dev/null || fail "tmux session atl-fix-login missing"
has_cid() { [[ -n "$(sess_field fix-login claude_session_id)" ]]; }
wait_for "SessionStart hook from stub claude" has_cid
CID="$(sess_field fix-login claude_session_id)"
expect_state fix-login idle "after SessionStart"
line="$(grep "sid=$CID" "$E2E_LOG" | head -n1)"
[[ "$line" == *"task=fix-login "* && "$line" == *" port=0 "* && "$line" == *" foo=bar "* && "$line" == *" cwd=$T "* ]] ||
	fail "stub claude env/cwd wrong: $line"
[[ "$line" == *"argv=[--add-dir=$ATL_REPOS/docs]" ]] || fail "stub claude argv wrong: $line"

ev() { printf '{"session_id":"%s","cwd":"%s","hook_event_name":"%s"%s}' "$CID" "$T" "$1" "${2:-}"; }
step "hook states"
hook UserPromptSubmit "$(ev UserPromptSubmit)" || fail "hook UserPromptSubmit"
expect_state fix-login running UserPromptSubmit
hook Notification "$(ev Notification ',"notification_type":"permission_prompt","message":"Claude needs your permission to use Bash"')" || fail "hook Notification"
expect_state fix-login waiting "Notification permission_prompt"
hook PostToolUse "$(ev PostToolUse ',"tool_name":"Bash","tool_input":{"command":"ls"}')" || fail "hook PostToolUse"
expect_state fix-login running PostToolUse
hook Stop "$(ev Stop)" || fail "hook Stop"
expect_state fix-login idle Stop
hook Notification "$(ev Notification ',"notification_type":"idle_prompt","message":"Claude is waiting for your input"')" || fail "hook Notification idle"
expect_state fix-login idle "Notification idle_prompt after Stop"

step "ro guard"
rc=0
hook PreToolUse "$(ev PreToolUse ",\"tool_name\":\"Edit\",\"tool_input\":{\"file_path\":\"$ATL_REPOS/docs/README.md\"}")" 2>/dev/null || rc=$?
expect_eq "PreToolUse on ro repo exit code" "$rc" "2"
rc=0
hook PreToolUse "$(ev PreToolUse ",\"tool_name\":\"Write\",\"tool_input\":{\"file_path\":\"$T/api/new.txt\"}")" || rc=$?
expect_eq "PreToolUse on rw worktree exit code" "$rc" "0"

step "status line"
out="$(printf '{"session_id":"%s","cwd":"%s","workspace":{"current_dir":"%s"}}' "$CID" "$T/api" "$T/api" | NO_COLOR=1 atl statusline)" ||
	fail "atl statusline failed"
expect_eq "status line by session id" "$out" "● Fix login"
out="$(printf '{"session_id":"nope","cwd":"%s"}' "$ATL_TASKS/second-task" | NO_COLOR=1 atl statusline)" || fail "atl statusline (cwd) failed"
expect_eq "status line by cwd" "$out" "● Second task"
out="$(printf 'not json' | ATL_TASK=fix-login atl statusline 2>&1)" || fail "atl statusline (bad input) exit code"
expect_eq "status line on bad input" "$out" ""

# ---- copy relay ------------------------------------------------------------

# In a task container wl-copy is atl, linked as wl-copy next to it; it asks
# the task's gate, which puts the text in the clipboard of the terminal on
# the task's tmux session (load-buffer -w: OSC 52). The gate runs here as atl
# starts it, without Docker (only its Docker socket would need the daemon);
# the terminal is a pane of a second tmux server that takes OSC 52
# (set-clipboard on), and atl's server takes any terminal for one that does.
step "copy relay"
mkdir -p "$W/relay"
for tool in wl-copy wl-paste; do ln -s "$W/bin/atl" "$W/relay/$tool"; done
# Reading the clipboard is refused, and prints nothing.
out="$(printf 'x' | ATL_SANDBOX_ID=e2e "$W/relay/wl-paste" 2>/dev/null)" && fail "wl-paste succeeded"
expect_eq "wl-paste output" "$out" ""
atl gate fix-login --task-id "$(task_field fix-login id)" >"$E2E_OUT/gate.log" 2>&1 &
GATE_PID=$!
ctl_sock() { find "$WS/run" -name atl.sock -type s 2>/dev/null | head -n1; }
gate_up() { [[ -n "$(ctl_sock)" ]]; }
wait_for "the gate's control socket" gate_up
CTL="$(ctl_sock)"
relay() { ATL_SANDBOX_ID=e2e ATL_CONTROL_SOCK="$CTL" "$W/relay/wl-copy" "$@"; }
TEXT='echo "copied from a task" \
  --flag=x'
rc=0
printf '%s' "$TEXT" | relay 2>"$E2E_OUT/wl-copy.err" || rc=$?
expect_eq "wl-copy without a terminal on the session: exit code" "$rc" "1"
grep -q "no terminal is attached" "$E2E_OUT/wl-copy.err" || fail "wl-copy without a terminal: $(cat "$E2E_OUT/wl-copy.err")"
tm set-option -as terminal-features ',*:clipboard'
tmux -L "$OUTER" -f /dev/null new-session -d -s term "env -u TMUX tmux -L $SOCK attach-session -t =atl-fix-login" \; \
	set-option -g set-clipboard on || fail "start the terminal's tmux server"
attached() { [[ -n "$(tm list-clients -t =atl-fix-login -F '#{client_name}')" ]]; }
wait_for "a terminal on atl-fix-login" attached
before="$(tm list-buffers | wc -l)"
printf '%s' "$TEXT" | relay || fail "wl-copy failed"
printf '%s' "$TEXT" | relay --primary || fail "wl-copy --primary failed"
expect_eq "tmux paste buffer" "$(tm show-buffer)" "$TEXT"
expect_eq "paste buffers added (the primary selection is not copied again)" "$(($(tm list-buffers | wc -l) - before))" "1"
clipboard() { [[ "$(tmux -L "$OUTER" show-buffer 2>/dev/null)" == "$TEXT" ]]; }
wait_for "the copy in the terminal's clipboard" clipboard
grep -qF "copy  ${#TEXT} bytes for fix-login to the clipboard" "$E2E_OUT/gate.log" || fail "gate log lacks the copy: $(cat "$E2E_OUT/gate.log")"
if grep -qF "copied from a task" "$E2E_OUT/gate.log"; then fail "the gate logged the copied text"; fi
kill "$GATE_PID"
wait "$GATE_PID" 2>/dev/null || true
GATE_PID=
tmux -L "$OUTER" kill-server
rm -rf "$(dirname "$CTL")" # as before the gate: no run dir, nothing for the close to clean up

# ---- crash recovery + resume -----------------------------------------------

step "crash recovery"
tm kill-server
start_tmux
expect_state fix-login stopped "after tmux server crash (startup recover)"

step resume
out="$(atl resume fix-login)" || fail "atl resume failed: $out"
expect_eq "atl resume count" "$out" "1"
resumed() { grep -qF "sid=$CID argv=[--resume=$CID][--add-dir=$ATL_REPOS/docs]" "$E2E_LOG"; }
wait_for "stub claude relaunched with --resume $CID" resumed
expect_state fix-login idle "after resume"
expect_eq "claude session id after resume" "$(sess_field fix-login claude_session_id)" "$CID"
expect_eq "session count after resume" "$(sess_count fix-login)" "1"
tm has-session -t "=atl-fix-login" 2>/dev/null || fail "tmux session atl-fix-login not recreated"
[[ -n "$(sess_field fix-login tmux_target)" ]] || fail "resumed session has no tmux target"

step "open --session (resume an ended session)"
rc=0
atl open fix-login --session 1 --new >/dev/null 2>&1 || rc=$?
expect_eq "open --session with --new exit code" "$rc" "2"
SID="$(sess_field fix-login id)"
hook SessionEnd "$(ev SessionEnd)" || fail "hook SessionEnd"
expect_state fix-login ended "after the user exits claude"
tm kill-window -t "$(sess_field fix-login tmux_target)"
# Attaching needs a terminal, so only the resume before it can succeed here.
out="$(atl open fix-login --session "$SID" </dev/null 2>&1)" && fail "atl open attached without a terminal: $out"
[[ "$out" == *"attach:"* ]] || fail "atl open --session failed before attaching: $out"
resumed_twice() { [[ "$(grep -cF "sid=$CID argv=[--resume=$CID][--add-dir=$ATL_REPOS/docs]" "$E2E_LOG")" == 2 ]]; }
wait_for "stub claude relaunched again with --resume $CID" resumed_twice
expect_state fix-login idle "after open --session"
expect_eq "session count after open --session" "$(sess_count fix-login)" "1"

# ---- diff ------------------------------------------------------------------

step diff
echo "login fixed" >"$T/api/login.txt"
git -C "$T/api" add login.txt
git -C "$T/api" commit -q -m "fix login"
out="$(atl diff fix-login)" || fail "atl diff failed: $out"
[[ "$out" == *"==> api (atl/fix-login vs "* ]] || fail "atl diff header missing:
$out"
[[ "$out" == *"+login fixed"* ]] || fail "atl diff lacks the change:
$out"

# ---- pr --------------------------------------------------------------------

step "pr (unpushed)"
out="$(atl pr fix-login)" || fail "atl pr (unpushed) failed: $out"
[[ "$out" == *"skipped: push atl/fix-login first"* ]] || fail "atl pr did not skip the unpushed branch: $out"
[[ ! -s "$E2E_GH_LOG" ]] || fail "gh was called for an unpushed branch: $(cat "$E2E_GH_LOG")"
expect_eq "status after skipped pr" "$(task_field fix-login status)" "active"

step "pr (pushed)"
heads="$(git -C "$T/api" ls-remote --heads origin atl/fix-login)" || fail "git ls-remote failed"
expect_eq "remote atl/fix-login before manual push (atelier never pushes)" "$heads" ""
[[ ! -s "$E2E_GH_LOG" ]] || fail "gh was called before the manual push: $(cat "$E2E_GH_LOG")"
git -C "$T/api" push -q origin atl/fix-login
out="$(atl pr fix-login)" || fail "atl pr failed: $out"
[[ "$out" == *"https://github.com/example/api/pull/1"* ]] || fail "atl pr output: $out"
expect_eq "gh calls" "$(grep -c '^gh ' "$E2E_GH_LOG")" "1"
grep -qF "[pr][create][--repo][example/api][--head][atl/fix-login][--base][dev]" "$E2E_GH_LOG" || fail "gh not called as expected: $(cat "$E2E_GH_LOG")"
# gh runs in an empty directory of its own (in the worktree it would read the
# task's remotes and run git there), removed afterwards.
gh_cwd="$(sed -n 's/^gh cwd=\(.*\) entries=[0-9]* argv=.*/\1/p' "$E2E_GH_LOG")"
[[ -n "$gh_cwd" && "$gh_cwd" != "$W" && "$gh_cwd" != "$W/"* ]] || fail "gh run in the test's tree: $(cat "$E2E_GH_LOG")"
grep -qF "cwd=$gh_cwd entries=0 " "$E2E_GH_LOG" || fail "gh's directory was not empty: $(cat "$E2E_GH_LOG")"
[[ ! -e "$gh_cwd" ]] || fail "gh's directory $gh_cwd was left behind"
expect_eq "status after pr" "$(task_field fix-login status)" "review"

step "pr (non-GitHub origin)"
# docs's origin is a local path: gh could not be told its repository.
D="$ATL_TASKS/second-task/docs"
echo "docs change" >>"$D/README.md"
git -C "$D" commit -q -am "docs change"
git -C "$D" push -q origin atl/second-task
out="$(atl pr second-task)" || fail "atl pr second-task failed: $out"
[[ "$out" == *"docs	skipped: origin $W/origin/docs.git is not a GitHub repository URL"* ]] ||
	fail "atl pr did not skip docs with its local origin: $out"
expect_eq "gh calls after skipped pr" "$(grep -c '^gh ' "$E2E_GH_LOG")" "1"
expect_eq "second-task status after skipped pr" "$(task_field second-task status)" "active"

# ---- done ------------------------------------------------------------------

step done
echo "dirty" >>"$T/api/login.txt"
if out="$(atl status fix-login done --yes 2>&1)"; then fail "a close of a dirty worktree ran without --force: $out"; fi
[[ "$out" == *"api  1 uncommitted file"* && "$out" == *"pass --force"* ]] || fail "atl status done refusal message: $out"
expect_eq "status after refused done" "$(task_field fix-login status)" "review"
[[ -d "$T/api" ]] || fail "refused done removed the worktree"

out="$(atl status fix-login done --yes --force 2>&1)" || fail "atl status done --force failed: $out"
[[ ! -e "$E2E_OUT/teardown-fix-login" ]] || fail "the project's teardown ran"
[[ ! -e "$T/api" ]] || fail "worktree still exists"
if git -C "$ATL_REPOS/api" worktree list --porcelain | grep -qx "worktree $T/api"; then
	fail "api worktree still registered: $(git -C "$ATL_REPOS/api" worktree list)"
fi
if git -C "$ATL_REPOS/api" rev-parse -q --verify refs/heads/atl/fix-login >/dev/null; then
	fail "branch atl/fix-login was kept"
fi
[[ "$out" == *"fix-login: delete its worktrees and branch atl/fix-login"* ]] || fail "atl status done progress: $out"
if tm has-session -t "=atl-fix-login" 2>/dev/null; then fail "tmux session atl-fix-login still exists"; fi
expect_eq "status after done" "$(task_field fix-login status)" "done"

# ---- notes -----------------------------------------------------------------

step "notes (closed task)"
printf 'Goal: fix login\n  - shipped\n' | atl notes fix-login --set >/dev/null || fail "atl notes --set failed"
atl note fix-login --author assistant "post-mortem done" >/dev/null || fail "atl note failed"
out="$(atl notes fix-login)" || fail "atl notes failed"
expect_eq "notes" "$out" "Goal: fix login
  - shipped
- $(date +%F) [assistant] post-mortem done"
expect_eq "show --notes" "$(atl show fix-login --notes)" "$out"
# an empty stdin with --set is refused (no hint on stderr: /dev/null is no terminal)
if err="$(atl notes fix-login --set </dev/null 2>&1 >/dev/null)"; then fail "atl notes --set with empty stdin succeeded"; fi
case "$err" in *"use --clear"*) ;; *) fail "atl notes --set empty stdin: unexpected error: $err" ;; esac
case "$err" in *"end with ctrl-d"*) fail "stdin hint printed for /dev/null: $err" ;; esac
expect_eq "notes after refused --set" "$(atl notes fix-login)" "$out"
# a bad ref fails before stdin is read (a fifo with no writer would block)
mkfifo "$E2E_OUT/nowriter"
rc=0
timeout 10 atl notes nope --set <>"$E2E_OUT/nowriter" >/dev/null 2>&1 || rc=$?
[ "$rc" -ne 124 ] || fail "atl notes --set read stdin before resolving the task"
[ "$rc" -ne 0 ] || fail "atl notes nope --set succeeded"
atl notes fix-login --clear </dev/null >/dev/null || fail "atl notes --clear failed"
expect_eq "notes after clear" "$(atl notes fix-login)" ""

# ---- cancel ----------------------------------------------------------------

step cancel
echo "wip" >"$ATL_TASKS/second-task/api/wip.txt"
git -C "$ATL_TASKS/second-task/api" add wip.txt
git -C "$ATL_TASKS/second-task/api" commit -q -m "unpushed work"
if out="$(atl status second-task cancelled --yes 2>&1)"; then fail "a close losing a commit ran without --force: $out"; fi
[[ "$out" == *"api   1 unpushed commit"* && "$out" == *"pass --force"* ]] || fail "atl status cancelled refusal message: $out"
out="$(atl status second-task cancelled --yes --force 2>&1)" || fail "atl status cancelled --force failed: $out"
if git -C "$ATL_REPOS/api" rev-parse -q --verify refs/heads/atl/second-task >/dev/null; then
	fail "branch atl/second-task was kept"
fi
expect_eq "status after cancel" "$(task_field second-task status)" "cancelled"
[[ ! -e "$ATL_TASKS/second-task/api" ]] || fail "second-task worktree still exists"
expect_eq "worktrees of api" "$(git -C "$ATL_REPOS/api" worktree list --porcelain | grep -c '^worktree ')" "1"

# ---- reopen ----------------------------------------------------------------

# An open status brings a closed task back, anew: each rw repo on a new
# task branch from its base, at a free port offset (no task is open now).
step reopen
S="$ATL_TASKS/second-task"
out="$(atl status second-task active 2>&1)" || fail "atl status (reopen) failed: $out"
[[ "$out" != *"warning"* ]] || fail "reopen warned: $out"
expect_eq "status after reopen" "$(task_field second-task status)" "active"
expect_eq "port offset after reopen" "$(task_field second-task port_offset)" "0"
expect_eq "reopened api branch" "$(git -C "$S/api" rev-parse --abbrev-ref HEAD)" "atl/second-task"
expect_eq "reopened api commit" "$(git -C "$S/api" rev-parse HEAD)" "$ORIGIN_DEV"
expect_eq "reopened docs branch" "$(git -C "$S/docs" rev-parse --abbrev-ref HEAD)" "atl/second-task"
expect_eq "reopened docs commit" "$(git -C "$S/docs" rev-parse HEAD)" "$(git -C "$W/origin/docs.git" rev-parse main)"
[[ -f "$S/CLAUDE.md" && -f "$S/.claude/settings.json" ]] || fail "reopen did not write CLAUDE.md and settings.json"
grep -q "ATL_PORT_OFFSET=0" "$S/CLAUDE.md" || fail "reopened CLAUDE.md lacks ATL_PORT_OFFSET=0"
out="$(atl session second-task)" || fail "atl session after reopen failed: $out"
has_cid2() { [[ -n "$(sess_field second-task claude_session_id)" ]]; }
wait_for "SessionStart hook in the reopened task" has_cid2
out="$(atl status second-task cancelled --yes 2>&1)" || fail "atl status cancelled (after reopen) failed: $out"
[[ "$out" == *"second-task: end its sessions"* ]] || fail "atl status cancelled (after reopen) progress: $out"
for repo in api docs; do
	if git -C "$ATL_REPOS/$repo" rev-parse -q --verify refs/heads/atl/second-task >/dev/null; then
		fail "branch atl/second-task was kept in $repo"
	fi
done
[[ ! -e "$S" ]] || fail "second-task dir still exists"
expect_eq "worktrees of api after the second cancel" "$(git -C "$ATL_REPOS/api" worktree list --porcelain | grep -c '^worktree ')" "1"

# ---- close from inside the task's tmux session -----------------------------

# A shell in a window of the task's own tmux session closes the task: that
# kills the session, which hangs up on the shell and atl; atl still finishes.
step "close from the task's own tmux session"
out="$(atl new "Self close" --repo api --no-fetch)" || fail "atl new (self close) failed: $out"
out="$(atl session self-close)" || fail "atl session self-close failed: $out"
tm new-window -d -t "=atl-self-close:" "atl status self-close done --yes >'$E2E_OUT/self-close.log' 2>&1; sleep 60" ||
	fail "start a shell window in atl-self-close"
self_closed() { [[ "$(task_field self-close status)" == done ]]; }
wait_for "a close run from the task's own tmux session" self_closed
[[ ! -e "$ATL_TASKS/self-close" ]] || fail "self-close dir still exists: $(cat "$E2E_OUT/self-close.log")"
expect_eq "worktrees of api after a close from inside" "$(git -C "$ATL_REPOS/api" worktree list --porcelain | grep -c '^worktree ')" "1"

# The same from the TUI, run in a pane of the task's session: it stops with
# its terminal, once the close has ended.
step "close from the TUI in the task's own tmux session"
out="$(atl new "Self tui" --repo api --no-fetch)" || fail "atl new (self tui) failed: $out"
out="$(atl session self-tui)" || fail "atl session self-tui failed: $out"
pane="$(tm split-window -d -P -F '#{pane_id}' -t "=atl-self-tui:" "exec env TERM=screen-256color atl")" || fail "split a pane in atl-self-tui"
tui_shows() { [[ "$(tm capture-pane -p -t "$pane")" == *"$1"* ]]; }
wait_for "the TUI" tui_shows "all keys"
tm send-keys -t "$pane" /
wait_for "the TUI's filter" tui_shows "type to filter"
tm send-keys -t "$pane" -l self-tui
tm send-keys -t "$pane" Enter
wait_for "the TUI's list, filtered" tui_shows "esc clears"
tm send-keys -t "$pane" d
wait_for "the TUI's close dialog" tui_shows 'Close "Self tui" as done?'
tm send-keys -t "$pane" Enter
tui_closed() { [[ "$(task_field self-tui status)" == done ]]; }
wait_for "a close run from the TUI in the task's own tmux session" tui_closed
[[ ! -e "$ATL_TASKS/self-tui" ]] || fail "self-tui dir still exists"

# ---- repo add from a pane of the task's own session ------------------------

# A shell split into the session's window adds a repo: that restarts the
# session, which hangs up on the shell and atl; atl still adds the repo and
# resumes the session. The hangup may also hit a git atl runs just then: the
# add then fails cleanly, the session resumed, and works when run again.
step "repo add from a pane of the task's own session"
out="$(atl new "Self add" --repo api --no-fetch)" || fail "atl new (self add) failed: $out"
out="$(atl session self-add)" || fail "atl session self-add failed: $out"
self_idle() { [[ "$(sess_field self-add state)" == idle ]]; }
resumes() { grep -c "task=self-add .*--resume" "$E2E_LOG" || true; }
self_resumed() { (($(resumes) > before)); }
self_added() { [[ "$(atl show self-add)" == *$'\n  docs (ro)'* ]]; }
for _ in 1 2 3; do
	wait_for "self-add's session idle" self_idle
	before="$(resumes)"
	tm split-window -d -t "=atl-self-add:" "atl repo add self-add docs:ro --no-fetch >>'$E2E_OUT/self-add.log' 2>&1; sleep 60" ||
		fail "split a pane in atl-self-add: $(cat "$E2E_OUT/self-add.log")"
	wait_for "self-add's session resumed after a repo add from its own pane" self_resumed
	if self_added; then break; fi
done
self_added || fail "docs not added to self-add: $(cat "$E2E_OUT/self-add.log")"
expect_eq "sessions of self-add" "$(sess_count self-add)" "1"
out="$(atl status self-add cancelled --yes 2>&1)" || fail "atl status self-add cancelled failed: $out"

# ---- resources -------------------------------------------------------------

# atl res, atl suspend and atl res free against the stub docker
# (test/stubs/docker), whose daemon is a directory of objects the test makes:
# res-task's container and one it created from an image it built, and a
# container old-task, now in the backlog, left. With the sandbox off a task
# may have something on Docker only if it has a run dir (it ran while the
# sandbox was on), so the test makes theirs.
step "resources"
export E2E_DOCKER="$W/docker"
mkdir -p "$E2E_DOCKER/containers" "$E2E_DOCKER/images"
res_atl() { PATH="$STUBS/docker:$PATH" atl "$@"; }
sha() { # string → its sha256, in hex
	if command -v sha256sum >/dev/null; then
		printf '%s' "$1" | sha256sum | cut -d' ' -f1
	else
		printf '%s' "$1" | shasum -a 256 | cut -d' ' -f1
	fi
}
hex64() { printf '%064d' 0 | tr 0 "$1"; } # digit → a full ID of it
docker_obj() {                             # containers|images ID ASSIGNMENT... → an object of the stub's daemon
	local f="$E2E_DOCKER/$1/$2"
	shift 2
	printf '%s\n' "$@" >"$f"
}
docker_calls() { cat "$E2E_DOCKER/calls" 2>/dev/null || true; }
# res_task SLUG → the task's group and rest marker in atl res --json, then
# its objects, "kind name state" each.
res_task() {
	if [[ $JSON == jq ]]; then
		res_atl res --json | jq -r --arg s "$1" '.tasks[] | select(.slug == $s) |
			"group=\(.group) rest=\(.rest)", (.objects[] | "\(.kind) \(.name) \(.state // "")")'
	else
		res_atl res --json | python3 -c 'import json,sys
for t in json.load(sys.stdin)["tasks"]:
    if t["slug"] == sys.argv[1]:
        print("group=%s rest=%s" % (t["group"], t["rest"]))
        for o in t["objects"]: print("%s %s %s" % (o["kind"], o["name"], o.get("state") or ""))' "$1"
	fi
}

out="$(atl new "Res task" --repo api --no-fetch)" || fail "atl new (res-task) failed: $out"
out="$(atl new "Old task" --repo api --no-fetch)" || fail "atl new (old-task) failed: $out"
out="$(atl status old-task backlog --yes 2>&1)" || fail "atl status old-task backlog failed: $out"
out="$(atl session res-task)" || fail "atl session res-task failed: $out"
has_rcid() { [[ -n "$(sess_field res-task claude_session_id)" ]]; }
wait_for "SessionStart hook in res-task" has_rcid
RCID="$(sess_field res-task claude_session_id)"
RH="$(sha "$ATL_TASKS/res-task")" OH="$(sha "$ATL_TASKS/old-task")"
RID="res-task-${RH:0:6}" OID="old-task-${OH:0:6}" NS="atl_${RH:0:6}"
mkdir -p "$WS/run/${RH:0:12}" "$WS/run/${OH:0:12}"
AGENT="$(hex64 a)" DB="$(hex64 b)" CACHE="$(hex64 c)"
docker_obj images "$(hex64 1)" "tags=atelier-task:latest" "size=1500000000"
docker_obj images "$(hex64 2)" "tags=$NS-web:latest" "label=atelier.task" "sandbox=$RID" "size=200000000"
docker_obj images "$(hex64 3)" "tags=redis:7" "size=40000000"
docker_obj containers "$AGENT" "name=atl-$RID" "state=running" "label=atelier.agent" "sandbox=$RID" \
	"image=sha256:$(hex64 1)" "ref=atelier-task" "size=50000000"
docker_obj containers "$DB" "name=$NS-db-1" "state=running" "label=atelier.task" "sandbox=$RID" \
	"image=sha256:$(hex64 2)" "ref=$NS-web" "size=1000000"
docker_obj containers "$CACHE" "name=atl_${OH:0:6}-cache-1" "state=exited" "label=atelier.task" "sandbox=$OID" \
	"image=sha256:$(hex64 3)" "ref=redis:7" "size=2000000"

step "atl res"
out="$(res_atl res 2>&1)" || fail "atl res failed: $out"
[[ $out == "TOTAL  2 tasks · 3 containers (2 running) · CPU "* ]] || fail "atl res lacks the TOTAL line: $out"
for name in res-task "atl-$RID" "$NS-db-1" old-task; do
	grep -qF -- "$name" <<<"$out" || fail "atl res lacks $name: $out"
done
out="$(res_task res-task)" || fail "atl res --json failed"
for want in "group=task rest=" "container atl-$RID running" "container $NS-db-1 running" "image $NS-web:latest "; do
	grep -qF -- "$want" <<<"$out" || fail "atl res --json lacks '$want' for res-task: $out"
done
out="$(res_task old-task)" || fail "atl res --json failed"
for want in "group=finished rest=" "container atl_${OH:0:6}-cache-1 exited"; do
	grep -qF -- "$want" <<<"$out" || fail "atl res --json lacks '$want' for old-task: $out"
done

step "atl res: refusals and prune --dry-run"
if out="$(res_atl res rm "atl-$RID" --yes 2>&1)"; then fail "atl res rm removed a task's own container: $out"; fi
[[ $out == *"container atl-$RID is task res-task's own container: use atl "*"suspend res-task"* ]] ||
	fail "atl res rm of the task container: $out"
out="$(res_atl res prune --dry-run 2>&1)" || fail "atl res prune --dry-run failed: $out"
for want in "task old-task (backlog), what it has on Docker removed as its status change would" \
	"  remove containers: atl_${OH:0:6}-cache-1 (exited)" "  remove its run dir and gate log" "$NS-web:latest"; do
	grep -qF -- "$want" <<<"$out" || fail "atl res prune --dry-run lacks '$want': $out"
done
if grep -E '^\[(stop|rm|start)\]|^\[image\]\[rm\]' <<<"$(docker_calls)"; then fail "a refusal or a dry run changed Docker"; fi
[[ -d "$WS/run/${OH:0:12}" ]] || fail "prune --dry-run removed old-task's run dir"

step "atl suspend"
# A window of the user's in the task's tmux session: suspend leaves it (a
# move to backlog would kill the session).
tm new-window -d -t "=atl-res-task:" -n mine "sleep 86400" || fail "open a window in atl-res-task"
out="$(res_atl suspend res-task --yes 2>&1)" || fail "atl suspend failed: $out"
[[ $out == *"suspended res-task: 1 session ended (resumable), 2 containers stopped (kept)"* ]] || fail "atl suspend: $out"
for id in "$AGENT" "$DB"; do
	grep -qxF "[stop][$id]" <<<"$(docker_calls)" || fail "atl suspend did not stop $id: $(docker_calls)"
	grep -qx "state=exited" "$E2E_DOCKER/containers/$id" || fail "container $id still runs"
done
expect_state res-task stopped "after atl suspend"
grep -qx mine <<<"$(tm list-windows -t "=atl-res-task" -F "#{window_name}")" || fail "atl suspend closed the user's window in the task's tmux session"
grep -qxF "group=task rest=suspended" <<<"$(res_task res-task)" || fail "res-task is not marked suspended: $(res_task res-task)"
out="$(res_atl resume res-task)" || fail "atl resume after atl suspend failed: $out"
expect_eq "atl resume count after atl suspend" "$out" "1"
res_resumed() { grep -qF "sid=$RCID argv=[--resume=$RCID]" "$E2E_LOG"; }
wait_for "stub claude relaunched in res-task with --resume $RCID" res_resumed

step "atl res free"
out="$(res_atl res free res-task --yes 2>&1)" || fail "atl res free failed: $out"
[[ $out == *"from res-task: 2 containers removed; volumes, worktrees, conversations and images kept"* ]] || fail "atl res free: $out"
for id in "$AGENT" "$DB"; do
	grep -qxF "[rm][-v][$id]" <<<"$(docker_calls)" || fail "atl res free did not remove $id: $(docker_calls)"
	[[ ! -e "$E2E_DOCKER/containers/$id" ]] || fail "container $id is still there"
done
if grep -qF '[-f]' <<<"$(docker_calls)"; then fail "something was forced: $(docker_calls)"; fi
expect_state res-task stopped "after atl res free"
grep -qxF "group=task rest=freed" <<<"$(res_task res-task)" || fail "res-task is not marked freed: $(res_task res-task)"

step "atl res rm (image)"
out="$(res_atl res rm "$NS-web" --yes 2>&1)" || fail "atl res rm of an image failed: $out"
[[ $out == *"removed image $NS-web"* ]] || fail "atl res rm of an image: $out"
grep -qxF "[image][rm][$NS-web:latest]" <<<"$(docker_calls)" || fail "atl res rm did not untag the image: $(docker_calls)"
[[ ! -e "$E2E_DOCKER/images/$(hex64 2)" ]] || fail "the image is still there"

# A close removes what is left, as ever.
out="$(res_atl status old-task cancelled --yes 2>&1)" || fail "atl status old-task cancelled failed: $out"
out="$(res_atl status res-task cancelled --yes 2>&1)" || fail "atl status res-task cancelled failed: $out"
[[ -z "$(ls -A "$E2E_DOCKER/containers")" ]] || fail "containers left after the closes: $(ls "$E2E_DOCKER/containers")"
[[ ! -e "$WS/run/${RH:0:12}" && ! -e "$WS/run/${OH:0:12}" ]] || fail "a run dir is left after the closes"

# ---- Antigravity -----------------------------------------------------------

# With only agy on PATH (the stub, test/stubs/antigravity) a new session runs
# it without asking, with AGENTS.md and .agents/hooks.json, and gets its
# conversation id from the stub's hooks (agy's JSON, atl hook --harness
# antigravity); a resume runs agy --resume <id>; closing the task removes
# atl's files. The tmux server starts anew with that PATH: a window finds its
# command on the server's.
step "antigravity"
tm kill-server
PATH="$AGY_PATH" start_tmux
agy_atl() { PATH="$AGY_PATH" atl "$@"; }
G="$ATL_TASKS/agy-task"
out="$(agy_atl new "Agy task" --repo api --repo docs:ro --no-fetch)" || fail "atl new (agy) failed: $out"
out="$(agy_atl session agy-task)" || fail "atl session agy-task failed: $out"
[[ $out == agy-* ]] || fail "atl session agy-task did not start an agy window: $out"
has_gcid() { [[ -n "$(sess_field agy-task claude_session_id)" ]]; }
wait_for "the conversation id from the stub agy's hooks" has_gcid
GCID="$(sess_field agy-task claude_session_id)"
GSID="$(sess_field agy-task id)"
expect_state agy-task idle "after agy's first turn (SessionStart, PreInvocation, Stop)"
# agy gets the ro repo by its link in the task dir (it runs commands in the
# first of its workspace dirs in sorted order: the task dir, not the repo).
grep -qF "cid=$GCID argv=[--add-dir][$G/.atl-ro/docs]" "$E2E_LOG" || fail "stub agy argv wrong: $(grep '^agy ' "$E2E_LOG")"
expect_eq "agy's link to docs" "$(readlink "$G/.atl-ro/docs")" "$ATL_REPOS/docs"
grep -q "docs.*$ATL_REPOS/docs.*READ-ONLY" "$G/AGENTS.md" || fail "AGENTS.md does not list docs as read-only"
grep -qF "'$W/bin/atl' hook --harness antigravity PreToolUse" "$G/.agents/hooks.json" ||
	fail ".agents/hooks.json lacks the PreToolUse hook: $(cat "$G/.agents/hooks.json")"
grep -qF '"matcher": "*"' "$G/.agents/hooks.json" || fail ".agents/hooks.json lacks the PreToolUse matcher"
grep -q '^{"injectSteps":\[{"systemMessage":{"systemMessage":"# atelier task context' "$E2E_OUT/agy-start-$GSID.json" ||
	fail "SessionStart did not print agy's injectSteps: $(cat "$E2E_OUT/agy-start-$GSID.json")"

agy_guard() { # path → the decision atl hook --harness antigravity PreToolUse prints
	printf '{"conversationId":"%s","cwd":"%s","hookEventName":"PreToolUse","toolCall":{"name":"write_file","args":{"Path":"%s","Content":"x"}}}' \
		"$GCID" "$G" "$1" | atl hook --harness antigravity PreToolUse
}
out="$(agy_guard "$ATL_REPOS/docs/README.md")" || fail "agy PreToolUse on ro repo exit code"
[[ $out == '{"decision":"deny","reason":"atelier: '*"inside read-only repo docs"* ]] || fail "agy PreToolUse on ro repo: $out"
out="$(agy_guard "$G/.atl-ro/docs/README.md")" || fail "agy PreToolUse through the link exit code"
[[ $out == '{"decision":"deny","reason":"atelier: '*"inside read-only repo docs"* ]] || fail "agy PreToolUse through the link: $out"
out="$(agy_guard "$G/api/new.txt")" || fail "agy PreToolUse on rw worktree exit code"
expect_eq "agy PreToolUse on rw worktree" "$out" '{"decision":"allow"}'

tm kill-window -t "$(sess_field agy-task tmux_target)"
out="$(agy_atl resume agy-task)" || fail "atl resume agy-task failed: $out"
expect_eq "atl resume agy-task count" "$out" "1"
agy_resumed() { grep -qF "cid=$GCID argv=[--resume][$GCID][--add-dir][$G/.atl-ro/docs]" "$E2E_LOG"; }
wait_for "stub agy relaunched with --resume $GCID" agy_resumed
expect_eq "conversation id after resume" "$(sess_field agy-task claude_session_id)" "$GCID"
expect_eq "session count after resume" "$(sess_count agy-task)" "1"

# agy has no SessionEnd hook: its window reports one (atl's own) when agy
# exits 0. A crash (non-zero) leaves the session to crash recovery: stopped,
# and resumed; the user quitting agy (0) ends it: not resumed.
agy_exit() { # status → the stub agy of the agy-task session exits with it; waits for its window to go
	local win
	win="$(sess_field agy-task tmux_target)"
	printf '%s\n' "$1" >"$E2E_OUT/agy-exit-$GSID"
	agy_win_gone() { ! tm list-windows -a -F '#{window_id}' | grep -qxF "$win"; }
	wait_for "the agy window to close after agy exited $1" agy_win_gone
}
agy_exit 3
expect_state agy-task stopped "after agy crashed (no SessionEnd: atl ls recovers it)"
out="$(agy_atl resume agy-task)" || fail "atl resume agy-task after a crash failed: $out"
expect_eq "atl resume agy-task count after a crash" "$out" "1"
agy_relaunched() { [[ "$(grep -cF "cid=$GCID argv=[--resume][$GCID]" "$E2E_LOG")" -ge 2 ]]; }
wait_for "stub agy relaunched after the crash" agy_relaunched
agy_exit 0
agy_ended() { [[ "$(sess_field agy-task state)" == ended ]]; }
wait_for "the agy session ended after agy exited 0" agy_ended
out="$(agy_atl resume agy-task)" || fail "atl resume agy-task after quitting failed: $out"
expect_eq "atl resume agy-task count after quitting agy" "$out" "0"
expect_state agy-task ended "after atl resume of a quit agy session"

out="$(agy_atl status agy-task cancelled --yes 2>&1)" || fail "atl status agy-task cancelled failed: $out"
[[ ! -e "$G" ]] || fail "agy-task dir still exists ($(ls -A "$G")): $out"

echo "E2E OK"
