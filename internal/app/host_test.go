package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/gitx"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/tmux"
)

// anyBin is the test Apps' CheckBin: their stand-in atl binaries are
// scripts, which no task container could run.
func anyBin(string) error { return nil }

// TestSandboxRefusesDynamicAtl: a sandboxed session does not start (Docker
// is asked for its version only) with an atl binary a task container
// cannot run; the error is one line that says how to build one.
func TestSandboxRefusesDynamicAtl(t *testing.T) {
	setCompanion(t, false) // a Linux host: containers run atl itself
	e, fd := sandboxEnv(t)
	e.app.CheckBin = nil // the real check: AtlBin is a shell script
	e.task(t, "boxed", model.StatusActive, true)
	_, err := e.app.NewSession(context.Background(), "boxed", "")
	if err == nil {
		t.Fatal("a session started with a script for atl")
	}
	msg := err.Error()
	if !strings.Contains(msg, e.app.AtlBin+" is not a Linux (ELF) binary") || !strings.Contains(msg, "must be a static Linux binary") ||
		!strings.Contains(msg, sandbox.BuildStatic) || strings.Contains(msg, "\n") {
		t.Errorf("error %q", msg)
	}
	for _, c := range fd.calls {
		if c[0] != "version" {
			t.Errorf("docker %q was run", c)
		}
	}
	if _, err := os.Stat(e.app.Paths.RunDir("boxed")); !os.IsNotExist(err) {
		t.Errorf("run dir made (%v)", err)
	}

	// The checker's verdict is what counts.
	e.app.CheckBin = func(path string) error { return errors.New(path + " is dynamically linked") }
	if _, err := e.app.NewSession(context.Background(), "boxed", ""); err == nil || !strings.Contains(err.Error(), "is dynamically linked") {
		t.Errorf("injected checker: %v", err)
	}
}

// TestSandboxCompanion: where task containers get a companion (a host
// that is not Linux), it is what is checked, against the host's atl and
// the Docker daemon's architecture, and what the run dir gets; a refusal
// says how to get one.
func TestSandboxCompanion(t *testing.T) {
	setCompanion(t, true)
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	task := e.task(t, "boxed", model.StatusActive, true)
	companion := filepath.Join(t.TempDir(), "atl-linux-arm64")
	if err := os.WriteFile(companion, []byte("companion\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.app.ContainerBin = companion
	var checked []string
	e.app.CheckBin = func(path string) error { checked = append(checked, path); return nil }
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
	if len(checked) != 1 || checked[0] != companion {
		t.Errorf("checked %q, want the companion", checked)
	}
	if got := readFile(t, filepath.Join(e.app.Paths.RunDir("boxed"), "bin", "atl")); got != "companion\n" {
		t.Errorf("run dir's atl %q, want the companion", got)
	}
	asked := false
	for _, c := range fd.calls {
		asked = asked || strings.Join(c, " ") == "version --format {{.Server.Arch}}"
	}
	if !asked {
		t.Errorf("the daemon's architecture was not asked (calls %q)", fd.calls)
	}

	// The real check: the host's atl is a script, the companion missing.
	e.app.CheckBin = nil
	e.app.ContainerBin = filepath.Join(t.TempDir(), "atl-linux-arm64")
	_, err := e.app.ensureSandbox(ctx, task)
	if err == nil || !strings.Contains(err.Error(), "companion "+e.app.ContainerBin) || !strings.Contains(err.Error(), "does not exist") ||
		!strings.Contains(err.Error(), "atl update --force") || strings.Contains(err.Error(), "\n") {
		t.Errorf("missing companion: %v", err)
	}
}

func TestDoctorAtlBinary(t *testing.T) {
	setCompanion(t, false) // a Linux host: containers run atl itself
	e := newEnv(t)
	check := func() Check {
		for _, c := range e.app.checkSandboxFor(t) {
			if c.Name == "atl binary" {
				return c
			}
		}
		t.Fatal("no atl binary check")
		return Check{}
	}
	if c := check(); !c.OK || !strings.Contains(c.Detail, e.app.AtlBin+": a static Linux binary") {
		t.Errorf("anyBin: %+v", c)
	}
	e.app.CheckBin = nil // /usr/bin/atl, which is not there
	if c := check(); c.OK || !strings.Contains(c.Detail, "does not exist") || !strings.Contains(c.Detail, sandbox.BuildStatic) {
		t.Errorf("missing binary: %+v", c)
	}
}

// checkSandboxFor runs doctor's sandbox checks with the sandbox on and no
// Docker daemon (only the checks before the daemon's matter here).
func (a *App) checkSandboxFor(t *testing.T) []Check {
	t.Helper()
	t.Setenv("ATL_SANDBOX", "")
	t.Setenv(sandbox.InEnv, "")
	a.Docker = (&fakeDocker{down: true}).run
	return a.checkSandbox(context.Background())
}

// TestDoctorTmuxServer: which config atl's tmux server runs with.
func TestDoctorTmuxServer(t *testing.T) {
	e := newEnv(t) // its server runs, started with -f /dev/null
	ctx := context.Background()
	one := func() Check {
		checks := e.app.checkTmuxServer(ctx)
		if len(checks) != 1 {
			t.Fatalf("checks %+v", checks)
		}
		return checks[0]
	}
	c := e.app.Tmux
	if err := c.UseConfig(e.app.Paths.TmuxConf(), e.app.Paths.UserTmuxConf()); err != nil {
		t.Fatal(err)
	}
	if ch := one(); !ch.Warn || !strings.Contains(ch.Detail, "-L "+c.Socket+" runs without "+e.app.Paths.TmuxConf()) {
		t.Errorf("running without the file: %+v", ch)
	}

	e.tmux(t, "kill-server")
	if ch := one(); ch.Warn || !ch.OK || !strings.Contains(ch.Detail, "not running: atl starts it with "+e.app.Paths.TmuxConf()) {
		t.Errorf("not running: %+v", ch)
	}
	if _, err := c.NewWindow(ctx, tmux.WindowSpec{Session: "s", Argv: []string{"sleep", "60"}}); err != nil {
		t.Fatal(err)
	}
	if ch := one(); ch.Warn || !ch.OK || !strings.Contains(ch.Detail, "running with "+e.app.Paths.TmuxConf()) {
		t.Errorf("running with the file: %+v", ch)
	}

	e.app.Tmux = &tmux.Client{Socket: tmux.DefaultSocket}
	if ch := one(); ch.Warn || !ch.OK || !strings.Contains(ch.Detail, "default server") {
		t.Errorf("default server: %+v", ch)
	}
}

// TestNewTmux: the App's tmux client starts its server with the generated
// config; with the default server it writes nothing.
func TestNewTmux(t *testing.T) {
	root := t.TempDir()
	paths := pathsUnder(root)
	paths.Workspace = root // its tmux.conf is sourced last
	t.Setenv("ATL_TMUX_SOCKET", "atl-x")
	var out bytes.Buffer
	if c := NewTmux(paths, &out); c.Config() != paths.TmuxConf() || out.Len() != 0 {
		t.Errorf("config %q, out %q", c.Config(), out.String())
	}
	if b, err := os.ReadFile(paths.TmuxConf()); err != nil || string(b) != tmux.ServerConfigWith(filepath.Join(root, "tmux.conf")) {
		t.Errorf("%s: %q, %v", paths.TmuxConf(), b, err)
	}

	t.Setenv("ATL_TMUX_SOCKET", "default")
	other := pathsUnder(filepath.Join(root, "other"))
	if c := NewTmux(other, &out); c.Config() != "" {
		t.Errorf("default server: config %q", c.Config())
	}
	if _, err := os.Stat(other.TmuxConf()); !os.IsNotExist(err) {
		t.Errorf("default server: %s written (%v)", other.TmuxConf(), err)
	}

	// Unwritable: a warning, and no config.
	t.Setenv("ATL_TMUX_SOCKET", "atl-x")
	blocked := pathsUnder(root)
	blocked.StateDir = filepath.Join(paths.TmuxConf(), "state")
	out.Reset()
	if c := NewTmux(blocked, &out); c.Config() != "" || !strings.HasPrefix(out.String(), "warning: tmux: write its config") {
		t.Errorf("unwritable: config %q, out %q", c.Config(), out.String())
	}
}

func pathsUnder(root string) config.Paths {
	return config.Paths{StateDir: filepath.Join(root, "state")}
}

// TestDoctorHostTools: with the sandbox on (or a $ATL_SANDBOX atl refuses),
// the harnesses run in containers only: doctor has no claude or agy row
// and does not run them, and the docker CLI is a tool. With the sandbox off
// claude is required and docker is not.
func TestDoctorHostTools(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv(sandbox.InEnv, "")
	t.Setenv(harness.EnvVar, "agy") // agy rows wherever there are any
	ran := filepath.Join(t.TempDir(), "ran")
	for name, out := range map[string]string{"claude": "9.9.9 (Claude Code)", "agy": "1.5.21", "docker": "Docker version 29.0.0, build x"} {
		script := "#!/bin/sh\necho " + name + " >> " + ran + "\necho '" + out + "'\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	a := &App{WorkspaceErr: errors.New("no workspace"), CheckBin: anyBin,
		Docker: func(context.Context, ...string) (string, error) { return "", errors.New("down") }}
	rows := func() map[string]Check {
		t.Helper()
		os.Remove(ran)
		m := map[string]Check{}
		for _, c := range a.Doctor(context.Background()) {
			m[c.Name] = c
		}
		return m
	}
	for _, v := range []string{"", "docker", "dokcer"} {
		t.Setenv("ATL_SANDBOX", v)
		m := rows()
		if _, ok := m["claude"]; ok {
			t.Errorf("ATL_SANDBOX=%q: a claude row", v)
		}
		if _, ok := m["agy"]; ok {
			t.Errorf("ATL_SANDBOX=%q: an agy row", v)
		}
		if c := m["docker"]; c.Level() != "ok" || c.Detail != "Docker version 29.0.0, build x" {
			t.Errorf("ATL_SANDBOX=%q: docker %s %q", v, c.Level(), c.Detail)
		}
		if b, _ := os.ReadFile(ran); string(b) != "docker\n" {
			t.Errorf("ATL_SANDBOX=%q: ran %q, want docker only", v, b)
		}
	}
	t.Setenv("ATL_SANDBOX", "off")
	m := rows()
	if c := m["claude"]; c.Level() != "ok" || c.Detail != "9.9.9 (Claude Code)" {
		t.Errorf("sandbox off: claude %s %q", c.Level(), c.Detail)
	}
	if c := m["agy"]; c.Level() != "ok" || c.Detail != "1.5.21" {
		t.Errorf("sandbox off: agy %s %q", c.Level(), c.Detail)
	}
	if _, ok := m["docker"]; ok {
		t.Error("sandbox off: a docker row")
	}
	os.Remove(filepath.Join(bin, "claude"))
	os.Remove(filepath.Join(bin, "agy"))
	if c := rows()["claude"]; c.OK || !strings.Contains(c.Detail, "not found") {
		t.Errorf("sandbox off, no claude: %s %q", c.Level(), c.Detail)
	}
}

// TestDoctorNoWorkspace: without a workspace doctor says why, and still
// checks the host's side of the sandbox (the atl binary, the mounts,
// Docker); nothing of a workspace's (its database, tasks, image, logins).
func TestDoctorNoWorkspace(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv(sandbox.InEnv, "")
	t.Setenv("ATL_SANDBOX", "")
	t.Setenv(sandbox.MountsVar, "")
	t.Setenv(sandbox.TransportVar, "")
	t.Setenv("DOCKER_HOST", "")
	var calls [][]string
	docker := func(_ context.Context, args ...string) (string, error) {
		calls = append(calls, args)
		if args[0] == "version" {
			return "29.0.0", nil
		}
		return "", nil
	}
	a := &App{WorkspaceErr: errors.New("no workspace selected"), CheckBin: anyBin, Docker: docker}
	var names []string
	m := map[string]Check{}
	for _, c := range a.Doctor(context.Background()) {
		names = append(names, c.Name)
		m[c.Name] = c
	}
	if c := m["workspace"]; c.Level() != "FAIL" || c.Detail != "no workspace selected" {
		t.Errorf("workspace: %s %q", c.Level(), c.Detail)
	}
	for _, name := range []string{"sandbox", "atl binary", mountsCheck, dockerCheck} {
		if c, ok := m[name]; !ok || c.Level() != "ok" {
			t.Errorf("%s: %s %q (rows %q)", name, c.Level(), c.Detail, names)
		}
	}
	if c := m[dockerCheck]; !strings.HasPrefix(c.Detail, "29.0.0 via ") {
		t.Errorf("docker daemon: %q", c.Detail)
	}
	for _, name := range []string{"database", "tasks dir", "hook log", "docker leftovers", "task image", "claude token", agyAuthCheck, "claude config"} {
		if _, ok := m[name]; ok {
			t.Errorf("a %s row without a workspace: %q", name, names)
		}
	}
	if i, j := slices.Index(names, "workspace"), slices.Index(names, "sandbox"); i < 0 || j < i {
		t.Errorf("rows %q: want the workspace's before the sandbox's", names)
	}
	for _, call := range calls {
		if call[0] != "version" && call[0] != "context" {
			t.Errorf("docker %q without a workspace", call)
		}
	}
}

// TestStateLogsPrivate: the state dir atl creates and the logs in it (the
// hook log doctor checks, the refusal log) are the user's alone, umask
// 022 or not.
func TestStateLogsPrivate(t *testing.T) {
	old := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(old) })
	a := &App{Paths: config.Paths{StateDir: filepath.Join(t.TempDir(), "state")}}
	if ch := a.checkStateDir(); !ch.OK {
		t.Fatalf("checkStateDir: %+v", ch)
	}
	refused := &gitx.RefusedError{Dir: "/r", Hazard: gitx.Hazard{Key: "core.fsmonitor", Value: "x"}}
	if err := a.noteRefusal(context.Background(), "api", "fetch", refused); err != refused {
		t.Fatalf("noteRefusal: %v", err)
	}
	for path, want := range map[string]os.FileMode{a.Paths.StateDir: 0o700, a.Paths.HookLog(): 0o600, a.Paths.RefusalLog(): 0o600} {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want %v", path, fi.Mode(), err, want)
		}
	}
}

// TestOriginPinPrivate: a pin written into a fresh workspace creates run/
// and run/origins the user's alone, like the other run-root creators
// (token, token lock, gate run dirs), umask 022 or not.
func TestOriginPinPrivate(t *testing.T) {
	old := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(old) })
	a := &App{Paths: config.Paths{Workspace: t.TempDir()}}
	if err := a.writePin("api", originPin{Origin: gitx.Origin{URLs: []string{"/o.git"}}}); err != nil {
		t.Fatal(err)
	}
	pins := filepath.Dir(a.Paths.OriginPin("api"))
	for _, dir := range []string{a.Paths.RunRoot(), pins} {
		if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v %v, want 0700", dir, fi.Mode(), err)
		}
	}
}

// TestDoctorGateTransport: doctor says nothing of the unix transport on
// Linux (it fails it elsewhere); tcp says where gates listen and what
// containers dial (and the VM it is the default for), warns of a loopback
// address on Linux, and of a daemon before Docker Engine 26, whose
// containers cannot mount the Docker socket through the relay.
func TestDoctorGateTransport(t *testing.T) {
	api, apiErr := "1.51", error(nil)
	a := &App{Docker: func(_ context.Context, args ...string) (string, error) {
		if strings.Join(args, " ") != "version --format {{.Server.APIVersion}}" {
			t.Errorf("docker %q", args)
		}
		return api, apiErr
	}}
	ctx := context.Background()
	unix := a.checkGateTransport(ctx, sandbox.Transport{})
	if runtime.GOOS == "linux" && len(unix) != 0 || runtime.GOOS != "linux" && (len(unix) != 1 || unix[0].OK) {
		t.Errorf("unix: %+v", unix)
	}
	tcp := func(listen string) sandbox.Transport {
		return sandbox.Transport{TCP: true, Listen: listen, Host: sandbox.DefaultGateHost}
	}
	c := a.checkGateTransport(ctx, tcp("172.17.0.1:0"))
	if len(c) != 1 || c[0].Level() != "ok" || !strings.Contains(c[0].Detail, "172.17.0.1:0") || !strings.Contains(c[0].Detail, "host.docker.internal") {
		t.Errorf("tcp: %+v", c)
	}
	colima := tcp("172.17.0.1:0")
	colima.Host, colima.HostVM = sandbox.LimaGateHost, "Colima"
	if c := a.checkGateTransport(ctx, colima); len(c) != 1 || !strings.Contains(c[0].Detail, "host.lima.internal (for Colima;") {
		t.Errorf("tcp with Colima: %+v", c)
	}
	c = a.checkGateTransport(ctx, tcp(sandbox.DefaultListen))
	if want := map[bool]string{true: "warn", false: "ok"}[runtime.GOOS == "linux"]; len(c) != 1 || c[0].Level() != want {
		t.Errorf("tcp on loopback: %+v; want %s", c, want)
	}
	api = "1.44"
	if c := a.checkGateTransport(ctx, tcp("172.17.0.1:0")); len(c) != 1 || c[0].Level() != "warn" || !strings.Contains(c[0].Detail, "Docker Engine 26") {
		t.Errorf("an old daemon: %+v", c)
	}
	apiErr = errors.New("docker version: down")
	if c := a.checkGateTransport(ctx, tcp("172.17.0.1:0")); len(c) != 1 || c[0].Level() != "warn" || !strings.Contains(c[0].Detail, "down") {
		t.Errorf("docker down: %+v", c)
	}
}

// setCompanion sets sandbox.Companion, which follows the OS the tests run
// on, to the host a test is about, for the test.
func setCompanion(t *testing.T, c bool) {
	old := sandbox.Companion
	sandbox.Companion = c
	t.Cleanup(func() { sandbox.Companion = old })
}
