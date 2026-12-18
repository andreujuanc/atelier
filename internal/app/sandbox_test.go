package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/gitx"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// TestSandboxStoredTokenFirstSession: with the token only in the file `atl
// token` stores (none in atl's environment, so a tmux server started by atl
// does not inherit it) and no tmux server running, as on the first session
// after a reboot, the session still gets the token; and so does the next.
func TestSandboxStoredTokenFirstSession(t *testing.T) {
	e, _ := sandboxEnv(t)
	ctx := context.Background()
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	os.Unsetenv("CLAUDE_CODE_OAUTH_TOKEN")
	const stored = "sk-ant-oat01-stored-by-atl-token-made-up-0123456789"
	if err := e.app.StoreToken(stored); err != nil {
		t.Fatal(err)
	}
	// No tmux server: the launch starts it. (HOME is the test's, so no user
	// tmux.conf is loaded.)
	e.tmux(t, "kill-server")
	if exec.Command("tmux", "-L", e.sock, "list-sessions").Run() == nil {
		t.Fatal("a tmux server still runs")
	}
	e.task(t, "boxed", model.StatusActive, true)
	for i := 0; i < 2; i++ {
		s, err := e.app.NewSession(ctx, "boxed", "")
		if err != nil {
			t.Fatal(err)
		}
		e.argv(t, s.ID)
		if env := readFile(t, filepath.Join(e.out, "env-"+strconv.FormatInt(s.ID, 10))); !strings.Contains(env, "CLAUDE_CODE_OAUTH_TOKEN="+stored+"\n") {
			t.Errorf("session %d did not get the stored token:\n%s", i+1, env)
		}
		if cmd := e.tmux(t, "display-message", "-p", "-t", s.TmuxTarget, "#{pane_start_command}"); strings.Contains(cmd, stored) {
			t.Errorf("the token is in the window's command: %s", cmd)
		}
	}
}

// TestSandboxOpenWaitsForTheTerminal: a session atl attaches the terminal
// to right after the launch (atl open, the TUI's Enter) starts docker exec
// only once a client is on the task's tmux session, so that Claude starts
// at the terminal's size; one nobody attaches to (atl session) at once.
func TestSandboxOpenWaitsForTheTerminal(t *testing.T) {
	e, _ := sandboxEnv(t)
	ctx := context.Background()
	task := e.task(t, "boxed", model.StatusActive, true)
	s, err := e.app.NewSession(ctx, "boxed", "")
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, s.ID)
	if cmd := e.tmux(t, "display-message", "-p", "-t", s.TmuxTarget, "#{pane_start_command}"); !strings.Contains(cmd, "atl-window detached docker exec") {
		t.Errorf("window command of atl session: %s", cmd)
	}

	if _, err := e.app.OpenNew(ctx, "boxed", ""); err != nil {
		t.Fatal(err)
	}
	sessions, err := e.app.Store.ListSessions(ctx, task.ID)
	if err != nil || len(sessions) != 2 {
		t.Fatalf("sessions: %v, %v", sessions, err)
	}
	opened := sessions[0]
	if sessions[1].ID > opened.ID {
		opened = sessions[1]
	}
	if cmd := e.tmux(t, "display-message", "-p", "-t", opened.TmuxTarget, "#{pane_start_command}"); !strings.Contains(cmd, "atl-window attach docker exec") {
		t.Errorf("window command of atl open: %s", cmd)
	}
	argv := filepath.Join(e.out, "argv-"+strconv.FormatInt(opened.ID, 10))
	time.Sleep(700 * time.Millisecond)
	if _, err := os.Stat(argv); err == nil {
		t.Fatal("claude started before the terminal attached")
	}
	// The terminal: a control-mode client, which needs none.
	client := exec.Command("tmux", "-L", e.sock, "-C", "attach-session", "-t", "=atl-boxed")
	stdin, err := client.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stdin.Close(); _ = client.Process.Kill(); _ = client.Wait() })
	attached := time.Now()
	e.argv(t, opened.ID)
	if d := time.Since(attached); d > 3*time.Second {
		t.Errorf("claude started %v after the terminal attached", d)
	}
}

// TestSandboxEndsWhatADeadWindowLeft: when a session's window is gone
// (closed, or tmux or the box restarted) its docker exec client is gone,
// not what it started in the container. Recover, which also runs when atl
// starts, ends those processes; and a resume does too before it starts
// Claude again, so two never share the conversation.
func TestSandboxEndsWhatADeadWindowLeft(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	e.task(t, "boxed", model.StatusActive, true)
	s, err := e.app.NewSession(ctx, "boxed", "")
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, s.ID)
	kill := strings.Join(sandbox.KillSessionArgs(fakeContainerID, s.ID), " ")
	kills := func() int {
		n := 0
		for _, c := range fd.find("exec") {
			if strings.Join(c, " ") == kill {
				n++
			}
		}
		return n
	}
	if n := kills(); n != 0 {
		t.Fatalf("killed before the window died: %d", n)
	}
	e.tmux(t, "kill-window", "-t", s.TmuxTarget)
	if n, err := e.app.Recover(ctx); err != nil || n != 1 {
		t.Fatalf("Recover = %d, %v", n, err)
	}
	if n := kills(); n != 1 {
		t.Errorf("after Recover: %d kills of session %d's processes, want 1", n, s.ID)
	}
	// Once only: the session is stopped now.
	if _, err := e.app.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if n := kills(); n != 1 {
		t.Errorf("after a second Recover: %d kills, want 1", n)
	}
	if err := e.app.Store.SetClaudeSessionID(ctx, s.ID, "cid-1", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if n, err := e.app.Resume(ctx, "boxed"); err != nil || n != 1 {
		t.Fatalf("Resume = %d, %v", n, err)
	}
	if n := kills(); n != 2 {
		t.Errorf("after Resume: %d kills, want 2 (one right before the relaunch)", n)
	}
	// The kill came before the new window's Claude: its docker exec runs in
	// the window, so the last exec atl itself ran is the kill, but for the
	// harness probe (a resume checks its harness is still there).
	var last []string
	for _, c := range fd.find("exec") {
		if !slices.Contains(c, harnessProbe) {
			last = c
		}
	}
	if strings.Join(last, " ") != kill {
		t.Errorf("last docker exec of atl: %q", last)
	}
}

// TestSandboxEndsWhatEndedSessionsLeft: a stopped session that Resume ends
// (it has no Claude id to resume) has what it left running in the task
// container end too. (The SessionEnd hook's own path is the gate's, see
// sandbox.Gate.EndSession.)
func TestSandboxEndsWhatEndedSessionsLeft(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "boxed", Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	fd := &fakeDocker{label: "spec", agent: e.app.sandboxID(task)} // the task's container runs
	e.app.Sandbox = &sandbox.Config{Image: "task-image"}
	e.app.Docker = fd.run
	kills := func(session int64) int {
		kill := strings.Join(sandbox.KillSessionArgs(fakeContainerID, session), " ")
		n := 0
		for _, c := range fd.find("exec") {
			if strings.Join(c, " ") == kill {
				n++
			}
		}
		return n
	}
	stopped := &model.Session{TaskID: task.ID, State: model.StateStopped}
	if err := e.app.Store.CreateSession(ctx, stopped); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.Resume(ctx, task.Slug); err != nil {
		t.Fatal(err)
	}
	if s, _ := e.app.Store.GetSession(ctx, stopped.ID); s.State != model.StateEnded || kills(stopped.ID) != 1 {
		t.Errorf("Resume ended session %d (%s): %d kills, want 1", stopped.ID, s.State, kills(stopped.ID))
	}
}

// TestSandboxLeavesAContainerNotItsOwn: a container that has the task
// container's name but not atl's labels (here: a task's, with atelier.agent
// from its image) is not adopted: the session fails with one line naming
// it, before a window or the token goes anywhere, and nothing of atl's
// starts, removes or runs anything in it; a close is refused, naming it.
func TestSandboxLeavesAContainerNotItsOwn(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	task := e.task(t, "boxed", model.StatusActive, true)
	id := e.app.sandboxID(task)
	fd.label, fd.agent, fd.task = "old", id, "other-1a2b3c"
	_, err := e.app.NewSession(ctx, "boxed", "")
	if err == nil || !strings.Contains(err.Error(), sandbox.ContainerName(id)) || strings.Contains(err.Error(), "\n") {
		t.Fatalf("NewSession = %v; want one line naming the container", err)
	}
	if tags, _ := e.app.Tmux.TaggedWindows(ctx); len(tags) != 0 {
		t.Errorf("a window was started: %v", tags)
	}
	e.app.killSessionProcs(ctx, task, 1)
	if err := e.app.setStatus(ctx, "boxed", model.StatusDone, true); err == nil || !strings.Contains(err.Error(), sandbox.ContainerName(id)) {
		t.Fatalf("close = %v; want a refusal naming the container", err)
	}
	for _, c := range fd.changes() {
		if !slices.Contains([]string{"inspect", "image", "ps", "network", "volume"}, c[0]) {
			t.Errorf("docker %q", c)
		}
	}
}

// TestCloseStopsTheGateFirst: closing a task stops its gate before it
// lists the containers the task made. A container of the task that has the
// gate's socket (mounted as its Docker socket) could otherwise create
// another one after the list, which would outlive the task, its worktrees'
// removal included, with them mounted.
func TestCloseStopsTheGateFirst(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	task := e.task(t, "boxed", model.StatusActive, true)
	runDir := e.app.Paths.RunDir(task.Slug)
	if err := sandbox.MakeRunDir(runDir); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", sandbox.SocketPath(runDir)) // the gate
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	p, err := e.app.PlanStatus(ctx, "boxed", model.StatusDone) // lists the running containers
	if err != nil {
		t.Fatal(err)
	}
	listed, aliveThen := false, false
	fd.onPs = func() {
		if !listed {
			listed, aliveThen = true, sandbox.Alive(runDir)
		}
	}
	if err := e.app.ChangeStatus(ctx, p, true); err != nil {
		t.Fatal(err)
	}
	if !listed || aliveThen {
		t.Errorf("the task's containers listed: %v, with its gate still up: %v", listed, aliveThen)
	}
}

// fakeDocker records docker CLI calls. No container exists until one is
// "run"; then inspect reports it running with the spec label it was given.
type fakeDocker struct {
	mu      sync.Mutex
	calls   [][]string
	label   string          // atelier.spec of the existing container; "" → none exists
	agent   string          // its atelier.agent (set by docker run)
	task    string          // its atelier.task: a task's container that has the name; "" → atl's own
	relay   string          // its atelier.relay (set by docker run); "" → none
	missing map[string]bool // images not on the daemon, which docker run cannot pull either
	down    bool            // the daemon cannot be reached
	ps      string          // what the activity probe prints (sandbox.ActivityArgs)
	onRm    func()          // called on docker rm
	onPs    func()          // called on docker ps
	onExec  func([]string)  // called on docker exec, with its arguments
	// harnesses is what the harness probe (harnessProbeArgs) prints: the
	// harness binaries in the container; "" → "claude".
	harnesses string
	// imageAgy: the image probe (agyImageProbeArgs) finds agy in the image.
	imageAgy bool
	// pullable: images of missing that docker pull fetches.
	pullable map[string]bool
	// imageErr: what docker image inspect fails with, if not nil.
	imageErr error
	// probeErr: what the image probe fails with, if not nil.
	probeErr error
	// oldImage: the container was made from another image (sha256:old)
	// than the one every image name has now (sha256:0123), as after a
	// rebuild. docker run makes one of the current image.
	oldImage bool
	// imageHarnesses is what the image harness probe (imageHarnessProbeArgs)
	// prints: the harness binaries in the current image.
	imageHarnesses string
	// endpoint is what docker context inspect prints: the CLI's endpoint;
	// "" → none (doctor takes it for the gate's upstream).
	endpoint string
}

// fakeContainerID is the full ID of fakeDocker's container.
const fakeContainerID = "c0ffeec0ffeec0ffeec0ffeec0ffeec0ffeec0ffeec0ffeec0ffeec0ffeec0ff"

// errDockerDown is what the docker CLI says when the daemon is not there.
var errDockerDown = errors.New("docker version: Cannot connect to the Docker daemon at unix:///var/run/docker.sock.\n" +
	"Is the docker daemon running?")

func (f *fakeDocker) run(_ context.Context, args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, args)
	if f.down {
		return "", errDockerDown
	}
	switch args[0] {
	case "version":
		return "29.0.0", nil
	case "context":
		return f.endpoint, nil
	case "inspect":
		if f.label == "" {
			return "", errors.New("docker inspect: Error: No such container: x")
		}
		// The format of sandbox.Agent.
		labels := map[string]string{"atelier.agent": f.agent, "atelier.spec": f.label}
		if f.task != "" {
			labels["atelier.task"] = f.task
		}
		if f.relay != "" {
			labels["atelier.relay"] = f.relay
		}
		b, _ := json.Marshal(labels)
		image := "sha256:0123"
		if f.oldImage {
			image = "sha256:old"
		}
		return fakeContainerID + " true " + image + " " + string(b), nil
	case "image":
		if f.imageErr != nil {
			return "", f.imageErr
		}
		if image := args[len(args)-1]; f.missing[image] {
			return "", errors.New("docker image: Error response from daemon: No such image: " + image + ":latest")
		}
		return "sha256:0123", nil
	case "run":
		if args[len(args)-1] == agyImageProbe {
			if f.probeErr != nil {
				return "", f.probeErr
			}
			if f.imageAgy {
				return "yes\n", nil
			}
			return "no\n", nil
		}
		if slices.Contains(args, imageHarnessProbe) {
			return f.imageHarnesses, nil
		}
		if image := args[len(args)-3]; f.missing[image] { // image sleep infinity
			return "", errors.New("docker run: Unable to find image '" + image + ":latest' locally\n" +
				"docker: Error response from daemon: pull access denied for " + image + ", repository does not exist")
		}
		f.relay = ""
		for i, a := range args {
			if a == "--label" && strings.HasPrefix(args[i+1], "atelier.relay=") {
				f.relay = strings.TrimPrefix(args[i+1], "atelier.relay=")
			}
			if a == "--label" && strings.HasPrefix(args[i+1], "atelier.spec=") {
				f.label = strings.TrimPrefix(args[i+1], "atelier.spec=")
			}
			if a == "--label" && strings.HasPrefix(args[i+1], "atelier.agent=") {
				f.agent = strings.TrimPrefix(args[i+1], "atelier.agent=")
			}
		}
		f.oldImage = false
		return fakeContainerID, nil
	case "pull":
		if image := args[len(args)-1]; f.missing[image] {
			if !f.pullable[image] {
				return "", errors.New("docker pull: Error response from daemon: pull access denied for " + image + ", repository does not exist")
			}
			delete(f.missing, image)
		}
	case "ps":
		if f.onPs != nil {
			f.onPs()
		}
		if slices.Contains(args, "label=atelier.agent") && f.label != "" && f.agent != "" {
			// The listing of sandbox.Agents: the container, named after
			// the sandbox its atelier.agent label names.
			return fakeContainerID + " " + sandbox.ContainerName(f.agent), nil
		}
	case "rm":
		f.label = ""
		if f.onRm != nil {
			f.onRm()
		}
	case "exec":
		if f.onExec != nil {
			f.onExec(args)
		}
		if slices.Contains(args, harnessProbe) {
			if f.harnesses == "" {
				return "claude", nil
			}
			return f.harnesses, nil
		}
		if args[len(args)-1] == "atl-activity" {
			return f.ps, nil
		}
	}
	return "", nil
}

// changes returns the calls other than the reachability check (docker
// version) and the image probe (docker image inspect, and
// agyImageProbeArgs: a throwaway container of the image, no network),
// which change nothing.
func (f *fakeDocker) changes() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][]string
	for _, c := range f.calls {
		if c[0] != "version" && !(c[0] == "image" && c[1] == "inspect") && !(c[0] == "run" && c[len(c)-1] == agyImageProbe) {
			out = append(out, c)
		}
	}
	return out
}

// find returns the calls of verb; "run" leaves out the image probe
// (agyImageProbeArgs), "probe" is only it.
func (f *fakeDocker) find(verb string) [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][]string
	for _, c := range f.calls {
		probe := c[0] == "run" && c[len(c)-1] == agyImageProbe
		if (verb == "probe" && probe) || (c[0] == verb && !probe) {
			out = append(out, c)
		}
	}
	return out
}

// taskSpec is the spec of t's container (sandboxSpecFor) with the task
// image of a launch of its own, as ensureContainer builds it.
func taskSpec(ctx context.Context, a *App, t *model.Task) (sandbox.Spec, error) {
	return a.sandboxSpecFor(ctx, t, a.newLaunchImage(t))
}

// testToken is the made-up Claude Code token of sandboxEnv.
const testToken = "sk-ant-oat01-test-token-made-up-1234567890"

// sandboxEnv is newEnv with the sandbox on: a fake docker daemon for atl's
// own calls, no gate process, and a stub `docker` on PATH whose `exec` runs
// the command after "atl-exec" locally, so the stub claude still records.
func sandboxEnv(t *testing.T) (*env, *fakeDocker) {
	t.Helper()
	e := newEnv(t)
	root := filepath.Dir(e.out)
	stub := "#!/bin/sh\nwhile [ $# -gt 0 ] && [ \"$1\" != atl-exec ]; do shift; done\nshift\nexec \"$@\"\n"
	if err := os.WriteFile(filepath.Join(root, "bin", "docker"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	atl := filepath.Join(root, "atl-binary")
	if err := os.WriteFile(atl, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, ".claude")) // the user's, never a task's
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", testToken)
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv(sandbox.InEnv, "")
	t.Setenv("ATL_CONTEXT", "rules of the shared box")
	t.Setenv("ATL_SANDBOX_CONTEXT", "rules of a task container")
	gitconfig := "[user]\n\tname = Lab User\n\temail = lab@example.com\n[credential]\n\thelper = store\n"
	if err := os.WriteFile(filepath.Join(root, ".gitconfig"), []byte(gitconfig), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(root, ".gitconfig")) // TestMain points it elsewhere
	fd := &fakeDocker{}
	e.app.AtlBin = atl
	e.app.Sandbox = &sandbox.Config{Image: "task-image"}
	e.app.Docker = fd.run
	e.app.StartGate = func(string, string, int64, string, string, []string) error { return nil }
	return e, fd
}

func TestSandboxSessionRunsInTaskContainer(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	p := e.app.Paths
	if err := os.MkdirAll(p.RepoPath("docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, t.TempDir(), "init", "-q", p.RepoPath("api"))
	task := e.task(t, "boxed", model.StatusActive, true,
		model.TaskRepo{Name: "api", Mode: model.ModeRW}, model.TaskRepo{Name: "docs", Mode: model.ModeRO})
	dir := p.TaskDir("boxed")

	s, err := e.app.NewSession(ctx, "boxed", "")
	if err != nil {
		t.Fatal(err)
	}
	// Claude ran through `docker exec` with its usual arguments.
	if got, want := e.argv(t, s.ID), []string{"--add-dir=" + p.RepoPath("docs")}; !slices.Equal(got, want) {
		t.Errorf("claude argv = %q, want %q", got, want)
	}

	runs := fd.find("run")
	if len(runs) != 1 {
		t.Fatalf("docker run calls = %d, want 1: %q", len(runs), fd.calls)
	}
	run := strings.Join(runs[0], " ")
	id := sandbox.ID("boxed", dir)
	for _, want := range []string{
		"--name atl-" + id,
		"--label atelier.agent=" + id,
		"type=bind,src=" + dir + ",dst=" + dir + " ",
		"type=bind,src=" + filepath.Join(p.RepoPath("api"), ".git") + ",dst=" + filepath.Join(p.RepoPath("api"), ".git") + " ",
		"type=bind,src=" + p.RepoPath("docs") + ",dst=" + p.RepoPath("docs") + ",readonly",
		// The task's own Claude dir, at the same path, and none other.
		"type=bind,src=" + p.ClaudeDir("boxed") + ",dst=" + p.ClaudeDir("boxed") + " ",
		"--env CLAUDE_CONFIG_DIR=" + p.ClaudeDir("boxed") + " ",
		"type=bind,src=" + p.RunDir("boxed") + ",dst=/run/atl,readonly",
		"--env DOCKER_HOST=unix:///run/atl/docker.sock",
		"--env ATL_SANDBOX_ID=" + id,
		// The container's own rules, not the shared box's; who commits, not the git config.
		"--env ATL_CONTEXT=rules of a task container",
		"--env GIT_AUTHOR_NAME=Lab User",
		"--env GIT_COMMITTER_EMAIL=lab@example.com",
		" task-image sleep infinity",
	} {
		if !strings.Contains(run, want) {
			t.Errorf("docker run lacks %q:\n%s", want, run)
		}
	}
	for _, never := range []string{"docker.sock,dst=/var/run", "--privileged", "ssh", "shared box", ".gitconfig", "credential",
		os.Getenv("CLAUDE_CONFIG_DIR"), "CLAUDE_CODE_OAUTH_TOKEN", testToken} {
		if strings.Contains(run, never) {
			t.Errorf("docker run has %q:\n%s", never, run)
		}
	}
	// Only the canonical clone's git database is mounted, not its files.
	if strings.Contains(run, "src="+p.RepoPath("api")+",") {
		t.Errorf("docker run mounts the whole rw clone:\n%s", run)
	}

	// The token reaches Claude by name: from the window's environment
	// (set in tmux without a command line), never in the window's command.
	if env := readFile(t, filepath.Join(e.out, "env-"+strconv.FormatInt(s.ID, 10))); !strings.Contains(env, "CLAUDE_CODE_OAUTH_TOKEN="+testToken+"\n") {
		t.Errorf("claude did not get the token:\n%s", env)
	}
	if cmd := e.tmux(t, "display-message", "-p", "-t", s.TmuxTarget, "#{pane_start_command}"); !strings.Contains(cmd, "-e CLAUDE_CODE_OAUTH_TOKEN ") ||
		strings.Contains(cmd, testToken) {
		t.Errorf("window command: %s", cmd)
	}

	// Hooks call the atl inside the container, and its copy is in the run dir.
	settings, err := os.ReadFile(filepath.Join(dir, ".claude", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(settings, []byte("'/run/atl/bin/atl' hook SessionStart")) {
		t.Errorf("settings.json does not call the container's atl:\n%s", settings)
	}
	if _, err := os.Stat(filepath.Join(p.RunDir("boxed"), "bin", "atl")); err != nil {
		t.Errorf("atl was not installed in the run dir: %v", err)
	}

	// A second session reuses the container.
	if _, err := e.app.NewSession(ctx, "boxed", ""); err != nil {
		t.Fatal(err)
	}
	if n := len(fd.find("run")); n != 1 {
		t.Errorf("docker run calls after a second session = %d, want 1", n)
	}

	// A changed repo list does not replace a container with live sessions.
	task.Repos = append(task.Repos, model.TaskRepo{Name: "extra", Mode: model.ModeRO})
	if err := os.MkdirAll(p.RepoPath("extra"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
	if n := len(fd.find("run")); n != 1 {
		t.Errorf("container replaced under live sessions: %d docker run calls", n)
	}
	if out := e.app.Out.(*bytes.Buffer).String(); !strings.Contains(out, "predates a change") {
		t.Errorf("no warning about the stale container: %q", out)
	}

	// Closing the task removes the container, what the task created, and the
	// run dir; of the Claude dir only the transcripts stay (atl show and atl
	// transcript read them for closed tasks).
	claude := p.ClaudeDir("boxed")
	transcript := filepath.Join(claude, "projects", "k", "t.jsonl")
	for _, f := range []string{transcript, filepath.Join(claude, "todos", "x.json")} {
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	evil := filepath.Join(claude, "projects", "k", "evil.jsonl") // planted by the task
	if err := os.Symlink("/etc/passwd", evil); err != nil {
		t.Fatal(err)
	}
	if err := e.app.setStatus(ctx, "boxed", model.StatusDone, true); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(claude); err != nil || len(entries) != 1 || entries[0].Name() != "projects" || !exists(transcript) {
		t.Errorf("Claude dir after done: %v, %v", entries, err)
	}
	if _, err := os.Lstat(evil); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a symlink in projects/ survived done: %v", err)
	}
	var cleanup []string
	for _, c := range fd.calls {
		cleanup = append(cleanup, strings.Join(c, " "))
	}
	all := strings.Join(cleanup, "\n")
	for _, want := range []string{
		"rm -f " + fakeContainerID, // by the ID its labels were checked on
		"ps -aq --filter label=atelier.task=" + id,
		"network ls -q --filter label=atelier.task=" + id,
		"volume ls -q --filter label=atelier.task=" + id,
	} {
		if !strings.Contains(all, want) {
			t.Errorf("done did not run docker %s:\n%s", want, all)
		}
	}
	if _, err := os.Stat(p.RunDir("boxed")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("run dir left behind: %v", err)
	}
}

// TestSandboxReadOnlyMounts: the paths of $ATL_SANDBOX_MOUNTS are in the
// task container's spec, read-only at the same paths, and the gate is
// started with them; another list changes the spec's hash, so the container
// is replaced (no session runs in it), and the same list keeps it.
func TestSandboxReadOnlyMounts(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	root := filepath.Dir(e.out)
	file, dir := filepath.Join(root, "host", "npmrc"), filepath.Join(root, "host", "certs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("registry\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var gate [][]string
	e.app.StartGate = func(_, _ string, _ int64, _, _ string, roMounts []string) error {
		gate = append(gate, roMounts)
		return nil
	}
	task := e.task(t, "boxed", model.StatusActive, true)
	ensure := func(mounts ...string) string {
		t.Helper()
		e.app.Sandbox.Mounts = mounts
		if _, err := e.app.ensureSandbox(ctx, task); err != nil {
			t.Fatal(err)
		}
		runs := fd.find("run")
		return strings.Join(runs[len(runs)-1], " ")
	}

	run := ensure(file, dir)
	for _, want := range []string{"--mount type=bind,src=" + file + ",dst=" + file + ",readonly ",
		"--mount type=bind,src=" + dir + ",dst=" + dir + ",readonly "} {
		if !strings.Contains(run, want) {
			t.Errorf("docker run lacks %q:\n%s", want, run)
		}
	}
	if len(gate) != 1 || !slices.Equal(gate[0], []string{file, dir}) {
		t.Errorf("gate started with %q", gate)
	}

	hash := func(mounts ...string) string {
		e.app.Sandbox.Mounts = mounts
		spec, err := taskSpec(ctx, e.app, task)
		if err != nil {
			t.Fatal(err)
		}
		return spec.Hash()
	}
	if h := hash(file, dir); h == hash(file) || h == hash() || hash(file) == hash() || h == hash(dir, file) {
		t.Error("the spec's hash does not change with the list")
	}

	ensure(file, dir)
	if n := len(fd.find("run")); n != 1 {
		t.Errorf("same list: %d docker run calls, want 1", n)
	}
	run = ensure(file)
	if n, rm := len(fd.find("run")), len(fd.find("rm")); n != 2 || rm != 1 || strings.Contains(run, dir) || !strings.Contains(run, "src="+file+",dst="+file+",readonly") {
		t.Errorf("another list: %d runs, %d rm, last run:\n%s", n, rm, run)
	}
	if !slices.Equal(gate[len(gate)-1], []string{file}) {
		t.Errorf("gate started with %q", gate)
	}
	run = ensure()
	if strings.Contains(run, "src="+file) {
		t.Errorf("no list: still mounted:\n%s", run)
	}
}

// TestDoctorSandboxMounts: doctor lists the read-only mounts, and fails
// naming each path that is missing or refused, and why, in one line; with
// the sandbox off it only warns that the list does nothing.
func TestDoctorSandboxMounts(t *testing.T) {
	e, _ := sandboxEnv(t)
	ctx := context.Background()
	root := filepath.Dir(e.out)
	file := filepath.Join(root, "host", "npmrc")
	for _, d := range []string{filepath.Dir(file), e.app.Paths.Tasks} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(file, []byte("registry\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check := func() Check {
		t.Helper()
		for _, c := range e.app.checkSandbox(ctx) {
			if c.Name == "sandbox mounts" {
				return c
			}
		}
		t.Fatal("no sandbox mounts check")
		return Check{}
	}
	t.Setenv("ATL_SANDBOX", "docker")
	t.Setenv("ATL_SANDBOX_MOUNTS", "")
	if c := check(); c.Level() != "ok" || c.Detail != "none ($ATL_SANDBOX_MOUNTS is unset)" {
		t.Errorf("unset: %s %q", c.Level(), c.Detail)
	}
	t.Setenv("ATL_SANDBOX_MOUNTS", file+":"+filepath.Dir(file))
	if c := check(); c.Level() != "ok" || c.Detail != file+", "+filepath.Dir(file)+": read-only in every task (they must be at the same paths on the host)" {
		t.Errorf("good: %s %q", c.Level(), c.Detail)
	}
	t.Setenv("ATL_SANDBOX_MOUNTS", file+":/:"+root+"/gone:"+e.app.Paths.Tasks)
	c := check()
	for _, want := range []string{"$ATL_SANDBOX_MOUNTS: / is the root directory", root + "/gone does not exist here",
		e.app.Paths.Tasks + " is the tasks dir", "the others are fine: " + file} {
		if !strings.Contains(c.Detail, want) {
			t.Errorf("bad: lacks %q: %s %q", want, c.Level(), c.Detail)
		}
	}
	if c.Level() != "FAIL" || strings.Count(c.Detail, "$ATL_SANDBOX_MOUNTS") != 1 || strings.Contains(c.Detail, "\n") {
		t.Errorf("bad: %s %q", c.Level(), c.Detail)
	}
	t.Setenv("ATL_SANDBOX", "off")
	if c := check(); c.Level() != "warn" || !strings.Contains(c.Detail, "with the sandbox off nothing is mounted") {
		t.Errorf("off: %s %q", c.Level(), c.Detail)
	}
}

// TestSandboxPinsOrigins: the task's repos get their origin pinned before
// its container starts, in a place none of the container's mounts reaches;
// an rw repo without origin is pinned as having none and does not stop the
// sandbox.
func TestSandboxPinsOrigins(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	p := e.app.Paths
	root := filepath.Dir(e.out)
	for _, name := range []string{"api", "docs"} {
		origin := filepath.Join(root, "origins", name+".git")
		git(t, root, "init", "-q", "--bare", origin)
		git(t, root, "clone", "-q", origin, p.RepoPath(name))
	}
	git(t, root, "init", "-q", p.RepoPath("local"))
	task := e.task(t, "boxed", model.StatusActive, true, model.TaskRepo{Name: "api", Mode: model.ModeRW},
		model.TaskRepo{Name: "local", Mode: model.ModeRW}, model.TaskRepo{Name: "docs", Mode: model.ModeRO})
	pinnedAtRun := false
	e.app.Docker = func(ctx context.Context, args ...string) (string, error) {
		if args[0] == "run" {
			pinnedAtRun = exists(p.OriginPin("api")) && exists(p.OriginPin("docs"))
		}
		return fd.run(ctx, args...)
	}
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
	if len(fd.find("run")) != 1 || !pinnedAtRun {
		t.Errorf("container started %d times, origins pinned before: %v", len(fd.find("run")), pinnedAtRun)
	}
	for _, name := range []string{"api", "docs"} {
		var o gitx.Origin
		if err := json.Unmarshal([]byte(readFile(t, p.OriginPin(name))), &o); err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(root, "origins", name+".git"); !o.Equal(gitx.Origin{URLs: []string{want}}) {
			t.Errorf("%s pin = %+v, want %s", name, o, want)
		}
	}
	// An rw repo without origin is pinned as having none.
	if pin, ok, err := e.app.loadPin("local"); err != nil || !ok || !pin.None {
		t.Errorf("local pin = %+v, %v, %v; want pinned as having none", pin, ok, err)
	}

	// No mount of the container reaches the pins, with or without a workspace.
	for _, paths := range []config.Paths{p, {
		Workspace: filepath.Join(root, "ws"), Repos: p.Repos, Tasks: filepath.Join(root, "ws", "tasks"),
		DB: filepath.Join(root, "ws", "data", "atelier.db"), StateDir: filepath.Join(root, "ws", "state"),
		ConfigDir: filepath.Join(root, "ws", "config"),
	}} {
		e.app.Paths = paths
		spec, err := taskSpec(ctx, e.app, task)
		if err != nil {
			t.Fatal(err)
		}
		pin := paths.OriginPin("api")
		for _, m := range spec.Mounts {
			for _, private := range []string{pin, paths.RefusalLog()} {
				if rel, err := filepath.Rel(m.Src, private); err == nil && !strings.HasPrefix(rel, "..") {
					t.Errorf("mount %s reaches %s", m.Src, private)
				}
			}
		}
	}
}

// TestSandboxSpecHidesAtelierDirs: a task container mounts none of
// atelier's database, state and config dirs (atl in it asks the gate), and
// gets no variable that only told atl in there where they are; with or
// without a workspace.
func TestSandboxSpecHidesAtelierDirs(t *testing.T) {
	e, fd := sandboxEnv(t)
	fd.imageAgy = true // agy's config dir mounted too
	ctx := context.Background()
	p := e.app.Paths
	root := filepath.Dir(e.out)
	task := e.task(t, "boxed", model.StatusActive, true)
	ws := filepath.Join(root, "ws")
	for _, paths := range []config.Paths{p, {
		Workspace: ws, Repos: p.Repos, Tasks: filepath.Join(ws, "tasks"),
		DB: filepath.Join(ws, "data", "atelier.db"), StateDir: filepath.Join(ws, "state"),
		ConfigDir: filepath.Join(ws, "config"),
	}} {
		for _, d := range []string{filepath.Dir(paths.DB), paths.StateDir, filepath.Join(paths.ConfigDir, "projects"), paths.TaskDir("boxed")} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		e.app.Paths = paths
		spec, err := taskSpec(ctx, e.app, task)
		if err != nil {
			t.Fatal(err)
		}
		// inside reports whether p is dir or below it.
		inside := func(dir, p string) bool {
			rel, err := filepath.Rel(dir, p)
			return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
		}
		for _, m := range spec.Mounts {
			for _, h := range []string{filepath.Dir(paths.DB), paths.StateDir, paths.ConfigDir} {
				if inside(m.Src, h) || inside(h, m.Src) {
					t.Errorf("mount %s reaches or is in %s", m.Src, h)
				}
			}
			if paths.Workspace != "" && inside(paths.Workspace, m.Src) &&
				m.Src != paths.TaskDir("boxed") && m.Src != paths.RunDir("boxed") && m.Src != paths.ClaudeDir("boxed") &&
				m.Src != paths.AgyDir("boxed") && m.Src != paths.AgyAuthToken() {
				t.Errorf("mount %s is in the workspace", m.Src)
			}
		}
		for _, k := range []string{"ATL_WORKSPACE", "ATL_REPOS", "ATL_TASKS", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME"} {
			if v, ok := spec.Env[k]; ok {
				t.Errorf("container env has %s=%s", k, v)
			}
		}
	}
}

// TestSandboxSpecTransport: with the unix transport a task container gets
// the gate's socket as $DOCKER_HOST and sleeps, as it always did; with tcp
// it runs the relay, with its volume, its sockets as $DOCKER_HOST and
// $ATL_CONTROL_SOCK and the gate's host, and the run dir all the same
// (gate.tcp, atl). The assistant's container gets the relay without Docker.
func TestSandboxSpecTransport(t *testing.T) {
	e, _ := sandboxEnv(t)
	ctx := context.Background()
	task := e.task(t, "boxed", model.StatusActive, true)
	unix, err := taskSpec(ctx, e.app, task)
	if err != nil {
		t.Fatal(err)
	}
	if unix.Relay != nil || unix.Env["DOCKER_HOST"] != "unix://"+sandbox.InSocket || unix.Env["ATL_CONTROL_SOCK"] != "" ||
		!slices.Equal(unix.RunArgs()[len(unix.RunArgs())-2:], []string{"sleep", "infinity"}) {
		t.Errorf("unix: relay %+v, env %v", unix.Relay, unix.Env)
	}
	e.app.Sandbox.Transport = sandbox.Transport{TCP: true, Listen: sandbox.DefaultListen, Host: sandbox.DefaultGateHost}
	tcp, err := taskSpec(ctx, e.app, task)
	if err != nil {
		t.Fatal(err)
	}
	id := e.app.sandboxID(task)
	if tcp.Relay == nil || tcp.Relay.Volume != sandbox.RelayVolume(id) || tcp.Env["DOCKER_HOST"] != "unix://"+sandbox.RelaySocket ||
		tcp.Env["ATL_CONTROL_SOCK"] != sandbox.RelayControlSocket || tcp.Env[sandbox.GateHostVar] != sandbox.DefaultGateHost {
		t.Errorf("tcp: relay %+v, env %v", tcp.Relay, tcp.Env)
	}
	if !slices.ContainsFunc(tcp.Mounts, func(m sandbox.Mount) bool { return m.Dst == sandbox.RunMount && m.RO }) {
		t.Errorf("tcp: mounts %+v; want the run dir, read-only", tcp.Mounts)
	}
	as, err := e.app.assistantSpec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if as.Relay == nil || as.Relay.Volume != "" || as.Env["DOCKER_HOST"] != "" || as.Env["ATL_CONTROL_SOCK"] != sandbox.RelayControlSocket {
		t.Errorf("assistant, tcp: relay %+v, env %v", as.Relay, as.Env)
	}
}

// TestSandboxClaudeToken: without a token nothing starts for Claude Code
// (the only harness the task image can have: it has no agy) and the error
// says how to get one; an API key alone does; either goes by name only, and
// the value is in no docker argument, spec (nor its hash) or output.
func TestSandboxClaudeToken(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	task := e.task(t, "boxed", model.StatusActive, true)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	_, err := e.app.NewSession(ctx, "boxed", "")
	if err == nil || !strings.Contains(err.Error(), "atl harness login") || !strings.Contains(err.Error(), "CLAUDE_CODE_OAUTH_TOKEN") {
		t.Fatalf("NewSession without a token: %v", err)
	}
	if len(fd.changes()) != 0 || exists(e.app.Paths.RunDir("boxed")) {
		t.Errorf("started something without a token: %q", fd.calls)
	}

	const key = "sk-ant-api03-made-up-key-0123456789abcdefghij"
	t.Setenv("ANTHROPIC_API_KEY", key)
	s, err := e.app.NewSession(ctx, "boxed", "")
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, s.ID)
	if env := readFile(t, filepath.Join(e.out, "env-"+strconv.FormatInt(s.ID, 10))); !strings.Contains(env, "ANTHROPIC_API_KEY="+key+"\n") {
		t.Errorf("claude did not get the API key:\n%s", env)
	}
	// Claude Code asks once whether to use an API key (default no): it is
	// approved in the task's state file, by its last 20 characters.
	var st struct {
		Responses struct{ Approved []string } `json:"customApiKeyResponses"`
	}
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(e.app.Paths.ClaudeDir("boxed"), ".claude.json"))), &st); err != nil ||
		!slices.Equal(st.Responses.Approved, []string{key[len(key)-20:]}) {
		t.Errorf("API key approval = %+v, %v", st, err)
	}

	spec, err := taskSpec(ctx, e.app, task)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", testToken+"-rotated")
	t.Setenv("ANTHROPIC_API_KEY", "")
	spec2, err := taskSpec(ctx, e.app, task)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Hash() != spec2.Hash() {
		t.Error("the spec hash depends on the token")
	}
	// A new token reaches the next session without a new container.
	s2, err := e.app.NewSession(ctx, "boxed", "")
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, s2.ID)
	if env := readFile(t, filepath.Join(e.out, "env-"+strconv.FormatInt(s2.ID, 10))); !strings.Contains(env, "CLAUDE_CODE_OAUTH_TOKEN="+testToken+"-rotated\n") {
		t.Errorf("claude did not get the new token:\n%s", env)
	}
	if n := len(fd.find("run")); n != 1 {
		t.Errorf("docker run calls = %d, want 1", n)
	}
	var all strings.Builder
	for _, c := range fd.calls {
		all.WriteString(strings.Join(c, " ") + "\n")
	}
	for _, sp := range []sandbox.Spec{spec, spec2} {
		all.WriteString(strings.Join(sp.RunArgs(), " ") + "\n")
	}
	all.WriteString(e.app.Out.(*bytes.Buffer).String())
	for _, secret := range []string{testToken, key} {
		if strings.Contains(all.String(), secret) {
			t.Errorf("a secret is in docker's arguments, the spec or the output:\n%s", all.String())
		}
	}
}

// TestSandboxTaskImage: the project's image wins over $ATL_SANDBOX_IMAGE,
// which wins over the default. A missing default image stops the launch
// before anything is created, in one line with the command that builds it;
// another missing image is pulled (as docker run would) and, when that
// fails, said in one line too.
func TestSandboxTaskImage(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	task := e.task(t, "boxed", model.StatusActive, true)

	e.app.Sandbox = &sandbox.Config{Image: sandbox.DefaultImage}
	if img, from, _ := e.app.taskImage(ctx, task); img != "atelier-task" || from != "default" {
		t.Errorf("default: %s from %s", img, from)
	}
	e.app.Sandbox = &sandbox.Config{Image: "mine:1"}
	if img, from, _ := e.app.taskImage(ctx, task); img != "mine:1" || from != "$ATL_SANDBOX_IMAGE" {
		t.Errorf("setting: %s from %s", img, from)
	}
	pf := e.app.Paths.ProjectFile("shop")
	if err := os.MkdirAll(filepath.Dir(pf), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pf, []byte("image = \"shop-image:2\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	task.Project = "shop"
	if img, from, _ := e.app.taskImage(ctx, task); img != "shop-image:2" || from != "project shop" {
		t.Errorf("project: %s from %s", img, from)
	}
	if spec, err := taskSpec(ctx, e.app, task); err != nil || spec.Image != "shop-image:2" {
		t.Errorf("spec image: %s, %v", spec.Image, err)
	}
	task.Project = ""

	// The default image is missing: one line with the build command.
	e.app.Sandbox = &sandbox.Config{Image: sandbox.DefaultImage}
	fd.missing = map[string]bool{sandbox.DefaultImage: true}
	_, err := e.app.NewSession(ctx, "boxed", "")
	if err == nil || strings.Contains(err.Error(), "\n") || !strings.Contains(err.Error(), "task image atelier-task is not on the Docker daemon") ||
		!strings.Contains(err.Error(), sandbox.BuildImage) {
		t.Fatalf("NewSession without the default image: %v", err)
	}
	if n := len(fd.find("run")); n != 0 {
		t.Errorf("docker run without the default image: %d calls", n)
	}

	// Another image docker cannot pull either.
	e.app.Sandbox = &sandbox.Config{Image: "mine:1"}
	fd.missing = map[string]bool{"mine:1": true}
	_, err = e.app.ensureSandbox(ctx, task)
	if err == nil || strings.Contains(err.Error(), "\n") ||
		!strings.Contains(err.Error(), "task image mine:1 (from $ATL_SANDBOX_IMAGE) is not on the Docker daemon and could not be pulled") {
		t.Fatalf("ensureSandbox without the image: %v", err)
	}
	if p, r := len(fd.find("pull")), len(fd.find("run")); p != 1 || r != 0 {
		t.Errorf("docker pull, run calls = %d, %d, want 1, 0 (pulled first, as docker run would)", p, r)
	}
	// A project that does not load is said once, not again for the error.
	broken := e.app.Paths.ProjectFile("broken")
	if err := os.WriteFile(broken, []byte("image = \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	task.Project = "broken"
	e.app.Out.(*bytes.Buffer).Reset()
	if _, err := e.app.ensureSandbox(ctx, task); err == nil || !strings.Contains(err.Error(), "task image mine:1 (from $ATL_SANDBOX_IMAGE)") {
		t.Fatalf("ensureSandbox with a broken project: %v", err)
	}
	if n := strings.Count(e.app.Out.(*bytes.Buffer).String(), "using the default task image"); n != 1 {
		t.Errorf("project warning said %d times:\n%s", n, e.app.Out.(*bytes.Buffer).String())
	}
	task.Project = ""

	// Once it is there, the container starts.
	fd.missing = nil
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
}

// TestDoctorTaskImage: doctor fails on a missing default image with the
// build command, warns on another missing one, passes when it is there.
func TestDoctorTaskImage(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	t.Setenv("ATL_SANDBOX", "docker")
	check := func() Check {
		t.Helper()
		for _, c := range e.app.checkSandbox(ctx) {
			if c.Name == "task image" {
				return c
			}
		}
		t.Fatal("no task image check")
		return Check{}
	}
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	e.app.Sandbox.Image = sandbox.DefaultImage // as atl sets it from the environment
	fd.missing = map[string]bool{sandbox.DefaultImage: true}
	if c := check(); c.Level() != "FAIL" || !strings.Contains(c.Detail, sandbox.BuildImage) || strings.Contains(c.Detail, "\n") {
		t.Errorf("missing default: %s %q", c.Level(), c.Detail)
	}
	fd.missing = nil
	if c := check(); c.Level() != "ok" || c.Detail != sandbox.DefaultImage {
		t.Errorf("default there: %s %q", c.Level(), c.Detail)
	}
	t.Setenv("ATL_SANDBOX_IMAGE", "mine:1")
	e.app.Sandbox.Image = "mine:1"
	fd.missing = map[string]bool{"mine:1": true}
	if c := check(); c.Level() != "warn" || !strings.Contains(c.Detail, "mine:1") {
		t.Errorf("missing other: %s %q", c.Level(), c.Detail)
	}
}

// TestDoctorTaskImageDockerFails: when docker cannot say whether the
// workspace's own image is there (another error than "no such image"),
// doctor warns with that error and asks docker about the image only once.
func TestDoctorTaskImageDockerFails(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	t.Setenv("ATL_SANDBOX", "docker")
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	e.app.Sandbox.Image = sandbox.DefaultImage // as atl sets it from the environment
	e.app.Workspace = &workspace.Applied{Workspace: &workspace.Workspace{Name: "alpha", Dir: filepath.Join(wsRoot(t), "alpha")}}
	own := e.app.OwnImage()
	if own == sandbox.DefaultImage {
		t.Fatalf("own image %q is the shared one", own)
	}
	fd.imageErr = errors.New("docker image inspect: context deadline exceeded")
	var c Check
	for _, ch := range e.app.checkSandbox(ctx) {
		if ch.Name == "task image" {
			c = ch
		}
	}
	if c.Level() != "warn" || !strings.Contains(c.Detail, own) || !strings.Contains(c.Detail, "deadline exceeded") {
		t.Errorf("task image: %s %q", c.Level(), c.Detail)
	}
	var inspects [][]string
	for _, call := range fd.find("image") {
		if call[1] == "inspect" {
			inspects = append(inspects, call)
		}
	}
	if len(inspects) != 1 || inspects[0][len(inspects[0])-1] != own {
		t.Errorf("image inspects %q, want one of %s", inspects, own)
	}
}

// TestDoctorSandboxMode: doctor says which mode is on. Off, it checks
// nothing of the sandbox and says the mode is going away; on (unset, empty
// or docker) it checks Docker, the task image and the token; when Docker
// cannot be reached it fails in one line that names the way out; an unknown
// value fails.
func TestDoctorSandboxMode(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	e.app.Sandbox.Image = sandbox.DefaultImage // as atl sets it from the environment
	checks := func() map[string]Check {
		t.Helper()
		m := map[string]Check{}
		for _, c := range e.app.checkSandbox(ctx) {
			m[c.Name] = c
		}
		return m
	}

	t.Setenv("ATL_SANDBOX", "off")
	m := checks()
	if c := m["sandbox"]; c.Level() != "ok" || !strings.HasPrefix(c.Detail, "off") || !strings.Contains(c.Detail, "going away") {
		t.Errorf("off: %s %q", c.Level(), c.Detail)
	}
	if len(m) != 1 || len(fd.calls) != 0 {
		t.Errorf("off: checks %v, docker calls %q", m, fd.calls)
	}

	for v, want := range map[string]string{"": "docker (the default): ", "docker": "docker: "} {
		t.Setenv("ATL_SANDBOX", v)
		m := checks()
		if c := m["sandbox"]; c.Level() != "ok" || !strings.HasPrefix(c.Detail, want) {
			t.Errorf("ATL_SANDBOX=%q: sandbox %s %q", v, c.Level(), c.Detail)
		}
		if c := m[dockerCheck]; c.Level() != "ok" || !strings.Contains(c.Detail, "29.0.0 via ") {
			t.Errorf("ATL_SANDBOX=%q: docker %s %q", v, c.Level(), c.Detail)
		}
		if c := m["task image"]; c.Level() != "ok" || c.Detail != sandbox.DefaultImage {
			t.Errorf("ATL_SANDBOX=%q: task image %s %q", v, c.Level(), c.Detail)
		}
		if c := m["claude token"]; c.Level() != "ok" {
			t.Errorf("ATL_SANDBOX=%q: claude token %s %q", v, c.Level(), c.Detail)
		}
	}
	os.Unsetenv("ATL_SANDBOX") // t.Setenv above restores it
	if c := checks()["sandbox"]; !strings.HasPrefix(c.Detail, "docker (the default): ") {
		t.Errorf("unset: %s %q", c.Level(), c.Detail)
	}

	fd.down = true
	if c := checks()[dockerCheck]; c.Level() != "FAIL" || strings.Contains(c.Detail, "\n") ||
		!strings.Contains(c.Detail, "cannot reach Docker") || !strings.Contains(c.Detail, "Is the docker daemon running?") ||
		!strings.Contains(c.Detail, "set ATL_SANDBOX=off") {
		t.Errorf("Docker down: %s %q", c.Level(), c.Detail)
	}
	fd.down = false

	// The docker CLI's endpoint (a context's) is another daemon than the
	// gate's upstream: atl's containers and the tasks' would be split.
	sock := filepath.Join(t.TempDir(), "docker.sock")
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "docker.sock")
	if err := os.Symlink(sock, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_HOST", "")
	// The current context is desktop-linux, whose socket the endpoint
	// names: the gate's upstream where it follows contexts (not on Linux),
	// another daemon where it does not.
	cfg := t.TempDir()
	desktop := "unix:///home/me/.docker/desktop/docker.sock"
	meta := filepath.Join(cfg, "contexts", "meta", "fe9c6bd7a66301f49ca9b6a70b217107cd1284598bfc254700c989b916da791e") // sha256("desktop-linux")
	if err := os.MkdirAll(meta, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(meta, "meta.json"), []byte(`{"Name":"desktop-linux","Endpoints":{"docker":{"Host":"`+desktop+`"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "config.json"), []byte(`{"currentContext":"desktop-linux"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", cfg)
	followsContext := sandbox.FollowsContext
	defer func() { sandbox.FollowsContext = followsContext }()
	for _, follows := range []bool{false, true} {
		sandbox.FollowsContext = follows
		upstream, hint := "/var/run/docker.sock", "docker contexts are not supported"
		if follows {
			upstream, hint = "/home/me/.docker/desktop/docker.sock", "at a local daemon's unix socket"
		}
		for endpoint, split := range map[string]bool{
			"":                                  false,
			"unix://" + upstream:                false,
			"unix:///run/user/1000/docker.sock": true,
			"ssh://me@builder":                  true,
			desktop:                             !follows,
		} {
			fd.endpoint = endpoint
			c := checks()[dockerCheck]
			switch {
			case split && (c.Level() != "warn" || !strings.Contains(c.Detail, "via "+endpoint) || !strings.Contains(c.Detail, "goes to "+upstream+" ") ||
				!strings.Contains(c.Detail, hint)):
				t.Errorf("following contexts %v, endpoint %q: %s %q; want a warning", follows, endpoint, c.Level(), c.Detail)
			case !split && (c.Level() != "ok" || !strings.Contains(c.Detail, "via "+upstream)):
				t.Errorf("following contexts %v, endpoint %q: %s %q", follows, endpoint, c.Level(), c.Detail)
			}
		}
	}
	sandbox.FollowsContext = followsContext
	t.Setenv("DOCKER_HOST", "unix://"+sock)
	fd.endpoint = "unix://" + link // the same socket
	if c := checks()[dockerCheck]; c.Level() != "ok" || !strings.Contains(c.Detail, "via "+sock) {
		t.Errorf("same socket: %s %q", c.Level(), c.Detail)
	}
	fd.endpoint = ""

	t.Setenv("ATL_SANDBOX", "dokcer")
	if c := checks()["sandbox"]; c.Level() != "FAIL" || !strings.Contains(c.Detail, `"dokcer": want docker`) {
		t.Errorf("unknown value: %s %q", c.Level(), c.Detail)
	}
}

// TestSandboxDockerUnreachable: with the sandbox on and no Docker daemon,
// starting a session fails before anything else (even without a token) in
// one line that says why Docker is needed and what to do, the only message
// that names ATL_SANDBOX=off; the token and image messages do not.
func TestSandboxDockerUnreachable(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	task := e.task(t, "boxed", model.StatusActive, true)
	fd.down = true
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	_, err := e.app.NewSession(ctx, "boxed", "")
	if err == nil || strings.Contains(err.Error(), "\n") || !strings.Contains(err.Error(), "cannot reach Docker, which runs each task's sessions") ||
		!strings.Contains(err.Error(), "(docker version: Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?)") ||
		!strings.Contains(err.Error(), "start Docker or give atl access to it, or set ATL_SANDBOX=off") {
		t.Fatalf("NewSession without Docker: %v", err)
	}
	if len(fd.changes()) != 0 || exists(e.app.Paths.RunDir("boxed")) {
		t.Errorf("started something without Docker: %q", fd.calls)
	}

	// Docker is back: the next missing thing is Claude Code's token, then
	// the image.
	fd.down = false
	if _, err := e.app.NewSession(ctx, "boxed", ""); err == nil || !strings.Contains(err.Error(), "atl harness login") ||
		strings.Contains(err.Error(), "ATL_SANDBOX") {
		t.Errorf("without a token: %v", err)
	}
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", testToken)
	e.app.Sandbox = &sandbox.Config{Image: sandbox.DefaultImage}
	fd.missing = map[string]bool{sandbox.DefaultImage: true}
	if _, err := e.app.ensureSandbox(ctx, task); err == nil || !strings.Contains(err.Error(), sandbox.BuildImage) ||
		strings.Contains(err.Error(), "ATL_SANDBOX") {
		t.Errorf("without the image: %v", err)
	}
	fd.missing = nil
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
}

// userClaudeDir makes a Claude config dir for the user at
// $CLAUDE_CONFIG_DIR with their setup, their secrets and a transcript.
func userClaudeDir(t *testing.T) string {
	t.Helper()
	user := os.Getenv("CLAUDE_CONFIG_DIR")
	for name, content := range map[string]string{
		"settings.json": `{"theme":"x","apiKeyHelper":"/home/u/bin/key","statusLine":{"type":"command","command":"mine"},` +
			`"env":{"GITHUB_TOKEN":"SECRET-GH","aws_profile":"SECRET-AWS","MY_API_KEY":"SECRET-KEY","Db_Password":"SECRET-PW",` +
			`"PGPASSWD":"SECRET-PG","OAUTH_CLIENT":"SECRET-OAUTH","GOOGLE_APPLICATION_CREDENTIALS":"SECRET-GCP","NPM_SECRET":"SECRET-NPM",` +
			`"ANTHROPIC_CUSTOM_HEADERS":"X-Key: SECRET-HDR","DATABASE_URL":"SECRET-DB","SENTRY_DSN":"SECRET-DSN",` +
			`"HTTPS_PROXY":"http://u:SECRET-PROXY@p:3128","ANTHROPIC_BASE_URL":"https://gw.example",` +
			`"EDITOR":"vim","NODE_OPTIONS":"--max-old-space-size=4096"}}`,
		"CLAUDE.md":               "# my rules\n",
		"keybindings.json":        `{"bindings":[]}`,
		"skills/review/SKILL.md":  "---\nname: review\n---\n",
		"agents/helper.md":        "an agent\n",
		"commands/go.md":          "a command\n",
		".credentials.json":       `{"claudeAiOauth":{"accessToken":"SECRET-LOGIN"}}`,
		".claude.json":            `{"theme":"light","oauthAccount":{"emailAddress":"me@example.com"},"mcpServers":{"x":{"env":{"K":"SECRET-MCP"}}}}`,
		"projects/-other/o.jsonl": `{"type":"user","message":{"content":"SECRET-TRANSCRIPT"}}`,
		"todos/t.json":            "[]",
	} {
		path := filepath.Join(user, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A symlink in a copied dir does not carry the credentials over either.
	if err := os.Symlink(filepath.Join(user, ".credentials.json"), filepath.Join(user, "skills", "creds.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(user, "projects"), filepath.Join(user, "agents", "old")); err != nil {
		t.Fatal(err)
	}
	return user
}

// TestSandboxSeedsClaudeDir: a new container's Claude dir gets copies of the
// user's setup and a state file that skips the first-start screens, nothing
// secret; the copies are refreshed only for a new container, never written
// through what the task left there, and Claude Code's own state is kept.
func TestSandboxSeedsClaudeDir(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	user := userClaudeDir(t)
	// An ro repo whose path is a symlink: trusted by both paths.
	docs := e.app.Paths.RepoPath("docs")
	docsReal, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(docs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(docsReal, docs); err != nil {
		t.Fatal(err)
	}
	task := e.task(t, "boxed", model.StatusActive, true, model.TaskRepo{Name: "docs", Mode: model.ModeRO})
	dir := e.app.Paths.ClaudeDir("boxed")
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"CLAUDE.md", "keybindings.json", "skills/review/SKILL.md", "agents/helper.md", "commands/go.md"} {
		if got, want := readFile(t, filepath.Join(dir, name)), readFile(t, filepath.Join(user, name)); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	var settings map[string]any
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(dir, "settings.json"))), &settings); err != nil {
		t.Fatal(err)
	}
	if _, ok := settings["apiKeyHelper"]; ok || settings["statusLine"] == nil || settings["theme"] != "x" {
		t.Errorf("settings.json copy: %v", settings)
	}
	// The env block keeps what does not look secret (the walk below finds
	// no SECRET in the copies).
	if env, _ := settings["env"].(map[string]any); len(env) != 3 || env["EDITOR"] != "vim" || env["NODE_OPTIONS"] == nil ||
		env["ANTHROPIC_BASE_URL"] != "https://gw.example" {
		t.Errorf("settings.json env copy: %v", settings["env"])
	}
	for _, never := range []string{".credentials.json", "projects", "todos", "skills/creds.md", "agents/old"} {
		if _, err := os.Lstat(filepath.Join(dir, never)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was carried over: %v", never, err)
		}
	}
	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if b := readFile(t, path); strings.Contains(b, "SECRET") || strings.Contains(b, "me@example.com") {
				t.Errorf("%s holds a secret of the user:\n%s", path, b)
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Onboarded bool   `json:"hasCompletedOnboarding"`
		Theme     string `json:"theme"`
		Projects  map[string]struct {
			Trusted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	state := filepath.Join(dir, ".claude.json")
	if err := json.Unmarshal([]byte(readFile(t, state)), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Onboarded || st.Theme != "light" || !st.Projects[e.app.Paths.TaskDir("boxed")].Trusted ||
		!st.Projects[docs].Trusted || !st.Projects[docsReal].Trusted {
		t.Errorf("state file: %+v", st)
	}

	// Claude Code writes its state; the task changes its copies and plants a
	// symlink to the user's settings. Sessions in the same container see
	// all that as it is.
	if err := os.WriteFile(state, []byte(`{"numStartups":3,"theme":"dark"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte("changed by the task\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "settings.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(user, "settings.json"), filepath.Join(dir, "settings.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(user, "CLAUDE.md"), []byte("# my new rules\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	userSettings := readFile(t, filepath.Join(user, "settings.json"))
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dir, "CLAUDE.md")); got != "changed by the task\n" {
		t.Errorf("copies refreshed without a new container: %q", got)
	}

	// A new container: the copies are the user's again, the symlink is
	// replaced (the user's file untouched), Claude Code's state is kept.
	fd.label = "" // the container is gone
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dir, "CLAUDE.md")); got != "# my new rules\n" {
		t.Errorf("CLAUDE.md not refreshed: %q", got)
	}
	if fi, err := os.Lstat(filepath.Join(dir, "settings.json")); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("settings.json: %v, %v", fi, err)
	}
	if got := readFile(t, filepath.Join(user, "settings.json")); got != userSettings {
		t.Errorf("the user's settings were written through: %s", got)
	}
	var st2 map[string]any
	if err := json.Unmarshal([]byte(readFile(t, state)), &st2); err != nil {
		t.Fatal(err)
	}
	if st2["numStartups"] != float64(3) || st2["theme"] != "dark" || st2["hasCompletedOnboarding"] != true {
		t.Errorf("state after refresh: %v", st2)
	}
	if p, _ := st2["projects"].(map[string]any)[docs].(map[string]any); p["hasTrustDialogAccepted"] != true {
		t.Errorf("ro repo not trusted after refresh: %v", st2)
	}

	// An ro repo added with no session running: the container is replaced,
	// and the new one trusts it.
	extra := e.app.Paths.RepoPath("extra")
	if err := os.MkdirAll(extra, 0o755); err != nil {
		t.Fatal(err)
	}
	task.Repos = append(task.Repos, model.TaskRepo{Name: "extra", Mode: model.ModeRO})
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
	var st3 struct {
		Projects map[string]struct {
			Trusted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	if err := json.Unmarshal([]byte(readFile(t, state)), &st3); err != nil {
		t.Fatal(err)
	}
	if !st3.Projects[extra].Trusted || !st3.Projects[docs].Trusted {
		t.Errorf("state after an ro repo was added: %+v", st3)
	}

	// A closed task with no transcripts keeps no Claude dir.
	e.app.pruneConfigDirs(ctx, task)
	if exists(dir) {
		t.Errorf("Claude dir left: %s", dir)
	}
}

// TestSandboxClaudeDirsApart: two tasks get different Claude dirs, and no
// mount of either reaches the other's or the user's, with or without a
// workspace.
func TestSandboxClaudeDirsApart(t *testing.T) {
	e, _ := sandboxEnv(t)
	ctx := context.Background()
	p := e.app.Paths
	root := filepath.Dir(e.out)
	a := e.task(t, "alpha", model.StatusActive, true)
	b := e.task(t, "beta", model.StatusActive, true)
	inside := func(dir, p string) bool {
		rel, err := filepath.Rel(dir, p)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
	}
	for _, paths := range []config.Paths{p, {
		Workspace: filepath.Join(root, "ws"), Repos: p.Repos, Tasks: filepath.Join(root, "ws", "tasks"),
		DB: filepath.Join(root, "ws", "data", "atelier.db"), StateDir: filepath.Join(root, "ws", "state"),
		ConfigDir: filepath.Join(root, "ws", "config"),
	}} {
		e.app.Paths = paths
		for _, d := range []string{paths.TaskDir("alpha"), paths.TaskDir("beta")} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if paths.ClaudeDir("alpha") == paths.ClaudeDir("beta") {
			t.Fatal("two tasks share a Claude dir")
		}
		for _, c := range []struct {
			task  *model.Task
			other string
		}{{a, "beta"}, {b, "alpha"}} {
			spec, err := taskSpec(ctx, e.app, c.task)
			if err != nil {
				t.Fatal(err)
			}
			if spec.Env["CLAUDE_CONFIG_DIR"] != paths.ClaudeDir(c.task.Slug) {
				t.Errorf("%s: CLAUDE_CONFIG_DIR = %s", c.task.Slug, spec.Env["CLAUDE_CONFIG_DIR"])
			}
			for _, m := range spec.Mounts {
				for _, h := range []string{paths.ClaudeDir(c.other), os.Getenv("CLAUDE_CONFIG_DIR")} {
					if inside(m.Src, h) || inside(h, m.Src) {
						t.Errorf("%s: mount %s reaches %s", c.task.Slug, m.Src, h)
					}
				}
			}
		}
	}
}

// TestSandboxResumesFromTaskClaudeDir: with the sandbox on, a past session
// can be resumed when its transcript is in the task's Claude dir (where
// claude --resume in the container looks), not in the user's.
func TestSandboxResumesFromTaskClaudeDir(t *testing.T) {
	e, _ := sandboxEnv(t)
	task := e.task(t, "boxed", model.StatusActive, true)
	dir := e.app.Paths.TaskDir("boxed")
	cfg := e.app.claudeConfigDirFor(task)
	if cfg != e.app.Paths.ClaudeDir("boxed") {
		t.Fatalf("config dir for a sandboxed task: %s", cfg)
	}
	key := claudeProjectKey(dir)
	own := model.Session{Name: "claude-1", TranscriptPath: filepath.Join(cfg, "projects", key, "a.jsonl")}
	users := model.Session{Name: "claude-2", TranscriptPath: filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", key, "b.jsonl")}
	if err := resumableHere(cfg, dir, own); err != nil {
		t.Errorf("own transcript: %v", err)
	}
	if err := resumableHere(cfg, dir, users); err == nil {
		t.Error("a transcript in the user's dir counts as resumable in the task container")
	}
}

func TestInsideSandboxRefusesToLaunchAndRecover(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.task(t, "t1", model.StatusActive, true)
	s, err := e.app.NewSession(ctx, "t1", "")
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, s.ID)

	t.Setenv(sandbox.InEnv, "t1-abcdef")
	if _, err := e.app.NewSession(ctx, "t1", ""); err == nil || !strings.Contains(err.Error(), "task container") {
		t.Errorf("NewSession inside a task container: %v", err)
	}
	// atl in a task container sees no tmux windows: it must not conclude
	// that every session stopped.
	e.tmux(t, "kill-server")
	if n, err := e.app.Recover(ctx); n != 0 || err != nil {
		t.Errorf("Recover inside a task container = %d, %v", n, err)
	}
	if got := e.session(t, s.ID).State; got == model.StateStopped {
		t.Error("session marked stopped from inside a task container")
	}
}

// TestSandboxProjectPath: in a sandboxed task the project's PATH and SHELL
// are the container's: docker exec gets them by value, while the window
// that runs docker exec where atl runs keeps atl's own (a container PATH
// need not hold docker, tmux or sh there). Other project variables still
// reach docker exec by name, from the window's environment.
func TestSandboxProjectPath(t *testing.T) {
	e, _ := sandboxEnv(t)
	ctx := context.Background()
	pf := e.app.Paths.ProjectFile("shop")
	if err := os.MkdirAll(filepath.Dir(pf), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "[env]\nPATH = \"/opt/in-container/bin\"\nSHELL = \"/bin/in-container-sh\"\nFOO = \"bar\"\n"
	if err := os.WriteFile(pf, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	task := &model.Task{Slug: "boxed", Title: "boxed", Status: model.StatusActive, Branch: "atl/boxed", Project: "shop"}
	if err := e.app.Store.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.app.Paths.TaskDir("boxed"), 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := e.app.NewSession(ctx, "boxed", "")
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, s.ID) // the stub claude ran: the window started docker exec
	cmd := e.tmux(t, "display-message", "-p", "-t", s.TmuxTarget, "#{pane_start_command}")
	for _, want := range []string{"-e PATH=/opt/in-container/bin ", "-e SHELL=/bin/in-container-sh ", "-e FOO "} {
		if !strings.Contains(cmd, want) {
			t.Errorf("window command lacks %q: %s", want, cmd)
		}
	}
	if strings.HasPrefix(cmd, "env ") {
		t.Errorf("window command runs with the project's PATH: %s", cmd)
	}
}

// TestSandboxComposeProject: a sandboxed task's container and sessions get
// COMPOSE_PROJECT_NAME set to the task's Docker namespace, over the
// project's own value, which atl warns about once; with the sandbox off,
// the project's value stands, and nothing is said.
func TestSandboxComposeProject(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	pf := e.app.Paths.ProjectFile("shop")
	if err := os.MkdirAll(filepath.Dir(pf), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pf, []byte("[env]\nCOMPOSE_PROJECT_NAME = \"shop\"\nFOO = \"bar\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	task := &model.Task{Slug: "boxed", Title: "boxed", Status: model.StatusActive, Branch: "atl/boxed", Project: "shop"}
	if err := e.app.Store.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.app.Paths.TaskDir("boxed"), 0o755); err != nil {
		t.Fatal(err)
	}
	ns := sandbox.ComposeProject(sandbox.ID("boxed", e.app.Paths.TaskDir("boxed")))
	var ids []int64
	for range 2 {
		s, err := e.app.NewSession(ctx, "boxed", "")
		if err != nil {
			t.Fatal(err)
		}
		e.argv(t, s.ID) // the stub claude ran
		ids = append(ids, s.ID)
	}
	if runs := fd.find("run"); len(runs) != 1 || !slices.Contains(runs[0], "COMPOSE_PROJECT_NAME="+ns) {
		t.Errorf("docker run = %q, want --env COMPOSE_PROJECT_NAME=%s", runs, ns)
	}
	for _, id := range ids {
		if env := "\n" + readFile(t, filepath.Join(e.out, "env-"+strconv.FormatInt(id, 10))); !strings.Contains(env, "\nCOMPOSE_PROJECT_NAME="+ns+"\n") ||
			!strings.Contains(env, "\nFOO=bar\n") {
			t.Errorf("session %d: claude's env:\n%s", id, env)
		}
	}
	out := e.app.Out.(*bytes.Buffer).String()
	if n := strings.Count(out, "warning: project shop sets COMPOSE_PROJECT_NAME=shop; sandboxed tasks use their own ("+ns+" for task boxed)"); n != 1 {
		t.Errorf("%d warnings, want 1:\n%s", n, out)
	}

	// Sandbox off: the project's.
	e.app.Sandbox = nil
	e.app.Out.(*bytes.Buffer).Reset()
	if env := e.app.launchEnv(ctx, task, &model.Session{ID: 9}, nil); env["COMPOSE_PROJECT_NAME"] != "shop" {
		t.Errorf("without the sandbox: COMPOSE_PROJECT_NAME=%q, want the project's", env["COMPOSE_PROJECT_NAME"])
	}
	task.Project = ""
	if env := e.app.launchEnv(ctx, task, &model.Session{ID: 9}, nil); env["COMPOSE_PROJECT_NAME"] != "" {
		t.Errorf("without the sandbox or a project: COMPOSE_PROJECT_NAME=%q", env["COMPOSE_PROJECT_NAME"])
	}
	if out := e.app.Out.(*bytes.Buffer).String(); out != "" {
		t.Errorf("output without the sandbox: %q", out)
	}
}

// TestSandboxMakesHome: the task container's $HOME is the host user's home
// dir, which an image built for /home/<user> lacks when the host keeps it
// elsewhere (/var/home/<user>): the new container gets it, made as root and
// handed to the user (with what docker made below it for mount points),
// before the session starts.
func TestSandboxMakesHome(t *testing.T) {
	e, fd := sandboxEnv(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	e.task(t, "boxed", model.StatusActive, true)
	if _, err := e.app.NewSession(context.Background(), "boxed", ""); err != nil {
		t.Fatal(err)
	}
	var verbs []string
	var root []string
	ran := false
	for _, c := range fd.changes() {
		verbs = append(verbs, c[0])
		switch {
		case c[0] == "run":
			ran = true
			if !slices.Contains(c, "HOME="+home) {
				t.Errorf("docker run without HOME=%s: %q", home, c)
			}
		case c[0] == "exec" && c[1] == "-u" && ran && root == nil:
			root = c
		}
	}
	owner := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	if len(root) < 4 || !slices.Equal(root[:4], []string{"exec", "-u", "0", fakeContainerID}) || len(root) < 9 || root[8] != owner || !slices.Contains(root, e.app.Paths.TaskDir("boxed")) {
		t.Fatalf("home made with %q (calls %q); want, after docker run, as root in the new container, for %s, with the mount points", root, verbs, owner)
	}
}

// ensureSandbox makes task t's gate and container run, as a session's
// launch does (checkContainerNeeds, then ensureContainer with an image of
// its own).
func (a *App) ensureSandbox(ctx context.Context, t *model.Task) (string, error) {
	if err := a.checkContainerNeeds(ctx); err != nil {
		return "", err
	}
	return a.ensureContainer(ctx, t, a.newLaunchImage(t))
}
