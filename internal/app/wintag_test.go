package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/store"
	"github.com/andreujuanc/atelier/internal/tmux"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// otherWorkspace returns the App of another workspace (its own database and
// dirs) on e's tmux server, as two workspaces with the same tmux_socket
// have, with a task slug of its own. Docker cannot be reached.
func (e *env) otherWorkspace(t *testing.T, slug string) (*App, *model.Task) {
	t.Helper()
	root := t.TempDir()
	paths := config.Paths{
		Repos:     filepath.Join(root, "repos"),
		Tasks:     filepath.Join(root, "tasks"),
		DB:        filepath.Join(root, "data", "atelier.db"),
		StateDir:  filepath.Join(root, "state"),
		ConfigDir: filepath.Join(root, "config"),
	}
	st, err := store.Open(paths.DB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	b := &App{Paths: paths, Store: st, Tmux: e.app.Tmux, Out: &bytes.Buffer{}, Now: time.Now, AtlBin: "/usr/bin/atl",
		CheckBin: anyBin, LookPath: e.app.LookPath,
		Docker: func(context.Context, ...string) (string, error) { return "", errors.New("no docker here") }}
	task := &model.Task{Slug: slug, Title: "T " + slug, Status: model.StatusActive, Branch: "atl/" + slug, PortOffset: 200}
	if err := st.CreateTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(paths.TaskDir(slug), 0o755); err != nil {
		t.Fatal(err)
	}
	return b, task
}

// windowAlive fails t unless window win is on e's tmux server, with its
// pane alive.
func (e *env) windowAlive(t *testing.T, what, win string) {
	t.Helper()
	if got := e.tmux(t, "display-message", "-p", "-t", win, "#{window_id} #{pane_dead}"); got != win+" 0" {
		t.Errorf("%s: window %s = %q, want it alive", what, win, got)
	}
}

// TestWindowTagsSharedServer: two workspaces on one tmux server have
// sessions with the same id; neither takes, adopts or kills the other's
// window.
func TestWindowTagsSharedServer(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.task(t, "a", model.StatusActive, true)
	sa, err := e.app.NewSession(ctx, "a", "")
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, sa.ID)
	winA := e.session(t, sa.ID).TmuxTarget

	b, tb := e.otherWorkspace(t, "b")
	sb := &model.Session{TaskID: tb.ID, State: model.StateIdle}
	if err := b.Store.CreateSession(ctx, sb); err != nil {
		t.Fatal(err)
	}
	if sb.ID != sa.ID {
		t.Fatalf("session ids %d and %d: the test needs equal ones", sa.ID, sb.ID)
	}
	if e.tag(t, sa.ID) == windowTagOf(t, b, sb.ID) {
		t.Errorf("both workspaces tag session %d %q", sa.ID, e.tag(t, sa.ID))
	}
	// B's session was launched in a window that is gone.
	if err := b.Store.SetSessionLaunch(ctx, sb.ID, "@9999", "claude-x"); err != nil {
		t.Fatal(err)
	}

	if live, err := b.liveSessions(ctx, tb); err != nil || len(live) != 0 {
		t.Errorf("B's live sessions = %v (%v), want none: A's window is not B's", live, err)
	}
	if ids, err := b.stopSessions(ctx, tb); err != nil || len(ids) != 0 {
		t.Errorf("B stopped %v (%v), want nothing", ids, err)
	}
	e.windowAlive(t, "after B's stopSessions", winA)
	if n, err := b.Recover(ctx); err != nil || n != 1 {
		t.Fatalf("B's Recover marked %d (%v), want 1", n, err)
	}
	if got, _ := b.Store.GetSession(ctx, sb.ID); got.State != model.StateStopped {
		t.Fatalf("B's session = %+v, want stopped", got)
	}

	// Resumed, B's session gets a window of its own (not A's, adopted),
	// and A's is left alone.
	if err := b.Store.SetClaudeSessionID(ctx, sb.ID, "cid-b", time.Now()); err != nil {
		t.Fatal(err)
	}
	if n, err := b.Resume(ctx, "b"); err != nil || n != 1 {
		t.Fatalf("B's Resume = %d, %v", n, err)
	}
	got, err := b.Store.GetSession(ctx, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.TmuxTarget == winA || got.TmuxTarget == "" || got.State != model.StateIdle {
		t.Fatalf("B's resumed session = %+v; A's window is %s", got, winA)
	}
	e.windowAlive(t, "after B's Resume", winA)
	if n, err := e.app.Recover(ctx); err != nil || n != 0 {
		t.Errorf("A's Recover marked %d (%v), want none", n, err)
	}
	if s := e.session(t, sa.ID); s.State != model.StateIdle || s.TmuxTarget != winA {
		t.Errorf("A's session = %+v, want idle in %s", s, winA)
	}
}

// TestWindowTagsLegacy: a window tagged with the bare session id (by an atl
// from before the tags named the workspace) is the session's on the
// workspace's own default tmux server only.
func TestWindowTagsLegacy(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	task := e.task(t, "t", model.StatusActive, true)
	s := &model.Session{TaskID: task.ID, State: model.StateIdle}
	if err := e.app.Store.CreateSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	win, err := e.app.Tmux.NewWindow(ctx, tmux.WindowSpec{Session: tmux.SessionName(task.Slug), Name: "claude-x",
		Dir: e.app.Paths.TaskDir(task.Slug), Argv: []string{"sleep", "300"}, Tag: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if s.ID != 1 {
		t.Fatalf("session id %d, want 1", s.ID)
	}
	if err := e.app.Store.SetSessionLaunch(ctx, s.ID, win, "claude-x"); err != nil {
		t.Fatal(err)
	}
	applied := func(src workspace.Source, socket string) *workspace.Applied {
		return &workspace.Applied{Workspace: &workspace.Workspace{Name: "w", Dir: t.TempDir()},
			Settings: []workspace.Setting{{Key: "tmux_socket", Var: "ATL_TMUX_SOCKET", Value: socket, Source: src}}}
	}

	// The workspace's own default server: the bare tag is the session's.
	e.app.Workspace = applied(workspace.FromDefault, e.sock)
	if n, err := e.app.Recover(ctx); err != nil || n != 0 {
		t.Fatalf("own server: Recover marked %d (%v), want none", n, err)
	}
	wins, err := e.app.sessionWindows(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := wins.window(s.ID); !ok || got != win {
		t.Errorf("own server: window = %q, %v; want %s", got, ok, win)
	}

	// A server named in atelier.toml, by the user, or none: it may be
	// another workspace's too, so the bare tag is not the session's.
	for what, ws := range map[string]*workspace.Applied{
		"tmux_socket in atelier.toml": applied(workspace.FromFile, e.sock),
		"$ATL_TMUX_SOCKET":            applied(workspace.FromEnv, e.sock),
		"another server":              applied(workspace.FromDefault, "another"),
		"no workspace":                nil,
	} {
		e.app.Workspace = ws
		if wins, err := e.app.sessionWindows(ctx); err != nil {
			t.Fatal(err)
		} else if got, ok := wins.window(s.ID); ok {
			t.Errorf("%s: window %s taken for session %d", what, got, s.ID)
		}
	}
	if n, err := e.app.Recover(ctx); err != nil || n != 1 {
		t.Fatalf("shared server: Recover marked %d (%v), want 1", n, err)
	}
	e.windowAlive(t, "shared server", win)
	if err := e.app.killSessionWindows(ctx, s.ID, ""); err != nil {
		t.Fatal(err)
	}
	e.windowAlive(t, "shared server, killed the session's windows", win)

	// On the own server it is killed with the session's windows.
	e.app.Workspace = applied(workspace.FromDefault, e.sock)
	if err := e.app.killSessionWindows(ctx, s.ID, ""); err != nil {
		t.Fatal(err)
	}
	if tags, err := e.app.Tmux.TaggedWindows(ctx); err != nil || len(tags) != 0 {
		t.Errorf("own server: tagged windows left %v (%v), want none", tags, err)
	}
}
