package gitx

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/andreujuanc/atelier/internal/nofollow"
)

// ErrUnregistered is the error for a worktree whose registration in its
// clone is lost: a `git worktree prune` or `git gc` that ran where the
// worktree could not be seen (a task container mounts the clone's .git but
// not the other tasks' worktrees) deleted it while it was not locked. git
// there fails, or acts on the worktree that took the registration's name
// since. RepairWorktree registers it again.
var ErrUnregistered = errors.New("git lost its registration in the clone")

// ErrUnlocked is the error for a worktree with a registration that is not
// locked (CheckWorktreeLock): a prune where the worktree cannot be seen
// would delete it. LockWorktree locks it.
var ErrUnlocked = errors.New("not locked")

// LockWorktree locks the worktree at path of repo with reason, as `git
// worktree lock --reason` does, unless it is locked already: `git worktree
// prune` and `git gc` keep a locked worktree's registration even where
// they cannot see the worktree. A path repo has no registration of is
// left alone, unless it is a worktree (a directory with a .git file)
// whose .git names no registration of it: that is ErrUnregistered. Nothing
// is run, and no symlink is followed. RemoveWorktree and RemoveLeftover
// remove the lock with the registration.
func LockWorktree(repo, path, reason string) error {
	return eachRegistration(repo, path, func(gitDir *nofollow.Dir, path, id string) error {
		// A lock there already (or a registration removed meanwhile) is
		// left as it is.
		err := gitDir.CreateExcl("worktrees/"+id+"/locked", []byte(reason+"\n"), 0o644)
		if err != nil && !errors.Is(err, fs.ErrExist) && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("lock worktree %s: %w", path, err)
		}
		return nil
	})
}

// CheckWorktreeLock is LockWorktree without writing: ErrUnlocked when it
// would lock the worktree at path of repo, ErrUnregistered as there.
func CheckWorktreeLock(repo, path string) error {
	return eachRegistration(repo, path, func(gitDir *nofollow.Dir, path, id string) error {
		_, err := gitDir.Lstat("worktrees/" + id + "/locked")
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("worktree %s: %w", path, ErrUnlocked)
		}
		return err
	})
}

// eachRegistration calls f, until it fails, with repo's git dir, path
// made absolute and each id of the registrations of the worktree at path
// (registrations: ErrUnregistered as there).
func eachRegistration(repo, path string, f func(gitDir *nofollow.Dir, path, id string) error) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("worktree: %w", err)
	}
	gitDir, err := nofollow.Open(filepath.Join(repo, ".git"))
	if err != nil {
		return fmt.Errorf("worktree %s: %w", path, err)
	}
	defer gitDir.Close()
	ids, err := registrations(gitDir, path)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := f(gitDir, path, id); err != nil {
			return err
		}
	}
	return nil
}

// RepairWorktree registers the worktree at path of repo again when git
// lost its registration (ErrUnregistered), and reports whether it did: a
// new registration on branch, locked with reason lock, which the
// worktree's .git then names, in place of any of path that its .git does
// not name. The index is read from branch: the worktree's files are not
// touched, and what was staged is no longer. A branch that is gone, or
// that another worktree has checked out, is refused before anything
// changes.
func RepairWorktree(ctx context.Context, repo, path, branch, lock string) (bool, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return false, fmt.Errorf("repair worktree: %w", err)
	}
	gitDir, err := nofollow.Open(filepath.Join(repo, ".git"))
	if err != nil {
		return false, fmt.Errorf("repair worktree %s: %w", path, err)
	}
	defer gitDir.Close()
	ids, err := registrations(gitDir, path)
	if !errors.Is(err, ErrUnregistered) {
		return false, err
	}
	commit, reftable, err := branchCommit(ctx, repo, "refs/heads/"+branch)
	if err == nil {
		err = checkBranchFree(ctx, repo, path, branch)
	}
	if err == nil {
		err = unregister(gitDir, path, ids)
	}
	if err != nil {
		return false, fmt.Errorf("repair worktree %s: %w", path, err)
	}
	id, err := register(ctx, gitDir, path, branch, reftable)
	if err == nil {
		// The index only: no file of the worktree is read or written.
		_, err = run(ctx, path, "read-tree", commit)
	}
	if err == nil {
		err = gitDir.WriteFile("worktrees/"+id+"/locked", []byte(lock+"\n"), 0o644)
	}
	if err != nil {
		if id != "" {
			gitDir.RemoveAll("worktrees/" + id)
		}
		return false, fmt.Errorf("repair worktree %s: %w", path, err)
	}
	return true, nil
}

// registrations returns the ids of gitDir's registrations of the worktree
// at path (worktreeIDs), or ErrUnregistered when path is a worktree whose
// .git file names none of them.
func registrations(gitDir *nofollow.Dir, path string) ([]string, error) {
	ids, err := worktreeIDs(gitDir, path)
	if err != nil {
		return nil, fmt.Errorf("worktree %s: %w", path, err)
	}
	link, err := gitLink(path)
	if errors.Is(err, fs.ErrNotExist) {
		return ids, nil
	}
	if err != nil {
		return nil, fmt.Errorf("worktree %s: %w", path, err)
	}
	if link == "" || !slices.Contains(ids, filepath.Base(link)) ||
		!samePath(filepath.Dir(link), filepath.Join(gitDir.Path(), "worktrees")) {
		return ids, fmt.Errorf("worktree %s: %w", path, ErrUnregistered)
	}
	return ids, nil
}

// gitLink returns the git dir the .git file of the worktree at path names,
// as git reads it ("" if it names none); an error satisfying
// errors.Is(err, fs.ErrNotExist) when there is no path or no .git in it.
func gitLink(path string) (string, error) {
	wt, err := nofollow.Open(path)
	if err != nil {
		return "", err
	}
	defer wt.Close()
	data, err := wt.ReadFile(".git", 64<<10)
	if err != nil {
		return "", err
	}
	link, ok := strings.CutPrefix(strings.TrimRight(string(data), " \t\n\v\f\r"), "gitdir: ")
	if !ok {
		return "", nil
	}
	if !filepath.IsAbs(link) {
		link = filepath.Join(path, link)
	}
	return filepath.Clean(link), nil
}
