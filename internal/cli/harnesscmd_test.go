package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/image"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/store"
)

// harnessEnv is workspace ws (setup) with the sandbox on, a fake docker
// (fakeImageDocker) whose daemon has the base and the shared atelier-task
// with Claude Code, Claude Code logged in by variable, Antigravity not,
// and no default harness. It returns the fake's dir and atelier.toml.
func harnessEnv(t *testing.T) (dir, toml string) {
	t.Helper()
	setup(t)
	wsInRoot(t)
	dir = fakeImageDocker(t)
	t.Setenv("ATL_SANDBOX", "docker")
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	t.Setenv("ATL_SANDBOX_ID", "")
	t.Setenv("ATL_HARNESS", "")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "sk-ant-oat01-test")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("AGY_ADC_AUTH", "")
	t.Setenv("FAKE_IMAGES", image.LocalBase+" atelier-task")
	t.Setenv("FAKE_LABEL", "1")
	t.Setenv("FAKE_PROBE", `claude\n`)
	old := image.BaseRef
	image.BaseRef = ""
	t.Cleanup(func() { image.BaseRef = old })
	return dir, filepath.Join(os.Getenv("ATL_WORKSPACE"), "atelier.toml")
}

// wsInRoot makes $ATL_WORKSPACES the dir holding workspace ws (setup):
// its own image is then atelier-task-ws, not hashed (workspace.ImageSuffix).
func wsInRoot(t *testing.T) {
	t.Setenv("ATL_WORKSPACES", filepath.Dir(os.Getenv("ATL_WORKSPACE")))
}

func readTOML(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestHarnessLsAdd: ls shows the legacy image; add moves the workspace to
// its own image (writing the table, rebuilding), a second add does
// nothing, and without a terminal the login and default are only named;
// an add the image has already needs no rebuild.
func TestHarnessLsAdd(t *testing.T) {
	dir, toml := harnessEnv(t)

	code, out, errs := atl(t, "harness", "ls", "--json")
	var r app.HarnessReport
	if code != 0 || json.Unmarshal([]byte(out), &r) != nil {
		t.Fatalf("ls --json: %d %s %s", code, out, errs)
	}
	if !r.Legacy || r.Image != "atelier-task" || r.Own != "atelier-task-ws" || !r.Managed || r.Info(harness.Claude).State != app.HarnessLegacy ||
		!r.Info(harness.Claude).LoggedIn || r.Info(harness.Antigravity).State != app.HarnessNotInstalled {
		t.Errorf("ls --json: %+v", r)
	}
	if code, out, _ := atl(t, "harness", "ls"); code != 0 || !strings.Contains(out, "image: atelier-task (shared legacy image: rebuild to move to atelier-task-ws") ||
		!strings.Contains(out, "claude       shared legacy image, rebuild to move") || !strings.Contains(out, "$CLAUDE_CODE_OAUTH_TOKEN") ||
		!strings.Contains(out, "default: none") {
		t.Errorf("ls: %d\n%s", code, out)
	}

	code, out, errs = atl(t, "harness", "add", "claude-code")
	// The move from the shared image enables what it has first: claude.
	if code != 0 || !strings.Contains(out, "==> enabled Claude Code (claude): [harnesses.claude] in atelier.toml (the shared image atelier-task") ||
		!strings.Contains(lastBuild(t, dir), "-t atelier-task-ws ") || strings.Contains(out, "harness login") ||
		!strings.Contains(out, "To make it the default (preselected for new sessions): atl -w ") {
		t.Fatalf("add: %d %s %s", code, out, errs)
	}
	if got := readTOML(t, toml); got != "[harnesses.claude]\n" {
		t.Errorf("atelier.toml: %q", got)
	}
	builds := strings.Count(readTOML(t, filepath.Join(dir, "log")), "\nbuild ")
	if code, out, errs := atl(t, "harness", "add", "claude"); code != 0 || !strings.Contains(out, "Claude Code (claude) is enabled already.") ||
		!strings.Contains(out, "The image atelier-task-ws has it already: no rebuild.") || strings.Count(readTOML(t, filepath.Join(dir, "log")), "\nbuild ") != builds {
		t.Errorf("add again: %d %s %s", code, out, errs)
	}

	// In the image already, not logged in: the login is named.
	t.Setenv("FAKE_PROBE", `claude\nagy\n`)
	t.Setenv("FAKE_ID", "sha256:5678") // another image: probed anew
	if code, out, errs := atl(t, "harness", "add", "agy"); code != 0 || !strings.Contains(out, "no rebuild") ||
		!strings.Contains(out, " harness login antigravity (Antigravity is not logged in for task sessions).") {
		t.Errorf("add agy: %d %s %s", code, out, errs)
	}
	if got := readTOML(t, toml); got != "[harnesses.claude]\n\n[harnesses.antigravity]\n" {
		t.Errorf("atelier.toml: %q", got)
	}
	if code, _, errs := atl(t, "harness", "add", "codex"); code != exitUsage || !strings.Contains(errs, "unknown agent harness") {
		t.Errorf("add codex: %d %s", code, errs)
	}
}

// TestHarnessRm: rm refuses the last harness and, without --yes off a
// terminal, one stopped sessions run in (listing them); it removes the
// table, clears the default and rebuilds; one not enabled is nothing.
func TestHarnessRm(t *testing.T) {
	dir, toml := harnessEnv(t)
	t.Setenv("ATL_SANDBOX", "off")
	if code, _, errs := atl(t, "new", "agy-task", "--repo", "api", "--no-fetch"); code != 0 {
		t.Fatalf("new: %d %s", code, errs)
	}
	t.Setenv("ATL_SANDBOX", "docker")
	if err := os.WriteFile(toml, []byte("# mine\nharness = \"agy\"\n\n[harnesses.claude]\n\n[harnesses.antigravity]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_IMAGES", image.LocalBase+" atelier-task-ws")
	t.Setenv("FAKE_ID", "sha256:5678")
	t.Setenv("FAKE_PROBE", `claude\nagy\n`)
	st, err := store.Open(testDB())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tk, err := st.ResolveTask(ctx, "agy-task")
	if err != nil {
		t.Fatal(err)
	}
	s := &model.Session{TaskID: tk.ID, ClaudeSessionID: "conv-1", Name: "agy-1", State: model.StateStopped, Harness: "antigravity"}
	if err := st.CreateSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	st.Close()

	code, out, errs := atl(t, "harness", "rm", "antigravity")
	if code != 1 || !strings.Contains(out, "These stopped sessions run in Antigravity and could not be resumed without it") ||
		!strings.Contains(out, "agy-task/") || !strings.Contains(errs, "pass --yes") {
		t.Fatalf("rm with a stopped session: %d %s %s", code, out, errs)
	}
	if !strings.Contains(readTOML(t, toml), "[harnesses.antigravity]") {
		t.Fatal("removed without --yes")
	}
	code, out, errs = atl(t, "harness", "rm", "agy", "--yes")
	if code != 0 || !strings.Contains(out, "Disabled Antigravity (agy): [harnesses.antigravity] removed from atelier.toml.") ||
		!strings.Contains(out, "It was the default harness: cleared") || !strings.Contains(lastBuild(t, dir), "INSTALL_CLAUDE=1 --build-arg INSTALL_ANTIGRAVITY=0 ") {
		t.Fatalf("rm --yes: %d %s %s", code, out, errs)
	}
	if got := readTOML(t, toml); got != "# mine\n\n[harnesses.claude]\n" {
		t.Errorf("atelier.toml: %q", got)
	}
	if code, _, errs := atl(t, "harness", "rm", "claude"); code != 1 || !strings.Contains(errs, "only harness the workspace enables") {
		t.Errorf("rm the last: %d %s", code, errs)
	}
	t.Setenv("FAKE_ID", "sha256:9abc")
	t.Setenv("FAKE_PROBE", `claude\n`)
	if code, out, errs := atl(t, "harness", "rm", "antigravity"); code != 0 || !strings.Contains(out, "is not enabled; nothing to do") {
		t.Errorf("rm again: %d %s %s", code, out, errs)
	}
}

// TestHarnessCustomImage: a [sandbox] image is the user's: add and rm
// refuse to change it.
func TestHarnessCustomImage(t *testing.T) {
	_, toml := harnessEnv(t)
	t.Setenv("ATL_SANDBOX_IMAGE", "corp/dev")
	for _, args := range [][]string{{"harness", "add", "claude"}, {"harness", "rm", "claude"}} {
		if code, _, errs := atl(t, args...); code != 1 || !strings.Contains(errs, "corp/dev is a user-managed image ([sandbox] image)") {
			t.Errorf("%v: %d %s", args, code, errs)
		}
	}
	if got := readTOML(t, toml); got != "" {
		t.Errorf("atelier.toml changed: %q", got)
	}
}

// TestHarnessDefault: default shows, sets and unsets harness in
// atelier.toml, warns when $ATL_HARNESS overrides it and when the harness
// is not enabled (with the sandbox on); a name and --unset together are a
// usage error.
func TestHarnessDefault(t *testing.T) {
	_, toml := harnessEnv(t)
	if err := os.WriteFile(toml, []byte("[harnesses.claude]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := atl(t, "harness", "default"); code != 0 || out != "none\n" {
		t.Errorf("show none: %d %q", code, out)
	}
	if code, out, errs := atl(t, "harness", "default", "claude"); code != 0 || !strings.Contains(out, "Default harness: Claude Code (claude)") || errs != "" {
		t.Errorf("set: %d %s %s", code, out, errs)
	}
	if code, out, _ := atl(t, "harness", "default"); code != 0 || out != "claude\tatelier.toml\n" {
		t.Errorf("show: %d %q", code, out)
	}
	if code, _, errs := atl(t, "harness", "default", "agy"); code != 0 || !strings.Contains(errs, "Antigravity (agy) is not enabled in this workspace") {
		t.Errorf("set not enabled: %d %s", code, errs)
	}
	t.Setenv("ATL_SANDBOX", "off") // nothing installs from the tables
	if code, _, errs := atl(t, "harness", "default", "agy"); code != 0 || errs != "" {
		t.Errorf("set not enabled, sandbox off: %d %s", code, errs)
	}
	t.Setenv("ATL_SANDBOX", "docker")
	t.Setenv("ATL_HARNESS", "claude")
	if code, out, errs := atl(t, "harness", "default", "--unset"); code != 0 || !strings.Contains(out, "No default harness") ||
		!strings.Contains(errs, "$ATL_HARNESS=claude in your environment overrides harness in atelier.toml") {
		t.Errorf("unset under $ATL_HARNESS: %d %s %s", code, out, errs)
	}
	if strings.Contains(readTOML(t, toml), "harness =") {
		t.Errorf("not unset: %s", readTOML(t, toml))
	}
	if code, _, _ := atl(t, "harness", "default", "claude", "--unset"); code != exitUsage {
		t.Errorf("both: %d", code)
	}
}

// TestHarnessLogin: login is atl token's flow: without a terminal it
// says what to run instead.
func TestHarnessLogin(t *testing.T) {
	harnessEnv(t)
	if code, _, errs := atl(t, "harness", "login", "claude"); code != 1 || !strings.Contains(errs, "needs a terminal") || !strings.Contains(errs, "atl harness login claude --paste") {
		t.Errorf("login claude: %d %s", code, errs)
	}
	if code, _, errs := atl(t, "harness", "login", "antigravity", "--paste"); code != 1 || !strings.Contains(errs, "--paste stores a Claude Code token") {
		t.Errorf("login agy --paste: %d %s", code, errs)
	}
}

// TestHarnessAddMigrates: on a legacy workspace without tables, add first
// writes the tables for what the shared image has, then its own: the
// shared image's other harnesses are kept. (The build itself stops at the
// Antigravity CLI's version lookup: the fake daemon has no architecture.)
func TestHarnessAddMigrates(t *testing.T) {
	_, toml := harnessEnv(t)
	t.Setenv("FAKE_ID", "sha256:a9a9")
	t.Setenv("FAKE_PROBE", `agy\n`)
	code, out, errs := atl(t, "harness", "add", "claude")
	if code != 1 || !strings.Contains(out, "==> enabled Antigravity (agy): [harnesses.antigravity] in atelier.toml (the shared image atelier-task") ||
		!strings.Contains(out, "Enabled Claude Code (claude)") || !strings.Contains(errs, "no Antigravity CLI build") {
		t.Errorf("add: %d %s %s", code, out, errs)
	}
	if got := readTOML(t, toml); got != "[harnesses.antigravity]\n\n[harnesses.claude]\n" {
		t.Errorf("atelier.toml: %q", got)
	}
}

// TestHarnessEditDockerError: when Docker cannot tell whether the
// workspace still runs on the shared image (down, or an inspect error that
// is not "No such image"), add and rm change nothing: a table written then
// would stop the move from the shared image for good.
func TestHarnessEditDockerError(t *testing.T) {
	dir, toml := harnessEnv(t)
	t.Setenv("FAKE_PROBE", `claude\nagy\n`)
	for _, env := range []string{"FAKE_DOWN", "FAKE_INSPECT_ERR"} {
		t.Setenv(env, "permission denied")
		for _, args := range [][]string{{"harness", "add", "agy"}, {"harness", "rm", "agy", "--yes"}} {
			code, out, errs := atl(t, args...)
			if code != 1 || errs == "" {
				t.Errorf("%s %v: %d %s %s", env, args, code, out, errs)
			}
			if env == "FAKE_INSPECT_ERR" && !strings.Contains(errs, "still runs on the shared image (nothing changed)") {
				t.Errorf("%s %v: %s", env, args, errs)
			}
		}
		if got := readTOML(t, toml); got != "" {
			t.Errorf("%s: atelier.toml changed: %q", env, got)
		}
		if b := lastBuild(t, dir); b != "" {
			t.Errorf("%s: built: %s", env, b)
		}
		t.Setenv(env, "")
	}
}

// TestHarnessRmLegacy: on a legacy workspace without tables, rm checks
// first against what the shared image has (the last harness: refused,
// nothing written), then writes its tables, removes the harness and builds
// the workspace's own image.
func TestHarnessRmLegacy(t *testing.T) {
	dir, toml := harnessEnv(t)
	if code, _, errs := atl(t, "harness", "rm", "claude"); code != 1 || !strings.Contains(errs, "only harness the workspace enables") {
		t.Errorf("rm the shared image's only harness: %d %s", code, errs)
	}
	if got := readTOML(t, toml); got != "" {
		t.Errorf("refused, atelier.toml changed: %q", got)
	}
	t.Setenv("FAKE_ID", "sha256:b1b1")
	t.Setenv("FAKE_PROBE", `claude\nagy\n`)
	code, out, errs := atl(t, "harness", "rm", "agy")
	if code != 0 || !strings.Contains(out, "==> enabled Claude Code (claude)") ||
		!strings.Contains(out, "Disabled Antigravity (agy)") ||
		!strings.Contains(out, "The workspace runs on the shared image atelier-task: building its own image atelier-task-ws.") ||
		!strings.Contains(lastBuild(t, dir), "-t atelier-task-ws ") || !strings.Contains(lastBuild(t, dir), "INSTALL_ANTIGRAVITY=0 ") {
		t.Fatalf("rm agy: %d %s %s", code, out, errs)
	}
	if got := readTOML(t, toml); got != "[harnesses.claude]\n" {
		t.Errorf("atelier.toml: %q", got)
	}
}

// TestHarnessAddRebuildsMissing: add of a harness the image has rebuilds
// when another enabled one is missing from it ("enabled, rebuild needed").
// (The build stops at the Antigravity CLI's version lookup: the fake
// daemon has no architecture.)
func TestHarnessAddRebuildsMissing(t *testing.T) {
	_, toml := harnessEnv(t)
	if err := os.WriteFile(toml, []byte("[harnesses.claude]\n\n[harnesses.antigravity]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_IMAGES", image.LocalBase+" atelier-task-ws")
	t.Setenv("FAKE_ID", "sha256:c2c2")
	code, out, errs := atl(t, "harness", "add", "claude")
	if code != 1 || !strings.Contains(out, "Claude Code (claude) is enabled already.") || strings.Contains(out, "no rebuild") ||
		!strings.Contains(errs, "no Antigravity CLI build") {
		t.Errorf("add: %d %s %s", code, out, errs)
	}
}

// TestHarnessConfig: config shows a harness's settings, sets model, env
// and the args list (a value that starts with a dash taken as --arg's
// whether joined or not), unsets them, and keeps the rest of atelier.toml;
// a secret, a variable atl sets, an unknown setting, one both set and
// unset, and a harness not enabled are refused, nothing written.
func TestHarnessConfig(t *testing.T) {
	_, toml := harnessEnv(t)
	t.Setenv("FAKE_IMAGES", image.LocalBase+" atelier-task-ws")
	if err := os.WriteFile(toml, []byte("# mine\nharness = \"claude\"\n\n[harnesses.claude] # cc\n\n[sandbox]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs := atl(t, "harness", "config", "claude")
	if code != 0 || !strings.Contains(out, "Claude Code (claude) settings ([harnesses.claude] in "+toml+"):\n  model: - (none)\n  args:  - (none)\n  env:   - (none)\n") {
		t.Fatalf("show none: %d %s %s", code, out, errs)
	}
	code, out, errs = atl(t, "harness", "config", "claude-code", "model=opus", "env.DISABLE_TELEMETRY=1", "env.NOTE=a b",
		"--arg", "--verbose", "--arg=--append-system-prompt", "--arg", "Be brief.")
	if code != 0 || !strings.Contains(out, "Saved. New Claude Code sessions use them; running ones on their next resume or restart") ||
		!strings.Contains(out, "  model: opus\n  args:  --verbose --append-system-prompt 'Be brief.'\n  env:   DISABLE_TELEMETRY=1 'NOTE=a b'\n") {
		t.Fatalf("set: %d %s %s", code, out, errs)
	}
	want := "# mine\nharness = \"claude\"\n\n[harnesses.claude] # cc\nmodel = \"opus\"\nargs = [\"--verbose\", \"--append-system-prompt\", \"Be brief.\"]\n" +
		"env = { DISABLE_TELEMETRY = \"1\", NOTE = \"a b\" }\n\n[sandbox]\n"
	if got := readTOML(t, toml); got != want {
		t.Fatalf("atelier.toml:\n%s\nwant\n%s", got, want)
	}
	// --arg replaces the list; --unset removes.
	if code, out, errs := atl(t, "harness", "config", "claude", "--arg", "-x", "--unset", "env.NOTE", "--unset", "model"); code != 0 ||
		!strings.Contains(out, "  model: - (none)\n  args:  -x\n  env:   DISABLE_TELEMETRY=1\n") {
		t.Errorf("replace and unset: %d %s %s", code, out, errs)
	}
	if code, out, _ := atl(t, "harness", "config", "claude", "--unset", "args", "--unset", "env"); code != 0 ||
		readTOML(t, toml) != "# mine\nharness = \"claude\"\n\n[harnesses.claude] # cc\n\n[sandbox]\n" || !strings.Contains(out, "  args:  - (none)") {
		t.Errorf("unset all: %d %s\n%s", code, out, readTOML(t, toml))
	}
	if code, out, _ := atl(t, "harness", "config", "claude", "--unset", "model"); code != 0 || !strings.Contains(out, "Nothing changed.") {
		t.Errorf("no change: %d %s", code, out)
	}

	before := readTOML(t, toml)
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"claude", "env.ANTHROPIC_API_KEY=sk"}, 1, "env.ANTHROPIC_API_KEY: part of Claude Code's login, and atelier.toml never holds secrets: log in with `atl harness login claude`"},
		{[]string{"claude", "env.HOME=/x"}, 1, "env.HOME: atl sets it itself"},
		{[]string{"claude", "--arg=--resume"}, 1, "args: --resume: atl runs Claude Code's sessions itself"},
		{[]string{"claude", "env.OPENAI_API_KEY=sk"}, 1, "env.OPENAI_API_KEY: a credential, and atelier.toml never holds secrets"},
		{[]string{"claude", "--arg", "--model=x"}, 1, "args: --model=x: set the model with model, not in args"},
		{[]string{"claude", "version=2"}, exitUsage, `"version=2": unknown setting version`},
		{[]string{"claude", "model"}, exitUsage, `"model": give model=X or env.KEY=VAL`},
		{[]string{"claude", "model="}, exitUsage, "model=: give a model, or --unset model"},
		{[]string{"claude", "model=a", "--unset", "model"}, exitUsage, "model: both set and unset"},
		{[]string{"claude", "env.A=1", "--unset", "env"}, exitUsage, "env.A: both set and unset"},
		{[]string{"claude", "--arg=-x", "--unset", "args"}, exitUsage, "args: both set and unset"},
		{[]string{"claude", "--unset", "version"}, exitUsage, "--unset version: give model, args, env or env.KEY"},
		{[]string{"agy", "model=g"}, 1, "Antigravity (agy) is not enabled in workspace ws: enable it first"},
	} {
		code, _, errs := atl(t, append([]string{"harness", "config"}, c.args...)...)
		if code != c.code || !strings.Contains(errs, c.want) {
			t.Errorf("%v: %d %s", c.args, code, errs)
		}
	}
	if got := readTOML(t, toml); got != before {
		t.Errorf("a refusal changed atelier.toml:\n%s", got)
	}
	if code, _, errs := atl(t, "harness", "config", "claude", "--help"); code != 0 {
		t.Errorf("help: %d %s", code, errs)
	} else if _, out, _ := atl(t, "harness", "config", "--help"); !strings.Contains(out, "--arg=--verbose") {
		t.Errorf("help lacks --arg=--verbose:\n%s", out)
	}
}

// TestHarnessConfigRepair: a setting atl refuses, written in atelier.toml
// by hand, stops every command that loads the workspace with an error
// that says to remove it; atl harness config still shows the settings as
// written and removes it (editing the file as it is), after which the
// workspace loads again. A repair that leaves the setting, or sets
// another refused one, is refused.
func TestHarnessConfigRepair(t *testing.T) {
	_, toml := harnessEnv(t)
	t.Setenv("FAKE_IMAGES", image.LocalBase+" atelier-task-ws")
	bad := "[harnesses.claude]\nmodel = \"opus\"\nenv = { ANTHROPIC_API_KEY = \"sk\", X = \"1\" }\n"
	if err := os.WriteFile(toml, []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	refused := "[harnesses.claude] env.ANTHROPIC_API_KEY: remove it from " + toml +
		" (by hand, or with atl harness config claude --unset env.ANTHROPIC_API_KEY): part of Claude Code's login"
	if code, _, errs := atl(t, "ls"); code != 1 || !strings.Contains(errs, refused) {
		t.Fatalf("ls: %d %s", code, errs)
	}
	if code, out, errs := atl(t, "harness", "config", "claude"); code != 1 || !strings.Contains(errs, refused) ||
		!strings.Contains(out, "  model: opus\n  args:  - (none)\n  env:   ANTHROPIC_API_KEY=sk X=1\n") {
		t.Fatalf("show: %d %s %s", code, out, errs)
	}
	for _, args := range [][]string{{"model=sonnet"}, {"--unset", "env.X"}, {"--unset", "env.ANTHROPIC_API_KEY", "env.GOOGLE_API_KEY=k"}} {
		if code, _, errs := atl(t, append([]string{"harness", "config", "claude"}, args...)...); code != 1 || !strings.Contains(errs, "credential") &&
			!strings.Contains(errs, "part of Claude Code's login") {
			t.Errorf("%v: %d %s", args, code, errs)
		}
	}
	if got := readTOML(t, toml); got != bad {
		t.Fatalf("a refused repair changed atelier.toml:\n%s", got)
	}
	code, out, errs := atl(t, "harness", "config", "claude", "--unset", "env.ANTHROPIC_API_KEY")
	if code != 0 || !strings.Contains(out, "Saved.") || !strings.Contains(out, "  env:   X=1\n") {
		t.Fatalf("repair: %d %s %s", code, out, errs)
	}
	if got, want := readTOML(t, toml), "[harnesses.claude]\nmodel = \"opus\"\nenv = { X = \"1\" }\n"; got != want {
		t.Fatalf("atelier.toml:\n%s\nwant\n%s", got, want)
	}
	if code, _, errs := atl(t, "ls"); code != 0 {
		t.Fatalf("ls after the repair: %d %s", code, errs)
	}
}

// TestHarnessUpdate: update rebuilds the workspace's own image fetching
// Claude Code anew, shows the versions, and, without a terminal, names
// the restart of the tasks still on the old image; with the same versions
// and image as before it says there is no new release, and offers
// nothing. Refused for a custom image and with the sandbox off.
func TestHarnessUpdate(t *testing.T) {
	dir, toml := harnessEnv(t)
	t.Setenv("ATL_SANDBOX", "off")
	if code, _, errs := atl(t, "new", "old-task", "--repo", "api", "--no-fetch"); code != 0 {
		t.Fatalf("new: %d %s", code, errs)
	}
	t.Setenv("ATL_SANDBOX", "docker")
	if err := os.WriteFile(toml, []byte("[harnesses.claude]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// No image before: nothing to compare with.
	t.Setenv("FAKE_IMAGES", image.LocalBase)
	t.Setenv("FAKE_CONTAINER_IMAGE", "sha256:old")
	code, out, errs := atl(t, "harness", "update")
	if code != 0 || !strings.Contains(lastBuild(t, dir), "-t atelier-task-ws ") || !strings.Contains(lastBuild(t, dir), "--build-arg CLAUDE_REFRESH=") ||
		!strings.Contains(out, "Claude Code (claude): ") ||
		!strings.Contains(out, "Tasks still on the old image: old-task.\nRestart them onto the new one with: atl -w ") ||
		!strings.HasSuffix(out, " restart --stale\n") {
		t.Fatalf("update: %d %s %s", code, out, errs)
	}
	if got := readTOML(t, toml); got != "[harnesses.claude]\n" {
		t.Errorf("atelier.toml: %q", got)
	}
	// The same versions before and after (the probe's first line) and the
	// same image: no new release, no restart offered.
	t.Setenv("FAKE_IMAGES", image.LocalBase+" atelier-task-ws")
	code, out, errs = atl(t, "harness", "update")
	if code != 0 || !strings.HasSuffix(out, "Claude Code (claude): claude\nNo new release: the image is unchanged.\n") {
		t.Fatalf("no new release: %d %s %s", code, out, errs)
	}
	t.Setenv("ATL_SANDBOX_IMAGE", "corp/dev")
	if code, _, errs := atl(t, "harness", "update"); code != 1 || !strings.Contains(errs, "corp/dev is a user-managed image ([sandbox] image)") {
		t.Errorf("custom: %d %s", code, errs)
	}
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	t.Setenv("ATL_SANDBOX", "off")
	if code, _, errs := atl(t, "harness", "update"); code != 1 || !strings.Contains(errs, "the sandbox is off") {
		t.Errorf("sandbox off: %d %s", code, errs)
	}
	if code, _, errs := atl(t, "harness", "update", "claude"); code != exitUsage {
		t.Errorf("a name: %d %s", code, errs)
	}
}
