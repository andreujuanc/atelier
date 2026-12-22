package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/andreujuanc/atelier/internal/atomicfile"
	"github.com/andreujuanc/atelier/internal/gitx"
	"github.com/andreujuanc/atelier/internal/model"
)

// originPin is what a pin file (config.Paths.OriginPin) holds: origin's
// URLs, as {"urls": [...], "push_urls": [...]}; or, for a repo that had no
// origin when atl pinned it, {"none": true} (None), and no URL.
type originPin struct {
	gitx.Origin
	None bool `json:"none,omitempty"`
}

func (p originPin) valid() bool {
	if p.None {
		return len(p.URLs) == 0 && len(p.PushURLs) == 0
	}
	return p.Origin.Valid()
}

// pinOrigin returns repo name's pinned origin (see config.Paths.OriginPin),
// pinning it first if it has none: origin's URLs as the config of the repo
// at dir says them now (before any url.<base>.insteadOf rule: the user's
// own rules apply when it is used). ok is false when the repo has no
// origin: pinned as having none, or, with no pin, none in its config. With
// rw (the repo is, or is becoming, rw in a task) such a repo is pinned as
// having none: an origin its config gets later, which a task can write, is
// refused (originAppearedError) until the user accepts it with `atl repo
// pin`.
//
// This is trust on first use. atl never clones a repo, so the first moment
// it can look is when a task needs it: ensureContainer pins every repo of a
// task before the task's container starts, so before any sandboxed agent
// of that task can touch the repo's config. The pin is per repo, as clones
// are shared between tasks: a later task never inherits a URL an earlier
// task wrote. atl never rewrites it on its own; `atl repo pin` accepts the
// config's URL (RepinOrigin).
func (a *App) pinOrigin(ctx context.Context, name, dir string, rw bool) (o gitx.Origin, ok bool, err error) {
	pin, had, err := a.loadPin(name)
	if err != nil {
		return o, false, err
	}
	if had && !pin.None {
		return pin.Origin, true, nil
	}
	now, cur, err := gitx.CurrentOrigin(ctx, dir)
	switch {
	case err != nil:
		return o, false, err
	case had && cur:
		return o, false, &originAppearedError{Name: name, Now: now}
	case had:
		return o, false, nil
	case cur:
		return now, true, a.writePin(name, originPin{Origin: now})
	case rw:
		return o, false, a.writePin(name, originPin{None: true})
	}
	return o, false, nil
}

// originAppearedError is the error for repo Name, pinned as having no
// origin, whose config has origin Now: a task may have written it, so atl
// neither uses nor pins it until the user accepts it (`atl repo pin`).
type originAppearedError struct {
	Name string
	Now  gitx.Origin
}

func (e *originAppearedError) Error() string {
	return fmt.Sprintf("repo %s: its config now has origin %s, but atl pinned it as having none; run `atl repo pin %s` on the host to accept it",
		e.Name, e.Now, e.Name)
}

// loadPin reads repo name's pin; ok is false when it has none. A pin file
// from before pins of no origin ({"urls": ...}) reads as it always did.
func (a *App) loadPin(name string) (p originPin, ok bool, err error) {
	path := a.Paths.OriginPin(name)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return p, false, nil
	}
	if err != nil {
		return p, false, err
	}
	if err := json.Unmarshal(data, &p); err != nil || !p.valid() {
		return originPin{}, false, fmt.Errorf("origin pin %s is damaged; run `atl repo pin %s` to pin the repo's current origin", path, name)
	}
	return p, true, nil
}

func (a *App) writePin(name string, p originPin) error {
	path := a.Paths.OriginPin(name)
	var v any = p.Origin // as pins always were
	if p.None {
		v = struct {
			None bool `json:"none"`
		}{true}
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := atomicfile.Write(path, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("pin origin: %w", err)
	}
	return nil
}

// RepinOrigin pins repo name's origin anew, from what the config of its
// canonical clone says now, and returns the old pin (had is false if there
// was none; the zero Origin, which prints as "none", if it was pinned as
// having no origin) and the new one. It is how the user accepts a changed
// origin, or the first origin of a repo pinned as having none; only where
// atl runs, never from a task container.
func (a *App) RepinOrigin(ctx context.Context, name string) (old gitx.Origin, had bool, now gitx.Origin, err error) {
	if err := outsideSandbox("pin a repo's origin"); err != nil {
		return old, false, now, err
	}
	if name, _, err = validRepoArg(name, model.ModeRW); err != nil {
		return old, false, now, err
	}
	dir := a.Paths.RepoPath(name)
	if err := checkRepo(ctx, name, dir); err != nil {
		return old, false, now, err
	}
	pin, had, err := a.loadPin(name)
	if err != nil {
		had = false // damaged: replaced
	}
	old = pin.Origin
	now, ok, err := gitx.CurrentOrigin(ctx, dir)
	if err != nil {
		return old, had, now, fmt.Errorf("repo %s: %w", name, err)
	}
	if !ok {
		return old, had, now, fmt.Errorf("repo %s has no origin URL (remote.origin.url)", name)
	}
	if err := a.writePin(name, originPin{Origin: now}); err != nil {
		return old, had, now, fmt.Errorf("repo %s: %w", name, err)
	}
	return old, had, now, nil
}

// noOriginError is the error of a push, fetch or other operation (what) that
// needs repo name's origin when it has none; pinned, when atl pinned it as
// having none (so the origin added must then be accepted).
func noOriginError(name, what string, pinned bool) error {
	if pinned {
		return fmt.Errorf("repo %s has no origin remote; add one (git remote add origin <url>) to %s, then run `atl repo pin %s` on the host",
			name, what, name)
	}
	return fmt.Errorf("repo %s has no origin remote; add one (git remote add origin <url>) to %s", name, what)
}

// remoteOrigin is the origin to push to or fetch from (what: "push",
// "fetch", ...; for the error when there is none) for repo name at dir: its
// pin, pinned now if it has none. When the repo's config says something
// else now, the pin wins and a warning on out says so; a repo pinned as
// having no origin whose config has one now is refused (see pinOrigin).
func (a *App) remoteOrigin(ctx context.Context, name, dir, what string, out io.Writer) (gitx.Origin, error) {
	pin, ok, err := a.pinOrigin(ctx, name, dir, false)
	if err != nil {
		return pin, err
	}
	if !ok {
		return pin, noOriginError(name, what, fileExists(a.Paths.OriginPin(name)))
	}
	now, ok, err := gitx.CurrentOrigin(ctx, dir)
	if err != nil {
		return pin, err
	}
	if !now.Equal(pin) {
		says := "no origin"
		if ok {
			says = now.String()
		}
		if out == nil {
			out = io.Discard
		}
		fmt.Fprintf(out, "warning: repo %s: its config now has origin %s; using the pinned %s (run `atl repo pin %s` to accept the config's)\n",
			name, says, pin, name)
	}
	return pin, nil
}

// pinOrigins pins the origin of each repo of t that has no pin yet: an rw
// repo with no origin as having none (see pinOrigin).
func (a *App) pinOrigins(ctx context.Context, t *model.Task) error {
	for _, r := range t.Repos {
		dir := a.Paths.RepoPath(r.Name)
		if fileExists(a.Paths.OriginPin(r.Name)) {
			continue
		}
		if !gitx.IsRepo(ctx, dir) {
			if err := ctx.Err(); err != nil { // git was stopped: dir may be a repo
				return fmt.Errorf("repo %s: %w", r.Name, err)
			}
			continue
		}
		if _, _, err := a.pinOrigin(ctx, r.Name, dir, r.Mode == model.ModeRW); err != nil {
			return fmt.Errorf("repo %s: %w", r.Name, err)
		}
	}
	return nil
}

// fetchBase is atl's own fetch of repo name's canonical clone at dir
// before it branches from it, and the branch and commit to start from under
// the task base choice base, as the pinned origin has them now
// (gitx.FetchBase; BaseAuto, BaseDefault and a named branch as in
// resolveBase): the pinned, guarded fetch of `atl fetch`, with the
// sandbox on or off (a task may have written the clone's config
// either way, and the plan is for the sandbox to be the only mode).
func (a *App) fetchBase(ctx context.Context, name, dir, base string) (branch, commit string, err error) {
	o, err := a.remoteOrigin(ctx, name, dir, "fetch", a.out(ctx))
	if err == nil {
		switch base {
		case model.BaseAuto:
			branch, commit, err = gitx.FetchBase(ctx, dir, o, gitx.IntegrationBranches, true)
		case model.BaseDefault:
			branch, commit, err = gitx.FetchBase(ctx, dir, o, nil, true)
		default:
			branch, commit, err = gitx.FetchBase(ctx, dir, o, []string{base}, false)
		}
	}
	return branch, commit, a.noteRefusal(ctx, name, "git fetch", err)
}

// addWorktree is gitx.AddWorktree for repo name (canonical clone at repo),
// with its pinned origin.
func (a *App) addWorktree(ctx context.Context, name, repo, wt, branch, start, lock string) error {
	o, _, err := a.pinOrigin(ctx, name, repo, true)
	if err == nil {
		err = gitx.AddWorktree(ctx, repo, wt, branch, start, o, lock, a.Paths.RunRoot())
	}
	return a.noteRefusal(ctx, name, "git worktree add", err)
}

// addBranchWorktree is gitx.AddBranchWorktree for repo name (canonical
// clone at repo), with its pinned origin.
func (a *App) addBranchWorktree(ctx context.Context, name, repo, wt, branch, lock string) error {
	o, _, err := a.pinOrigin(ctx, name, repo, true)
	if err == nil {
		err = gitx.AddBranchWorktree(ctx, repo, wt, branch, o, lock, a.Paths.RunRoot())
	}
	return a.noteRefusal(ctx, name, "git worktree add", err)
}

// noteRefusal makes sure the user hears of a git command atl refused to run
// (err is a *gitx.RefusedError: a setting in the repo's own config would
// have made git run a program or go elsewhere): a warning on Out, and a
// line in Paths.RefusalLog, which no task container sees. It returns err.
func (a *App) noteRefusal(ctx context.Context, repo, what string, err error) error {
	var re *gitx.RefusedError
	if !errors.As(err, &re) {
		return err
	}
	log := a.Paths.RefusalLog()
	a.warnf(ctx, "repo %s: atl did not run %s: %s; `atl doctor` lists such settings (logged in %s)", repo, what, re.Hazard, log)
	line := fmt.Sprintf("%s repo %s: refused %s in %s: %s\n", a.now().UTC().Format(time.RFC3339), repo, what, re.Dir, re.Hazard)
	if err := a.Paths.EnsureStateDir(); err == nil {
		if f, err := os.OpenFile(log, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600); err == nil {
			_, _ = f.WriteString(line)
			_ = f.Close()
		}
	}
	return err
}

// originless reports whether rw repo name (canonical clone at dir) has no
// origin, pinning it first (pinOrigin, rw): it is pinned as having none, or
// has no pin and no origin in its config (and is now pinned as having
// none). Such a repo's tasks branch from its local branches (see
// resolveLocalBase). A repo pinned with an origin is never originless,
// whatever its config says now: its origin was taken away after atl pinned
// it (by a task, perhaps), and atl keeps going by the pin there (and fails
// where the clone's refs of origin are needed: resolveBase). One pinned as having none whose config
// has an origin now is an error (originAppearedError), as are a damaged pin
// and git's errors; each error names the repo.
func (a *App) originless(ctx context.Context, name, dir string) (bool, error) {
	_, ok, err := a.pinOrigin(ctx, name, dir, true)
	var appeared *originAppearedError
	if errors.As(err, &appeared) {
		return false, err
	}
	if err != nil {
		return false, fmt.Errorf("repo %s: %w", name, err)
	}
	return !ok, nil
}
