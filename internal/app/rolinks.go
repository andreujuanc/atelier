package app

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"

	"github.com/andreujuanc/atelier/internal/gen"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/nofollow"
)

// roLinksDir, in a task dir, holds a symlink to each of the task's ro
// repos, named after it, for Antigravity sessions: agy takes the first of
// its workspace dirs in sorted order as the dir it runs commands (and its
// hooks) in, and repos commonly sort before tasks (<workspace>/repos,
// ~/repos), so `agy --add-dir <ro repo>` would run its commands in a
// canonical clone. Given the links (agyROPaths) it stays in the task dir,
// which sorts before them. The task container mounts each ro repo at its
// own path, so the links resolve there too, and the ro guard resolves them
// (a write through a link is a write into the repo).
const roLinksDir = gen.ROLinksDir

// agyROPaths are the paths agy gets the task's ro repos at: their links in
// the task dir (syncROLinks), in repo order.
func (a *App) agyROPaths(t *model.Task) []string {
	var out []string
	for _, r := range t.Repos {
		if r.Mode == model.ModeRO {
			out = append(out, filepath.Join(a.Paths.TaskDir(t.Slug), roLinksDir, r.Name))
		}
	}
	return out
}

// syncROLinks makes the task dir's roLinksDir hold exactly a symlink to
// each of t's ro repos (named after it), removing it when there are none.
// The task dir is the task's to write: nothing found there is followed,
// and whatever is in the way (a file, a dir, a symlink elsewhere) is
// replaced.
func (a *App) syncROLinks(t *model.Task) error {
	want := map[string]string{}
	for _, r := range t.Repos {
		if r.Mode == model.ModeRO && r.Name != "" && r.Name != "." && r.Name != ".." && filepath.Base(r.Name) == r.Name {
			want[r.Name] = a.Paths.RepoPath(r.Name)
		}
	}
	taskDir := a.Paths.TaskDir(t.Slug)
	d, err := nofollow.Open(taskDir)
	if err != nil {
		return err
	}
	defer d.Close()
	if len(want) == 0 {
		if _, err := d.Lstat(roLinksDir); errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return d.RemoveAll(roLinksDir)
	}
	if fi, err := d.Lstat(roLinksDir); err == nil && !fi.IsDir() {
		if err := d.Remove(roLinksDir); err != nil {
			return err
		}
	}
	if err := d.MkdirAll(roLinksDir, 0o755); err != nil {
		return err
	}
	// Opened by itself, without following it: the task dir's own path is
	// atl's (its parent is not the task's).
	fd, err := unix.Open(filepath.Join(taskDir, roLinksDir), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return &fs.PathError{Op: "open", Path: filepath.Join(taskDir, roLinksDir), Err: err}
	}
	defer unix.Close(fd)
	links, err := nofollow.Open(filepath.Join(taskDir, roLinksDir))
	if err != nil {
		return err
	}
	defer links.Close()
	names, err := links.ReadDirNames(".")
	if err != nil {
		return err
	}
	for _, n := range names {
		if _, ok := want[n]; !ok {
			if err := links.RemoveAll(n); err != nil {
				return err
			}
		}
	}
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, name := range keys {
		target := want[name]
		if fi, err := links.Lstat(name); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
			if got, err := links.Readlink(name); err == nil && got == target {
				continue
			}
		}
		if err := replaceSymlinkAt(fd, links, name, target); err != nil {
			return fmt.Errorf("link %s to %s: %w", filepath.Join(taskDir, roLinksDir, name), target, err)
		}
	}
	return nil
}

// replaceSymlinkAt replaces name in the dir open at fd (links, the same
// dir) with a symlink to target: one made under a temporary name, renamed
// over what is there; a dir there is removed first (not followed).
func replaceSymlinkAt(fd int, links *nofollow.Dir, name, target string) error {
	tmp := "." + name + ".atl-tmp"
	if err := links.RemoveAll(tmp); err != nil {
		return err
	}
	if err := unix.Symlinkat(target, fd, tmp); err != nil {
		return err
	}
	err := unix.Renameat(fd, tmp, fd, name)
	if errors.Is(err, unix.EISDIR) || errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTDIR) {
		if rerr := links.RemoveAll(name); rerr == nil {
			err = unix.Renameat(fd, tmp, fd, name)
		}
	}
	if err != nil {
		unix.Unlinkat(fd, tmp, 0)
	}
	return err
}

// removeROLinks removes the task dir's roLinksDir when it holds nothing but
// symlinks (what syncROLinks makes); anything else there is left (a
// warning). A missing one is no error.
func removeROLinks(taskDir string) error {
	links, err := nofollow.Open(filepath.Join(taskDir, roLinksDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer links.Close()
	names, err := links.ReadDirNames(".")
	if err != nil {
		return err
	}
	for _, n := range names {
		if fi, err := links.Lstat(n); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			return fmt.Errorf("left %s: it holds more than atl's links to the ro repos", links.Path())
		}
	}
	for _, n := range names {
		if err := links.Remove(n); err != nil {
			return err
		}
	}
	return os.Remove(links.Path())
}

// maxInstructions bounds the instructions file ownsInstructions reads.
const maxInstructions = 1 << 20

// ownsInstructions reports whether atl may rewrite or remove the
// instructions file name in the task dir open at d: CLAUDE.md whenever it
// is there (atelier owns it), another (AGENTS.md) only when atl generated
// it (gen.IsGenerated): a user's own AGENTS.md, in a task that never ran
// Antigravity, is never touched. A missing file is not owned.
func ownsInstructions(d *nofollow.Dir, name string) (bool, error) {
	if name == "CLAUDE.md" {
		_, err := d.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	}
	data, err := d.ReadFile(name, maxInstructions)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, nofollow.ErrSymlink) ||
		errors.Is(err, nofollow.ErrNotRegular) || errors.Is(err, nofollow.ErrTooLarge):
		return false, nil
	case err != nil:
		return false, err
	}
	return gen.IsGenerated(data), nil
}

// rewriteOwnInstructions rewrites every harness's instructions file in
// t's task dir that atl owns (ownsInstructions), CLAUDE.md first; none is
// created.
func (a *App) rewriteOwnInstructions(t *model.Task) error {
	dir := a.Paths.TaskDir(t.Slug)
	d, err := nofollow.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	for _, h := range harness.All() {
		name := h.InstructionsFile()
		own, err := ownsInstructions(d, name)
		if err != nil {
			return err
		}
		if !own {
			continue
		}
		if beforeClaudeMDRewrite != nil && h.Name() == harness.Claude {
			beforeClaudeMDRewrite(dir)
		}
		if err := gen.RewriteInstructions(dir, name, *t, a.repoInfos(t)); err != nil {
			return err
		}
	}
	return nil
}

// refreshAgyRepos brings what Antigravity sessions of t are told about its
// repos up to date after a repo was added: AGENTS.md if atl generated it,
// and the links to the ro repos if there are any (syncROLinks). Failures
// are warnings: the next agy launch writes both again.
func (a *App) refreshAgyRepos(t *model.Task) {
	dir := a.Paths.TaskDir(t.Slug)
	d, err := nofollow.Open(dir)
	if err != nil {
		return
	}
	defer d.Close()
	name := gen.AgentsMD
	if own, err := ownsInstructions(d, name); err == nil && own {
		if err := gen.RewriteInstructions(dir, name, *t, a.repoInfos(t)); err != nil {
			a.warnf("task %s: %s not updated: %v", t.Slug, name, err)
		}
	}
	if _, err := d.Lstat(roLinksDir); err == nil {
		if err := a.syncROLinks(t); err != nil {
			a.warnf("task %s: links to the ro repos not updated: %v", t.Slug, err)
		}
	}
}
