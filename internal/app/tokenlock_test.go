package app

import (
	"context"
	"errors"
	"io/fs"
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
	if _, err := e.app.lockTokenLogin(ctx); err == nil || !strings.Contains(err.Error(), "another atl harness login is running") {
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

// TestOpenTokenLock: openTokenLock takes only a regular file, never
// through a symlink (nothing is created at its target); a lock held is
// busy; a file replaced or removed between its open and its flock is tried
// again, as the lock would be on a file nobody else looks at, and one that
// keeps going is busy; a path it cannot look at again is an error.
func TestOpenTokenLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, tokenLockName)

	if _, _, err := openTokenLock(path, false); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing, not created: %v", err)
	}
	target := filepath.Join(dir, "target")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if l, busy, err := openTokenLock(path, true); err == nil || busy || l != nil || exists(target) {
		t.Errorf("a symlink: %v %v %v, target made %v", l, busy, err, exists(target))
	}
	os.Remove(path)
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, busy, err := openTokenLock(path, true); err == nil || busy || !strings.Contains(err.Error(), "is not a regular file") {
		t.Errorf("a FIFO: %v %v", busy, err)
	}
	os.Remove(path)

	l, busy, err := openTokenLock(path, true)
	if err != nil || busy {
		t.Fatalf("free: %v %v", busy, err)
	}
	if l2, busy, err := openTokenLock(path, true); err != nil || !busy || l2 != nil {
		t.Errorf("held: %v %v %v", l2, busy, err)
	}
	l.release()

	// Replaced once after the open: the file at path now is the one locked.
	calls := 0
	beforeTokenLockCheck = func(p string) {
		calls++
		if calls == 1 {
			if err := os.WriteFile(p+".new", nil, 0o600); err != nil {
				t.Error(err)
			}
			if err := os.Rename(p+".new", p); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() { beforeTokenLockCheck = nil })
	l, busy, err = openTokenLock(path, true)
	if err != nil || busy || calls != 2 {
		t.Fatalf("replaced once: %v %v, %d tries", busy, err, calls)
	}
	locked, _ := l.f.Stat()
	if now, err := os.Lstat(path); err != nil || !os.SameFile(locked, now) {
		t.Errorf("locked a file not at %s: %v", path, err)
	}
	l.release()

	// Removed after every open: given up on, as busy.
	calls = 0
	beforeTokenLockCheck = func(p string) {
		calls++
		os.Remove(p)
	}
	if l, busy, err := openTokenLock(path, true); err != nil || !busy || l != nil || calls != 10 {
		t.Errorf("removed each time: %v %v %v, %d tries", l, busy, err, calls)
	}

	// The path cannot be looked at again: an error, the lock let go of.
	if os.Geteuid() == 0 {
		return // root looks at it all the same
	}
	beforeTokenLockCheck = func(string) {
		if err := os.Chmod(dir, 0o600); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	var pe *fs.PathError
	if _, busy, err := openTokenLock(path, true); !errors.As(err, &pe) || pe.Op != "lstat" || !errors.Is(err, os.ErrPermission) || busy {
		t.Errorf("Lstat refused: %v %v", busy, err)
	}
	beforeTokenLockCheck = nil
	os.Chmod(dir, 0o700)
	if l, busy, err := openTokenLock(path, true); err != nil || busy {
		t.Errorf("lock not let go of after the error: %v %v", busy, err)
	} else {
		l.release()
	}
}
