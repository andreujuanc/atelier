package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/gen"
	"github.com/andreujuanc/atelier/internal/gitx"
)

// ReposVar is the environment variable of the repos setting: the
// directory that holds the user's git repos (the canonical clones). It
// has no default: atl refuses to run until it is set (CheckRepos), in the
// workspace's atelier.toml (repos) or the environment.
const ReposVar = "ATL_REPOS"

// ReposError says why a repos dir is not usable, or that none is set.
type ReposError struct {
	Path   string // the directory, absolute ("" when none is set)
	NotSet bool   // none is set (not one that is not usable)
	Msg    string
}

func (e *ReposError) Error() string { return e.Msg }

// ValidateReposDir checks path as the repos dir of the workspace in wsDir
// ("" for none): with "~" expanded and made absolute (relative to the
// current directory), it must be an existing, readable directory with at
// least one git repo directly in it (gitx.ReposIn, as `atl repo ls` and the
// TUI's repo picker find them), and not the workspace dir itself nor in
// one of the directories atl keeps there (tasks, data, config, state, run)
// or in $ATL_TASKS. It returns the absolute path and the names of the
// repos found, sorted; the error, a *ReposError, says what is wrong and
// what to give instead.
func ValidateReposDir(wsDir, path string) (string, []string, error) {
	return validateRepos(wsDir, path, false)
}

// CheckReposDir is ValidateReposDir stopping at the first repo found: for
// the check atl makes each time it starts, where one is enough.
func CheckReposDir(wsDir, path string) (string, error) {
	abs, _, err := validateRepos(wsDir, path, true)
	return abs, err
}

// what a repos dir must be, said after each refusal.
const reposWant = "give the directory that holds your git repos (each repo a subdirectory of it)"

func validateRepos(wsDir, path string, first bool) (string, []string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", nil, &ReposError{Msg: "no repos dir given: " + reposWant}
	}
	home, _ := os.UserHomeDir()
	abs, err := filepath.Abs(config.ExpandHome(path, home))
	if err != nil {
		return "", nil, &ReposError{Msg: fmt.Sprintf("repos dir %q: %v", path, err)}
	}
	bad := func(format string, a ...any) (string, []string, error) {
		return "", nil, &ReposError{Path: abs, Msg: fmt.Sprintf(format, a...)}
	}
	fi, err := os.Stat(abs)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return bad("%s does not exist: %s", abs, reposWant)
	case errors.Is(err, fs.ErrPermission):
		return bad("cannot read %s (permission denied): give a directory you can read", abs)
	case err != nil:
		return bad("%s: %v", abs, err)
	case !fi.IsDir():
		return bad("%s is not a directory: %s", abs, reposWant)
	}
	if what, dir := ownDir(wsDir, abs); what != "" {
		if what == "the workspace dir" {
			return bad("%s is the workspace dir, where atl keeps its own files: %s", abs, reposWant)
		}
		return bad("%s is in %s (%s), which atl manages: %s", abs, what, dir, reposWant)
	}
	repos, err := gitx.ReposIn(context.Background(), abs, gen.IsRepoName, first)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return bad("cannot read %s (permission denied): give a directory you can read", abs)
		}
		return bad("cannot read %s: %v", abs, err)
	}
	if len(repos) == 0 {
		return bad("%s has no git repos in it: clone your repos into it (%s/<repo>), or give the directory that holds them", abs, abs)
	}
	return abs, repos, nil
}

// ownDir reports whether dir (absolute) is the workspace dir wsDir ("":
// none) or in one of the directories atl keeps there (or in $ATL_TASKS):
// what that is ("" when not) and its path. Paths are compared as given
// and with symlinks resolved.
func ownDir(wsDir, dir string) (what, at string) {
	forms := func(p string) []string {
		out := []string{filepath.Clean(p)}
		if r, err := filepath.EvalSymlinks(p); err == nil && r != out[0] {
			out = append(out, r)
		}
		return out
	}
	type own struct{ what, dir string }
	var owns []own
	if wsDir != "" {
		ws := config.Paths{Workspace: wsDir}
		for _, d := range []string{"tasks", "data", "config", "state"} {
			owns = append(owns, own{"the workspace's " + d + " dir", filepath.Join(wsDir, d)})
		}
		owns = append(owns, own{"the workspace's run dir", ws.RunRoot()})
	}
	if t := os.Getenv("ATL_TASKS"); t != "" && filepath.IsAbs(t) {
		owns = append(owns, own{"the tasks dir ($ATL_TASKS)", t})
	}
	ds := forms(dir)
	if wsDir != "" {
		for _, w := range forms(wsDir) {
			for _, d := range ds {
				if d == w {
					return "the workspace dir", wsDir
				}
			}
		}
	}
	for _, o := range owns {
		for _, od := range forms(o.dir) {
			for _, d := range ds {
				if _, ok := inside(od, d); ok {
					return o.what, o.dir
				}
			}
		}
	}
	return "", ""
}

// CheckRepos checks the repos dir in effect ($ATL_REPOS, as Apply set it
// from the workspace in wsDir or the user set it) the way atl does each
// time it starts (CheckReposDir): a *ReposError when none is set or it is
// not usable, saying where to set or fix it.
func CheckRepos(wsDir string) error {
	path := os.Getenv(ReposVar)
	if strings.TrimSpace(path) == "" {
		return &ReposError{NotSet: true, Msg: "repos dir not set: set repos in " + tomlPath(wsDir) + " or $" + ReposVar}
	}
	_, err := CheckReposDir(wsDir, path)
	var re *ReposError
	if !errors.As(err, &re) {
		return err
	}
	from := "repos in " + tomlPath(wsDir)
	if UserEnv(ReposVar) != "" {
		from = "$" + ReposVar + ", which overrides repos in " + tomlPath(wsDir)
	}
	return &ReposError{Path: re.Path, Msg: "repos dir (" + from + "): " + re.Msg}
}

// tomlPath is the workspace in wsDir's atelier.toml, for a message.
func tomlPath(wsDir string) string {
	if wsDir == "" {
		return "the workspace's " + File
	}
	return filepath.Join(wsDir, File)
}

// SetRepos sets repos = path (absolute, as ValidateReposDir returns it) in
// dir's atelier.toml, keeping the rest of the file (see SetKey).
func SetRepos(dir, path string) error { return SetKey(dir, "repos", path) }
