package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/andreujuanc/atelier/internal/gitx"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/textutil"
)

// Diff writes, for each rw repo of the task in order, a header
// `==> <repo> (<branch> vs <base_commit[:8]>)`, `git diff <base_commit>`
// (committed and uncommitted changes to tracked files, with ANSI colour if
// color) and the untracked files as `?? <path>` lines, the path quoted like
// git when needed (see quotePath). A missing worktree is reported under its
// header. Write errors (e.g. EPIPE when the pager
// quits) are returned as is; git errors are returned after all repos have
// been shown.
func (a *App) Diff(ctx context.Context, ref string, w io.Writer, color bool) error {
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return err
	}
	var errs []error
	n := 0
	for _, r := range t.Repos {
		if r.Mode != model.ModeRW {
			continue
		}
		if n > 0 {
			if _, err := fmt.Fprintln(w); err != nil {
				return err
			}
		}
		n++
		if _, err := fmt.Fprintf(w, "==> %s (%s vs %s)\n", r.Name, t.Branch, textutil.ShortSHA(r.BaseCommit)); err != nil {
			return err
		}
		wt, err := a.checkWorktree(ctx, t, r) // a check, not a guarantee: the task can still swap it afterwards
		if errors.Is(err, os.ErrNotExist) {
			if _, err := fmt.Fprintln(w, "(worktree missing)"); err != nil {
				return err
			}
			continue
		} else if err != nil {
			errs = append(errs, fmt.Errorf("repo %s: %w", r.Name, err))
			continue
		}
		if err := gitx.Diff(ctx, wt, r.BaseCommit, color, w, a.Paths.RunRoot()); err != nil {
			errs = append(errs, fmt.Errorf("repo %s: %w", r.Name, a.noteRefusal(ctx, r.Name, "git diff", err)))
			continue
		}
		untracked, err := gitx.Untracked(ctx, wt)
		if err != nil {
			errs = append(errs, fmt.Errorf("repo %s: %w", r.Name, err))
			continue
		}
		for _, p := range untracked {
			if _, err := fmt.Fprintf(w, "?? %s\n", quotePath(p)); err != nil {
				return err
			}
		}
	}
	if n == 0 {
		if _, err := fmt.Fprintln(w, "no rw repos"); err != nil {
			return err
		}
	}
	return errors.Join(errs...)
}

// quotePath returns p double-quoted with Go escapes (like git's C-style path
// quoting) when it holds a control character, '"', '\\', another
// non-printable rune or invalid UTF-8, so a file name the task chose cannot
// send escape sequences to the terminal or fake output lines. Other names,
// spaces included, are returned as is.
func quotePath(p string) string {
	if strings.ContainsFunc(p, func(r rune) bool {
		return r == '"' || r == '\\' || r == utf8.RuneError || !unicode.IsPrint(r)
	}) {
		return strconv.Quote(p)
	}
	return p
}
