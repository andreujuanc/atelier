package workspace

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/andreujuanc/atelier/internal/learn"
)

// env clears every variable a workspace sets or reads, and points HOME and
// the root at temp dirs; it returns the root.
func env(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	root := filepath.Join(home, "ws")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv(RootVar, root)
	for _, k := range []string{Var, VarsVar, "ATL_REPOS", "GIT_CONFIG_GLOBAL", "ATL_CONTEXT", "ATL_TMUX_SOCKET",
		"ATL_SANDBOX_IMAGE", "ATL_SANDBOX_MOUNTS", "ATL_SANDBOX_CONTEXT", "ATL_SANDBOX_REGISTRIES", "ATL_HARNESS"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	t.Chdir(home)
	return root
}

// mk makes workspace name under root with atelier.toml content toml.
func mk(t *testing.T, root, name, toml string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, File), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCheckName(t *testing.T) {
	for _, ok := range []string{"alpha", "beta", "a", "0", "a-b_c", "x1234567890123456789012345678901"} {
		if err := CheckName(ok); err != nil {
			t.Errorf("CheckName(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"", "-a", "_a", "A", "a.b", "a/b", "..", ".", "a b", "x12345678901234567890123456789012", "é"} {
		if CheckName(bad) == nil {
			t.Errorf("CheckName(%q) accepted", bad)
		}
	}
}

func TestRoot(t *testing.T) {
	env(t)
	home := os.Getenv("HOME")
	t.Setenv(RootVar, "")
	if r, err := Root(); err != nil || r != filepath.Join(home, "atelier", "workspaces") {
		t.Errorf("default root %q %v", r, err)
	}
	t.Setenv(RootVar, "~/w")
	if r, _ := Root(); r != filepath.Join(home, "w") {
		t.Errorf("~ root %q", r)
	}
	t.Setenv(RootVar, "rel")
	if r, _ := Root(); r != filepath.Join(home, "rel") { // cwd is home
		t.Errorf("relative root %q", r)
	}
}

func TestSelectOrder(t *testing.T) {
	root := env(t)
	alpha, beta := mk(t, root, "alpha", ""), mk(t, root, "beta", "")
	other := t.TempDir()

	// Nothing: none, and Open says how to pick one, naming the workspaces.
	if sel, err := Select(""); sel != nil || err != nil {
		t.Fatalf("none: %+v %v", sel, err)
	}
	_, _, err := Open("")
	var none *NoneError
	if !errors.As(err, &none) || !strings.Contains(err.Error(), "--workspace <name>") ||
		!strings.Contains(err.Error(), "cd $ATL_WORKSPACES/<name>") || !strings.HasSuffix(err.Error(), "workspaces: alpha, beta") {
		t.Fatalf("none: %v", err)
	}

	// The current directory.
	t.Chdir(filepath.Join(alpha))
	if sel, _ := Select(""); sel == nil || sel.Dir != alpha || sel.By != ByCwd || sel.Name != "alpha" {
		t.Fatalf("cwd: %+v", sel)
	}
	// $ATL_WORKSPACE wins over it: a name, or a path.
	t.Setenv(Var, "beta")
	if sel, _ := Select(""); sel == nil || sel.Dir != beta || sel.By != ByEnv {
		t.Fatalf("env name: %+v", sel)
	}
	t.Setenv(Var, other)
	if sel, _ := Select(""); sel == nil || sel.Dir != other || sel.By != ByEnv || sel.Name != filepath.Base(other) {
		t.Fatalf("env path: %+v", sel)
	}
	t.Setenv(Var, "Bad Name")
	if _, err := Select(""); err == nil || !strings.Contains(err.Error(), "$ATL_WORKSPACE") {
		t.Fatalf("env bad name: %v", err)
	}
	// The flag wins over both.
	if sel, _ := Select("alpha"); sel == nil || sel.Dir != alpha || sel.By != ByFlag {
		t.Fatalf("flag: %+v", sel)
	}
	if sel, _ := Select("~/ws/beta"); sel == nil || sel.Dir != beta {
		t.Fatalf("flag ~ path: %+v", sel)
	}

	// A selected directory without atelier.toml: how to adopt it.
	if err := os.Mkdir(filepath.Join(root, "old"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, err = Open("old")
	var nw *NotWorkspaceError
	if !errors.As(err, &nw) || !strings.Contains(err.Error(), "atl workspace new old") {
		t.Fatalf("no atelier.toml: %v", err)
	}
	// Outside the root: adopting it needs that root.
	if _, _, err := Open(other); err == nil || !strings.Contains(err.Error(), "ATL_WORKSPACES="+filepath.Dir(other)+" atl workspace new "+filepath.Base(other)) {
		t.Fatalf("outside the root: %v", err)
	}
	if _, _, err := Open("gone"); err == nil || !strings.Contains(err.Error(), "atl workspace new gone") {
		t.Fatalf("missing: %v", err)
	}
	if ws, by, err := Open("beta"); err != nil || ws.Dir != beta || ws.Name != "beta" || by != ByFlag {
		t.Fatalf("open beta: %+v %s %v", ws, by, err)
	}
}

func TestSelectCwd(t *testing.T) {
	root := env(t)
	alpha := mk(t, root, "alpha", "")
	deep := filepath.Join(alpha, "tasks", "x", "api")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root+"2/alpha", 0o755); err != nil { // a sibling with the root as prefix
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(deep, link); err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]string{
		alpha:              "alpha",
		deep:               "alpha",
		link:               "alpha", // the cwd through a symlink
		root:               "",      // the root itself is no workspace
		root + "2/alpha":   "",
		filepath.Dir(root): "",
	} {
		t.Chdir(dir)
		got := ""
		if sel, _ := Select(""); sel != nil {
			got = sel.Name
			if sel.Dir != filepath.Join(root, got) {
				t.Errorf("cwd %s: dir %s", dir, sel.Dir)
			}
		}
		if got != want {
			t.Errorf("cwd %s: %q, want %q", dir, got, want)
		}
	}
	// The root through a symlink.
	rootLink := filepath.Join(t.TempDir(), "root")
	if err := os.Symlink(root, rootLink); err != nil {
		t.Fatal(err)
	}
	t.Setenv(RootVar, rootLink)
	t.Chdir(deep)
	if sel, _ := Select(""); sel == nil || sel.Name != "alpha" || sel.Dir != filepath.Join(rootLink, "alpha") {
		t.Errorf("symlinked root: %+v", sel)
	}
	// An invalid name under the root selects nothing.
	bad := filepath.Join(root, "Bad")
	if err := os.Mkdir(bad, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(bad)
	if sel, _ := Select(""); sel != nil {
		t.Errorf("invalid name: %+v", sel)
	}
	// A workspace that is a symlink under the root to a directory elsewhere.
	t.Setenv(RootVar, root)
	away := mk(t, t.TempDir(), "away", "")
	if err := os.MkdirAll(filepath.Join(away, "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(away, filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(away, "tasks"))
	if sel, _ := Select(""); sel == nil || sel.Name != "linked" || sel.Dir != filepath.Join(root, "linked") {
		t.Errorf("symlinked workspace: %+v", sel)
	}
}

func TestLoadStrict(t *testing.T) {
	root := env(t)
	for content, want := range map[string]string{
		`repo = "x"`:                      "unknown keys: repo",
		"[sandbox]\nimages = \"x\"":       "unknown keys: sandbox.images",
		`repos = `:                        "parse",
		`tmux_socket = "a/b"`:             "not a path",
		`harness = "gemini"`:              `harness: unknown agent harness "gemini"`,
		"[sandbox]\nmounts = [\"/a:/b\"]": "contains ':'",
		"[sandbox]\nregistries = [\"127.0.0.1:5000/x\"]": "sandbox.registries",
		`repos = 3`: "parse",
		"[learn]\nprompt_cap = 2048\nbudgets = 1":             "unknown keys: learn.budgets",
		"[learn]\nparallelism = 0":                            "learn.parallelism: 0",
		"[learn]\nnotes_cap = 100000":                         "learn.notes_cap + learn.prompt_cap: 100000 + 2048: more than learn.task_cap",
		"[learn]\nweight_mild = 5":                            "strong >= normal >= mild",
		"[learn]\npreclean_effort = \"extreme\"":              "learn.preclean_effort",
		"[learn]\nhalf_life_proposed = \"45d\"":               "parse",
		"learn = 3":                                           "parse",
		"[learn]\nanalyse_model = \"-x\"\ninject_budget = -1": "learn.inject_budget: -1",
	} {
		dir := mk(t, root, "w", content)
		if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", content, err, want)
		}
	}
}

func TestLoadLearn(t *testing.T) {
	root := env(t)
	ws, err := Load(mk(t, root, "none", ""))
	if err != nil || ws.Config.Learn != nil {
		t.Fatalf("no [learn]: %+v, %v", ws.Config.Learn, err)
	}
	ws, err = Load(mk(t, root, "empty", "[learn]\n"))
	if err != nil || ws.Config.Learn == nil || *ws.Config.Learn != learn.Defaults() {
		t.Fatalf("empty [learn]: %+v, %v", ws.Config.Learn, err)
	}
	ws, err = Load(mk(t, root, "some", "[learn]\nprompt_cap = 4096\nweight_mild = 0.25\nanalyse_model = \"sonnet\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := learn.Defaults()
	want.PromptCap, want.WeightMild, want.AnalyseModel = 4096, 0.25, "sonnet"
	if *ws.Config.Learn != want {
		t.Errorf("[learn] over the defaults: %+v, want %+v", *ws.Config.Learn, want)
	}
}

func setting(ws []Setting, key string) Setting {
	for _, s := range ws {
		if s.Key == key {
			return s
		}
	}
	return Setting{}
}

func TestLoadDefaults(t *testing.T) {
	root := env(t)
	home := os.Getenv("HOME")
	dir := mk(t, root, "beta", "")
	ws, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]Setting{
		"repos":              {Var: "ATL_REPOS"}, // no default
		"git_config":         {Var: "GIT_CONFIG_GLOBAL"},
		"tmux_socket":        {Var: "ATL_TMUX_SOCKET", Value: "atl-beta", Source: FromDefault},
		"context":            {Var: "ATL_CONTEXT"},
		"sandbox.image":      {Var: "ATL_SANDBOX_IMAGE"},
		"sandbox.mounts":     {Var: "ATL_SANDBOX_MOUNTS"},
		"sandbox.context":    {Var: "ATL_SANDBOX_CONTEXT"},
		"sandbox.registries": {Var: "ATL_SANDBOX_REGISTRIES"},
		"harness":            {Var: "ATL_HARNESS"},
	} {
		want.Key = key
		if got := setting(ws.Settings, key); got != want {
			t.Errorf("%s = %+v, want %+v", key, got, want)
		}
	}
	// git_config defaults to <ws>/gitconfig once it exists.
	if err := os.WriteFile(filepath.Join(dir, "gitconfig"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ws, _ = Load(dir)
	if s := setting(ws.Settings, "git_config"); s.Value != filepath.Join(dir, "gitconfig") || s.Source != FromDefault {
		t.Errorf("git_config default %+v", s)
	}

	// Every key; relative paths are the workspace's, ~ is home.
	dir = mk(t, root, "full", `repos = "../src"
git_config = "~/gc"
context = "ctx"
tmux_socket = "sock"
harness = "agy"
[sandbox]
image = "img"
mounts = ["~/.npmrc", "/etc/x"]
context = "sctx"
registries = ["registry.corp:5000", "*.pkg.dev"]
`)
	ws, err = Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"repos":              filepath.Join(root, "src"),
		"git_config":         filepath.Join(home, "gc"),
		"context":            "ctx",
		"tmux_socket":        "sock",
		"sandbox.image":      "img",
		"sandbox.mounts":     "~/.npmrc:/etc/x",
		"sandbox.context":    "sctx",
		"sandbox.registries": "registry.corp:5000,*.pkg.dev",
		"harness":            "agy",
	} {
		if s := setting(ws.Settings, key); s.Value != want || s.Source != FromFile {
			t.Errorf("%s = %+v, want %q from the file", key, s, want)
		}
	}
	vars := make([]string, len(ws.Settings))
	for i, s := range ws.Settings {
		vars[i] = s.Var
	}
	if want := []string{"ATL_REPOS", "GIT_CONFIG_GLOBAL", "ATL_CONTEXT", "ATL_TMUX_SOCKET", "ATL_HARNESS", "ATL_SANDBOX_IMAGE",
		"ATL_SANDBOX_MOUNTS", "ATL_SANDBOX_CONTEXT", "ATL_SANDBOX_REGISTRIES"}; !slices.Equal(vars, want) {
		t.Errorf("vars %v", vars)
	}
}

func TestApply(t *testing.T) {
	root := env(t)
	alpha := mk(t, root, "alpha", "context = \"from file\"\n[sandbox]\nimage = \"img\"\n")
	beta := mk(t, root, "beta", "")
	t.Setenv("ATL_REPOS", "/srv/repos") // the environment wins
	before := os.Environ()

	ws, _ := Load(alpha)
	a, err := Apply(ws, ByFlag)
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		Var: alpha, "ATL_REPOS": "/srv/repos", "ATL_CONTEXT": "from file", "ATL_TMUX_SOCKET": "atl-alpha", "ATL_SANDBOX_IMAGE": "img",
		VarsVar: "ATL_CONTEXT=" + valueHash("from file") + ",ATL_TMUX_SOCKET=" + valueHash("atl-alpha") + ",ATL_SANDBOX_IMAGE=" + valueHash("img") + ",ATL_WORKSPACE=" + valueHash(alpha),
	} {
		if got := os.Getenv(k); got != want {
			t.Errorf("$%s = %q, want %q", k, got, want)
		}
	}
	if _, ok := os.LookupEnv("GIT_CONFIG_GLOBAL"); ok {
		t.Error("GIT_CONFIG_GLOBAL set without a git_config")
	}
	for key, src := range map[string]Source{"repos": FromEnv, "context": FromFile, "tmux_socket": FromDefault, "git_config": ""} {
		if s := setting(a.Settings, key); s.Source != src {
			t.Errorf("%s: %+v, want source %q", key, s, src)
		}
	}
	if !AtlSet("ATL_CONTEXT") || AtlSet("ATL_REPOS") || UserEnv("ATL_CONTEXT") != "" || UserEnv("ATL_REPOS") != "/srv/repos" {
		t.Error("AtlSet/UserEnv")
	}
	if !slices.Equal(OriginalEnv(), before) && !slices.Contains(OriginalEnv(), "ATL_REPOS=/srv/repos") {
		t.Error("OriginalEnv is not the environment before Apply")
	}
	if slices.Contains(OriginalEnv(), "ATL_TMUX_SOCKET=atl-alpha") {
		t.Error("OriginalEnv has what Apply set")
	}

	// An atl started from there in the same workspace (the gate, `atl
	// diff` from the TUI): what atl set keeps its source, and follows
	// atelier.toml when it changed.
	if err := os.WriteFile(filepath.Join(alpha, File), []byte("context = \"edited\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws2, _ := Load(alpha)
	b, err := Apply(ws2, ByEnv)
	if err != nil {
		t.Fatal(err)
	}
	if s := setting(b.Settings, "tmux_socket"); s.Source != FromDefault || s.Value != "atl-alpha" {
		t.Errorf("same workspace again: %+v", s)
	}
	if s := setting(b.Settings, "context"); s.Source != FromFile || os.Getenv("ATL_CONTEXT") != "edited" {
		t.Errorf("edited context: %+v", s)
	}
	if v := os.Getenv("ATL_SANDBOX_IMAGE"); v != "" {
		t.Errorf("image removed from the file, still %q", v)
	}
	if s := setting(b.Settings, "repos"); s.Source != FromEnv {
		t.Errorf("same workspace again: %+v", s)
	}
	b.Undo()

	// From there, another workspace: what atl set for alpha is not taken
	// for the user's; what the user set (also since: a value that is not
	// the recorded one) still wins.
	t.Setenv("ATL_SANDBOX_IMAGE", "mine")
	other, _ := Load(beta)
	c, err := Apply(other, ByFlag)
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{Var: beta, "ATL_REPOS": "/srv/repos", "ATL_TMUX_SOCKET": "atl-beta", "ATL_CONTEXT": "", "ATL_SANDBOX_IMAGE": "mine"} {
		if got := os.Getenv(k); got != want {
			t.Errorf("another workspace: $%s = %q, want %q", k, got, want)
		}
	}
	if s := setting(c.Settings, "sandbox.image"); s.Source != FromEnv {
		t.Errorf("user's image: %+v", s)
	}
	c.Undo()
	t.Setenv("ATL_SANDBOX_IMAGE", "img")

	// $ATL_WORKSPACE_VARS left over without $ATL_WORKSPACE: what it
	// records is still atl's, and replaced.
	os.Unsetenv(Var)
	d, err := Apply(other, ByCwd)
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"ATL_TMUX_SOCKET": "atl-beta", "ATL_CONTEXT": "", "ATL_SANDBOX_IMAGE": ""} {
		if got := os.Getenv(k); got != want {
			t.Errorf("leftover vars: $%s = %q, want %q", k, got, want)
		}
	}
	d.Undo()
	a.Undo()
	for _, k := range []string{VarsVar, "ATL_CONTEXT", "ATL_TMUX_SOCKET"} {
		if v, ok := os.LookupEnv(k); ok {
			t.Errorf("after Undo $%s = %q", k, v)
		}
	}
	if os.Getenv("ATL_REPOS") != "/srv/repos" {
		t.Error("Undo changed ATL_REPOS")
	}
}

func TestWindowEnv(t *testing.T) {
	root := env(t)
	ws, _ := Load(mk(t, root, "alpha", "context = \"c\"\n"))
	a, err := Apply(ws, ByFlag)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Undo()
	got := WindowEnv()
	for k, want := range map[string]string{Var: ws.Dir, "ATL_CONTEXT": "c", "ATL_TMUX_SOCKET": "atl-alpha", "ATL_SANDBOX_IMAGE": "",
		"ATL_REPOS": "", VarsVar: os.Getenv(VarsVar)} {
		if v, ok := got[k]; !ok || v != want {
			t.Errorf("%s = %q (%v), want %q", k, v, ok, want)
		}
	}
	if _, ok := got["GIT_CONFIG_GLOBAL"]; ok {
		t.Error("GIT_CONFIG_GLOBAL given empty")
	}
}

// TestSetSetting: a harness saved while atl runs (the TUI) is recorded as
// atl's, so an atl started in a window created afterwards still follows
// atelier.toml when it changes again, and Undo restores the variable.
func TestSetSetting(t *testing.T) {
	root := env(t)
	dir := mk(t, root, "alpha", "")
	ws, _ := Load(dir)
	a, err := Apply(ws, ByFlag)
	if err != nil {
		t.Fatal(err)
	}
	if err := SetHarness(dir, "antigravity"); err != nil {
		t.Fatal(err)
	}
	if err := a.SetSetting("ATL_HARNESS", "antigravity"); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("ATL_HARNESS") != "antigravity" || !AtlSet("ATL_HARNESS") || !AtlSet(Var) || !AtlSet("ATL_TMUX_SOCKET") {
		t.Errorf("not recorded as atl's: %q", os.Getenv(VarsVar))
	}

	// An atl in a window atl creates now, after atelier.toml switched to
	// claude.
	for k, v := range WindowEnv() {
		t.Setenv(k, v)
	}
	if err := SetHarness(dir, "claude"); err != nil {
		t.Fatal(err)
	}
	ws2, _ := Load(dir)
	b, err := Apply(ws2, ByEnv)
	if err != nil {
		t.Fatal(err)
	}
	if s := setting(b.Settings, "harness"); s.Value != "claude" || s.Source != FromFile || os.Getenv("ATL_HARNESS") != "claude" {
		t.Errorf("nested atl: %+v, $ATL_HARNESS %q", s, os.Getenv("ATL_HARNESS"))
	}
	b.Undo()
	a.Undo()
	if v, ok := os.LookupEnv("ATL_HARNESS"); ok {
		t.Errorf("after Undo $ATL_HARNESS = %q", v)
	}
}

func TestDefaultSocket(t *testing.T) {
	root := env(t)
	in := mk(t, root, "alpha", "")
	out := mk(t, t.TempDir(), "alpha", "")
	a, _ := Load(in)
	b, _ := Load(out)
	sa, sb := setting(a.Settings, "tmux_socket").Value, setting(b.Settings, "tmux_socket").Value
	if sa != "atl-alpha" || !strings.HasPrefix(sb, "atl-alpha-") || len(sb) != len("atl-alpha-")+6 {
		t.Errorf("sockets %q %q", sa, sb)
	}
}

func TestCreate(t *testing.T) {
	root := env(t)
	home := os.Getenv("HOME")
	// The repos dir has no default: refused without one, writing nothing.
	var re *ReposError
	if _, _, err := create(root, "beta", Config{}); !errors.As(err, &re) || !re.NotSet || !strings.Contains(err.Error(), "--repos DIR") {
		t.Errorf("no repos: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "beta")); err == nil {
		t.Error("refused workspace made")
	}
	if _, _, err := create(root, "beta", Config{Repos: filepath.Join(home, "nope")}); !errors.As(err, &re) ||
		!strings.Contains(err.Error(), "repos (from --repos): "+filepath.Join(home, "nope")+" does not exist") {
		t.Errorf("missing repos: %v", err)
	}
	src := srcRepos(t)
	dir, _, err := create(root, "beta", Config{Repos: src})
	if err != nil {
		t.Fatal(err)
	}
	if dir != filepath.Join(root, "beta") {
		t.Fatalf("dir %s", dir)
	}
	if _, err := os.Stat(filepath.Join(dir, "repos")); err == nil {
		t.Error("made a repos dir in the workspace")
	}
	for _, d := range []string{"tasks", "data", "config", "state"} {
		if fi, err := os.Stat(filepath.Join(dir, d)); err != nil || !fi.IsDir() {
			t.Errorf("%s: %v", d, err)
		}
	}
	ws, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s := setting(ws.Settings, "repos"); s.Source != FromFile || s.Value != src {
		t.Errorf("repos %+v", s)
	}
	// atelier.toml exists: refused, whatever the settings.
	if _, _, err := create(root, "beta", Config{Repos: "/x"}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("existing: %v", err)
	}

	// Adopt a directory without atelier.toml: its contents stay.
	old := filepath.Join(root, "old")
	if err := os.MkdirAll(filepath.Join(old, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "data", "atelier.db"), []byte("db"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ATL_REPOS", "~/src")
	t.Setenv("ATL_SANDBOX_MOUNTS", "~/.npmrc:/etc/hosts")
	t.Setenv("ATL_CONTEXT", "box rules\nline 2")
	t.Setenv(Var, "old") // in old's box: its $ATL_WORKSPACE, by name
	c := Config{Sandbox: &SandboxConfig{Image: "img"}}
	fillFromEnv(&c)
	_, notes, err := create(root, "old", c)
	if err != nil {
		t.Fatal(err)
	}
	// It had a database, atl runs in its box and $ATL_TMUX_SOCKET is
	// unset: its sessions stay on tmux's default server.
	if len(notes) != 1 || !strings.Contains(notes[0], `tmux_socket = "default"`) {
		t.Errorf("notes %q", notes)
	}
	if b, _ := os.ReadFile(filepath.Join(old, File)); !strings.Contains(string(b), "# Remove this line once no session runs on the old server") ||
		!strings.Contains(string(b), "atl-<name>, a tmux server of its own.\ntmux_socket = \"default\"\n") {
		t.Errorf("atelier.toml:\n%s", b)
	}
	if b, _ := os.ReadFile(filepath.Join(old, "data", "atelier.db")); string(b) != "db" {
		t.Error("adopting changed the database")
	}
	if _, err := os.Stat(filepath.Join(old, "repos")); err == nil {
		t.Error("repos dir made inside the workspace although repos is elsewhere")
	}
	ws, err = Load(old)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"repos":          filepath.Join(home, "src"),
		"sandbox.image":  "img",
		"sandbox.mounts": "~/.npmrc:/etc/hosts",
		"context":        "box rules\nline 2",
	} {
		if s := setting(ws.Settings, key); s.Value != want || s.Source != FromFile {
			t.Errorf("%s = %+v, want %q", key, s, want)
		}
	}

	if s := setting(ws.Settings, "tmux_socket"); s.Value != "default" || s.Source != FromFile {
		t.Errorf("tmux_socket %+v", s)
	}

	// Not with $ATL_TMUX_SOCKET the user's, nor without a database; values
	// atl set for another workspace are not taken.
	t.Setenv(Var, filepath.Join(root, "old2")) // in old2's box, by path
	t.Setenv("ATL_TMUX_SOCKET", "box")
	t.Setenv("ATL_SANDBOX_IMAGE", "theirs")
	t.Setenv(VarsVar, "ATL_SANDBOX_IMAGE="+valueHash("theirs")+",ATL_REPOS="+valueHash("~/src"))
	for _, n := range []string{"old2", "old3"} {
		if err := os.MkdirAll(filepath.Join(root, n, "data"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "old2", "data", "atelier.db"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	c = Config{}
	fillFromEnv(&c)
	if c.Repos != "" || c.Sandbox.Image != "" || c.Context == "" {
		t.Errorf("fillFromEnv took atl's values: %+v %+v", c, c.Sandbox)
	}
	c.Repos = src
	if _, notes, err := create(root, "old2", c); err != nil || len(notes) != 0 {
		t.Errorf("old2: %q %v", notes, err)
	}
	t.Setenv("ATL_TMUX_SOCKET", "")
	if _, notes, err := create(root, "old3", Config{Repos: src}); err != nil || len(notes) != 0 {
		t.Errorf("old3 (no database): %q %v", notes, err)
	}
	t.Setenv(VarsVar, "")
	for _, k := range []string{"ATL_REPOS", "ATL_SANDBOX_MOUNTS", "ATL_CONTEXT"} {
		t.Setenv(k, "")
	}

	// On the host (no $ATL_WORKSPACE, or one atl set, or another
	// directory's), a directory with a database needs its repos: refused
	// without them, writing nothing; with them adopted on atl-<name>.
	box := filepath.Join(root, "box")
	if err := os.MkdirAll(filepath.Join(box, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(box, "data", "atelier.db"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, ws := range []struct{ val, vars string }{
		{"", ""},
		{box, Var + "=" + valueHash(box)}, // atl's: an atl child on the host
		{filepath.Join(root, "old"), ""},  // another box
	} {
		t.Setenv(Var, ws.val)
		t.Setenv(VarsVar, ws.vars)
		_, _, err := create(root, "box", Config{})
		var ae *AdoptDBError
		if !errors.As(err, &ae) || !strings.Contains(err.Error(), "`atl workspace new box --repos DIR [--mount PATH]...`") ||
			!strings.Contains(err.Error(), `"Moving from a devcontainer box" in atelier's docs/workspaces.md`) || strings.Contains(err.Error(), "\n") {
			t.Errorf("$%s=%q %q: %v", Var, ws.val, ws.vars, err)
		}
		for _, p := range []string{File, "repos", "tasks"} {
			if _, err := os.Stat(filepath.Join(box, p)); err == nil {
				t.Errorf("refused adoption made %s", p)
			}
		}
	}
	t.Setenv(VarsVar, "")
	t.Setenv(Var, "")
	boxRepos := gitRepos(t, filepath.Join(home, "srv", "box"), "app")
	if _, notes, err := create(root, "box", Config{Repos: boxRepos}); err != nil || len(notes) != 0 {
		t.Errorf("box with repos: %q %v", notes, err)
	}
	if b, _ := os.ReadFile(filepath.Join(box, File)); strings.Contains(string(b), "tmux_socket") || !strings.Contains(string(b), `repos = "`+boxRepos+`"`) {
		t.Errorf("box atelier.toml:\n%s", b)
	}
	// A repos dir in the box's own directory counts as given.
	box2 := filepath.Join(root, "box2")
	gitRepos(t, filepath.Join(box2, "repos"), "app")
	if err := os.MkdirAll(filepath.Join(box2, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(box2, "data", "atelier.db"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := create(root, "box2", Config{Repos: filepath.Join(box2, "repos")}); err != nil {
		t.Errorf("box2 with its own repos: %v", err)
	}

	// A repos dir inside the workspace is written relative to it.
	gitRepos(t, filepath.Join(root, "in", "clones"), "app")
	dir, _, err = create(root, "in", Config{Repos: filepath.Join(root, "in", "clones")})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, File)); !strings.Contains(string(b), `repos = "clones"`) {
		t.Errorf("atelier.toml:\n%s", b)
	}

	if _, _, err := create(root, "Bad", Config{}); err == nil {
		t.Error("invalid name accepted")
	}
	if _, _, err := create(root, "m", Config{Repos: src, Sandbox: &SandboxConfig{Mounts: []string{"/a:b"}}}); err == nil || !strings.Contains(err.Error(), "':'") {
		t.Error("mount with ':' accepted")
	}
	// The gate socket must fit: <ws>/run/<12>/docker.sock ≤ sandbox.MaxSocketPath bytes.
	long := filepath.Join(root, strings.Repeat("d", 100-len(root)))
	if _, _, err := create(long, "w", Config{}); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Errorf("long path: %v", err)
	}
	if _, err := os.Stat(long); err == nil {
		t.Error("made the too-long workspace")
	}
}

// TestLast: the last workspace opened, kept in the root; anything wrong
// reads as none.
func TestLast(t *testing.T) {
	root := t.TempDir()
	if got := Last(root); got != "" {
		t.Errorf("none: %q", got)
	}
	if err := SaveLast(root, "alpha"); err != nil {
		t.Fatal(err)
	}
	if got := Last(root); got != "alpha" {
		t.Errorf("Last = %q", got)
	}
	if err := SaveLast(root, "Bad"); err == nil {
		t.Error("saved an invalid name")
	}
	if err := SaveLast(filepath.Join(root, "missing"), "alpha"); err == nil {
		t.Error("saved into a missing root")
	}
	if err := os.WriteFile(filepath.Join(root, ".last"), []byte("../x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := Last(root); got != "" {
		t.Errorf("invalid content: %q", got)
	}
	if es, _ := List(root); len(es) != 0 {
		t.Errorf("listed %v", es)
	}
}

// TestApplyUserVar: Applied.UserVar says whether $ATL_WORKSPACE was the
// user's (a box's), not one atl set; atl records its own value.
func TestApplyUserVar(t *testing.T) {
	root := env(t)
	alpha := mk(t, root, "alpha", "")
	ws, _ := Load(alpha)
	a, err := Apply(ws, ByCwd)
	if err != nil {
		t.Fatal(err)
	}
	if a.UserVar || !AtlSet(Var) || UserEnv(Var) != "" {
		t.Errorf("none set: UserVar %v, AtlSet %v", a.UserVar, AtlSet(Var))
	}
	b, err := Apply(ws, ByEnv) // an atl started by atl
	if err != nil {
		t.Fatal(err)
	}
	if b.UserVar {
		t.Error("atl's own $ATL_WORKSPACE taken for the user's")
	}
	b.Undo()
	a.Undo()
	t.Setenv(Var, alpha) // a box's
	c, err := Apply(ws, ByEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Undo()
	if !c.UserVar {
		t.Error("the user's $ATL_WORKSPACE not taken for the user's")
	}
}

// TestNotWorkspaceBox: selecting a directory without atelier.toml that has
// a database says to adopt it with its repos, except in its own box.
func TestNotWorkspaceBox(t *testing.T) {
	root := env(t)
	dir := filepath.Join(root, "box")
	if err := os.MkdirAll(filepath.Join(dir, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := Load(dir)
	var nw *NotWorkspaceError
	if !errors.As(err, &nw) || strings.Contains(err.Error(), "--repos") {
		t.Errorf("no database: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data", "atelier.db"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir); !errors.As(err, &nw) || !strings.Contains(err.Error(), "`atl workspace new box --repos DIR [--mount PATH]...`") {
		t.Errorf("database: %v", err)
	}
	t.Setenv(Var, "box")
	if _, err := Load(dir); !errors.As(err, &nw) || strings.Contains(err.Error(), "--repos") || !strings.Contains(err.Error(), "`atl workspace new box`") {
		t.Errorf("in its box: %v", err)
	}
}

// create is Create returning the directory and the notes.
func create(root, name string, c Config) (string, []string, error) {
	p, err := Create(root, name, c)
	if err != nil {
		return "", nil, err
	}
	return p.Dir, p.Notes, nil
}

// fillFromEnv sets the settings c does not have from the user's
// environment (see envConfig), as Prepare does with no flags and no
// devcontainer.json.
func fillFromEnv(c *Config) { fill(c, envConfig(), nil, nil) }

// A failed write of atelier.toml (a full disk) leaves no partial file
// behind: a retry makes the workspace rather than calling it existing.
func TestCreateWriteFails(t *testing.T) {
	root := env(t)
	write := writeFile
	t.Cleanup(func() { writeFile = write })
	writeFile = func(f *os.File, b []byte) (int, error) {
		n, _ := f.Write(b[:len(b)/2])
		return n, syscall.ENOSPC
	}
	src := srcRepos(t)
	if _, _, err := create(root, "full", Config{Repos: src}); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("create on a full disk: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "full", File)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("partial %s left: %v", File, err)
	}
	writeFile = write
	dir, _, err := create(root, "full", Config{Repos: src})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir); err != nil {
		t.Fatal(err)
	}
}

// TestCreateKilledMidWrite: atl killed while it writes a new workspace's
// atelier.toml (here: half written, then SIGKILL) leaves no atelier.toml,
// neither a partial one (which would not load and make a retry call the
// workspace existing) nor an empty one (which would load as the defaults):
// a retry makes the workspace with its settings.
func TestCreateKilledMidWrite(t *testing.T) {
	if root := os.Getenv("CRASHTEST_WS_ROOT"); root != "" {
		writeFile = func(f *os.File, b []byte) (int, error) {
			f.Write(b[:len(b)/2])
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
		Create(root, "killed", Config{Repos: os.Getenv("CRASHTEST_WS_REPOS")})
		t.Fatal("not killed")
	}
	root := env(t)
	src := srcRepos(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestCreateKilledMidWrite$", "-test.count=1")
	cmd.Env = append(os.Environ(), "CRASHTEST_WS_ROOT="+root, "CRASHTEST_WS_REPOS="+src)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("child not killed: %v\n%s", err, out)
	}
	if _, err := os.Lstat(filepath.Join(root, "killed", File)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s left by the killed write: %v", File, err)
	}
	dir, _, err := create(root, "killed", Config{Repos: src})
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	ws, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if ws.Config.Repos != src {
		t.Fatalf("repos %q", ws.Config.Repos)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, tmpPrefix+"*")); len(left) > 0 {
		t.Fatalf("the killed write's temporary file left: %v", left)
	}
}

// TestCreateWithoutHardLinks: on a file system without hard links,
// atelier.toml is written in place, whole, and a second create is refused.
func TestCreateWithoutHardLinks(t *testing.T) {
	root := env(t)
	l := link
	t.Cleanup(func() { link = l })
	link = func(string, string) error { return &os.LinkError{Op: "link", Err: syscall.EPERM} }
	src := srcRepos(t)
	dir, _, err := create(root, "nolinks", Config{Repos: src})
	if err != nil {
		t.Fatal(err)
	}
	if ws, err := Load(dir); err != nil || ws.Config.Repos != src {
		t.Fatalf("load: %+v, %v", ws, err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, tmpPrefix+"*")); len(left) > 0 {
		t.Fatalf("temporary files left: %v", left)
	}
	if err := (&Plan{Name: "nolinks", Dir: dir}).Write(); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("second write: %v", err)
	}
}

// `atl workspace new --harness`: written by its canonical name, an
// unknown one refused before anything is written.
func TestCreateHarness(t *testing.T) {
	root := env(t)
	dir, _, err := create(root, "h", Config{Repos: srcRepos(t), Harness: "agy"})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s := setting(ws.Settings, "harness"); s.Value != "antigravity" || s.Var != "ATL_HARNESS" || s.Source != FromFile {
		t.Errorf("harness %+v", s)
	}
	if _, err := Prepare(root, "bad", Config{Repos: srcRepos(t), Harness: "gemini"}); err == nil || !strings.Contains(err.Error(), `harness (from --harness): unknown agent harness "gemini"`) {
		t.Errorf("unknown harness: %v", err)
	}
}

// TestSetSettingConcurrent: the TUI may save settings from goroutines
// (its tea.Cmds) while another save or Undo runs: no record in
// $ATL_WORKSPACE_VARS is lost, and (under -race) no data race.
func TestSetSettingConcurrent(t *testing.T) {
	root := env(t)
	dir := mk(t, root, "alpha", "")
	ws, _ := Load(dir)
	a, err := Apply(ws, ByFlag)
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{"ATL_HARNESS", "ATL_TEST_ONE", "ATL_TEST_TWO", "ATL_TEST_THREE"}
	for _, k := range keys {
		t.Setenv(k, "")
	}
	var wg sync.WaitGroup
	for _, k := range keys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := a.SetSetting(k, "v-"+k); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	for _, k := range keys {
		if !AtlSet(k) {
			t.Errorf("%s not recorded: %q", k, os.Getenv(VarsVar))
		}
	}
	a.Undo()
}

// TestCreatePrivateDirs: a new workspace's data, config and state dirs
// (the database, settings and logs) are the user's alone, umask 022 or
// not; tasks, which holds the checkouts, is not.
func TestCreatePrivateDirs(t *testing.T) {
	old := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(old) })
	root := env(t)
	dir, _, err := create(root, "private", Config{Repos: srcRepos(t)})
	if err != nil {
		t.Fatal(err)
	}
	for d, want := range map[string]os.FileMode{"tasks": 0o755, "data": 0o700, "config": 0o700, "state": 0o700} {
		if fi, err := os.Stat(filepath.Join(dir, d)); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want %v", d, fi.Mode(), err, want)
		}
	}
}

// TestSettingTables: the tables naming settings agree with settingDefs:
// Load's Settings are in its order with its variables; getKey and setKey
// take every key, stored under that key in atelier.toml; and envKeys,
// envFillKeys and topKeys name settings, with their variables.
func TestSettingTables(t *testing.T) {
	root := env(t)
	// A distinct value per setting (harness must name one).
	val := func(i int, k string) string {
		if k == "harness" {
			return "claude"
		}
		return "v" + strconv.Itoa(i)
	}
	var c Config
	for i, k := range settingKeys {
		want := val(i, k)
		setKey(&c, k, want)
		if got := getKey(&c, k); got != want {
			t.Errorf("getKey(%s) = %q after setKey %q", k, got, want)
		}
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(c); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if _, err := toml.Decode(buf.String(), &m); err != nil {
		t.Fatal(err)
	}
	for i, k := range settingKeys {
		var v any = m
		for _, part := range strings.Split(k, ".") {
			tbl, _ := v.(map[string]any)
			v = tbl[part]
		}
		if l, ok := v.([]any); ok && len(l) == 1 {
			v = l[0]
		}
		if want := val(i, k); v != want {
			t.Errorf("atelier.toml %s = %v, want %q\n%s", k, v, want, buf.String())
		}
	}

	ws, err := Load(mk(t, root, "alpha", buf.String()))
	if err != nil {
		t.Fatal(err)
	}
	var keys, vars []string
	for _, s := range ws.Settings {
		keys, vars = append(keys, s.Key), append(vars, s.Var)
	}
	if !slices.Equal(keys, settingKeys) || !slices.Equal(vars, settingVars) {
		t.Errorf("Settings keys %v vars %v, want %v %v", keys, vars, settingKeys, settingVars)
	}
	if !slices.Contains(settingVars, ReposVar) || keyVar("repos") != ReposVar || keyVar("nope") != "" {
		t.Errorf("keyVar(repos) = %q, keyVar(nope) = %q", keyVar("repos"), keyVar("nope"))
	}

	for v, k := range envKeys {
		if keyVar(k) != v {
			t.Errorf("envKeys[%s] = %s, whose variable is %q", v, k, keyVar(k))
		}
	}
	for _, k := range envFillKeys {
		if keyVar(k) == "" || envKeys[keyVar(k)] != k {
			t.Errorf("envFillKeys %s: not a setting a box's variables give", k)
		}
	}
	var top []string
	for _, k := range settingKeys {
		if !strings.Contains(k, ".") {
			top = append(top, k)
		}
	}
	if !slices.Equal(topKeys, top) {
		t.Errorf("topKeys = %v, want %v", topKeys, top)
	}
}
