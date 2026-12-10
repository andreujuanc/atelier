package app

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/gen"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/nofollow"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// agySecret is in every made-up credential: no output, error or task file
// may hold it.
const agySecret = "SECRET-made-up-value"

const agyTestToken = `{"token":{"access_token":"ya29.` + agySecret + `","token_type":"Bearer","refresh_token":"1//` + agySecret +
	`","expiry":"2026-12-02T15:25:41Z","expires_in":3599},"auth_method":"oauth","id_token_email":"someone@example.com"}`

// writeAgyLogin writes what agy saves when it logs in into the config dir
// gemini.
func writeAgyLogin(t *testing.T, gemini string) {
	t.Helper()
	for rel, data := range map[string]string{
		agyTokenRel:     agyTestToken,
		agyProjectIDRel: "made-up-project-42\n",
		agyProjectRel:   `{"id":"default-cli-project","name":"CLI Project"}`,
	} {
		p := filepath.Join(gemini, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestTokenAgent: atl token logs in --agent, else the workspace's
// default agent, else the one agent where sessions run (the task image,
// or PATH with the sandbox off); several or none is an error saying how
// to choose.
func TestTokenAgent(t *testing.T) {
	ctx := context.Background()
	t.Setenv(harness.EnvVar, "")
	os.Unsetenv(harness.EnvVar)
	a := &App{Paths: config.Paths{StateDir: t.TempDir()}, Sandbox: &sandbox.Config{Image: "atelier-task"}}
	var st ImageStatus
	asked := 0
	old := imageStatus
	t.Cleanup(func() { imageStatus = old })
	imageStatus = func(*App, context.Context) (ImageStatus, error) { asked++; return st, nil }
	pick := func(explicit string) (harness.Name, error) { t.Helper(); return a.TokenAgent(ctx, explicit) }

	// --agent wins, aliases taken; junk refused.
	if got, err := pick("agy"); err != nil || got != harness.Antigravity {
		t.Errorf("--agent agy: %v %v", got, err)
	}
	if _, err := pick("gpt"); err == nil || !strings.Contains(err.Error(), "--agent") {
		t.Errorf("--agent gpt: %v", err)
	}
	// The default agent, without asking the image.
	t.Setenv(harness.EnvVar, "antigravity")
	if got, err := pick(""); err != nil || got != harness.Antigravity || asked != 0 {
		t.Errorf("preferred: %v %v (%d image asks)", got, err, asked)
	}
	if got, err := pick("claude"); err != nil || got != harness.Claude {
		t.Errorf("--agent over the default: %v %v", got, err)
	}
	t.Setenv(harness.EnvVar, "")
	os.Unsetenv(harness.EnvVar)
	// The one in the task image.
	st = ImageStatus{Tag: "atelier-task", Present: true, Harnesses: []harness.Name{harness.Antigravity}}
	if got, err := pick(""); err != nil || got != harness.Antigravity {
		t.Errorf("agy-only image: %v %v", got, err)
	}
	for _, c := range []struct {
		name string
		st   ImageStatus
		want string
	}{
		{"both", ImageStatus{Tag: "atelier-task", Present: true, Harnesses: []harness.Name{harness.Claude, harness.Antigravity}}, "has Claude Code, Antigravity"},
		{"none", ImageStatus{Tag: "atelier-task", Present: true}, "neither claude nor agy"},
		{"not built", ImageStatus{Tag: "atelier-task"}, "is not built"},
		{"docker down", ImageStatus{Tag: "atelier-task", Err: "cannot reach Docker"}, "cannot reach Docker"},
	} {
		st = c.st
		if _, err := pick(""); err == nil || !strings.Contains(err.Error(), c.want) ||
			!strings.Contains(err.Error(), "set a default harness (atl harness default <name>, H in the TUI) or pass --agent claude|antigravity") {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// The sandbox off: PATH.
	a.Sandbox = nil
	onPath := []string{"claude", "agy"}
	a.LookPath = func(f string) (string, error) {
		if slices.Contains(onPath, f) {
			return "/usr/bin/" + f, nil
		}
		return "", exec.ErrNotFound
	}
	if _, err := pick(""); err == nil || !strings.Contains(err.Error(), "PATH has Claude Code, Antigravity") {
		t.Errorf("both on PATH: %v", err)
	}
	onPath = []string{"claude"}
	if got, err := pick(""); err != nil || got != harness.Claude {
		t.Errorf("claude on PATH: %v %v", got, err)
	}
}

// TestStoreAgyLogin: atl keeps the three files of agy's login from the
// scratch home, read without following a symlink, regular files only,
// bounded, the token's shape checked; mode 0700 and 0600; nothing stored
// unless all pass; no error holds a credential.
func TestStoreAgyLogin(t *testing.T) {
	a := &App{Paths: config.Paths{Workspace: t.TempDir()}}
	auth := a.Paths.AgyAuthDir()
	outside := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(outside, []byte(agyTestToken), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		setup func(gemini string)
		want  string
	}{
		{"no config dir", func(gemini string) { os.RemoveAll(gemini) }, "agy saved no login"},
		{"no token", func(gemini string) { os.Remove(filepath.Join(gemini, agyTokenRel)) }, "agy saved no login"},
		{"config dir a symlink", func(gemini string) {
			real := gemini + ".real"
			os.Rename(gemini, real)
			os.Symlink(real, gemini)
		}, "symlink"},
		{"token a symlink", func(gemini string) {
			p := filepath.Join(gemini, agyTokenRel)
			os.Remove(p)
			os.Symlink(outside, p)
		}, "symlink"},
		{"token a FIFO", func(gemini string) {
			p := filepath.Join(gemini, agyTokenRel)
			os.Remove(p)
			if err := syscall.Mkfifo(p, 0o600); err != nil {
				t.Fatal(err)
			}
		}, "not a regular file"},
		{"token a directory", func(gemini string) {
			p := filepath.Join(gemini, agyTokenRel)
			os.Remove(p)
			os.Mkdir(p, 0o700)
		}, "not a regular file"},
		{"token too large", func(gemini string) {
			os.WriteFile(filepath.Join(gemini, agyTokenRel), bytes.Repeat([]byte(" "), maxAgyAuthFile+1), 0o600)
		}, "too large"},
		{"token not JSON", func(gemini string) {
			os.WriteFile(filepath.Join(gemini, agyTokenRel), []byte("ya29."+agySecret), 0o600)
		}, "is not a JSON object"},
		{"no refresh token", func(gemini string) {
			os.WriteFile(filepath.Join(gemini, agyTokenRel), []byte(`{"token":{"access_token":"`+agySecret+`","refresh_token":""}}`), 0o600)
		}, "has no refresh token"},
		{"no project id", func(gemini string) { os.Remove(filepath.Join(gemini, agyProjectIDRel)) }, "default_project_id.txt, which it needs too"},
		{"project not JSON", func(gemini string) {
			os.WriteFile(filepath.Join(gemini, agyProjectRel), []byte("nope"), 0o600)
		}, "default-cli-project.json is not a JSON object"},
		{"project a symlink", func(gemini string) {
			p := filepath.Join(gemini, agyProjectRel)
			os.Remove(p)
			os.Symlink(outside, p)
		}, "symlink"},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			gemini := filepath.Join(home, ".gemini")
			writeAgyLogin(t, gemini)
			c.setup(gemini)
			err := a.storeAgyLogin(home)
			if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), agySecret) {
				t.Errorf("err = %v, want %q", err, c.want)
			}
			if exists(auth) {
				t.Error("something was stored")
			}
		})
	}

	home := t.TempDir()
	writeAgyLogin(t, filepath.Join(home, ".gemini"))
	if err := a.storeAgyLogin(home); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(auth); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("auth dir %v %v", fi, err)
	}
	entries, _ := os.ReadDir(auth)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
		fi, _ := e.Info()
		if fi.Mode().Perm() != 0o600 || !fi.Mode().IsRegular() {
			t.Errorf("%s: %v", e.Name(), fi.Mode())
		}
	}
	if want := []string{"antigravity-oauth-token", "default-cli-project.json", "default_project_id.txt"}; !slices.Equal(names, want) {
		t.Errorf("stored %q, want %q", names, want)
	}
	if got := readFile(t, a.Paths.AgyAuthToken()); got != agyTestToken {
		t.Error("the token was not stored as agy saved it")
	}
	if a.agyAuthToken() != a.Paths.AgyAuthToken() {
		t.Errorf("agyAuthToken = %q", a.agyAuthToken())
	}
}

// TestStoreAgyLoginWriteFails: the token is written last, so a login whose
// other files cannot all be stored never brings a new token (the one
// stored before, if any, stays as it was), and the error says the store
// failed; an auth dir that is a symlink is not written through.
func TestStoreAgyLoginWriteFails(t *testing.T) {
	a := &App{Paths: config.Paths{Workspace: t.TempDir()}}
	auth := a.Paths.AgyAuthDir()
	token := a.Paths.AgyAuthToken()
	home := t.TempDir()
	gemini := filepath.Join(home, ".gemini")
	writeAgyLogin(t, gemini)
	// block makes the stored project id a non-empty directory, which no
	// file is renamed over.
	block := func() {
		t.Helper()
		p := filepath.Join(auth, path.Base(agyProjectIDRel))
		os.Remove(p)
		if err := os.MkdirAll(filepath.Join(p, "x"), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// No login stored yet: no token after the failure.
	block()
	if err := a.storeAgyLogin(home); err == nil || !strings.Contains(err.Error(), "store agy's login") {
		t.Errorf("first login, write failing: %v", err)
	}
	if exists(token) {
		t.Error("a token was stored for a login stored in part")
	}

	// A login stored before: its token stays.
	if err := os.RemoveAll(auth); err != nil {
		t.Fatal(err)
	}
	if err := a.storeAgyLogin(home); err != nil {
		t.Fatal(err)
	}
	newToken := strings.Replace(agyTestToken, "1//", "1//new-", 1)
	if err := os.WriteFile(filepath.Join(gemini, agyTokenRel), []byte(newToken), 0o600); err != nil {
		t.Fatal(err)
	}
	block()
	if err := a.storeAgyLogin(home); err == nil || !strings.Contains(err.Error(), "store agy's login") || strings.Contains(err.Error(), agySecret) {
		t.Errorf("new login, write failing: %v", err)
	}
	if got := readFile(t, token); got != agyTestToken {
		t.Errorf("token after a failed store = %q, want the old one", got)
	}

	// The auth dir a symlink: nothing written where it points.
	if err := os.RemoveAll(auth); err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, auth); err != nil {
		t.Fatal(err)
	}
	if err := a.storeAgyLogin(home); err == nil {
		t.Error("stored through a symlinked auth dir")
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Errorf("written through the symlink: %v", entries)
	}

	// Its parent a file: no auth dir.
	if err := os.Remove(auth); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(auth)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Dir(auth), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.storeAgyLogin(home); err == nil {
		t.Error("stored with no auth dir to store in")
	}
}

// agyLoginStub is a docker that plays agy's login container: it records
// its arguments, and with save, writes agy's login into the home its
// HOME= names.
func agyLoginStub(t *testing.T, bin, argsFile string, save bool) {
	t.Helper()
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\n[ \"$1\" = run ] || exit 3\nhome=\nfor a; do case $a in HOME=*) home=${a#HOME=} ;; esac; done\n[ -n \"$home\" ] || exit 4\n"
	if save {
		g := "\"$home/.gemini\""
		script += "mkdir -p " + g + "/antigravity-cli/cache " + g + "/config/projects\n" +
			"printf '%s' '" + agyTestToken + "' > " + g + "/" + agyTokenRel + "\n" +
			"echo made-up-project > " + g + "/" + agyProjectIDRel + "\n" +
			"echo '{\"id\":\"default-cli-project\"}' > " + g + "/" + agyProjectRel + "\n"
	}
	script += "echo 'agy has quit'\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// userAtLogin plays the user at the login window: Enter to start agy,
// Enter once it quit, then waits for the window to end.
func userAtLogin(t *testing.T, e *env) func(*exec.Cmd) error {
	return func(*exec.Cmd) error {
		deadline := time.Now().Add(10 * time.Second)
		for _, prompt := range []string{"Press Enter to start agy", "Press Enter to go back to atl"} {
			for time.Now().Before(deadline) {
				out, _ := exec.Command("tmux", "-L", e.sock, "capture-pane", "-p", "-t", "="+TokenSession+":").Output()
				if bytes.Contains(out, []byte(prompt)) {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			if err := exec.Command("tmux", "-L", e.sock, "send-keys", "-t", "="+TokenSession+":", "Enter").Run(); err != nil {
				return err
			}
		}
		for time.Now().Before(deadline) {
			if alive, err := e.app.Tmux.WindowAlive(context.Background(), TokenSession, agyLoginWindow); err != nil || !alive {
				return nil
			}
			time.Sleep(50 * time.Millisecond)
		}
		return errors.New("login window still alive")
	}
}

// TestAgyLoginChoices: the login window and the error without a login
// name both of agy's logins: Google sign-in for a personal account, a
// Google Cloud project (its billing, project ID and location) for a work
// account.
func TestAgyLoginChoices(t *testing.T) {
	for name, text := range map[string]string{"window": agyLoginScript, "error": errNoAgyLogin.Error()} {
		for _, want := range []string{"Sign in with Google", "Use a Google Cloud project", "personal", "work", "/quit"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: no %q in %q", name, want, text)
			}
		}
	}
	for _, want := range []string{"Gemini Enterprise licence", "pay-as-you-go", "project ID", "location"} {
		if !strings.Contains(agyLoginScript, want) {
			t.Errorf("window: no %q", want)
		}
	}
}

// TestAgyLogin: atl token --agent antigravity runs agy in a throwaway
// container of the task image (never pulled) with a scratch home in the
// run root as its only mount and file token storage, keeps the login agy
// saved, and removes the scratch home (and one an earlier run left)
// whether the login worked or not. Nothing of the login is printed.
func TestAgyLogin(t *testing.T) {
	e := newEnv(t)
	root := filepath.Dir(e.out)
	argsFile := filepath.Join(root, "docker-args")
	fd := &fakeDocker{imageHarnesses: "claude"}
	e.app.Docker = fd.run
	e.app.Sandbox = &sandbox.Config{Image: "task-image"}
	run := e.app.Paths.RunRoot()
	stale := filepath.Join(run, agyScratchPrefix+"left-over")
	if err := os.MkdirAll(filepath.Join(stale, ".gemini"), 0o700); err != nil {
		t.Fatal(err)
	}
	scratch := func() []string { m, _ := filepath.Glob(filepath.Join(run, agyScratchPrefix+"*")); return m }

	// The image has no agy: refused before any login window, with how to
	// get it there.
	if err := e.app.AgyLogin(context.Background(), userAtLogin(t, e)); err == nil || !strings.Contains(err.Error(), "Antigravity (agy) is not in the task image task-image") {
		t.Fatalf("agy not in the image: %v", err)
	}
	fd.imageHarnesses = "claude\nagy"

	// agy quit without a login: nothing stored, no scratch home left.
	agyLoginStub(t, filepath.Join(root, "bin"), argsFile, false)
	if err := e.app.AgyLogin(context.Background(), userAtLogin(t, e)); err == nil || !strings.Contains(err.Error(), "agy saved no login") {
		t.Fatalf("no login: %v", err)
	}
	if left := scratch(); len(left) != 0 || exists(e.app.Paths.AgyAuthDir()) {
		t.Errorf("after a failed login: scratch %q, auth dir %v", left, exists(e.app.Paths.AgyAuthDir()))
	}

	agyLoginStub(t, filepath.Join(root, "bin"), argsFile, true)
	if err := e.app.AgyLogin(context.Background(), userAtLogin(t, e)); err != nil {
		t.Fatal(err)
	}
	if readFile(t, e.app.Paths.AgyAuthToken()) != agyTestToken {
		t.Error("login not stored")
	}
	if left := scratch(); len(left) != 0 {
		t.Errorf("scratch homes left: %q", left)
	}
	args := strings.Split(strings.TrimSpace(readFile(t, argsFile)), "\n")
	var home string
	for _, a := range args {
		if strings.HasPrefix(a, "HOME=") {
			home = strings.TrimPrefix(a, "HOME=")
		}
	}
	if filepath.Dir(home) != run || !strings.HasPrefix(filepath.Base(home), agyScratchPrefix) {
		t.Fatalf("HOME %q is not a scratch home in %s", home, run)
	}
	want := []string{"run", "--rm", "-it", "--pull=never", "--name"}
	if !slices.Equal(args[:5], want) || !strings.HasPrefix(args[5], "atl-token-") {
		t.Errorf("docker %q", args)
	}
	want = []string{"--user", sandboxUser(), "-e", "TERM", "-e", "LANG", "-e", "HOME=" + home,
		"-e", "AGY_CLI_DISABLE_AUTO_UPDATE=true", "-e", "AGY_CLI_FORCE_FILE_TOKEN_STORAGE=true",
		"--mount", "type=bind,src=" + home + ",dst=" + home, "--workdir", filepath.Join(home, "work"), "task-image", "agy"}
	if !slices.Equal(args[6:], want) {
		t.Errorf("docker %q,\nwant %q", args[6:], want)
	}
	if rms := fd.find("rm"); len(rms) == 0 || rms[len(rms)-1][2] != args[5] {
		t.Errorf("login container not removed: %q", rms)
	}
	if out := e.app.Out.(*bytes.Buffer).String(); strings.Contains(out, agySecret) {
		t.Errorf("output has the login: %q", out)
	}
	if e.app.Tmux.HasSession(context.Background(), TokenSession) {
		t.Error("the token session is still there")
	}

	// The image is never pulled for it.
	fd.missing = map[string]bool{"task-image": true}
	if err := e.app.AgyLogin(context.Background(), userAtLogin(t, e)); err == nil || !strings.Contains(err.Error(), "its agy makes the login") {
		t.Errorf("missing image: %v", err)
	}
	// With the sandbox off there is nothing to log in here.
	e.app.Sandbox = nil
	if err := e.app.AgyLogin(context.Background(), userAtLogin(t, e)); err == nil || !strings.Contains(err.Error(), "~/.gemini") {
		t.Errorf("sandbox off: %v", err)
	}
}

// TestAgyTokenMount: the stored token is mounted read-only at agy's place
// for it in the task's agy config dir, only while there is one (the spec
// is otherwise the same, and stable from launch to launch); whatever the
// task planted there (a symlink, a directory, antigravity-cli as a
// symlink) is removed without following it, for an empty file.
func TestAgyTokenMount(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	fd.imageAgy = true
	task := e.task(t, "boxed", model.StatusActive, true)
	home := os.Getenv("HOME")
	dst := filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	agy := e.app.Paths.AgyDir("boxed")
	planted := filepath.Join(agy, filepath.FromSlash(agyTokenRel))

	without, err := taskSpec(ctx, e.app, task)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range without.Mounts {
		if m.Dst == dst {
			t.Fatalf("token mounted without a login: %+v", m)
		}
	}
	if exists(planted) {
		t.Error("mount point made without a login")
	}

	if err := os.MkdirAll(e.app.Paths.AgyAuthDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.app.Paths.AgyAuthToken(), []byte(agyTestToken), 0o600); err != nil {
		t.Fatal(err)
	}
	with, err := taskSpec(ctx, e.app, task)
	if err != nil {
		t.Fatal(err)
	}
	mount := sandbox.Mount{Src: e.app.Paths.AgyAuthToken(), Dst: dst, RO: true}
	if !slices.Contains(with.Mounts, mount) || len(with.Mounts) != len(without.Mounts)+1 {
		t.Fatalf("mounts %+v", with.Mounts)
	}
	if !strings.Contains(strings.Join(with.RunArgs(), " "), "--mount type=bind,src="+e.app.Paths.AgyAuthToken()+",dst="+dst+",readonly") {
		t.Errorf("run args %q", with.RunArgs())
	}
	if with.Hash() == without.Hash() {
		t.Error("the spec did not change with the login")
	}
	if again, _ := taskSpec(ctx, e.app, task); again.Hash() != with.Hash() {
		t.Error("the spec is not stable")
	}
	if fi, err := os.Lstat(planted); err != nil || !fi.Mode().IsRegular() || fi.Size() != 0 {
		t.Errorf("mount point %v %v", fi, err)
	}

	outside := t.TempDir()
	victim := filepath.Join(outside, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(agy, "antigravity-cli")
	for _, c := range []struct {
		name  string
		plant func()
	}{
		{"symlink", func() { os.Remove(planted); os.Symlink(victim, planted) }},
		{"dangling symlink", func() { os.Remove(planted); os.Symlink(filepath.Join(outside, "new"), planted) }},
		{"directory", func() { os.Remove(planted); os.MkdirAll(filepath.Join(planted, "x"), 0o700) }},
		{"FIFO", func() { os.Remove(planted); syscall.Mkfifo(planted, 0o600) }},
		{"antigravity-cli a symlink", func() { os.RemoveAll(cli); os.Symlink(outside, cli) }},
	} {
		c.plant()
		if _, err := taskSpec(ctx, e.app, task); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if fi, err := os.Lstat(planted); err != nil || !fi.Mode().IsRegular() || fi.Size() != 0 {
			t.Errorf("%s: mount point %v %v", c.name, fi, err)
		}
		if fi, err := os.Lstat(cli); err != nil || !fi.IsDir() {
			t.Errorf("%s: antigravity-cli %v %v", c.name, fi, err)
		}
		if got := readFile(t, victim); got != "keep" {
			t.Errorf("%s: the file outside changed", c.name)
		}
		if entries, _ := os.ReadDir(outside); len(entries) != 1 {
			t.Errorf("%s: files made outside: %v", c.name, entries)
		}
	}
	// What the task wrote in a regular file there stays hidden under the
	// mount; atl leaves it (and never reads it).
	if err := os.WriteFile(planted, []byte("the task's"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := taskSpec(ctx, e.app, task); err != nil || readFile(t, planted) != "the task's" {
		t.Errorf("regular file: %v", err)
	}

	// The login gone: no mount again, the spec as it was.
	os.Remove(e.app.Paths.AgyAuthToken())
	if gone, err := taskSpec(ctx, e.app, task); err != nil || gone.Hash() != without.Hash() {
		t.Errorf("without the login again: %v", err)
	}
}

// TestAgyReloginChangesSpec: a new login replaces the stored token by a
// rename, which a running container's mount of the old file never shows,
// at the same mount: the spec changes with the token's content (label
// atelier.agy-login, a short hash of it, never the token itself), and
// stays the same when the login stored is the same again.
func TestAgyReloginChangesSpec(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	fd.imageAgy = true
	task := e.task(t, "boxed", model.StatusActive, true)
	home := t.TempDir()
	gemini := filepath.Join(home, ".gemini")
	login := func(token string) sandbox.Spec {
		t.Helper()
		writeAgyLogin(t, gemini)
		if err := os.WriteFile(filepath.Join(gemini, filepath.FromSlash(agyTokenRel)), []byte(token), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := e.app.storeAgyLogin(home); err != nil {
			t.Fatal(err)
		}
		spec, err := taskSpec(ctx, e.app, task)
		if err != nil {
			t.Fatal(err)
		}
		return spec
	}

	first := login(agyTestToken)
	id := first.Labels[agyLoginLabel]
	if len(id) != 16 || strings.Contains(agyTestToken, id) {
		t.Fatalf("login label %q", id)
	}
	if args := strings.Join(first.RunArgs(), " "); !strings.Contains(args, "--label "+agyLoginLabel+"="+id) || strings.Contains(args, agySecret) {
		t.Errorf("run args %q", args)
	}
	for k, v := range first.Env {
		if strings.Contains(v, id) {
			t.Errorf("the login label is in the environment: %s", k)
		}
	}
	if again := login(agyTestToken); again.Hash() != first.Hash() {
		t.Error("the spec changed with the same login stored again")
	}
	other := login(strings.Replace(agyTestToken, "someone@", "someone-else@", 1))
	if other.Hash() == first.Hash() {
		t.Error("the spec did not change with a new login")
	}
	if other.Labels[agyLoginLabel] == id {
		t.Error("the login label did not change")
	}
}

// TestSeedAgyUser: each launch copies the user's agy settings (only the
// allow-listed keys with a plain value: no permissions, mode, provider,
// trusted dirs, proxies, scripts or unknown keys; the task's trust and
// agy's own keys kept, a key the user removed taken out, one an older atl
// copied too), rules (*.md) and instructions, and the login's project
// files; never their MCP servers, login, hooks, plugins, conversations or
// caches, nor a file through a symlink to those. The task's own MCP
// config is left alone. The task's dir is written without following its
// symlinks.
func TestSeedAgyUser(t *testing.T) {
	e, _ := sandboxEnv(t)
	task := e.task(t, "boxed", model.StatusActive, true)
	taskDir := e.app.Paths.TaskDir("boxed")
	user := filepath.Join(os.Getenv("HOME"), ".gemini")
	writeAgyLogin(t, user)
	put := func(dir, rel, data string) {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put(user, agySettingsRel, `{"colorScheme":"dark","model":"Gemini 3 Pro","historySize":100,"notifications":true,
		"trustedWorkspaces":["/host/project"],"apiKey":"`+agySecret+`","agentMode":"auto","toolPermission":"always",
		"permissions":{"allow":["run_command(curl -H 'X: `+agySecret+`')"]},"modelProvider":"vertex",
		"sandboxProxy":{"url":"http://u:`+agySecret+`@proxy"},"statusLine":{"command":"`+agySecret+`"},
		"customModelsConfig":{"key":"`+agySecret+`"},"verbosity":{"x":"`+agySecret+`"}}`)
	put(user, "config/mcp_config.json", `{"mcpServers":{"gh":{"command":"gh-mcp","env":{"GITHUB_PERSONAL_ACCESS_TOKEN":"`+agySecret+`"}}}}`)
	put(user, "config/rules/style.md", "# style")
	put(user, "config/rules/notes.txt", "not a rule")
	put(user, "AGENTS.md", "# agents")
	put(user, "GEMINI.md", "# gemini")
	put(user, "config/hooks.json", `{"hooks":"`+agySecret+`"}`)
	put(user, "antigravity-cli/hooks.json", `{"hooks":"`+agySecret+`"}`)
	put(user, "config/plugins/p/plugin.json", agySecret)
	put(user, "antigravity-cli/brain/c1/x.md", agySecret)
	put(user, "antigravity-cli/conversations/c1.db", agySecret)
	if err := os.Symlink(filepath.Join(user, filepath.FromSlash(agyTokenRel)), filepath.Join(user, "config", "rules", "token.md")); err != nil {
		t.Fatal(err)
	}
	// The login's project files, as atl token stored them.
	home := t.TempDir()
	writeAgyLogin(t, filepath.Join(home, ".gemini"))
	if err := e.app.storeAgyLogin(home); err != nil {
		t.Fatal(err)
	}
	agy := e.app.Paths.AgyDir("boxed")
	// The task planted a symlink where GEMINI.md goes, and has MCP
	// servers of its own.
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim")
	put(outside, "victim", "keep")
	put(agy, "config/mcp_config.json", `{"mcpServers":{"task":{"command":"task-mcp"}}}`)
	if err := os.Symlink(victim, filepath.Join(agy, "GEMINI.md")); err != nil {
		t.Fatal(err)
	}

	if err := e.app.seedAgyDir(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, victim); got != "keep" {
		t.Error("written through the task's symlink")
	}
	var files []string
	filepath.WalkDir(agy, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(agy, p)
			files = append(files, filepath.ToSlash(rel))
			if b, _ := os.ReadFile(p); bytes.Contains(b, []byte(agySecret)) {
				t.Errorf("%s holds a secret: %s", rel, b)
			}
		}
		return nil
	})
	sort.Strings(files)
	want := []string{".atl-user-settings", "AGENTS.md", "GEMINI.md", agyProjectIDRel, "antigravity-cli/cache/onboarding.json", agySettingsRel,
		"config/mcp_config.json", agyProjectRel, "config/rules/style.md"}
	sort.Strings(want)
	if !slices.Equal(files, want) {
		t.Errorf("task's agy dir:\n%q\nwant\n%q", files, want)
	}
	if fi, err := os.Lstat(filepath.Join(agy, "GEMINI.md")); err != nil || !fi.Mode().IsRegular() || readFile(t, filepath.Join(agy, "GEMINI.md")) != "# gemini" {
		t.Error("GEMINI.md not copied in place of the task's symlink")
	}
	if got := readFile(t, filepath.Join(agy, "config", "mcp_config.json")); !strings.Contains(got, "task-mcp") {
		t.Errorf("the task's MCP config changed: %s", got)
	}
	settings, err := gen.ParseJSONObject([]byte(readFile(t, filepath.Join(agy, filepath.FromSlash(agySettingsRel)))))
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range settings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if !slices.Equal(keys, []string{"colorScheme", "historySize", "model", "notifications", "trustedWorkspaces"}) ||
		settings["colorScheme"] != "dark" || settings["notifications"] != true {
		t.Errorf("settings %v", settings)
	}
	if tr := settings["trustedWorkspaces"].([]any); len(tr) != 1 || tr[0] != taskDir {
		t.Errorf("trusted %v", tr)
	}
	if readFile(t, filepath.Join(agy, filepath.FromSlash(agyProjectIDRel))) != "made-up-project-42\n" {
		t.Error("project id not copied")
	}

	// agy's own key stays; what the user removed goes, settings key and
	// files alike, and so does a key an older atl copied (in the mark).
	sf := filepath.Join(agy, filepath.FromSlash(agySettingsRel))
	settings["agyChose"] = "this"
	settings["permissions"] = map[string]any{"allow": []any{"x"}}
	data, _ := gen.EncodeJSON(settings)
	if err := os.WriteFile(sf, data, 0o600); err != nil {
		t.Fatal(err)
	}
	put(agy, agyUserKeysMark, `["colorScheme","historySize","model","notifications","permissions"]`)
	put(user, agySettingsRel, `{"showTips":false}`)
	os.Remove(filepath.Join(user, "AGENTS.md"))
	os.RemoveAll(filepath.Join(user, "config", "rules"))
	if err := e.app.seedAgyDir(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	settings, _ = gen.ParseJSONObject([]byte(readFile(t, sf)))
	if settings["colorScheme"] != nil || settings["permissions"] != nil || settings["showTips"] != false || settings["agyChose"] != "this" {
		t.Errorf("reseeded settings %v", settings)
	}
	if exists(filepath.Join(agy, "AGENTS.md")) || exists(filepath.Join(agy, "config", "rules")) {
		t.Error("removed files still copied")
	}
	if out := e.app.Out.(*bytes.Buffer).String(); strings.Contains(out, agySecret) {
		t.Errorf("output holds a secret: %s", out)
	}
}

// TestPruneAgyDir: closing a task keeps exactly agy's conversation logs
// (antigravity-cli/history.jsonl and brain/<id>/.system_generated/logs/
// transcript_full.jsonl for the task's conversation ids only, plain files
// of at most 64 MiB) and removes everything else, symlinks in kept places
// included, never following one.
func TestPruneAgyDir(t *testing.T) {
	a := &App{Paths: config.Paths{Workspace: t.TempDir()}, Out: &bytes.Buffer{}}
	task := &model.Task{Slug: "boxed"}
	agy := a.Paths.AgyDir("boxed")
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	put := func(rel string) {
		t.Helper()
		p := filepath.Join(agy, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(rel), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := func(rel, target string) {
		t.Helper()
		p := filepath.Join(agy, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
	}
	const log = ".system_generated/logs/transcript_full.jsonl"
	kept := []string{"antigravity-cli/brain/c1/" + log, "antigravity-cli/brain/c2/" + log, "antigravity-cli/history.jsonl"}
	for _, rel := range kept {
		put(rel)
	}
	for _, rel := range []string{agyTokenRel, agySettingsRel, agyProjectIDRel, "antigravity-cli/cache/onboarding.json", agyProjectRel, "config/mcp_config.json",
		"AGENTS.md", ".atl-model-provider", "antigravity-cli/conversations/c1.db", "antigravity-cli/brain/c1/task.md",
		"antigravity-cli/brain/c1/.system_generated/logs/other.log", "antigravity-cli/brain/c1/.system_generated/steps/1.json",
		"antigravity-cli/brain/stray", "antigravity-cli/log/cli.log", "antigravity-cli/brain/c4/" + log + "/inside",
		"antigravity-cli/brain/unknown/" + log} {
		put(rel)
	}
	// Over the size kept (sparse).
	put("antigravity-cli/brain/c7/" + log)
	if err := os.Truncate(filepath.Join(agy, "antigravity-cli", "brain", "c7", filepath.FromSlash(log)), maxAgyKept+1); err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{"c1": true, "c2": true, "c3": true, "c4": true, "c5": true, "c7": true, "..": true, "a/b": true}
	link("antigravity-cli/brain/c3/"+log, victim)
	link("antigravity-cli/brain/c5", outside)
	link("antigravity-cli/cli.log", victim)
	if err := syscall.Mkfifo(filepath.Join(agy, "antigravity-cli", "brain", "c2", ".system_generated", "logs", "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}

	a.pruneAgyDir(context.Background(), task, ids)
	var left []string
	filepath.WalkDir(agy, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(agy, p)
			left = append(left, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(left)
	if !slices.Equal(left, kept) {
		t.Errorf("left %q, want %q", left, kept)
	}
	for _, gone := range []string{"antigravity-cli/brain/c3", "antigravity-cli/brain/c4", "antigravity-cli/brain/c7", "antigravity-cli/brain/unknown",
		"antigravity-cli/conversations", "config"} {
		if exists(filepath.Join(agy, filepath.FromSlash(gone))) {
			t.Errorf("%s left", gone)
		}
	}
	if readFile(t, victim) != "keep" {
		t.Error("the file outside changed")
	}
	if out := a.Out.(*bytes.Buffer).String(); out != "" {
		t.Errorf("warnings: %s", out)
	}
	// What atl learn reads is where it looks.
	d, err := nofollow.Open(a.Paths.AgyDir("boxed"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.ReadFile("antigravity-cli/brain/c1/"+log, 1<<20); err != nil {
		t.Error(err)
	}

	// Nothing kept: the dir goes.
	os.RemoveAll(agy)
	put(agySettingsRel)
	link("antigravity-cli/history.jsonl", victim)
	a.pruneAgyDir(context.Background(), task, ids)
	if exists(agy) {
		t.Error("an empty agy dir was left")
	}
}

// TestCloseKeepsAgyDirUnknownConversations: when the task's Antigravity
// conversations cannot be told (the database fails), a closed task's
// Antigravity dir is left whole rather than pruned as if it had none, and
// a warning says so; it and the Claude dir's prune warnings go to the
// writer WithOut gave the close, not to App.Out.
func TestCloseKeepsAgyDirUnknownConversations(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "agy", Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(e.app.Paths.AgyDir(task.Slug), "antigravity-cli", "brain", "c1", ".system_generated", "logs", "transcript_full.jsonl")
	if err := os.MkdirAll(filepath.Dir(log), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log, []byte("conversation"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &model.Session{TaskID: task.ID, State: model.StateEnded, Harness: string(harness.Antigravity), ClaudeSessionID: "c1"}
	if err := e.app.Store.CreateSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	claude := e.app.Paths.ClaudeDir(task.Slug) // a file, not a dir: its prune warns
	if err := os.MkdirAll(filepath.Dir(claude), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claude, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e.app.Store.Close() // agyConversationIDs fails
	e.app.Out.(*bytes.Buffer).Reset()
	var steps bytes.Buffer
	e.app.pruneConfigDirs(WithOut(ctx, &steps), task)
	if readFile(t, log) != "conversation" {
		t.Fatal("the conversation log was deleted")
	}
	if out := steps.String(); !strings.Contains(out, "warning: task agy: open "+claude) ||
		!strings.Contains(out, "cannot tell its Antigravity conversations") || e.outString() != "" {
		t.Errorf("steps %q, App.Out %q", out, e.outString())
	}
}
