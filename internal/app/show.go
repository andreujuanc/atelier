package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/andreujuanc/atelier/internal/gitx"
	"github.com/andreujuanc/atelier/internal/model"
)

// TaskDetail is everything known about one task (atl show): the task, its
// repos with git state, its sessions and its notes.
type TaskDetail struct {
	Task     model.Task
	TaskDir  string
	Repos    []RepoDetail
	Sessions []model.Session // created_at asc
	Notes    string          // the task's notes text ("" if none)
	// SessionTitles maps a session id to its conversation title, read from
	// its transcript (an Antigravity session's: its conversation's, see
	// sessionTranscriptInfo): the harness's title, else the first user prompt.
	// Sessions without one (no or unreadable transcript) are absent.
	SessionTitles map[int64]string
}

// RepoDetail is the git state of one repo of a task. For rw repos it
// describes the task worktree; for ro repos the canonical clone (Ahead,
// Unpushed and Pushed are then always zero).
type RepoDetail struct {
	Name string
	Mode model.Mode
	Path string // worktree (rw) or canonical repo (ro)
	// BaseBranch is the origin branch the task branch started from (rw;
	// "" for ro).
	BaseBranch string
	// BaseLocal: the repo had no origin; BaseBranch is a local branch.
	BaseLocal bool
	Dirty     bool
	// Ahead is the number of commits on HEAD not in the task's base commit (rw).
	Ahead int
	// LastCommit is HEAD's commit; nil if it could not be read.
	LastCommit *Commit
	// Pushed: the local remote-tracking ref refs/remotes/origin/<branch>
	// exists, i.e. the branch was pushed (as of the last fetch/push; no
	// network is used). rw only.
	Pushed bool
	// Unpushed is the number of commits on the worktree's HEAD not in
	// refs/remotes/origin/<branch> when Pushed, else equal to Ahead (rw;
	// zero when the worktree is missing).
	Unpushed int
	// Err is "missing" if the repo directory is gone (closed tasks have
	// their worktrees removed), else the first git error, or "".
	Err string
}

// Commit identifies a commit.
type Commit struct {
	SHA     string
	Subject string
	Date    time.Time // committer date
}

// Show returns the full detail of a task. Git problems in one repo are
// reported in that repo's Err; only lookup and database errors fail.
func (a *App) Show(ctx context.Context, ref string) (*TaskDetail, error) {
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return nil, err
	}
	sessions, err := a.Store.ListSessions(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	notes, err := a.Store.GetNotes(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	d := &TaskDetail{Task: *t, TaskDir: a.Paths.TaskDir(t.Slug), Sessions: sessions, Notes: notes,
		Repos: make([]RepoDetail, 0, len(t.Repos))}
	for _, r := range t.Repos {
		d.Repos = append(d.Repos, a.repoDetail(ctx, t, r))
	}
	d.SessionTitles = map[int64]string{}
	for _, s := range sessions {
		if info, err := a.sessionTranscriptInfo(t, s); err == nil {
			if title := info.Title; title != "" {
				d.SessionTitles[s.ID] = title
			} else if info.FirstPrompt != "" {
				d.SessionTitles[s.ID] = info.FirstPrompt
			}
		}
	}
	return d, nil
}

func (a *App) repoDetail(ctx context.Context, t *model.Task, r model.TaskRepo) RepoDetail {
	rd := RepoDetail{Name: r.Name, Mode: r.Mode, Path: a.RepoPathFor(t, r), BaseBranch: r.BaseBranch, BaseLocal: r.BaseLocal}
	var errs []string
	note := func(err error) {
		if err != nil {
			errs = append(errs, firstLineOf(err.Error()))
		}
	}
	if r.Mode == model.ModeRW {
		// Refs are shared by all worktrees of a repo: ask the canonical
		// clone, so a closed task (worktree removed) still answers.
		pushed, err := gitx.RefExists(ctx, a.Paths.RepoPath(r.Name), "refs/remotes/origin/"+t.Branch)
		rd.Pushed = pushed
		note(err)
	}
	_, err := a.repoDir(ctx, t, r)
	if err == nil && r.Mode == model.ModeRO {
		_, err = os.Stat(rd.Path)
	}
	if errors.Is(err, os.ErrNotExist) {
		rd.Err = "missing"
		return rd
	} else if err != nil {
		rd.Err = firstLineOf(err.Error())
		return rd
	}
	rd.Dirty, err = gitx.IsDirty(ctx, rd.Path)
	note(err)
	if sha, subject, when, err := gitx.LastCommit(ctx, rd.Path); err == nil {
		rd.LastCommit = &Commit{SHA: sha, Subject: subject, Date: when}
	} else {
		note(err)
	}
	if r.Mode == model.ModeRW && r.BaseCommit != "" {
		rd.Ahead, err = gitx.CommitsAhead(ctx, rd.Path, r.BaseCommit)
		note(err)
	}
	if r.Mode == model.ModeRW {
		rd.Unpushed = rd.Ahead
		if rd.Pushed {
			rd.Unpushed, err = gitx.CommitsAhead(ctx, rd.Path, "refs/remotes/origin/"+t.Branch)
			note(err)
		}
	}
	if len(errs) > 0 {
		rd.Err = errs[0]
	}
	return rd
}

func firstLineOf(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// AppendNote appends the line "- YYYY-MM-DD [author] body" to a task's
// notes (open or closed) and returns it. The body is sanitised and trimmed
// and must not be empty; model.ValidAuthor must accept author ("" means
// user).
func (a *App) AppendNote(ctx context.Context, ref, body, author string) (string, error) {
	body = strings.TrimSpace(model.SanitizeNotes(body))
	if body == "" {
		return "", errors.New("note is empty")
	}
	if author == "" {
		author = model.AuthorUser
	}
	if !model.ValidAuthor(author) {
		return "", fmt.Errorf("invalid note author %q (want user, assistant or agent)", author)
	}
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return "", err
	}
	return a.Store.AppendNote(ctx, t.ID, author, body)
}

// Notes returns a task's notes text ("" if none).
func (a *App) Notes(ctx context.Context, ref string) (*model.Task, string, error) {
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return nil, "", err
	}
	text, err := a.Store.GetNotes(ctx, t.ID)
	if err != nil {
		return nil, "", err
	}
	return t, text, nil
}

// SetNotes replaces a task's notes with text if they are still base, the
// text the edit started from (compare-and-set); else it fails with a
// *model.NotesConflictError holding the current text. It returns the text
// as stored (model.SanitizeNotes). The write is the user's (the TUI editor).
func (a *App) SetNotes(ctx context.Context, ref, text, base string) (string, error) {
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return "", err
	}
	return a.Store.SetNotes(ctx, t.ID, model.AuthorUser, text, base)
}

// ReplaceNotes replaces a task's notes with text unconditionally ("" clears
// them) and returns the text as stored. The write is the user's (atl notes
// on the host).
func (a *App) ReplaceNotes(ctx context.Context, ref, text string) (string, error) {
	return a.ReplaceNotesAs(ctx, ref, model.AuthorUser, text)
}

// ReplaceNotesAs is ReplaceNotes written by author (atl notes --set from a
// task session on the host: an agent's).
func (a *App) ReplaceNotesAs(ctx context.Context, ref, author, text string) (string, error) {
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return "", err
	}
	return a.Store.ReplaceNotes(ctx, t.ID, author, text)
}

// NotesHistory is the file that keeps, for task slug, the notes the
// assistant replaced or cleared (ReplaceNotesKept): in the state dir, which
// no container sees.
func (a *App) NotesHistory(slug string) string {
	return filepath.Join(a.Paths.StateDir, "notes-history", slug+".md")
}

// ReplaceNotesKept is ReplaceNotes for the assistant's gate (atl notes
// --set or --clear run for the assistant): the notes it replaces are first
// appended, under a dated heading, to NotesHistory, and are then replaced
// only if they are still those (a compare-and-set, retried a few times), so
// the user's text is never lost, whatever the assistant's container asked
// for. If they cannot be kept, nothing changes. Notes that text would leave
// as they are (or would refuse: too large), or that the try before already
// kept (the same version again after a lost compare-and-set), are not kept
// (again); a try that loses the compare-and-set may still have kept a version
// that another writer, not the assistant, replaced. The write is the
// assistant's.
func (a *App) ReplaceNotesKept(ctx context.Context, ref, text string) (string, error) {
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return "", err
	}
	want := model.SanitizeNotes(text) // the notes as SetNotes stores them
	if len(want) > model.MaxNotesLen {
		return "", model.NotesTooLarge(len(want))
	}
	kept := ""
	for i := 0; ; i++ {
		prev, err := a.Store.GetNotes(ctx, t.ID)
		if err != nil {
			return "", err
		}
		if prev != want && prev != kept {
			if err := a.keepNotes(t.Slug, prev); err != nil {
				return "", fmt.Errorf("task %s: keep its notes before they are replaced: %w", t.Slug, err)
			}
			kept = prev
		}
		out, err := a.Store.SetNotes(ctx, t.ID, model.AuthorAssistant, text, prev)
		if errors.Is(err, model.ErrNotesConflict) && i < 3 {
			continue
		}
		return out, err
	}
}

// maxNotesHistory caps a task's NotesHistory: the oldest entries go first.
const maxNotesHistory = 1 << 20

// notesEntry finds where each NotesHistory entry starts: its heading line.
var notesEntry = regexp.MustCompile(`(?m)^## \d{4}-\d\d-\d\dT\S+ — before the assistant replaced or cleared them$`)

// keepNotes appends notes ("" is nothing to keep) to slug's NotesHistory,
// dropping the oldest entries when the file would be over maxNotesHistory.
// The new history is written to a temp file renamed over the old one, so a
// crash or a failed write leaves the old history whole; writers take turns
// under a lock file beside it (<slug>.md.lock: not the history itself, whose
// inode each rename replaces).
func (a *App) keepNotes(slug, notes string) error {
	if notes == "" {
		return nil
	}
	path := a.NotesHistory(slug)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if fi, err := lock.Stat(); err != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("%s.lock is not a regular file", path)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	var old []byte
	var start int64 // where old starts in the file
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", path)
		}
		start = max(0, fi.Size()-maxNotesHistory)
		old = make([]byte, fi.Size()-start)
		n, err := f.ReadAt(old, start)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		old = old[:n]
	}
	entry := "## " + a.now().Format(time.RFC3339) + " — before the assistant replaced or cleared them\n\n" + strings.TrimRight(notes, "\n") + "\n\n"
	data := string(old) + entry
	if start > 0 || len(data) > maxNotesHistory {
		// From the first entry that starts late enough for the rest to fit.
		cut := len(data) - len(entry)
		for _, m := range notesEntry.FindAllStringIndex(data, -1) {
			if m[0] >= len(data)-maxNotesHistory {
				cut = m[0]
				break
			}
		}
		data = data[cut:]
	}
	tmp, err := os.CreateTemp(dir, "."+slug+".md.tmp*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after the rename
	if _, err := tmp.WriteString(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
