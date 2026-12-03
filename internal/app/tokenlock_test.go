package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/tmux"
)

// TestRecoverTokenLogin: what a login of an atl that died left (its tmux
// session, its container, agy's scratch home, the lock file) goes at the
// next recovery; a login that runs is left alone, and a second login is
// refused meanwhile. With nothing left, recovery creates nothing.
func TestRecoverTokenLogin(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	fd := &fakeDocker{}
	e.app.Docker = fd.run
	e.app.Sandbox = &sandbox.Config{Image: "task-image"}
	old := tokenLockWait
	tokenLockWait = 100 * time.Millisecond
	t.Cleanup(func() { tokenLockWait = old })
	run := e.app.Paths.RunRoot()
	lockPath := filepath.Join(run, tokenLockName)

	if _, err := e.app.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if exists(lockPath) {
		t.Error("recovery with nothing left made a lock file")
	}

	l, err := e.app.lockTokenLogin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	l.setContainer("atl-token-abcdef")
	scratch := filepath.Join(run, agyScratchPrefix+"x")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.Tmux.NewWindow(ctx, tmux.WindowSpec{Session: TokenSession, Name: agyLoginWindow, Dir: run,
		Env: e.app.windowEnv(nil), Argv: []string{"sleep", "60"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.app.Tmux.KillSession(context.Background(), TokenSession) })

	// The login runs: left alone; another is refused.
	e.app.recoverTokenLogin(ctx)
	if !exists(scratch) || !e.app.Tmux.HasSession(ctx, TokenSession) || len(fd.find("rm")) != 0 || !exists(lockPath) {
		t.Fatal("recovery touched a running login")
	}
	if _, err := e.app.lockTokenLogin(ctx); err == nil || !strings.Contains(err.Error(), "another atl token is running") {
		t.Errorf("second login: %v", err)
	}

	// Its atl died: the lock is let go of, the file stays.
	syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	l.f.Close()
	if _, err := e.app.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if exists(scratch) || exists(lockPath) || e.app.Tmux.HasSession(ctx, TokenSession) {
		t.Errorf("left: scratch %v, lock %v, session %v", exists(scratch), exists(lockPath), e.app.Tmux.HasSession(ctx, TokenSession))
	}
	if rms := fd.find("rm"); len(rms) != 1 || rms[0][len(rms[0])-1] != "atl-token-abcdef" {
		t.Errorf("container not removed: %q", rms)
	}

	// A login that ended removed its lock file.
	l, err = e.app.lockTokenLogin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	l.release()
	if exists(lockPath) {
		t.Error("lock file left after the login")
	}
}
