package app

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/andreujuanc/atelier/internal/workspace"
)

// windowTag is the @atl_session tag (tmux.WindowSpec.Tag) of session id's
// windows: the store's instance token, a colon and the id. Session ids
// repeat across workspaces (each has its own database), and workspaces may
// share a tmux server (the same tmux_socket, or the user's
// $ATL_TMUX_SOCKET), so the bare id would match another workspace's window.
func (a *App) windowTag(ctx context.Context, id int64) (string, error) {
	tok, err := a.instanceToken(ctx)
	if err != nil {
		return "", err
	}
	return tok + ":" + strconv.FormatInt(id, 10), nil
}

// instanceToken returns Store.InstanceToken, read once.
func (a *App) instanceToken(ctx context.Context) (string, error) {
	a.tagMu.Lock()
	defer a.tagMu.Unlock()
	if a.tagToken == "" {
		tok, err := a.Store.InstanceToken(ctx)
		if err != nil {
			return "", fmt.Errorf("tmux window tag: %w", err)
		}
		a.tagToken = tok
	}
	return a.tagToken, nil
}

// legacyTags reports whether windows tagged with a bare session id (as
// before windowTag, by an atl from before the upgrade) are taken for this
// workspace's: only on the workspace's own default tmux server
// (tmux_socket from the default, neither atelier.toml's nor the user's
// $ATL_TMUX_SOCKET), which no other workspace uses. On any other server a
// bare tag could be another workspace's, so it is ignored: such a window
// counts as gone (its session is marked stopped, and resumed in a new
// window).
func (a *App) legacyTags() bool {
	if a.Workspace == nil || a.Tmux == nil || !a.Tmux.OwnServer() {
		return false
	}
	for _, s := range a.Workspace.Settings {
		if s.Key == "tmux_socket" {
			return s.Source == workspace.FromDefault && s.Value == a.Tmux.Socket
		}
	}
	return false
}

// sessionWindows are this workspace's session windows among the tagged
// windows tmux has (tmux.Client.TaggedWindows), by windowTag.
type sessionWindows struct {
	tags   map[string]string // tag → window id
	token  string            // the store's instance token
	legacy bool              // bare session ids count too (legacyTags)
}

// sessionWindows lists the live tagged windows of the tmux server (see
// tmux.Client.TaggedWindows) for looking up this workspace's sessions.
func (a *App) sessionWindows(ctx context.Context) (sessionWindows, error) {
	tok, err := a.instanceToken(ctx)
	if err != nil {
		return sessionWindows{}, err
	}
	tags, err := a.Tmux.TaggedWindows(ctx)
	if err != nil {
		return sessionWindows{}, err
	}
	return sessionWindows{tags: tags, token: tok, legacy: a.legacyTags()}, nil
}

// window returns the id of session id's live window, if it has one.
func (w sessionWindows) window(id int64) (string, bool) {
	n := strconv.FormatInt(id, 10)
	if win, ok := w.tags[w.token+":"+n]; ok {
		return win, true
	}
	if w.legacy {
		win, ok := w.tags[n]
		return win, ok
	}
	return "", false
}

// empty reports whether the server has no live tagged window at all.
func (w sessionWindows) empty() bool { return len(w.tags) == 0 }

// killSessionWindows kills every window tagged with session id (windowTag;
// also a bare id where legacyTags), live or dead, except the window except
// (if non-empty): tmux.Client.KillTaggedWindows.
func (a *App) killSessionWindows(ctx context.Context, id int64, except string) error {
	tag, err := a.windowTag(ctx, id)
	if err != nil {
		return err
	}
	_, err = a.Tmux.KillTaggedWindows(ctx, tag, except)
	if a.legacyTags() {
		_, lerr := a.Tmux.KillTaggedWindows(ctx, strconv.FormatInt(id, 10), except)
		err = errors.Join(err, lerr)
	}
	return err
}
