package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/gen"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/hook"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// TestSandboxAntigravityOnly: with only agy in the task image and no Claude
// Code token, a new session runs agy: the container is started to find
// out, the session gets its hooks, instructions and config dir (mounted at
// ~/.gemini, seeded), its settings and Gemini key (by name only). With
// claude in the image instead, the missing token stops it before any
// session exists.
func TestSandboxAntigravityOnly(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	t.Setenv(harness.EnvVar, "")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	const key = "AIzaMadeUpGeminiKey0123456789abcdef"
	t.Setenv("GEMINI_API_KEY", key)
	for _, k := range []string{"AGY_ADC_AUTH", "GOOGLE_CLOUD_QUOTA_PROJECT"} {
		t.Setenv(k, "")
	}
	t.Setenv("GOOGLE_CLOUD_LOCATION", "europe-west4")
	task := e.task(t, "boxed", model.StatusActive, true)
	addAgy(t, e)
	fd.harnesses = "agy"
	fd.imageAgy = true

	s, err := e.app.NewSession(ctx, "boxed", "")
	if err != nil || s.Harness != "antigravity" {
		t.Fatalf("NewSession = %+v, %v", s, err)
	}
	e.argv(t, s.ID)
	env := readFile(t, filepath.Join(e.out, "env-"+strconv.FormatInt(s.ID, 10)))
	for _, want := range []string{"GEMINI_API_KEY=" + key + "\n", "GOOGLE_CLOUD_LOCATION=europe-west4\n",
		"AGY_CLI_DISABLE_AUTO_UPDATE=true\n", "AGY_CLI_FORCE_FILE_TOKEN_STORAGE=true\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("agy's env lacks %q:\n%s", want, env)
		}
	}
	if strings.Contains(env, "AGY_ADC_AUTH=") {
		t.Errorf("an unset variable was passed:\n%s", env)
	}
	cmd := e.tmux(t, "display-message", "-p", "-t", s.TmuxTarget, "#{pane_start_command}")
	if strings.Contains(cmd, key) || !strings.Contains(cmd, "GEMINI_API_KEY") {
		t.Errorf("window command (the key goes by name only): %q", cmd)
	}
	for _, c := range fd.calls {
		if strings.Contains(strings.Join(c, " "), key) {
			t.Errorf("the key is in a docker call: %q", c)
		}
	}

	dir := e.app.Paths.TaskDir("boxed")
	if !exists(filepath.Join(dir, "AGENTS.md")) || exists(filepath.Join(dir, ".claude", "settings.json")) {
		t.Error("want AGENTS.md and no Claude settings")
	}
	var hooks map[string]map[string][]map[string]any
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(dir, ".agents", "hooks.json"))), &hooks); err != nil {
		t.Fatal(err)
	}
	pre := hooks["atelier"]["PreToolUse"]
	if len(pre) != 1 || pre[0]["matcher"] != "*" {
		t.Fatalf("PreToolUse hooks %v", pre)
	}
	if h := pre[0]["hooks"].([]any)[0].(map[string]any); h["command"] != gen.AgyHookCommand(sandbox.InBin, "PreToolUse") {
		t.Errorf("PreToolUse command %v", h["command"])
	}

	agy := e.app.Paths.AgyDir("boxed")
	var settings struct {
		Trusted  []string `json:"trustedWorkspaces"`
		Provider string   `json:"modelProvider"`
	}
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(agy, "antigravity-cli", "settings.json"))), &settings); err != nil ||
		!slices.Equal(settings.Trusted, []string{dir}) || settings.Provider != "gemini" {
		t.Errorf("agy settings %+v, %v", settings, err)
	}
	if got := readFile(t, filepath.Join(agy, "antigravity-cli", "cache", "onboarding.json")); got != agyOnboarding {
		t.Errorf("onboarding %q", got)
	}
	runs := fd.find("run")
	if len(runs) != 1 || !strings.Contains(strings.Join(runs[0], " "), "src="+agy+",dst="+filepath.Join(os.Getenv("HOME"), ".gemini")) {
		t.Errorf("agy's config dir is not mounted at ~/.gemini: %q", runs)
	}

	// Seeding again keeps what agy and the user set, and adds nothing twice.
	settingsFile := filepath.Join(agy, "antigravity-cli", "settings.json")
	if err := os.WriteFile(settingsFile, []byte(`{"trustedWorkspaces":["/elsewhere","`+dir+`"],"theme":"dark"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.app.seedAgyDir(ctx, task); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, settingsFile); !strings.Contains(got, `"theme": "dark"`) || strings.Count(got, dir) != 1 || !strings.Contains(got, "/elsewhere") {
		t.Errorf("reseeded settings %s", got)
	}

	// Claude Code in the image, and no token: no session.
	fd.harnesses = "claude"
	if _, err := e.app.NewSession(ctx, "boxed", ""); err == nil || !strings.Contains(err.Error(), "atl harness login") {
		t.Fatalf("claude without a token: %v", err)
	}
	if ss, _ := e.app.Store.ListSessions(ctx, task.ID); len(ss) != 1 {
		t.Errorf("sessions %+v", ss)
	}

	// A closed task keeps no agy config dir without conversations.
	e.app.pruneConfigDirs(ctx, task)
	if exists(agy) {
		t.Error("agy's config dir outlived the task")
	}
}

// TestAgyResumable: an Antigravity session is resumable when agy has its
// conversation (conversations/<id>.db, a regular file) in the config dir
// its sessions use; its brain/<id> alone (what a closed task keeps) is not
// enough.
func TestAgyResumable(t *testing.T) {
	cfg := t.TempDir()
	s := model.Session{ID: 1, Harness: "antigravity", ClaudeSessionID: "c-1", Name: "agy-1"}
	if err := agyResumable(cfg, s); err == nil {
		t.Error("resumable without its conversation")
	}
	if err := os.MkdirAll(filepath.Join(cfg, "antigravity-cli", "brain", "c-1", ".system_generated", "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := agyResumable(cfg, s); err == nil {
		t.Error("resumable with only its brain dir (a closed task's)")
	}
	if err := os.MkdirAll(filepath.Join(cfg, "antigravity-cli", "conversations", "c-1.db"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := agyResumable(cfg, s); err == nil {
		t.Error("resumable with a directory for its conversation")
	}
	if err := os.Remove(filepath.Join(cfg, "antigravity-cli", "conversations", "c-1.db")); err != nil {
		t.Fatal(err)
	}
	putAgyConversation(t, cfg, "c-1")
	if err := agyResumable(cfg, s); err != nil {
		t.Error(err)
	}
	for _, id := range []string{"..", "a/b", ""} {
		s.ClaudeSessionID = id
		if err := agyResumable(cfg, s); err == nil {
			t.Errorf("id %q resumable", id)
		}
	}
}

// putAgyConversation makes agy's conversation id in the config dir cfg.
func putAgyConversation(t *testing.T, cfg, id string) {
	t.Helper()
	dir := filepath.Join(cfg, filepath.FromSlash(agyConversationsRel))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".db"), []byte("db"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestSandboxOffNoUserAgyTrust: with the sandbox off atl leaves the user's
// ~/.gemini alone (agy asks whether to trust the task dir itself): no
// settings are created or changed by a launch, nor by closing the task.
func TestSandboxOffNoUserAgyTrust(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	task := e.task(t, "t", model.StatusActive, true)
	addAgy(t, e)
	file := filepath.Join(os.Getenv("HOME"), ".gemini", agySettingsRel)
	if _, err := e.app.NewSession(ctx, "t", "agy"); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Dir(file)) {
		t.Fatalf("atl wrote into the user's ~/.gemini: %s", readFile(t, file))
	}
	const mine = `{"trustedWorkspaces":["/mine"]}`
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(mine), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.NewSession(ctx, "t", "agy"); err != nil {
		t.Fatal(err)
	}
	e.crash(t)
	if err := e.app.removeTaskDir(task); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, file); got != mine {
		t.Errorf("user's agy settings changed: %s", got)
	}
}

// TestSeedAgyProvider: with $GEMINI_API_KEY atl sets modelProvider in a
// task's agy settings only if they name none, records that it did, and
// takes it out once the key is gone; a provider the user (or agy) chose
// stays, key or not.
func TestSeedAgyProvider(t *testing.T) {
	e, _ := sandboxEnv(t)
	task := e.task(t, "boxed", model.StatusActive, true)
	agy := e.app.Paths.AgyDir("boxed")
	file := filepath.Join(agy, agySettingsRel)
	mark := filepath.Join(agy, agyProviderMark)
	provider := func() any {
		t.Helper()
		m, err := gen.ParseJSONObject([]byte(readFile(t, file)))
		if err != nil {
			t.Fatal(err)
		}
		return m["modelProvider"]
	}
	seed := func() {
		t.Helper()
		if err := e.app.seedAgyDir(context.Background(), task); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GEMINI_API_KEY", "")
	seed()
	if p := provider(); p != nil || exists(mark) {
		t.Fatalf("no key: provider %v, mark %v", p, exists(mark))
	}
	t.Setenv("GEMINI_API_KEY", "k")
	seed()
	if p := provider(); p != "gemini" || !exists(mark) {
		t.Fatalf("key: provider %v, mark %v", p, exists(mark))
	}
	seed()
	if p := provider(); p != "gemini" || !exists(mark) {
		t.Fatalf("key again: provider %v", p)
	}
	t.Setenv("GEMINI_API_KEY", "")
	seed()
	if p := provider(); p != nil || exists(mark) {
		t.Fatalf("key gone: provider %v, mark %v", p, exists(mark))
	}
	// The user's own choice: kept with the key and without it.
	if err := os.WriteFile(file, []byte(`{"modelProvider":"vertex"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GEMINI_API_KEY", "k")
	seed()
	if p := provider(); p != "vertex" || exists(mark) {
		t.Fatalf("user's provider with the key: %v, mark %v", p, exists(mark))
	}
	t.Setenv("GEMINI_API_KEY", "")
	seed()
	if p := provider(); p != "vertex" {
		t.Fatalf("user's provider without the key: %v", p)
	}
	// atl set it, then the user changed it: theirs stays once the key goes.
	if err := os.WriteFile(file, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GEMINI_API_KEY", "k")
	seed()
	if err := os.WriteFile(file, []byte(`{"modelProvider":"vertex"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GEMINI_API_KEY", "")
	seed()
	if p := provider(); p != "vertex" || exists(mark) {
		t.Fatalf("changed by the user: %v, mark %v", p, exists(mark))
	}
}

// TestSeedAgyDirSymlinks: the task's agy config dir is the task's to write
// (its container mounts it): a symlink in place of antigravity-cli,
// settings.json or cache/onboarding.json is never read or written
// through.
func TestSeedAgyDirSymlinks(t *testing.T) {
	e, _ := sandboxEnv(t)
	t.Setenv("GEMINI_API_KEY", "k")
	task := e.task(t, "boxed", model.StatusActive, true)
	agy := e.app.Paths.AgyDir("boxed")
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim.json")
	const secret = `{"secret":"outside","trustedWorkspaces":["/outside"]}`
	reset := func() {
		t.Helper()
		if err := os.RemoveAll(agy); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(agy, "antigravity-cli", "cache"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(victim, []byte(secret), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(what string) {
		t.Helper()
		if got := readFile(t, victim); got != secret {
			t.Errorf("%s: the file outside was written: %s", what, got)
		}
		if entries, _ := os.ReadDir(outside); len(entries) != 1 {
			t.Errorf("%s: files created outside: %v", what, entries)
		}
	}

	// antigravity-cli itself a symlink to a dir outside.
	reset()
	os.RemoveAll(filepath.Join(agy, "antigravity-cli"))
	if err := os.Symlink(outside, filepath.Join(agy, "antigravity-cli")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(victim, filepath.Join(outside, "settings.json")); err != nil {
		t.Fatal(err)
	}
	victim = filepath.Join(outside, "settings.json")
	if err := e.app.seedAgyDir(context.Background(), task); err == nil {
		t.Error("seeded through a symlinked antigravity-cli")
	}
	check("antigravity-cli")
	os.Remove(victim)
	victim = filepath.Join(outside, "victim.json")

	// settings.json a symlink: replaced by a file, the target untouched,
	// and what it holds not read (its trusted dir is not carried over).
	reset()
	settings := filepath.Join(agy, agySettingsRel)
	if err := os.Symlink(victim, settings); err != nil {
		t.Fatal(err)
	}
	if err := e.app.seedAgyDir(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	check("settings.json")
	if fi, err := os.Lstat(settings); err != nil || !fi.Mode().IsRegular() || strings.Contains(readFile(t, settings), "outside") {
		t.Errorf("settings.json after seeding: %v, %v", fi, err)
	}

	// cache/onboarding.json a symlink: left as it is, not written through.
	reset()
	onboarding := filepath.Join(agy, agyOnboardRel)
	if err := os.Symlink(victim, onboarding); err != nil {
		t.Fatal(err)
	}
	if err := e.app.seedAgyDir(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	check("onboarding.json")
	if fi, err := os.Lstat(onboarding); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("onboarding.json after seeding: %v, %v", fi, err)
	}
}

// TestSeedAgyOnboarding: a task's agy starts with all its first-run
// screens marked done, the enterprise ones too (a login of a Google Cloud
// project shows them otherwise); the record atl seeded before (those not
// done) is replaced, one agy wrote itself is left as it is.
func TestSeedAgyOnboarding(t *testing.T) {
	e, _ := sandboxEnv(t)
	task := e.task(t, "boxed", model.StatusActive, true)
	file := filepath.Join(e.app.Paths.AgyDir("boxed"), agyOnboardRel)
	for _, c := range []struct{ name, before, after string }{
		{"none", "", agyOnboarding},
		{"atl's old record", agyOnboardingOld, agyOnboarding},
		{"agy's own", `{"consumerOnboardingComplete":true,"enterpriseOnboardingComplete":false,"onboardingComplete":true}`, ""},
		{"agy's own, other screens", `{"onboardingComplete":false}` + "\n", ""},
	} {
		os.Remove(file)
		if c.before != "" {
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(c.before), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := e.app.seedAgyDir(context.Background(), task); err != nil {
			t.Fatal(err)
		}
		want := c.after
		if want == "" {
			want = c.before
		}
		if got := readFile(t, file); got != want {
			t.Errorf("%s: onboarding.json %q, want %q", c.name, got, want)
		}
	}
}

// TestAgyEndScript: the window's wrapper of agy reports atl's SessionEnd
// (`atl hook --harness antigravity SessionEnd`, with a JSON object on
// stdin) only when agy exits 0, and exits with agy's status either way.
func TestAgyEndScript(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "hook.log")
	atl := filepath.Join(dir, "atl")
	if err := os.WriteFile(atl, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+log+"\ncat >> "+log+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		code int
		hook bool
	}{{0, true}, {1, false}, {130, false}} {
		os.Remove(log)
		argv := agyEndArgv(atl, []string{"sh", "-c", fmt.Sprintf("exit %d", c.code)})
		if argv[0] != "/bin/sh" || argv[3] != agyEnd || argv[4] != atl {
			t.Fatalf("argv %q", argv)
		}
		cmd := exec.Command(argv[0], argv[1:]...)
		err := cmd.Run()
		got := 0
		if ee, ok := err.(*exec.ExitError); ok {
			got = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if got != c.code {
			t.Errorf("agy exit %d: wrapper exit %d", c.code, got)
		}
		b, _ := os.ReadFile(log)
		want := ""
		if c.hook {
			want = "hook --harness antigravity SessionEnd\n{\"hookEventName\":\"SessionEnd\"}\n"
		}
		if string(b) != want {
			t.Errorf("agy exit %d: hook calls %q, want %q", c.code, b, want)
		}
	}
}

// TestAgyEndScriptWrapperPID: the window's wrapper runs agy as its child
// (not exec'd) with ATL_AGY_WRAPPER_PID (hook.AgyWrapperEnv) set to its own
// pid, so that agy's hooks tell the window's agy from a nested one.
func TestAgyEndScriptWrapperPID(t *testing.T) {
	if !strings.Contains(agyEndScript, hook.AgyWrapperEnv+"=$$") || !strings.Contains(agyEndScript, "export "+hook.AgyWrapperEnv) {
		t.Fatalf("the script does not export %s", hook.AgyWrapperEnv)
	}
	// "agy": prints the variable and its parent's pid.
	argv := agyEndArgv("/nonexistent/atl", []string{"sh", "-c", `printf '%s %s' "$ATL_AGY_WRAPPER_PID" "$PPID"; exit 3`})
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", hook.AgyWrapperEnv + "=1"}
	out, err := cmd.Output()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 3 {
		t.Fatalf("wrapper: %v (output %q)", err, out)
	}
	f := strings.Fields(string(out))
	if len(f) != 2 || f[0] != f[1] || f[0] == "1" {
		t.Errorf("agy saw %s=%q with parent %q; want its parent's pid", hook.AgyWrapperEnv, firstOr(f, 0), firstOr(f, 1))
	}
}

func firstOr(f []string, i int) string {
	if i < len(f) {
		return f[i]
	}
	return ""
}

// TestAgyQuitEndsSession: an agy session whose agy exits 0 (the user quit
// it) is ended through atl's SessionEnd, run by its window, and atl open
// or atl resume do not start it again; one whose agy crashes (non-zero)
// is stopped by crash recovery and resumed.
func TestAgyQuitEndsSession(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.task(t, "t", model.StatusActive, true)
	bin := filepath.Join(filepath.Dir(e.out), "bin")
	// agy: records its argv, then exits with the status in exit-<session>
	// once that file appears.
	stub := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q/argv.tmp-$ATL_SESSION\nmv %q/argv.tmp-$ATL_SESSION %q/argv-$ATL_SESSION\nwhile [ ! -e %q/exit-$ATL_SESSION ]; do sleep 0.05; done\nexit $(cat %q/exit-$ATL_SESSION)\n", e.out, e.out, e.out, e.out, e.out)
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	// atl: the hook it runs records what it was asked, and the test
	// applies it (the real atl is not built here).
	hookLog := filepath.Join(e.out, "hooks")
	atl := filepath.Join(bin, "fake-atl")
	if err := os.WriteFile(atl, []byte("#!/bin/sh\nprintf '%s %s %s\\n' \"$ATL_SESSION\" \"$ATL_LAUNCH\" \"$*\" >> "+hookLog+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.app.AtlBin = atl
	waitGone := func(id int64) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; {
			if tags, _ := e.app.Tmux.TaggedWindows(ctx); tags[e.tag(t, id)] == "" {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("window of session %d still there", id)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	quit, err := e.app.NewSession(ctx, "t", "agy")
	if err != nil {
		t.Fatal(err)
	}
	crash, err := e.app.NewSession(ctx, "t", "agy")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*model.Session{quit, crash} {
		e.argv(t, s.ID)
		if err := e.app.Store.SetClaudeSessionID(ctx, s.ID, fmt.Sprintf("conv-%d", s.ID), e.app.now()); err != nil {
			t.Fatal(err)
		}
		putAgyConversation(t, filepath.Join(os.Getenv("HOME"), ".gemini"), fmt.Sprintf("conv-%d", s.ID))
	}
	os.WriteFile(filepath.Join(e.out, fmt.Sprintf("exit-%d", quit.ID)), []byte("0"), 0o644)
	os.WriteFile(filepath.Join(e.out, fmt.Sprintf("exit-%d", crash.ID)), []byte("3"), 0o644)
	waitGone(quit.ID)
	waitGone(crash.ID)
	hooks := readFile(t, hookLog)
	var sid, launch int64
	var rest string
	if n, _ := fmt.Sscanf(hooks, "%d %d hook --harness antigravity %s\n", &sid, &launch, &rest); n != 3 || sid != quit.ID ||
		rest != "SessionEnd" || strings.Count(hooks, "\n") != 1 {
		t.Fatalf("hooks run %q, want one SessionEnd of session %d", hooks, quit.ID)
	}
	// What atl hook does with it (see hook.TestAgySessionEndLaunch).
	if ok, err := e.app.Store.EndLive(ctx, quit.ID, launch, e.app.now()); !ok || err != nil {
		t.Fatalf("EndLive: %v, %v", ok, err)
	}
	for _, s := range []*model.Session{quit, crash} {
		os.Remove(filepath.Join(e.out, fmt.Sprintf("exit-%d", s.ID)))
		os.Remove(filepath.Join(e.out, fmt.Sprintf("argv-%d", s.ID)))
	}
	if n, err := e.app.Resume(ctx, "t"); err != nil || n != 1 {
		t.Fatalf("Resume = %d, %v", n, err)
	}
	if st := e.session(t, quit.ID).State; st != model.StateEnded {
		t.Errorf("quit session: %s, want ended", st)
	}
	if st := e.session(t, crash.ID).State; st != model.StateIdle {
		t.Errorf("crashed session: %s, want resumed (idle)", st)
	}
	if argv := e.argv(t, crash.ID); !slices.Equal(argv, []string{"--resume", fmt.Sprintf("conv-%d", crash.ID)}) {
		t.Errorf("resumed argv %q", argv)
	}
	if _, err := os.Stat(filepath.Join(e.out, fmt.Sprintf("argv-%d", quit.ID))); err == nil {
		t.Error("the quit session was started again")
	}
}

// TestAgyImageMount: the task's agy config dir is mounted at ~/.gemini
// only in a container of an image that has agy, asked of the image once
// per image ID and remembered; a container of an image without agy has
// exactly the spec it had before atl knew agy (no new container on
// upgrade).
func TestAgyImageMount(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	task := e.task(t, "boxed", model.StatusActive, true)
	gemini := filepath.Join(os.Getenv("HOME"), ".gemini")
	claudeOnly, err := taskSpec(ctx, e.app, task)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range claudeOnly.Mounts {
		if m.Dst == gemini || m.Src == e.app.Paths.AgyDir("boxed") {
			t.Fatalf("claude-only image gets agy's dir: %+v", claudeOnly.Mounts)
		}
	}
	if strings.Contains(strings.Join(claudeOnly.RunArgs(), " "), ".gemini") {
		t.Fatalf("claude-only run args name .gemini: %q", claudeOnly.RunArgs())
	}
	if n := len(fd.find("probe")); n != 1 {
		t.Fatalf("%d image probes, want 1", n)
	}
	// Asked once per image ID: not again in this process, nor in the next
	// (the state dir remembers).
	if _, err := taskSpec(ctx, e.app, task); err != nil {
		t.Fatal(err)
	}
	fresh := &App{Paths: e.app.Paths, Docker: fd.run, Sandbox: e.app.Sandbox}
	if has, err := fresh.imageHasAgy(ctx, "task-image", ""); err != nil || has {
		t.Errorf("remembered answer: %v, %v", has, err)
	}
	if n := len(fd.find("probe")); n != 1 {
		t.Fatalf("%d image probes after asking again, want 1", n)
	}

	// An image with agy (another ID: rebuilt).
	fd.imageAgy = true
	os.Remove(filepath.Join(e.app.Paths.StateDir, agyImagesFile))
	e.app.agyImages.Clear()
	withAgy, err := taskSpec(ctx, e.app, task)
	if err != nil {
		t.Fatal(err)
	}
	agyMount := sandbox.Mount{Src: e.app.Paths.AgyDir("boxed"), Dst: gemini}
	got := withAgy.Mounts
	var without []sandbox.Mount
	for _, m := range got {
		if m.Dst != gemini {
			without = append(without, m)
		}
	}
	if !slices.Equal(without, claudeOnly.Mounts) || len(got) != len(claudeOnly.Mounts)+1 || !slices.Contains(got, agyMount) {
		t.Fatalf("mounts with agy %+v, without %+v", got, claudeOnly.Mounts)
	}
	withAgy.Mounts = without
	if withAgy.Hash() != claudeOnly.Hash() {
		t.Error("the specs differ by more than agy's mount")
	}
	if !strings.Contains(readFile(t, filepath.Join(e.app.Paths.StateDir, agyImagesFile)), "sha256:0123 1\n") {
		t.Errorf("state file %q", readFile(t, filepath.Join(e.app.Paths.StateDir, agyImagesFile)))
	}
}

// TestAgyImageProbeUnknown: an image docker cannot ask about never flips
// the spec. One not on the daemon is pulled, then asked; the default
// image (built for the user) is never pulled; a failing docker image
// inspect, or probe, fails the launch with no container made, unless an
// answer for the image's name is remembered; a remembered answer for the
// image ID asks no probe.
func TestAgyImageProbeUnknown(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	task := e.task(t, "boxed", model.StatusActive, true)
	gemini := filepath.Join(os.Getenv("HOME"), ".gemini")
	hasMount := func(s sandbox.Spec) bool {
		return slices.ContainsFunc(s.Mounts, func(m sandbox.Mount) bool { return m.Dst == gemini })
	}

	// Not on the daemon: pulled, then probed (the image has agy).
	fd.imageAgy = true
	fd.missing = map[string]bool{"task-image": true}
	fd.pullable = map[string]bool{"task-image": true}
	spec, err := taskSpec(ctx, e.app, task)
	if err != nil || !hasMount(spec) {
		t.Fatalf("pulled image: %v, mounts %+v", err, spec.Mounts)
	}
	var order []string
	for _, c := range fd.calls {
		switch {
		case c[0] == "pull":
			order = append(order, "pull "+c[len(c)-1])
		case c[0] == "run" && c[len(c)-1] == agyImageProbe:
			order = append(order, "probe")
		}
	}
	if !slices.Equal(order, []string{"pull task-image", "probe"}) {
		t.Errorf("pull and probe: %q", order)
	}

	// Cannot be pulled: the launch's error says so; nothing is remembered.
	reset := func() {
		os.Remove(filepath.Join(e.app.Paths.StateDir, agyImagesFile))
		e.app.agyImages.Clear()
		fd.calls = nil
	}
	reset()
	fd.missing = map[string]bool{"task-image": true}
	fd.pullable = nil
	if _, err := e.app.ensureSandbox(ctx, task); err == nil || !strings.Contains(err.Error(), "could not be pulled") ||
		!strings.Contains(err.Error(), "pull access denied") {
		t.Errorf("unpullable image: %v", err)
	}
	if n := len(fd.find("probe")) + len(fd.find("run")); n != 0 {
		t.Errorf("%d probes or containers for an image not there", n)
	}
	// The default image is never pulled.
	reset()
	e.app.Sandbox.Image = sandbox.DefaultImage
	fd.missing = map[string]bool{sandbox.DefaultImage: true}
	if _, err := e.app.ensureSandbox(ctx, task); err == nil || !strings.Contains(err.Error(), sandbox.BuildImage) {
		t.Errorf("default image missing: %v", err)
	}
	if n := len(fd.find("pull")); n != 0 {
		t.Errorf("the default image was pulled")
	}
	e.app.Sandbox.Image = "task-image"
	fd.missing = nil

	// docker image inspect fails (a timeout): the launch fails, no
	// container is made, and the spec is not guessed.
	reset()
	fd.imageErr = errors.New("docker image inspect: context deadline exceeded")
	if _, err := e.app.ensureSandbox(ctx, task); err == nil || !strings.Contains(err.Error(), "ask whether task image task-image has agy") ||
		!strings.Contains(err.Error(), "deadline exceeded") {
		t.Errorf("inspect error: %v", err)
	}
	if n := len(fd.find("run")) + len(fd.find("probe")); n != 0 {
		t.Errorf("%d containers or probes after an inspect error", n)
	}
	if _, err := taskSpec(ctx, e.app, task); err == nil {
		t.Error("a spec without knowing whether the image has agy")
	}
	// The probe fails: the same.
	fd.imageErr = nil
	fd.probeErr = errors.New("docker run: Cannot connect to the Docker daemon")
	if _, err := e.app.ensureSandbox(ctx, task); err == nil || !strings.Contains(err.Error(), "Cannot connect") {
		t.Errorf("probe error: %v", err)
	}
	if len(fd.find("run")) != 0 {
		t.Error("a container made after a probe error")
	}
	fd.probeErr = nil

	// Asked once (has agy): the answer is remembered by ID and by name.
	reset()
	withAgy, err := taskSpec(ctx, e.app, task)
	if err != nil || !hasMount(withAgy) {
		t.Fatalf("with agy: %v, %+v", err, withAgy.Mounts)
	}
	state := readFile(t, filepath.Join(e.app.Paths.StateDir, agyImagesFile))
	if !strings.Contains(state, "sha256:0123 1\n") || !strings.Contains(state, "ref:task-image 1\n") {
		t.Errorf("state file %q", state)
	}
	// Remembered by ID: no probe, in this process or the next.
	fd.calls = nil
	fd.imageAgy = false // a probe now would say otherwise
	next := &App{Paths: e.app.Paths, Docker: fd.run, Sandbox: e.app.Sandbox}
	for _, a := range []*App{e.app, next} {
		if has, err := a.imageHasAgy(ctx, "task-image", ""); err != nil || !has {
			t.Errorf("remembered by ID: %v, %v", has, err)
		}
	}
	if n := len(fd.find("probe")); n != 0 {
		t.Errorf("%d probes for a remembered image", n)
	}
	// docker cannot say: the answer remembered for the name, with no
	// probe; the spec is the one before.
	fd.imageErr = errors.New("docker image inspect: context deadline exceeded")
	spec, err = taskSpec(ctx, &App{Paths: e.app.Paths, Docker: fd.run, Sandbox: e.app.Sandbox}, task)
	if err != nil || spec.Hash() != withAgy.Hash() {
		t.Errorf("remembered by name: %v, spec changed %v", err, spec.Hash() != withAgy.Hash())
	}
	if n := len(fd.find("probe")); n != 0 {
		t.Errorf("%d probes for an image remembered by name", n)
	}
	// Another PATH is another answer: asked again (and docker cannot).
	if _, err := e.app.imageHasAgy(ctx, "task-image", "/opt/p/bin:/usr/bin"); err == nil {
		t.Error("an answer for another PATH reused")
	}
	fd.imageErr = nil
}

// TestAgyImageProbeArgs: the image probe looks for agy on a session's
// PATH, as the harness probe does: the project's, after the run dir's bin.
// Its answers are remembered per PATH.
func TestAgyImageProbeArgs(t *testing.T) {
	args := agyImageProbeArgs("sha256:1", "")
	if slices.Contains(args, "-e") || args[len(args)-1] != agyImageProbe || !strings.Contains(args[len(args)-2], "PATH=/run/atl/bin:$PATH;") {
		t.Errorf("without a project PATH: %q", args)
	}
	harness := harnessProbeArgs("c1", "/opt/p/bin")
	args = agyImageProbeArgs("sha256:1", "/opt/p/bin")
	if i := slices.Index(args, "-e"); i < 0 || args[i+1] != "PATH=/opt/p/bin" || !slices.Contains(harness, args[i+1]) {
		t.Errorf("with a project PATH: %q", args)
	}
	if !slices.Contains(args, "--pull=never") || !slices.Contains(args, "--network=none") {
		t.Errorf("probe pulls or has a network: %q", args)
	}
	if k1, k2 := agyImageKey("sha256:1", ""), agyImageKey("sha256:1", "/opt/p/bin"); k1 != "sha256:1" || k1 == k2 || strings.ContainsAny(k2, " \t") {
		t.Errorf("keys %q %q", k1, k2)
	}

	// The project's PATH reaches the probe, and its answer is its own.
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	pf := e.app.Paths.ProjectFile("shop")
	if err := os.MkdirAll(filepath.Dir(pf), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pf, []byte("[env]\nPATH = \"/opt/shop/bin:/usr/bin\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	task := e.task(t, "boxed", model.StatusActive, true)
	task.Project = "shop"
	if _, err := taskSpec(ctx, e.app, task); err != nil {
		t.Fatal(err)
	}
	probes := fd.find("probe")
	if len(probes) != 1 || !slices.Contains(probes[0], "PATH=/opt/shop/bin:/usr/bin") {
		t.Fatalf("probes %q", probes)
	}
	if !strings.Contains(readFile(t, filepath.Join(e.app.Paths.StateDir, agyImagesFile)), agyImageKey("sha256:0123", "/opt/shop/bin:/usr/bin")+" 0\n") {
		t.Errorf("state file %q", readFile(t, filepath.Join(e.app.Paths.StateDir, agyImagesFile)))
	}
}

// TestDoctorAgyAuth: without a Claude Code token, doctor's token check
// fails unless the workspace's harness is Antigravity (then it only
// warns): credentials for agy alone do not say which harness runs. The
// Antigravity check names the variables set, never their values, and
// warns for ADC unless its credentials file is in a [sandbox] mount.
func TestDoctorAgyAuth(t *testing.T) {
	for _, k := range append([]string{harness.EnvVar}, agyAuthVars...) {
		t.Setenv(k, "")
	}
	if agyPreferred() {
		t.Error("Antigravity preferred with nothing set")
	}
	a := &App{Paths: config.Paths{Workspace: t.TempDir()}, Sandbox: &sandbox.Config{}}
	check := func(mounts []string) Check { return checkAgyAuth(a.harnessLogin(harness.Antigravity), mounts) }
	if c := check(nil); !c.Warn || !strings.Contains(c.Detail, "not logged in: run `atl harness login antigravity`") {
		t.Errorf("no credentials: %+v", c)
	}
	// The login atl token stored: where, never what.
	stored := a.Paths.AgyAuthToken()
	if err := os.MkdirAll(filepath.Dir(stored), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stored, []byte(`{"token":{"refresh_token":"secret-refresh"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if c := check(nil); !c.OK || c.Warn || !strings.Contains(c.Detail, "from "+stored+": stored by `atl harness login antigravity` on ") ||
		!strings.Contains(c.Detail, "read-only") || strings.Contains(c.Detail, "secret-refresh") {
		t.Errorf("stored login: %+v", c)
	}
	if err := os.Remove(stored); err != nil {
		t.Fatal(err)
	}
	// An ADC credentials file without $AGY_ADC_AUTH is passed, but is no
	// credential of agy's.
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/creds/adc.json")
	if c := check(nil); !c.Warn || !strings.Contains(c.Detail, "not logged in") ||
		!strings.Contains(c.Detail, "$GOOGLE_APPLICATION_CREDENTIALS set, which without $AGY_ADC_AUTH do not authenticate agy") ||
		strings.Contains(c.Detail, "from the environment") || strings.Contains(c.Detail, "/creds/adc.json") {
		t.Errorf("credentials file alone: %+v", c)
	}
	if agyAuth()["GOOGLE_APPLICATION_CREDENTIALS"] != "/creds/adc.json" {
		t.Error("$GOOGLE_APPLICATION_CREDENTIALS not passed")
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("GEMINI_API_KEY", "secret-key")
	if c := check(nil); agyPreferred() || !c.OK || c.Warn || !strings.Contains(c.Detail, "$GEMINI_API_KEY") || strings.Contains(c.Detail, "secret-key") {
		t.Errorf("Gemini key: %+v (preferred %v)", c, agyPreferred())
	}
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("AGY_ADC_AUTH", "secret-adc")
	if c := check(nil); agyPreferred() || !c.Warn || !strings.Contains(c.Detail, "ADC needs a credentials file") || !strings.Contains(c.Detail, "least-privilege service account") || strings.Contains(c.Detail, "secret-adc") {
		t.Errorf("ADC: %+v", c)
	}
	creds := filepath.Join(t.TempDir(), "gcloud", "adc.json")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", creds)
	if c := check([]string{filepath.Dir(creds)}); !c.Warn || !strings.Contains(c.Detail, "[sandbox] mount") || !strings.Contains(c.Detail, "agent can read") {
		t.Errorf("ADC file in a mount: %+v", c)
	}
	if c := check([]string{"/elsewhere"}); !c.Warn {
		t.Errorf("ADC file in no mount: %+v", c)
	}
	t.Setenv(harness.EnvVar, "claude")
	if agyPreferred() {
		t.Error("Antigravity preferred over the workspace's claude")
	}
	t.Setenv(harness.EnvVar, "agy")
	t.Setenv("AGY_ADC_AUTH", "")
	if !agyPreferred() {
		t.Error("the workspace's antigravity is not preferred")
	}
}

// TestSeedAgyDirTrustsRORepos: the task's agy settings trust the task dir
// and each ro repo, both at its link in the task dir (what agy is given)
// and at its own path (where the link resolves); an rw repo is not listed
// (its worktree is in the task dir).
func TestSeedAgyDirTrustsRORepos(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home")) // no ~/.gemini of the user's
	t.Setenv("GEMINI_API_KEY", "")
	var out strings.Builder
	a := &App{Paths: config.Paths{Workspace: root, StateDir: filepath.Join(root, "state")}, Out: &out, Sandbox: &sandbox.Config{}}
	task := &model.Task{Slug: "boxed", Repos: []model.TaskRepo{
		{Name: "api", Mode: model.ModeRW}, {Name: "docs", Mode: model.ModeRO}, {Name: "specs", Mode: model.ModeRO}}}
	if err := a.seedAgyDir(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Trusted []string `json:"trustedWorkspaces"`
	}
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(a.Paths.AgyDir("boxed"), filepath.FromSlash(agySettingsRel)))), &settings); err != nil {
		t.Fatal(err)
	}
	taskDir := a.Paths.TaskDir("boxed")
	want := []string{taskDir,
		filepath.Join(taskDir, roLinksDir, "docs"), filepath.Join(taskDir, roLinksDir, "specs"),
		a.Paths.RepoPath("docs"), a.Paths.RepoPath("specs")}
	if !slices.Equal(settings.Trusted, want) {
		t.Errorf("trusted %q, want %q", settings.Trusted, want)
	}
	// Seeding again adds nothing twice.
	if err := a.seedAgyDir(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(a.Paths.AgyDir("boxed"), filepath.FromSlash(agySettingsRel)))), &settings); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(settings.Trusted, want) {
		t.Errorf("trusted after a reseed %q, want %q", settings.Trusted, want)
	}
}

// TestSandboxLaunchAsksImageOnce: a sandboxed launch (a new session, a
// resume) asks docker about the task image once: its name (taskImage: no
// call for a custom image, one for the workspace's own), then its ID and
// whether it has agy (one docker image inspect), which selectHarness,
// ensureContainer, sandbox.Ensure (is the container on an older image?)
// and agyMountMissing all go by.
func TestSandboxLaunchAsksImageOnce(t *testing.T) {
	for _, c := range []struct {
		name string
		own  bool // the workspace's own image, not a custom one
		want int  // docker image inspect calls per launch
	}{
		{"custom image", false, 1},
		{"workspace's own image", true, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, fd := sandboxEnv(t)
			ctx := context.Background()
			t.Setenv(harness.EnvVar, "")
			t.Setenv("GEMINI_API_KEY", "AIzaMadeUpGeminiKey0123456789abcdef")
			if c.own {
				ws := filepath.Dir(e.out)
				if err := os.WriteFile(filepath.Join(ws, workspace.File), nil, 0o644); err != nil {
					t.Fatal(err)
				}
				e.app.Sandbox.Image = sandbox.DefaultImage
				e.app.Workspace = &workspace.Applied{Workspace: &workspace.Workspace{Name: "w", Dir: ws}}
			}
			e.task(t, "boxed", model.StatusActive, true)
			addAgy(t, e)
			fd.harnesses = "agy"
			fd.imageAgy = true
			inspects := func() int {
				t.Helper()
				fd.mu.Lock()
				defer fd.mu.Unlock()
				n := 0
				for _, call := range fd.calls {
					if len(call) > 1 && call[0] == "image" && call[1] == "inspect" {
						n++
					}
				}
				fd.calls = nil
				return n
			}
			// The first launch makes the container; the next ones find it.
			s, err := e.app.NewSession(ctx, "boxed", "")
			if err != nil || s.Harness != "antigravity" {
				t.Fatalf("NewSession = %+v, %v", s, err)
			}
			e.argv(t, s.ID)
			inspects()
			s, err = e.app.NewSession(ctx, "boxed", "")
			if err != nil {
				t.Fatal(err)
			}
			e.argv(t, s.ID)
			if n := inspects(); n != c.want {
				t.Errorf("new session: %d docker image inspect calls, want %d", n, c.want)
			}

			e.tmux(t, "kill-window", "-t", s.TmuxTarget)
			if _, err := e.app.Recover(ctx); err != nil {
				t.Fatal(err)
			}
			if err := e.app.Store.SetClaudeSessionID(ctx, s.ID, "conv-1", time.Time{}); err != nil {
				t.Fatal(err)
			}
			inspects()
			if n, err := e.app.Resume(ctx, "boxed"); err != nil || n != 1 {
				t.Fatalf("Resume = %d, %v", n, err)
			}
			if n := inspects(); n != c.want {
				t.Errorf("resume: %d docker image inspect calls, want %d", n, c.want)
			}
		})
	}
}
