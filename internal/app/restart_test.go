package app

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/model"
)

// gitInit makes path an empty git repository with one commit.
func gitInit(t *testing.T, path string) {
	t.Helper()
	for _, args := range [][]string{{"init", "-q", "-b", "main", path},
		{"-C", path, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init"}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
}

// With the sandbox on and a live session, AddRepos refuses while things
// run (changing nothing), and otherwise closes the session, replaces the
// container, adds the repo and resumes the same conversation.
func TestAddReposRestartsSandboxedSessions(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	p := e.app.Paths
	if err := os.MkdirAll(filepath.Join(p.RepoPath("api"), ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitInit(t, p.RepoPath("docs"))
	gitInit(t, p.RepoPath("web"))
	task := e.task(t, "boxed", model.StatusActive, true, model.TaskRepo{Name: "api", Mode: model.ModeRW})
	s, err := e.app.NewSession(ctx, "boxed", "")
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, s.ID)
	s = e.session(t, s.ID)
	s.ClaudeSessionID = "cid-1" // as the SessionStart hook would
	if err := e.app.Store.UpdateSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	oldTarget := e.session(t, s.ID).TmuxTarget
	repos := func() []string {
		t.Helper()
		got, err := e.app.Store.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, r := range got.Repos {
			names = append(names, r.Name)
		}
		return names
	}

	sid := fmt.Sprint(s.ID)
	idle := "1\t0\t\t/sbin/docker-init -- sleep infinity\n7\t1\t\tsleep infinity\n8\t0\t" + sid + "\tclaude --resume x\n" +
		"9\t8\t" + sid + "\tnode /mcp/server.js\n"
	fd.ps = idle + "20\t8\t" + sid + "\t/bin/bash -c source snap.sh && eval 'npm run dev'\n21\t20\t" + sid + "\tnpm run dev\n" +
		"30\t1\t\tpython3 -m http.server\n40\t0\t\tbash\n"
	if err := e.app.Store.SetSessionState(ctx, s.ID, model.StateRunning, e.app.now()); err != nil {
		t.Fatal(err)
	}
	_, err = e.app.AddRepos(ctx, "boxed", []RepoArg{{"docs", model.ModeRO}}, AddOpts{NoFetch: true})
	var busy *BusyError
	if !errors.As(err, &busy) {
		t.Fatalf("AddRepos while things run: %v", err)
	}
	name := fmt.Sprintf("claude-%d", s.ID)
	want := []string{"session " + name + ": the agent is working", "session " + name + " runs npm run dev",
		"process 30: python3 -m http.server", "process 40: bash"}
	if !slices.Equal(busy.Running, want) {
		t.Fatalf("running = %q, want %q", busy.Running, want)
	}
	if got := repos(); !slices.Equal(got, []string{"api"}) || len(fd.find("rm")) != 0 || e.session(t, s.ID).TmuxTarget != oldTarget {
		t.Fatalf("a refused AddRepos changed things: repos %v, rm %v", got, fd.find("rm"))
	}

	// Idle, but a background subagent still works (in Claude's own process,
	// so only its Stop hook tells): busy.
	if ok, err := e.app.Store.SetLiveState(ctx, s.ID, -1, model.StateIdle, "subagent: Review the diff", e.app.now()); !ok || err != nil {
		t.Fatalf("SetLiveState = %v, %v", ok, err)
	}
	fd.ps = idle
	_, err = e.app.AddRepos(ctx, "boxed", []RepoArg{{"docs", model.ModeRO}}, AddOpts{NoFetch: true})
	if !errors.As(err, &busy) || !slices.Equal(busy.Running, []string{"session " + name + " works in the background: subagent: Review the diff"}) {
		t.Fatalf("AddRepos with a background subagent: %v", err)
	}
	if running, err := e.app.AddCheck(ctx, "boxed", []RepoArg{{"docs", model.ModeRO}}); err != nil || len(running) != 1 {
		t.Fatalf("AddCheck with a background subagent: %q, %v", running, err)
	}

	// Idle: restarted around the add.
	if ok, err := e.app.Store.SetLiveState(ctx, s.ID, -1, model.StateIdle, "", e.app.now()); !ok || err != nil {
		t.Fatalf("SetLiveState = %v, %v", ok, err)
	}
	os.Remove(filepath.Join(e.out, "argv-"+sid))
	res, err := e.app.AddRepos(ctx, "boxed", []RepoArg{{"docs", model.ModeRO}}, AddOpts{NoFetch: true})
	if err != nil || len(res.Added) != 1 || len(res.Failed) != 0 || res.Restarted != 1 {
		t.Fatalf("AddRepos idle = %+v, %v", res, err)
	}
	if got := repos(); !slices.Equal(got, []string{"api", "docs"}) {
		t.Fatalf("repos %v", got)
	}
	if len(fd.find("rm")) != 1 {
		t.Fatalf("container not replaced: %v", fd.changes())
	}
	if argv := e.argv(t, s.ID); !slices.Equal(argv, []string{"--resume=cid-1", "--add-dir=" + p.RepoPath("docs")}) {
		t.Fatalf("resumed argv %q", argv)
	}
	if got := e.session(t, s.ID); got.TmuxTarget == oldTarget || !got.State.Live() {
		t.Fatalf("session not resumed: %+v", got)
	}
	if !strings.Contains(e.app.Out.(*bytes.Buffer).String(), "restarted 1 session(s) of boxed") {
		t.Fatalf("output:\n%s", e.app.Out.(*bytes.Buffer).String())
	}

	// Forced: things run, the restart goes on.
	fd.ps = idle + "40\t0\t\tbash\n"
	os.Remove(filepath.Join(e.out, "argv-"+sid))
	res, err = e.app.AddRepos(ctx, "boxed", []RepoArg{{"web", model.ModeRO}}, AddOpts{NoFetch: true, Force: true})
	if err != nil || len(res.Added) != 1 || res.Restarted != 1 {
		t.Fatalf("AddRepos forced = %+v, %v", res, err)
	}
	if argv := e.argv(t, s.ID); !slices.Contains(argv, "--add-dir="+p.RepoPath("web")) {
		t.Fatalf("resumed argv %q lacks web", argv)
	}

	// Repos that cannot be added (missing, already there, twice) are found
	// before the sessions are touched: no restart for nothing.
	fd.ps = idle
	rms := len(fd.find("rm"))
	target := e.session(t, s.ID).TmuxTarget
	res, err = e.app.AddRepos(ctx, "boxed", []RepoArg{{"nope", model.ModeRO}, {"docs", model.ModeRO}}, AddOpts{NoFetch: true, Force: true})
	if err != nil || len(res.Added) != 0 || len(res.Failed) != 2 || res.Restarted != 0 {
		t.Fatalf("AddRepos failing = %+v, %v", res, err)
	}
	if len(fd.find("rm")) != rms || e.session(t, s.ID).TmuxTarget != target {
		t.Fatal("sessions restarted for repos that could not be added")
	}

	// An interrupt once the sessions are closed does not stop the rest:
	// the repo is added and the session resumed.
	gitInit(t, p.RepoPath("lib"))
	cctx, cancel := context.WithCancel(ctx)
	fd.onRm = cancel
	os.Remove(filepath.Join(e.out, "argv-"+sid))
	res, err = e.app.AddRepos(cctx, "boxed", []RepoArg{{"lib", model.ModeRO}}, AddOpts{NoFetch: true})
	fd.onRm = nil
	if err != nil || len(res.Added) != 1 || res.Restarted != 1 {
		t.Fatalf("AddRepos interrupted = %+v, %v", res, err)
	}
	if argv := e.argv(t, s.ID); !slices.Contains(argv, "--add-dir="+p.RepoPath("lib")) {
		t.Fatalf("resumed argv %q lacks lib", argv)
	}

	// A live session whose Claude is not in the container, or that has not
	// reported its conversation id: what it runs, or how to resume it, is unknown.
	fd.ps = "1\t0\t\t/sbin/docker-init -- sleep infinity\n7\t1\t\tsleep infinity\n"
	gitInit(t, p.RepoPath("more"))
	_, err = e.app.AddRepos(ctx, "boxed", []RepoArg{{"more", model.ModeRO}}, AddOpts{NoFetch: true})
	if !errors.As(err, &busy) || len(busy.Running) != 1 || !strings.Contains(busy.Running[0], "not found in the container") {
		t.Fatalf("Claude missing from the container: %v", err)
	}
	fd.ps = idle
	fresh, err := e.app.NewSession(ctx, "boxed", "") // no SessionStart yet
	if err != nil {
		t.Fatal(err)
	}
	fd.ps = idle + "50\t0\t" + fmt.Sprint(fresh.ID) + "\tclaude\n"
	_, err = e.app.AddRepos(ctx, "boxed", []RepoArg{{"more", model.ModeRO}}, AddOpts{NoFetch: true})
	if !errors.As(err, &busy) || !slices.Contains(busy.Running, fmt.Sprintf("session claude-%d: has not reported its conversation yet, so it could not be resumed", fresh.ID)) {
		t.Fatalf("session without a Claude id: %v", err)
	}
}

// Without the sandbox, a live session sees a rw worktree added under it:
// no restart. A ro repo reaches Claude only at launch: restart.
func TestAddReposWithoutSandbox(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := e.app.Paths
	gitInit(t, p.RepoPath("docs"))
	e.task(t, "plain", model.StatusActive, true)
	s, err := e.app.NewSession(ctx, "plain", "")
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, s.ID)
	s = e.session(t, s.ID)
	s.ClaudeSessionID = "cid-2"
	if err := e.app.Store.UpdateSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	if need, err := e.app.addNeedsRestart(ctx, s2task(t, e, "plain"), []RepoArg{{"docs", model.ModeRW}}); err != nil || need {
		t.Fatalf("rw without sandbox needs restart: %v %v", need, err)
	}
	if err := e.app.Store.SetSessionState(ctx, s.ID, model.StateRunning, e.app.now()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.AddRepos(ctx, "plain", []RepoArg{{"docs", model.ModeRO}}, AddOpts{NoFetch: true}); !errors.As(err, new(*BusyError)) {
		t.Fatalf("ro while Claude works: %v", err)
	}
	if err := e.app.Store.SetSessionState(ctx, s.ID, model.StateIdle, e.app.now()); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(e.out, fmt.Sprintf("argv-%d", s.ID)))
	res, err := e.app.AddRepos(ctx, "plain", []RepoArg{{"docs", model.ModeRO}}, AddOpts{NoFetch: true})
	if err != nil || res.Restarted != 1 {
		t.Fatalf("ro idle = %+v, %v", res, err)
	}
	if argv := e.argv(t, s.ID); !slices.Equal(argv, []string{"--resume=cid-2", "--add-dir=" + p.RepoPath("docs")}) {
		t.Fatalf("resumed argv %q", argv)
	}
}

func s2task(t *testing.T, e *env, slug string) *model.Task {
	t.Helper()
	task, err := e.app.Store.ResolveTask(context.Background(), slug)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// A forced restart ends a live session that has not reported its conversation id
// (it cannot be resumed) with a warning, instead of relaunching it; the
// repo is still added.
func TestAddReposForcedEndsUnreportedSession(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	gitInit(t, e.app.Paths.RepoPath("docs"))
	e.task(t, "plain", model.StatusActive, true)
	s, err := e.app.NewSession(ctx, "plain", "") // no SessionStart: no Claude id
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, s.ID)
	if _, err := e.app.AddRepos(ctx, "plain", []RepoArg{{"docs", model.ModeRO}}, AddOpts{NoFetch: true}); !errors.As(err, new(*BusyError)) {
		t.Fatalf("unforced add with an unreported session: %v", err)
	}
	os.Remove(filepath.Join(e.out, fmt.Sprintf("argv-%d", s.ID)))
	res, err := e.app.AddRepos(ctx, "plain", []RepoArg{{"docs", model.ModeRO}}, AddOpts{NoFetch: true, Force: true})
	if err != nil || len(res.Added) != 1 || res.Restarted != 0 {
		t.Fatalf("forced add = %+v, %v", res, err)
	}
	if got := e.session(t, s.ID); got.State != model.StateEnded {
		t.Fatalf("unreported session is %s, want ended", got.State)
	}
	if out := e.app.Out.(*bytes.Buffer).String(); !strings.Contains(out, "had not reported its conversation: ended, not resumed") {
		t.Fatalf("no warning:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(e.out, fmt.Sprintf("argv-%d", s.ID))); err == nil {
		t.Fatal("the unreported session was launched again")
	}
	if live, err := e.app.liveSessions(ctx, s2task(t, e, "plain")); err != nil || len(live) != 0 {
		t.Fatalf("live sessions after the restart: %v, %v", live, err)
	}
}

// RestartTask moves a task onto a new container: refused while things run
// (nothing changed), else, or forced, its live sessions are closed, the
// container replaced and the same conversations resumed. StaleTasks finds
// the tasks whose container was made from an older image than its image
// name has now (fakeDocker.oldImage: a container made before atl asked,
// as any has the image ID), which the warning of a kept container names;
// it inspects the containers of all the open tasks at once.
func TestRestartTask(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	task := e.task(t, "boxed", model.StatusActive, true)
	e.task(t, "bare", model.StatusActive, true)    // no container of its own
	e.task(t, "later", model.StatusBacklog, false) // nor this one
	s, err := e.app.NewSession(ctx, "boxed", "")
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, s.ID)
	if err := e.app.Store.SetClaudeSessionID(ctx, s.ID, "cid-1", e.app.now()); err != nil {
		t.Fatal(err)
	}
	sid := fmt.Sprint(s.ID)
	idle := "1\t0\t\t/sbin/docker-init -- sleep infinity\n8\t0\t" + sid + "\tclaude --resume x\n"
	fd.ps = idle
	stale := func() []string {
		t.Helper()
		inspects := len(fd.find("inspect"))
		ts, err := e.app.StaleTasks(ctx)
		if n := len(fd.find("inspect")) - inspects; n > 1 {
			t.Errorf("StaleTasks ran docker inspect %d times for 3 tasks, 1 container; want once", n)
		}
		if err != nil {
			t.Fatal(err)
		}
		var slugs []string
		for _, x := range ts {
			slugs = append(slugs, x.Slug)
		}
		return slugs
	}
	if got := stale(); len(got) != 0 {
		t.Fatalf("stale before a rebuild: %v", got)
	}

	// The image is rebuilt: the container is kept for the live session,
	// with a warning that names the restart.
	fd.oldImage = true
	if got := stale(); !slices.Equal(got, []string{"boxed"}) {
		t.Fatalf("stale after a rebuild: %v", got)
	}
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
	if out := e.app.Out.(*bytes.Buffer).String(); !fd.oldImage || !strings.Contains(out, "or now (restarting its sessions) with `atl restart boxed` (S in the TUI)") {
		t.Fatalf("kept container: replaced %v, output:\n%s", !fd.oldImage, out)
	}

	// Busy: refused, nothing changed.
	if err := e.app.Store.SetSessionState(ctx, s.ID, model.StateRunning, e.app.now()); err != nil {
		t.Fatal(err)
	}
	oldTarget := e.session(t, s.ID).TmuxTarget
	_, err = e.app.RestartTask(ctx, "boxed", false)
	var busy *BusyError
	if !errors.As(err, &busy) || busy.Verb != "restart" || !strings.HasPrefix(err.Error(), "cannot restart task boxed now: things are running in it: session claude-"+sid+": the agent is working") {
		t.Fatalf("RestartTask while things run: %v", err)
	}
	if len(fd.find("rm")) != 0 || e.session(t, s.ID).TmuxTarget != oldTarget {
		t.Fatalf("a refused restart changed things: %q", fd.find("rm"))
	}
	if running, err := e.app.RestartCheck(ctx, "boxed"); err != nil || len(running) != 1 {
		t.Fatalf("RestartCheck = %q, %v", running, err)
	}

	// Idle: restarted onto the current image.
	if ok, err := e.app.Store.SetLiveState(ctx, s.ID, -1, model.StateIdle, "", e.app.now()); !ok || err != nil {
		t.Fatalf("SetLiveState = %v, %v", ok, err)
	}
	if running, err := e.app.RestartCheck(ctx, "boxed"); err != nil || len(running) != 0 {
		t.Fatalf("RestartCheck idle = %q, %v", running, err)
	}
	os.Remove(filepath.Join(e.out, "argv-"+sid))
	if res, err := e.app.RestartTask(ctx, "boxed", false); err != nil || res != (RestartResult{Removed: true, Resumed: 1}) {
		t.Fatalf("RestartTask idle = %+v, %v", res, err)
	}
	if len(fd.find("rm")) != 1 || fd.oldImage {
		t.Fatalf("container not replaced: %q", fd.changes())
	}
	if argv := e.argv(t, s.ID); !slices.Equal(argv, []string{"--resume=cid-1"}) {
		t.Fatalf("resumed argv %q", argv)
	}
	if got := e.session(t, s.ID); got.TmuxTarget == oldTarget || !got.State.Live() {
		t.Fatalf("session not resumed: %+v", got)
	}
	if got := stale(); len(got) != 0 {
		t.Fatalf("stale after the restart: %v", got)
	}

	// Forced: things run, the restart goes on; a current container is
	// replaced all the same.
	if err := e.app.Store.SetSessionState(ctx, s.ID, model.StateRunning, e.app.now()); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(e.out, "argv-"+sid))
	if res, err := e.app.RestartTask(ctx, "boxed", true); err != nil || res.Resumed != 1 {
		t.Fatalf("RestartTask forced = %+v, %v", res, err)
	}
	if len(fd.find("rm")) != 2 {
		t.Fatalf("container not replaced: %q", fd.changes())
	}
	e.argv(t, s.ID)

	// A Docker daemon that does not answer is said as such, not as busy.
	fd.down = true
	if _, err := e.app.RestartTask(ctx, "boxed", false); err == nil || errors.As(err, new(*BusyError)) || !strings.Contains(err.Error(), "cannot reach Docker") {
		t.Fatalf("RestartTask, Docker down: %v", err)
	}
	fd.down = false

	// No container with the sandbox off; none in a closed task.
	sb := e.app.Sandbox
	e.app.Sandbox = nil
	if _, err := e.app.RestartTask(ctx, "boxed", false); err == nil || !strings.Contains(err.Error(), "sandbox is off") {
		t.Fatalf("RestartTask with the sandbox off: %v", err)
	}
	e.app.Sandbox = sb
	e.task(t, "closed", model.StatusDone, false)
	if _, err := e.app.RestartTask(ctx, "closed", false); err == nil || !strings.Contains(err.Error(), "only open tasks") {
		t.Fatalf("RestartTask of a closed task: %v", err)
	}
}

// A restart resumes each session in the harness it was started in (an
// Antigravity session with agy --resume); a session whose harness the new
// container lacks is not dropped silently: the resume's error names it.
func TestRestartTaskHarnesses(t *testing.T) {
	e, fd := sandboxEnv(t)
	t.Setenv("GEMINI_API_KEY", "test-key") // logged in: ready
	ctx := context.Background()
	t.Setenv(harness.EnvVar, "")
	e.task(t, "boxed", model.StatusActive, true)
	addAgy(t, e)
	fd.harnesses = "claude\nagy\n"
	cs, err := e.app.NewSession(ctx, "boxed", "claude")
	if err != nil {
		t.Fatal(err)
	}
	as, err := e.app.NewSession(ctx, "boxed", "antigravity")
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, cs.ID)
	e.argv(t, as.ID)
	for id, conv := range map[int64]string{cs.ID: "cid-1", as.ID: "conv-2"} {
		if err := e.app.Store.SetClaudeSessionID(ctx, id, conv, e.app.now()); err != nil {
			t.Fatal(err)
		}
	}
	putAgyConversation(t, e.app.Paths.AgyDir("boxed"), "conv-2")
	fd.ps = fmt.Sprintf("1\t0\t\t/sbin/docker-init -- sleep infinity\n8\t0\t%d\tclaude\n9\t0\t%d\tagy\n", cs.ID, as.ID)
	clear := func() {
		for _, id := range []int64{cs.ID, as.ID} {
			os.Remove(filepath.Join(e.out, fmt.Sprintf("argv-%d", id)))
		}
	}

	clear()
	if res, err := e.app.RestartTask(ctx, "boxed", false); err != nil || res != (RestartResult{Removed: true, Resumed: 2}) {
		t.Fatalf("RestartTask = %+v, %v", res, err)
	}
	if argv := e.argv(t, cs.ID); !slices.Equal(argv, []string{"--resume=cid-1"}) {
		t.Errorf("claude resumed with %q", argv)
	}
	if argv := e.argv(t, as.ID); !slices.Equal(argv, []string{"--resume", "conv-2"}) {
		t.Errorf("agy resumed with %q", argv)
	}
	if got := e.session(t, as.ID); got.Harness != "antigravity" || !got.State.Live() {
		t.Fatalf("agy session after the restart: %+v", got)
	}

	// The image the new container is made from has no agy any more.
	fd.harnesses = "claude"
	clear()
	res, err := e.app.RestartTask(ctx, "boxed", true)
	if res.Resumed != 1 || err == nil || !strings.Contains(err.Error(), "resume its sessions") ||
		!strings.Contains(err.Error(), fmt.Sprintf("resume session %d: ", as.ID)) || !strings.Contains(err.Error(), "agent harness antigravity") {
		t.Fatalf("RestartTask without agy in the image = %+v, %v", res, err)
	}
	if got := e.session(t, as.ID); got.State.Live() {
		t.Fatalf("agy session live without agy: %+v", got)
	}
}

// A hook of the closed session's Claude may move its row while a restart
// claims it: the claim is tried again from the state the row has now, so
// the session is resumed rather than silently left closed; a row that
// keeps moving is an error. A SQLite trigger plays the hook, firing on the
// claim's own update of the row back to stopped.
func TestRestartTaskRowMovedDuringClaim(t *testing.T) {
	e, _ := sandboxEnv(t)
	ctx := context.Background()
	task := e.task(t, "boxed", model.StatusActive, true)
	s, err := e.app.NewSession(ctx, "boxed", "")
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, s.ID)
	if err := e.app.Store.SetClaudeSessionID(ctx, s.ID, "cid-1", e.app.now()); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", e.app.Paths.DB)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sid := fmt.Sprint(s.ID)

	for _, tc := range []struct {
		name, trigger, err string
	}{
		{"ended by a SessionEnd", `CREATE TRIGGER race BEFORE UPDATE ON sessions
			WHEN OLD.state = 'idle' AND NEW.state = 'stopped'
			BEGIN UPDATE sessions SET state = 'ended' WHERE id = OLD.id; SELECT RAISE(IGNORE); END`, ""},
		{"set running by a prompt", `CREATE TRIGGER race BEFORE UPDATE ON sessions
			WHEN OLD.state = 'idle' AND NEW.state = 'stopped'
			BEGIN UPDATE sessions SET state = 'running' WHERE id = OLD.id; SELECT RAISE(IGNORE); END`, ""},
		{"never still", `CREATE TRIGGER race BEFORE UPDATE ON sessions
			WHEN OLD.state IN ('idle', 'running') AND NEW.state = 'stopped'
			BEGIN UPDATE sessions SET state = CASE OLD.state WHEN 'idle' THEN 'running' ELSE 'idle' END
				WHERE id = OLD.id; SELECT RAISE(IGNORE); END`,
			"session " + sid + ": its state kept changing; not resumed"},
	} {
		os.Remove(filepath.Join(e.out, "argv-"+sid))
		oldTarget := e.session(t, s.ID).TmuxTarget
		// With the session closed, its Claude's hook sets it idle again;
		// the trigger moves it once more when the claim sets it stopped.
		change := func(ctx context.Context) {
			if err := e.app.Store.SetSessionState(ctx, s.ID, model.StateIdle, e.app.now()); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(tc.trigger); err != nil {
				t.Fatal(err)
			}
		}
		n, ran, err := e.app.restartTask(ctx, task, true, "restart", change)
		if _, derr := db.Exec(`DROP TRIGGER race`); derr != nil {
			t.Fatal(derr)
		}
		if tc.err != "" {
			if n != 0 || !ran || err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("%s: restartTask = %d, %v, %v", tc.name, n, ran, err)
			}
			if _, serr := os.Stat(filepath.Join(e.out, "argv-"+sid)); serr == nil {
				t.Fatalf("%s: resumed all the same", tc.name)
			}
			continue
		}
		if n != 1 || !ran || err != nil {
			t.Fatalf("%s: restartTask = %d, %v, %v", tc.name, n, ran, err)
		}
		if argv := e.argv(t, s.ID); !slices.Equal(argv, []string{"--resume=cid-1"}) {
			t.Fatalf("%s: resumed argv %q", tc.name, argv)
		}
		if got := e.session(t, s.ID); got.TmuxTarget == oldTarget || !got.State.Live() {
			t.Fatalf("%s: session not resumed: %+v", tc.name, got)
		}
	}
}

// reportedSession starts a session in task slug whose Claude has reported
// conversation conv, its stub's argv record read and removed.
func (e *env) reportedSession(t *testing.T, slug, conv string) *model.Session {
	t.Helper()
	ctx := context.Background()
	s, err := e.app.NewSession(ctx, slug, "")
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, s.ID)
	os.Remove(filepath.Join(e.out, fmt.Sprintf("argv-%d", s.ID)))
	if err := e.app.Store.SetClaudeSessionID(ctx, s.ID, conv, e.app.now()); err != nil {
		t.Fatal(err)
	}
	return e.session(t, s.ID)
}

// failUpdate makes the store's updates of sessions that match when (a
// SQL condition on OLD and NEW) fail, until the returned func is called.
func failUpdate(t *testing.T, e *env, when string) func() {
	t.Helper()
	db, err := sql.Open("sqlite", e.app.Paths.DB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TRIGGER fail BEFORE UPDATE ON sessions WHEN ` + when +
		` BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if _, err := db.Exec(`DROP TRIGGER fail`); err != nil {
			t.Fatal(err)
		}
	}
}

// A restart that cannot close all the sessions of the task (a session's
// state write fails) goes no further: what it closed is resumed, and the
// error says what failed, the resume of what it could not stop included.
func TestRestartTaskCloseFails(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	task := e.task(t, "plain", model.StatusActive, true)
	a := e.reportedSession(t, "plain", "cid-a")
	b := e.reportedSession(t, "plain", "cid-b")
	failUpdate(t, e, fmt.Sprintf("OLD.id = %d AND NEW.state = 'stopped'", b.ID))

	changed := false
	n, ran, err := e.app.restartTask(ctx, task, true, "restart", func(context.Context) { changed = true })
	if n != 0 || ran || changed || err == nil || !strings.Contains(err.Error(), "task plain: close its sessions: ") ||
		!strings.Contains(err.Error(), "disk I/O error") || !strings.Contains(err.Error(), fmt.Sprintf("session %d: ", b.ID)) {
		t.Fatalf("restartTask = %d, %v, %v (changed %v)", n, ran, err, changed)
	}
	if argv := e.argv(t, a.ID); !slices.Equal(argv, []string{"--resume=cid-a"}) {
		t.Errorf("closed session resumed with %q", argv)
	}
	if got := e.session(t, a.ID); got.TmuxTarget == a.TmuxTarget || !got.State.Live() {
		t.Errorf("closed session not resumed: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(e.out, fmt.Sprintf("argv-%d", b.ID))); err == nil {
		t.Error("the session that could not be stopped was launched again")
	}
}

// resumeSessions resumes what it can and says why not the rest: a session
// with a live window again is left as it is (someone resumed it), and an
// unknown one and one whose claim fails are errors, the others resumed all
// the same. Nothing to resume does nothing; a task closed meanwhile is an
// error, its sessions left closed.
func TestResumeSessionsPartly(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	task := e.task(t, "plain", model.StatusActive, true)
	s2 := e.reportedSession(t, "plain", "cid-2")
	s3 := e.reportedSession(t, "plain", "cid-3")
	closed, err := e.app.stopSessions(ctx, task)
	if err != nil || len(closed) != 2 || !slices.Contains(closed, s2.ID) || !slices.Contains(closed, s3.ID) {
		t.Fatalf("stopSessions = %v, %v", closed, err)
	}
	s1 := e.reportedSession(t, "plain", "cid-1")
	allow := failUpdate(t, e, fmt.Sprintf("OLD.id = %d AND NEW.state = 'idle'", s3.ID))
	argv := func(id int64) bool {
		_, err := os.Stat(filepath.Join(e.out, fmt.Sprintf("argv-%d", id)))
		return err == nil
	}

	n, err := e.app.resumeSessions(ctx, task, []int64{s1.ID, 99999, s2.ID, s3.ID})
	if n != 1 || err == nil || !strings.Contains(err.Error(), "session 99999: ") ||
		!strings.Contains(err.Error(), fmt.Sprintf("claim session %d: ", s3.ID)) || strings.Contains(err.Error(), fmt.Sprintf("session %d:", s1.ID)) {
		t.Fatalf("resumeSessions = %d, %v", n, err)
	}
	if got := e.session(t, s1.ID); got.TmuxTarget != s1.TmuxTarget || argv(s1.ID) {
		t.Errorf("the session running again was touched: %+v", got)
	}
	if got := e.argv(t, s2.ID); !slices.Equal(got, []string{"--resume=cid-2"}) || !e.session(t, s2.ID).State.Live() {
		t.Errorf("s2 resumed with %q", got)
	}
	if got := e.session(t, s3.ID); got.State != model.StateStopped || argv(s3.ID) {
		t.Errorf("s3, its claim failed: %+v", got)
	}
	allow()

	if n, err := e.app.resumeSessions(ctx, task, nil); n != 0 || err != nil {
		t.Errorf("nothing to resume: %d, %v", n, err)
	}
	if err := e.app.Store.SetTaskStatus(ctx, task.ID, model.StatusDone); err != nil {
		t.Fatal(err)
	}
	if n, err := e.app.resumeSessions(ctx, task, []int64{s3.ID}); n != 0 || err == nil || !strings.Contains(err.Error(), "cannot start sessions in it") {
		t.Errorf("task closed: %d, %v", n, err)
	}
	if got := e.session(t, s3.ID); got.State != model.StateStopped || argv(s3.ID) {
		t.Errorf("s3 in the closed task: %+v", got)
	}
}

// A container that only predates a rebuilt image (same spec) is replaced
// at a session start only once nothing runs in it at all, as atl restart
// asks (a dev server a closed session left running counts); one whose spec
// changed keeps today's rule (no live session).
func TestSandboxImageOnlyStaleWaitsForActivity(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	task := e.task(t, "boxed", model.StatusActive, true)
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
	const idle = "1\t0\t\t/sbin/docker-init -- sleep infinity\n7\t1\t\tsleep infinity\n"
	fd.oldImage, fd.ps = true, idle+"30\t1\t9\tpython3 -m http.server\n" // left by closed session 9
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
	if n := len(fd.find("rm")); n != 0 || !fd.oldImage || !strings.Contains(e.app.Out.(*bytes.Buffer).String(), "predates a change") {
		t.Fatalf("replaced under a running dev server: %d rm, output:\n%s", n, e.app.Out.(*bytes.Buffer).String())
	}
	fd.ps = idle
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
	if n := len(fd.find("rm")); n != 1 || fd.oldImage {
		t.Fatalf("not replaced once nothing runs: %d rm", n)
	}

	// Its spec changed: no live session is enough, as before.
	fd.label, fd.ps = "other", idle+"30\t1\t9\tpython3 -m http.server\n"
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
	if n := len(fd.find("rm")); n != 2 {
		t.Fatalf("spec change not replaced: %d rm", n)
	}
}

// TestRestartBacklogTask: a backlog task with a live session (an older atl
// let a backlog task run) is restarted as a session start would: it moves
// to active and the session is resumed. The assistant's restart of it is
// refused before anything stops.
func TestRestartBacklogTask(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	task := e.task(t, "legacy", model.StatusActive, true)
	s, err := e.app.NewSession(ctx, "legacy", "")
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, s.ID)
	if err := e.app.Store.SetClaudeSessionID(ctx, s.ID, "cid-1", e.app.now()); err != nil {
		t.Fatal(err)
	}
	if ok, err := e.app.Store.SetLiveState(ctx, s.ID, -1, model.StateIdle, "", e.app.now()); !ok || err != nil {
		t.Fatalf("SetLiveState = %v, %v", ok, err)
	}
	fd.ps = "1\t0\t\t/sbin/docker-init -- sleep infinity\n8\t0\t" + fmt.Sprint(s.ID) + "\tclaude --resume x\n"
	if err := e.app.Store.SetTaskStatus(ctx, task.ID, model.StatusBacklog); err != nil {
		t.Fatal(err)
	}

	e.app.ForAssistant = true
	target := e.session(t, s.ID).TmuxTarget
	if _, err := e.app.RestartTask(ctx, "legacy", false); err == nil || !strings.Contains(err.Error(), "the assistant changes no task's status") {
		t.Fatalf("assistant's restart: %v", err)
	}
	if got := e.session(t, s.ID); got.TmuxTarget != target || !got.State.Live() || len(fd.find("rm")) != 0 {
		t.Fatalf("a refused restart changed things: %+v %q", got, fd.find("rm"))
	}
	e.app.ForAssistant = false

	os.Remove(filepath.Join(e.out, "argv-"+fmt.Sprint(s.ID)))
	if res, err := e.app.RestartTask(ctx, "legacy", false); err != nil || res.Resumed != 1 {
		t.Fatalf("RestartTask = %+v, %v", res, err)
	}
	if got, _ := e.app.Store.GetTask(ctx, task.ID); got.Status != model.StatusActive {
		t.Errorf("status %s, want active", got.Status)
	}
	if got := e.session(t, s.ID); got.TmuxTarget == target || !got.State.Live() {
		t.Errorf("session not resumed: %+v", got)
	}
	if out := e.app.Out.(*bytes.Buffer).String(); !strings.Contains(out, "task legacy moved from backlog to active") {
		t.Errorf("output %q", out)
	}
}
