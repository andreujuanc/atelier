package workspace

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// gitRepos makes dir with a git repo named after each of names in it and
// returns dir.
func gitRepos(t *testing.T, dir string, names ...string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if out, err := exec.Command("git", "init", "-q", filepath.Join(dir, n)).CombinedOutput(); err != nil {
			t.Fatalf("git init %s: %v\n%s", n, err, out)
		}
	}
	return dir
}

// TestValidateReposDir: "~" and relative paths made absolute; it must
// exist, be a directory and hold a git repo (plain directories and files
// do not count); not the workspace dir nor in what atl keeps there; each
// refusal is a *ReposError that says why.
func TestValidateReposDir(t *testing.T) {
	root := env(t)
	home := os.Getenv("HOME")
	src := gitRepos(t, filepath.Join(home, "src"), "web", "api")
	if err := os.Mkdir(filepath.Join(src, "notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, in := range []string{"~/src", "src", src + "/", " " + src + " "} {
		abs, found, err := ValidateReposDir("", in)
		if err != nil || abs != src || !slices.Equal(found, []string{"api", "web"}) {
			t.Errorf("ValidateReposDir(%q) = %q %v %v", in, abs, found, err)
		}
	}
	if abs, err := CheckReposDir("", src); err != nil || abs != src {
		t.Errorf("CheckReposDir = %q %v", abs, err)
	}

	ws := filepath.Join(root, "alpha")
	gitRepos(t, filepath.Join(ws, "repos"), "app")
	gitRepos(t, filepath.Join(ws, "tasks"), "fix")
	gitRepos(t, filepath.Join(ws, "run", "x"), "y")
	gitRepos(t, ws, "z")
	if err := os.WriteFile(filepath.Join(home, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(home, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if abs, _, err := ValidateReposDir(ws, filepath.Join(ws, "repos")); err != nil || abs != filepath.Join(ws, "repos") {
		t.Errorf("repos/ in the workspace: %q %v", abs, err)
	}
	for in, want := range map[string]string{
		"":                            "no repos dir given",
		"   ":                         "no repos dir given",
		"~/missing":                   filepath.Join(home, "missing") + " does not exist: give the directory that holds your git repos",
		"file":                        filepath.Join(home, "file") + " is not a directory",
		"empty":                       filepath.Join(home, "empty") + " has no git repos in it",
		filepath.Join(src, "notes"):   "has no git repos in it",
		ws:                            "is the workspace dir, where atl keeps its own files",
		filepath.Join(ws, "tasks"):    "is in the workspace's tasks dir (" + filepath.Join(ws, "tasks") + "), which atl manages",
		filepath.Join(ws, "run", "x"): "is in the workspace's run dir",
	} {
		_, _, err := ValidateReposDir(ws, in)
		var re *ReposError
		if !errors.As(err, &re) || !strings.Contains(err.Error(), want) || re.NotSet {
			t.Errorf("ValidateReposDir(%q) = %v, want %q", in, err, want)
		}
	}
	// Through a symlink to the workspace's tasks dir: refused too.
	link := filepath.Join(home, "link")
	if err := os.Symlink(filepath.Join(ws, "tasks"), link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ValidateReposDir(ws, link); err == nil || !strings.Contains(err.Error(), "tasks dir") {
		t.Errorf("a link to tasks/: %v", err)
	}
	// $ATL_TASKS elsewhere: refused as well.
	t.Setenv("ATL_TASKS", src)
	if _, _, err := ValidateReposDir("", src); err == nil || !strings.Contains(err.Error(), "$ATL_TASKS") {
		t.Errorf("in $ATL_TASKS: %v", err)
	}
}

// TestCheckRepos: atl's startup check reads $ATL_REPOS: unset, it says
// where to set it; not usable, why and where it comes from.
func TestCheckRepos(t *testing.T) {
	root := env(t)
	ws := mk(t, root, "alpha", "")
	err := CheckRepos(ws)
	var re *ReposError
	if !errors.As(err, &re) || !re.NotSet || err.Error() != "repos dir not set: set repos in "+filepath.Join(ws, File)+" or $ATL_REPOS" {
		t.Errorf("unset: %v", err)
	}
	src := gitRepos(t, filepath.Join(root, "src"), "api")
	t.Setenv(ReposVar, src)
	if err := CheckRepos(ws); err != nil {
		t.Errorf("set: %v", err)
	}
	t.Setenv(ReposVar, filepath.Join(root, "nope"))
	if err := CheckRepos(ws); err == nil || !strings.HasPrefix(err.Error(), "repos dir ($ATL_REPOS, which overrides repos in "+filepath.Join(ws, File)+"): ") {
		t.Errorf("from the environment: %v", err)
	}
	// Set by atl from atelier.toml: the file is to fix.
	// (Apply records it in $ATL_WORKSPACE_VARS; set here as it does.)
	nope := filepath.Join(ws, "nope")
	t.Setenv(ReposVar, nope)
	t.Setenv(VarsVar, ReposVar+"="+valueHash(nope))
	if err := CheckRepos(ws); err == nil || !strings.HasPrefix(err.Error(), "repos dir (repos in "+filepath.Join(ws, File)+"): "+filepath.Join(ws, "nope")+" does not exist") {
		t.Errorf("from atelier.toml: %v", err)
	}
}

// TestSetRepos: SetRepos adds repos (below the header), or replaces its
// value keeping the comment; the rest stays.
func TestSetRepos(t *testing.T) {
	root := env(t)
	ws := mk(t, root, "alpha", "# atelier workspace alpha\nharness = \"claude\"\n")
	if err := SetRepos(ws, "/srv/src"); err != nil {
		t.Fatal(err)
	}
	read := func() string {
		data, err := os.ReadFile(filepath.Join(ws, File))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if got, want := read(), "# atelier workspace alpha\nrepos = \"/srv/src\"\nharness = \"claude\"\n"; got != want {
		t.Errorf("added:\n%s\nwant:\n%s", got, want)
	}
	if err := os.WriteFile(filepath.Join(ws, File), []byte("repos = 'old' # mine\n[sandbox]\nimage = \"x\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SetRepos(ws, "/srv/new \"q\""); err != nil {
		t.Fatal(err)
	}
	if got, want := read(), "repos = \"/srv/new \\\"q\\\"\" # mine\n[sandbox]\nimage = \"x\"\n"; got != want {
		t.Errorf("replaced:\n%s\nwant:\n%s", got, want)
	}
	if c, err := ReadConfig(ws); err != nil || c.Repos != "/srv/new \"q\"" {
		t.Errorf("read back %q %v", c.Repos, err)
	}
	if err := SetKey(ws, "sandbox.image", "y"); err == nil {
		t.Error("SetKey of a table's key accepted")
	}
	if err := SetRepos(ws, ""); err == nil {
		t.Error("SetRepos with no path accepted")
	}
}

// TestSetReposControlChars: SetRepos writes a path holding control
// characters with TOML escapes (not Go's \a, \v or \xNN, which TOML has
// not), so it reads back; a path that is not UTF-8 is refused up front.
func TestSetReposControlChars(t *testing.T) {
	root := env(t)
	ws := mk(t, root, "alpha", "# atelier workspace alpha\n")
	for _, p := range []string{"/srv/a\x01b", "/srv/a\x07b", "/srv/a\x0bb", "/srv/a\x1bb", "/srv/a\x7fb", "/srv/a\tb\u00adé"} {
		if err := SetRepos(ws, p); err != nil {
			t.Errorf("SetRepos(%q): %v", p, err)
			continue
		}
		if c, err := ReadConfig(ws); err != nil || c.Repos != p {
			t.Errorf("SetRepos(%q) read back %q %v", p, c.Repos, err)
		}
	}
	if err := SetRepos(ws, "/srv/a\xffb"); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Errorf("SetRepos of a path that is not UTF-8: %v, want a UTF-8 error", err)
	}
}

// srcRepos makes ~/src with a git repo "api" in it and returns it: a
// usable repos dir.
func srcRepos(t *testing.T) string {
	t.Helper()
	return gitRepos(t, filepath.Join(os.Getenv("HOME"), "src"), "api")
}
