package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// A login of `atl harness login` (SetupToken, AgyLogin) holds tokenLockName in the
// run root while it runs: a flock (released when atl dies, however), on a
// file that names the login's container (tokenLock.setContainer) and that
// the login removes when it ends. An atl killed mid-login (its terminal
// closed before it caught SIGHUP, kill -9) leaves the file unlocked, with
// TokenSession, the container and agy's scratch home (which may hold a
// login): recoverTokenLogin, run by Recover, removes them.

const tokenLockName = "token-login.lock"

// tokenLockWait is how long lockTokenLogin waits for a lock held; tests
// shorten it.
var tokenLockWait = 2 * time.Second

// tokenContainerRE is what a login's container is named (runTokenWindow).
var tokenContainerRE = regexp.MustCompile(`^atl-token-[0-9a-f]{6}$`)

// tokenLock is the lock of a running login.
type tokenLock struct {
	f    *os.File
	path string
}

// openTokenLock opens the lock file at path (created when create) and
// takes its flock, without waiting: busy is true when another process
// holds it. Only a regular file is taken, never through a symlink, and only
// the file still at path (one removed meanwhile is tried again).
func openTokenLock(path string, create bool) (l *tokenLock, busy bool, err error) {
	flags := os.O_RDWR | syscall.O_NOFOLLOW | syscall.O_CLOEXEC | syscall.O_NONBLOCK
	if create {
		flags |= os.O_CREATE
	}
	for range 10 {
		f, err := os.OpenFile(path, flags, 0o600)
		if err != nil {
			return nil, false, err
		}
		fi, err := f.Stat()
		if err != nil || !fi.Mode().IsRegular() {
			f.Close()
			return nil, false, fmt.Errorf("%s is not a regular file", path)
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			f.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR) {
				return nil, true, nil
			}
			return nil, false, fmt.Errorf("lock %s: %w", path, err)
		}
		if beforeTokenLockCheck != nil {
			beforeTokenLockCheck(path)
		}
		// Removed (by the login that held it) after it was opened: the
		// lock is on a file nobody else looks at.
		if now, err := os.Lstat(path); err == nil && os.SameFile(fi, now) {
			return &tokenLock{f, path}, false, nil
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			f.Close()
			return nil, false, err
		}
		f.Close()
	}
	return nil, true, nil
}

// beforeTokenLockCheck, if set (tests only), runs in openTokenLock between
// the flock and the check that the file locked is still the one at path.
var beforeTokenLockCheck func(path string)

// lockTokenLogin takes the lock of a login, waiting a little for another
// atl cleaning up after a dead one; another login running is an error.
func (a *App) lockTokenLogin(ctx context.Context) (*tokenLock, error) {
	root := a.Paths.RunRoot()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(root, tokenLockName)
	deadline := time.Now().Add(tokenLockWait)
	for {
		l, busy, err := openTokenLock(path, true)
		if err != nil {
			return nil, err
		}
		if !busy {
			if err := l.f.Truncate(0); err != nil {
				l.release()
				return nil, err
			}
			return l, nil
		}
		if time.Now().After(deadline) {
			return nil, errors.New("another atl harness login is running (its login is in the tmux session " + TokenSession + "): finish it first")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// setContainer records the name of the login's container, for
// recoverTokenLogin to remove should atl die. Best effort.
func (l *tokenLock) setContainer(name string) {
	if l == nil {
		return
	}
	if err := l.f.Truncate(0); err == nil {
		l.f.WriteAt([]byte(name+"\n"), 0)
	}
}

// release removes the lock file, then lets go of its lock.
func (l *tokenLock) release() {
	if l == nil {
		return
	}
	os.Remove(l.path)
	syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	l.f.Close()
}

// recoverTokenLogin removes what a login of an atl that died left: its
// tmux session (TokenSession), its container and agy's scratch homes. It
// is cheap when there is nothing to do (a stat and a glob of the run
// root), and does nothing while a login runs (its lock is held).
func (a *App) recoverTokenLogin(ctx context.Context) {
	if a.Paths.Workspace == "" && a.Paths.StateDir == "" {
		return
	}
	root := a.Paths.RunRoot()
	path := filepath.Join(root, tokenLockName)
	scratch, _ := filepath.Glob(filepath.Join(root, agyScratchPrefix+"*"))
	_, err := os.Lstat(path)
	locked := err == nil
	if !locked && len(scratch) == 0 {
		return
	}
	l, busy, err := openTokenLock(path, true)
	if err != nil || busy {
		return
	}
	defer l.release()
	if locked {
		var b [64]byte
		n, _ := l.f.ReadAt(b[:], 0)
		if name := strings.TrimSpace(string(b[:n])); tokenContainerRE.MatchString(name) && a.Sandbox != nil {
			// Best effort, as runTokenWindow's own.
			a.docker()(context.WithoutCancel(ctx), "rm", "-f", name)
		}
		if a.Tmux != nil && a.Tmux.HasSession(ctx, TokenSession) {
			if err := a.Tmux.KillSession(ctx, TokenSession); err != nil {
				a.warnf(ctx, "remove the session of an unfinished atl harness login: %v", err)
			}
		}
	}
	a.removeAgyScratch(ctx)
}
