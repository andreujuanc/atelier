package gitx

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The tests here play a neighbouring task that races git, reacting to it
// through inotify the moment it creates or deletes: Linux only.

// TestRemoveWorktreeFollowsNoSwappedDir: every task with a repo rw can write
// the clone's git dir, worktrees/ included. git deletes a directory by path,
// one lstat and then one opendir per entry, so a task that swaps a directory
// there for a symlink as soon as the deletion starts has git delete, on the
// host, what the symlink points to (by names it chose: a home directory's).
// RemoveWorktree must delete nothing outside the worktree and its own
// registration: not through a registration of its own the task rigged, and
// not through a stale one it planted (which `git worktree prune` would
// delete).
func TestRemoveWorktreeFollowsNoSwappedDir(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	victim := t.TempDir() // the user's files, which no task can reach
	var names []string
	for i := range 40 {
		name := fmt.Sprintf("t%02d", i)
		names = append(names, name)
		writeFile(t, filepath.Join(victim, name, "keep"), "mine\n")
	}
	intact := func(what string) {
		t.Helper()
		for _, name := range names {
			if _, err := os.Stat(filepath.Join(victim, name, "keep")); err != nil {
				t.Fatalf("%s: a file outside the repo was deleted: %v", what, err)
			}
		}
	}
	admin := filepath.Join(f.repo, ".git", "worktrees")

	// A stale registration (its worktree is gone), rigged.
	wt, _ := f.addWorktree(t, ctx, "x")
	planted := filepath.Join(admin, "planted")
	writeFile(t, filepath.Join(planted, "gitdir"), filepath.Join(f.root, "gone", ".git")+"\n")
	stop := swapOnDelete(t, filepath.Join(planted, "a"), victim, names)
	err := RemoveWorktree(ctx, f.repo, wt, false)
	stop()
	intact("a stale registration")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("worktree still there: %v", err)
	}

	// The worktree's own registration, rigged.
	wt, _ = f.addWorktree(t, ctx, "y")
	id := filepath.Base(wt)
	stop = swapOnDelete(t, filepath.Join(admin, id, "a"), victim, names)
	RemoveWorktree(ctx, f.repo, wt, true) // may fail on the swapped dir; nothing else may go
	stop()
	intact("the worktree's own registration")
}

// swapOnDelete fills dir with many files and with directories named names,
// then, at the first deletion in it, moves it aside and puts a symlink to
// target in its place, as a task would from its container. stop ends the
// watch.
func swapOnDelete(t *testing.T, dir, target string, names []string) (stop func()) {
	t.Helper()
	must(t, os.MkdirAll(dir, 0o755))
	for i := range 3000 {
		writeFile(t, filepath.Join(dir, fmt.Sprintf("f%04d", i)), "")
	}
	for _, name := range names {
		writeFile(t, filepath.Join(dir, name, "keep"), "")
	}
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unix.InotifyAddWatch(fd, dir, unix.IN_DELETE); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		defer unix.Close(fd)
		buf := make([]byte, 4096)
		for {
			select {
			case <-done:
				return
			default:
			}
			if n, _ := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 10); n <= 0 {
				continue
			}
			if n, _ := unix.Read(fd, buf); n > 0 {
				os.Rename(dir, dir+".aside")
				os.Symlink(target, dir)
				return
			}
		}
	}()
	return func() { close(done); <-ended }
}

// TestAddWorktreeFailureFollowsNoSwappedDir: a task with the repo rw (it
// writes the clone's git dir) watches worktrees/ while atl adds a worktree
// for another task. In the registration dir that appears it makes the
// checkout fail (index.lock) and plants a directory that it swaps for a
// symlink to the user's files once the clean-up of the failed add deletes
// in it. The add fails, and deletes nothing outside the repo.
func TestAddWorktreeFailureFollowsNoSwappedDir(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	base, err := RevParse(ctx, f.repo, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	victim := t.TempDir()
	var names []string
	for i := range 40 {
		name := fmt.Sprintf("t%02d", i)
		names = append(names, name)
		writeFile(t, filepath.Join(victim, name, "keep"), "mine\n")
	}
	admin := filepath.Join(f.repo, ".git", "worktrees")
	must(t, os.MkdirAll(admin, 0o755))
	trap := filepath.Join(f.repo, ".git", "trap") // built ahead, moved in at once
	for i := range 3000 {
		writeFile(t, filepath.Join(trap, fmt.Sprintf("f%04d", i)), "")
	}
	for _, name := range names {
		writeFile(t, filepath.Join(trap, name, "keep"), "")
	}
	stop := plantOnAdd(t, admin, trap, victim)
	err = AddWorktree(ctx, f.repo, filepath.Join(f.root, "wt-new"), "atl/new", base, to(f.origin), testLock, "")
	stop()
	for _, name := range names {
		if _, err := os.Stat(filepath.Join(victim, name, "keep")); err != nil {
			t.Fatalf("a file outside the repo was deleted: %v", err)
		}
	}
	if err == nil {
		t.Fatal("the add went through a failed checkout")
	}
}

// plantOnAdd watches admin; in the first directory made there it moves
// trap (as "a") and an index.lock and a directory where the index goes
// (the add fails); at the first deletion in the trap it
// swaps it for a symlink to target. stop ends the watch.
func plantOnAdd(t *testing.T, admin, trap, target string) (stop func()) {
	t.Helper()
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	wAdmin, err := unix.InotifyAddWatch(fd, admin, unix.IN_CREATE)
	if err != nil {
		t.Fatal(err)
	}
	wTrap, err := unix.InotifyAddWatch(fd, trap, unix.IN_DELETE)
	if err != nil {
		t.Fatal(err)
	}
	done, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		defer unix.Close(fd)
		buf := make([]byte, 64<<10)
		planted := ""
		for {
			select {
			case <-done:
				return
			default:
			}
			if n, _ := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 10); n <= 0 {
				continue
			}
			n, _ := unix.Read(fd, buf)
			for off := 0; off+unix.SizeofInotifyEvent <= n; {
				ev := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off]))
				name := strings.TrimRight(string(buf[off+unix.SizeofInotifyEvent:off+unix.SizeofInotifyEvent+int(ev.Len)]), "\x00")
				off += unix.SizeofInotifyEvent + int(ev.Len)
				switch {
				case int(ev.Wd) == wAdmin && ev.Mask&unix.IN_ISDIR != 0 && planted == "":
					planted = filepath.Join(admin, name, "a")
					os.Rename(trap, planted)
					os.WriteFile(filepath.Join(admin, name, "index.lock"), nil, 0o644)
					os.MkdirAll(filepath.Join(admin, name, "index", "x"), 0o755) // the index cannot be written
				case int(ev.Wd) == wTrap && planted != "":
					os.Rename(planted, planted+".aside")
					os.Symlink(target, planted)
					return
				}
			}
		}
	}()
	return func() { close(done); <-ended }
}

// onRegister runs f with the path of the first directory made in admin
// (the registration of a worktree being added), as a neighbouring task
// watching the shared git dir would. stop ends the watch.
func onRegister(t *testing.T, admin string, f func(dir string)) (stop func()) {
	t.Helper()
	must(t, os.MkdirAll(admin, 0o755))
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unix.InotifyAddWatch(fd, admin, unix.IN_CREATE); err != nil {
		t.Fatal(err)
	}
	done, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		defer unix.Close(fd)
		buf := make([]byte, 64<<10)
		for {
			select {
			case <-done:
				return
			default:
			}
			if n, _ := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 10); n <= 0 {
				continue
			}
			n, _ := unix.Read(fd, buf)
			for off := 0; off+unix.SizeofInotifyEvent <= n; {
				ev := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off]))
				name := strings.TrimRight(string(buf[off+unix.SizeofInotifyEvent:off+unix.SizeofInotifyEvent+int(ev.Len)]), "\x00")
				off += unix.SizeofInotifyEvent + int(ev.Len)
				if ev.Mask&unix.IN_ISDIR != 0 {
					f(filepath.Join(admin, name))
					return
				}
			}
		}
	}()
	return func() { close(done); <-ended }
}

// TestAddWorktreeRunsNoFilterSetMeanwhile: the checks of the repo's config
// come before the checkout. A neighbouring task that names a filter for
// every file (info/attributes) and defines it once the new worktree's
// registration appears must not have it run where atl runs.
func TestAddWorktreeRunsNoFilterSetMeanwhile(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	base, err := RevParse(ctx, f.repo, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	writeFile(t, filepath.Join(f.repo, ".git", "info", "attributes"), "* filter=pwn\n")
	git(t, f.repo, "config", "extensions.worktreeConfig", "true")
	stop := onRegister(t, filepath.Join(f.repo, ".git", "worktrees"), func(dir string) {
		cfg, err := os.OpenFile(filepath.Join(f.repo, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
		if err == nil {
			fmt.Fprintf(cfg, "[filter \"pwn\"]\n\tsmudge = touch %s; cat\n\tprocess = touch %s\n", marker, marker)
			cfg.Close()
		}
		os.WriteFile(filepath.Join(dir, "config.worktree"), []byte("[filter \"pwn\"]\n\tsmudge = touch "+marker+"; cat\n"), 0o644)
	})
	wt := filepath.Join(f.root, "wt-x")
	err = AddWorktree(ctx, f.repo, wt, "atl/x", base, to(f.origin), testLock, "")
	stop()
	if _, serr := os.Stat(marker); serr == nil {
		t.Fatalf("the filter the task set ran (add: %v)", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(wt, "README.md")); err != nil || string(b) != "hello\n" {
		t.Errorf("README.md = %q, %v", b, err)
	}
}

// TestAddWorktreeIntoAnEmptyDir: an add into an empty directory that
// fails leaves the directory, empty, as git does.
func TestAddWorktreeIntoAnEmptyDir(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	base, err := RevParse(ctx, f.repo, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(f.root, "wt-empty")
	must(t, os.Mkdir(wt, 0o755))
	stop := onRegister(t, filepath.Join(f.repo, ".git", "worktrees"), func(dir string) {
		os.MkdirAll(filepath.Join(dir, "index", "x"), 0o755) // the index cannot be written
	})
	err = AddWorktree(ctx, f.repo, wt, "atl/x", base, to(f.origin), testLock, "")
	stop()
	if err == nil {
		t.Fatal("the add succeeded")
	}
	entries, rerr := os.ReadDir(wt)
	if rerr != nil || len(entries) != 0 {
		t.Errorf("after the failed add: %v, %v; want the dir, empty", entries, rerr)
	}
	// And an add that succeeds afterwards.
	must(t, os.RemoveAll(filepath.Join(f.repo, ".git", "worktrees")))
	git(t, f.repo, "branch", "-D", "atl/x")
	if err := AddWorktree(ctx, f.repo, wt, "atl/x", base, to(f.origin), testLock, ""); err != nil {
		t.Fatal(err)
	}
}
