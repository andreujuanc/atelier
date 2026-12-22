package gitx

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// secretRepo is another repo of the user's on the host, which no task sees:
// its last commit's subject has "private" in it, its file "hunter2".
func secretRepo(t *testing.T, f fixture) string {
	t.Helper()
	secret := filepath.Join(t.TempDir(), "secret")
	git(t, f.root, "init", "-q", "-b", "main", secret)
	commitFile(t, secret, "creds", "hunter2\n", "the user's private work")
	return secret
}

// TestHostGitReadsOnlyTheRepo: a task writes its clone's git dir. Listing
// another host repo's objects as alternates (or linking its object
// directories in), or pointing the clone's git dir at another repo's
// (commondir), would have atl's git on the host read that repo: atl show
// print its last commit (HEAD a symlink to its branch), atl diff its files,
// atl push send its objects to origin (given a commit id), atl fetch write
// that repo's refs. Each is refused; HEAD and the branch it names are read
// without following a symlink.
func TestHostGitReadsOnlyTheRepo(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	wt, base := f.addWorktree(t, ctx, "x")
	commitFile(t, wt, "work.txt", "work\n", "the task's work")
	head := git(t, wt, "rev-parse", "HEAD")
	secret := secretRepo(t, f)
	secretMain := git(t, secret, "rev-parse", "main")
	gitDir := filepath.Join(f.repo, ".git")
	regHEAD := filepath.Join(git(t, wt, "rev-parse", "--absolute-git-dir"), "HEAD")
	alternates := filepath.Join(gitDir, "objects", "info", "alternates")

	if sha, subject, _, err := LastCommit(ctx, wt); err != nil || sha != head || subject != "the task's work" {
		t.Fatalf("last commit of a plain worktree = %s %q, %v", sha, subject, err)
	}
	leaks := func(name string) {
		t.Helper()
		if sha, subject, _, err := LastCommit(ctx, wt); err == nil || sha == secretMain || strings.Contains(subject, "private") {
			t.Errorf("%s: last commit = %s %q, %v; want refused", name, sha, subject, err)
		}
	}

	// HEAD a symlink to the other repo's branch, whose objects are
	// alternates.
	writeFile(t, alternates, filepath.Join(secret, ".git", "objects")+"\n")
	must(t, os.Rename(regHEAD, regHEAD+".saved"))
	symlinkHEAD(t, regHEAD, filepath.Join(secret, ".git", "refs", "heads", "main"))
	leaks("symlinked HEAD, alternates")
	var out bytes.Buffer
	if err := Diff(ctx, wt, base, false, &out, ""); err == nil || strings.Contains(out.String(), "hunter2") {
		t.Errorf("diff with alternates: %v\n%s", err, out.String())
	}
	git(t, f.repo, "update-ref", "refs/heads/atl/x", secretMain) // a commit id the task knows
	if err := PushBranch(ctx, f.repo, to(f.origin), "atl/x", true, io.Discard); err == nil {
		t.Errorf("push with alternates: no error")
	}
	if out := testGit(t, f.origin, "log", "--format=%s", "atl/x"); strings.Contains(out, "private") {
		t.Errorf("push with alternates sent the other repo's history: %s", out)
	}
	git(t, f.repo, "update-ref", "refs/heads/atl/x", head)

	// HEAD a symlink to a branch of the repo's own (still not followed);
	// the branch HEAD names a symlink.
	must(t, os.Remove(alternates))
	must(t, os.Remove(regHEAD))
	symlinkHEAD(t, regHEAD, filepath.Join(gitDir, "refs", "heads", "atl", "x"))
	leaks("symlinked HEAD")
	must(t, os.Remove(regHEAD))
	must(t, os.Rename(regHEAD+".saved", regHEAD))
	branch := filepath.Join(gitDir, "refs", "heads", "atl", "x")
	must(t, os.Rename(branch, branch+".saved"))
	writeFile(t, filepath.Join(f.root, "elsewhere"), head+"\n")
	must(t, os.Symlink(filepath.Join(f.root, "elsewhere"), branch))
	leaks("symlinked branch")
	must(t, os.Remove(branch))
	must(t, os.Rename(branch+".saved", branch))

	// The other repo's packs linked in, HEAD detached at its commit.
	git(t, secret, "gc", "-q")
	writeFile(t, regHEAD+".detached", secretMain+"\n")
	must(t, os.Rename(regHEAD, regHEAD+".saved"))
	must(t, os.Rename(regHEAD+".detached", regHEAD))
	pack := filepath.Join(gitDir, "objects", "pack")
	must(t, os.Rename(pack, pack+".saved"))
	must(t, os.Symlink(filepath.Join(secret, ".git", "objects", "pack"), pack))
	leaks("linked packs")
	must(t, os.Remove(pack))
	must(t, os.Rename(pack+".saved", pack))
	must(t, os.Rename(regHEAD+".saved", regHEAD))

	// The clone's git dir takes its refs and objects from the other repo's.
	writeFile(t, filepath.Join(gitDir, "commondir"), filepath.Join(secret, ".git")+"\n")
	if err := FetchOrigin(ctx, f.repo, to(f.origin), io.Discard); err == nil {
		t.Errorf("fetch with a commondir: no error")
	}
	if out := testGit(t, secret, "for-each-ref"); strings.Contains(out, "refs/remotes") {
		t.Errorf("fetch with a commondir wrote the other repo's refs:\n%s", out)
	}
	must(t, os.Remove(filepath.Join(gitDir, "commondir")))

	if sha, _, _, err := LastCommit(ctx, wt); err != nil || sha != head {
		t.Errorf("last commit once restored = %s, %v", sha, err)
	}
}

// testGit runs git in dir as a user would; a failure is not fatal.
func testGit(t *testing.T, dir string, args ...string) string {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = testEnv(t)
	out, _ := cmd.CombinedOutput()
	return string(out)
}

// symlinkHEAD makes head a symlink to target that git takes for a valid
// HEAD: one into refs/ (a directory made next to it), out again with "..".
func symlinkHEAD(t *testing.T, head, target string) {
	t.Helper()
	dir := filepath.Dir(head)
	must(t, os.MkdirAll(filepath.Join(dir, "refs"), 0o755))
	rel, err := filepath.Rel(dir, target)
	must(t, err)
	must(t, os.Symlink("refs/../"+rel, head))
}

// TestTransportWritesOnlyTheRepo: a task writes its clone's git dir. A
// directory there that git writes into for a fetch or push (refs/remotes/
// origin and below, their reflogs in logs/) made a symlink to one of the
// user's directories had atl's git on the host create or replace a file
// named after a branch there, and FETCH_HEAD a symlink to a file of the
// user's had it overwritten. Nothing outside the git dir is written, and
// the refs git did not write there are not written at all.
func TestTransportWritesOnlyTheRepo(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	wt, base := f.addWorktree(t, ctx, "x")
	commitFile(t, wt, "work.txt", "work\n", "the task's work")
	f.pushFromOtherClone(t, "new")
	gitDir := filepath.Join(f.repo, ".git")
	// The user's directory: another repo's refs, say.
	victim := t.TempDir()
	content := map[string]string{"main": base + "\n", "x": base + "\n", "HEAD": "ref: refs/heads/main\n"}
	precious := filepath.Join(t.TempDir(), "precious")
	writeFile(t, precious, "the user's\n")
	for name, c := range content {
		writeFile(t, filepath.Join(victim, name), c)
	}
	untouched := func(name string) {
		t.Helper()
		entries, _ := os.ReadDir(victim)
		if len(entries) != len(content) {
			t.Errorf("%s: the user's directory has %d entries, want %d", name, len(entries), len(content))
		}
		if data, _ := os.ReadFile(precious); string(data) != "the user's\n" {
			t.Errorf("%s: the user's file now has %q", name, data)
		}
		for n, c := range content {
			if data, _ := os.ReadFile(filepath.Join(victim, n)); string(data) != c {
				t.Errorf("%s: the user's file %s now has %q", name, n, data)
			}
		}
	}
	swap := func(rel, target string) (restore func()) {
		p := filepath.Join(gitDir, rel)
		must(t, os.MkdirAll(p, 0o755))
		must(t, os.Rename(p, p+".saved"))
		must(t, os.Symlink(target, p))
		return func() {
			must(t, os.Remove(p))
			must(t, os.Rename(p+".saved", p))
		}
	}

	restore := swap("refs/remotes/origin", victim)
	FetchOrigin(ctx, f.repo, to(f.origin), io.Discard)
	untouched("fetch, refs/remotes/origin a symlink")
	restore()

	restore = swap("logs/refs/remotes/origin", victim)
	FetchOrigin(ctx, f.repo, to(f.origin), io.Discard)
	untouched("fetch, its reflogs' dir a symlink")
	restore()

	os.Remove(filepath.Join(gitDir, "FETCH_HEAD"))
	must(t, os.Symlink(precious, filepath.Join(gitDir, "FETCH_HEAD")))
	if err := FetchOrigin(ctx, f.repo, to(f.origin), io.Discard); err != nil {
		t.Errorf("fetch: %v", err)
	}
	untouched("fetch, FETCH_HEAD a symlink")
	must(t, os.Remove(filepath.Join(gitDir, "FETCH_HEAD")))

	restore = swap("refs/remotes/origin/atl", victim)
	PushBranch(ctx, wt, to(f.origin), "atl/x", false, io.Discard)
	untouched("push, refs/remotes/origin/atl a symlink")
	restore()

	restore = swap("logs/refs/remotes/origin", victim)
	commitFile(t, wt, "more.txt", "more\n", "more work")
	PushBranch(ctx, wt, to(f.origin), "atl/x", false, io.Discard)
	untouched("push, its reflogs' dir a symlink")
	restore()

	// Without symlinks, the refs are where they belong.
	if err := FetchOrigin(ctx, f.repo, to(f.origin), io.Discard); err != nil {
		t.Fatal(err)
	}
	if got, want := git(t, f.repo, "rev-parse", "refs/remotes/origin/main"), git(t, f.origin, "rev-parse", "main"); got != want {
		t.Errorf("origin/main = %s after the fetch, want %s", got, want)
	}
	if err := PushBranch(ctx, wt, to(f.origin), "atl/x", false, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got, want := git(t, f.repo, "rev-parse", "refs/remotes/origin/atl/x"), git(t, wt, "rev-parse", "HEAD"); got != want {
		t.Errorf("origin/atl/x = %s after the push, want %s", got, want)
	}
}

// TestTransportKeepsTheUsersConditionalConfig: git runs a push or fetch in
// a git dir of atl's own, yet the user's config applies as for the repo,
// conditional includes too (a work identity's rules for repos under a
// directory, say).
func TestTransportKeepsTheUsersConditionalConfig(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	wt, _ := f.addWorktree(t, ctx, "x")
	commitFile(t, wt, "work.txt", "work\n", "the task's work")
	tip := f.pushFromOtherClone(t, "new")
	work := filepath.Join(t.TempDir(), "work.gitconfig")
	writeFile(t, work, "[url \""+f.origin+"\"]\n\tinsteadOf = work:\n")
	global := filepath.Join(t.TempDir(), "gitconfig")
	writeFile(t, global, "[includeIf \"gitdir:"+f.root+"/\"]\n\tpath = "+work+"\n"+
		"[includeIf \"gitdir:/nowhere/\"]\n\tpath = /nowhere/config\n")
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	o := Origin{URLs: []string{"work:"}}
	if err := FetchOrigin(ctx, f.repo, o, io.Discard); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if got := git(t, f.repo, "rev-parse", "origin/main"); got != tip {
		t.Errorf("origin/main = %s, want %s", got, tip)
	}
	if err := PushBranch(ctx, wt, o, "atl/x", false, io.Discard); err != nil {
		t.Fatalf("push: %v", err)
	}
	if got, want := git(t, f.origin, "rev-parse", "atl/x"), git(t, wt, "rev-parse", "HEAD"); got != want {
		t.Errorf("origin atl/x = %s, want %s", got, want)
	}
}

// TestReftableTransport: in a reftable repo a push and a fetch run on a copy
// of the stack and add their changes to the repo's as new tables, without
// following a symlink: a reftable dir that is a symlink to another
// reftable repo's is left alone, and so is a stack someone holds the lock
// of. HEAD and its branch are read for LastCommit.
func TestReftableTransport(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	if _, err := exec.Command("git", "init", "-q", "--ref-format=reftable", t.TempDir()).CombinedOutput(); err != nil {
		t.Skip("git without reftable")
	}
	repo := filepath.Join(f.root, "rt")
	git(t, f.root, "clone", "-q", "--ref-format=reftable", f.origin, repo)
	base := git(t, repo, "rev-parse", "origin/main")
	wt := filepath.Join(f.root, "wt-rt")
	if err := AddWorktree(ctx, repo, wt, "atl/rt", base, to(f.origin), testLock, ""); err != nil {
		t.Fatal(err)
	}
	commitFile(t, wt, "w.txt", "w\n", "work")
	head := git(t, wt, "rev-parse", "HEAD")
	if sha, subject, _, err := LastCommit(ctx, wt); err != nil || sha != head || subject != "work" {
		t.Errorf("LastCommit = %s %q, %v", sha, subject, err)
	}
	if err := PushBranch(ctx, repo, to(f.origin), "atl/rt", false, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := git(t, repo, "rev-parse", "refs/remotes/origin/atl/rt"); got != head {
		t.Errorf("origin/atl/rt = %s after the push, want %s", got, head)
	}
	tip := f.pushFromOtherClone(t, "new")
	if err := FetchOrigin(ctx, repo, to(f.origin), io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := git(t, repo, "rev-parse", "refs/remotes/origin/main"); got != tip {
		t.Errorf("origin/main = %s after the fetch, want %s", got, tip)
	}
	if got := git(t, wt, "rev-parse", "HEAD"); got != head {
		t.Errorf("the worktree's HEAD moved to %s", got)
	}
	git(t, repo, "fsck", "--no-progress")

	// Someone holds the stack's lock: nothing is written.
	lock := filepath.Join(repo, ".git", "reftable", "tables.list.lock")
	writeFile(t, lock, "")
	tip = f.pushFromOtherClone(t, "newer")
	if err := FetchOrigin(ctx, repo, to(f.origin), io.Discard); err == nil {
		t.Error("fetch under someone else's lock: no error")
	}
	must(t, os.Remove(lock))

	// The reftable dir a symlink to another reftable repo's.
	other := filepath.Join(t.TempDir(), "other")
	git(t, f.root, "init", "-q", "--ref-format=reftable", "-b", "main", other)
	commitFile(t, other, "o.txt", "o\n", "other")
	otherList, err := os.ReadFile(filepath.Join(other, ".git", "reftable", "tables.list"))
	must(t, err)
	stack := filepath.Join(repo, ".git", "reftable")
	must(t, os.Rename(stack, stack+".saved"))
	must(t, os.Symlink(filepath.Join(other, ".git", "reftable"), stack))
	FetchOrigin(ctx, repo, to(f.origin), io.Discard)
	PushBranch(ctx, repo, to(f.origin), "atl/rt", true, io.Discard)
	if list, _ := os.ReadFile(filepath.Join(other, ".git", "reftable", "tables.list")); string(list) != string(otherList) {
		t.Errorf("the other repo's stack changed:\n%s\nwas:\n%s", list, otherList)
	}
	must(t, os.Remove(stack))
	must(t, os.Rename(stack+".saved", stack))
	if err := FetchOrigin(ctx, repo, to(f.origin), io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := git(t, repo, "rev-parse", "refs/remotes/origin/main"); got != tip {
		t.Errorf("origin/main = %s after the last fetch, want %s", got, tip)
	}

	// A branch deleted in the stack.
	git(t, repo, "branch", "atl/gone", base)
	if err := DeleteBranchIfAt(ctx, repo, "atl/gone", head); err == nil {
		t.Error("deleted with a stale oid")
	}
	if err := DeleteBranchIfAt(ctx, repo, "atl/gone", base); err != nil {
		t.Fatal(err)
	}
	if out := git(t, repo, "for-each-ref", "refs/heads/atl/gone"); out != "" {
		t.Errorf("branch left: %s", out)
	}
	git(t, repo, "fsck", "--no-progress")
}

// TestDeleteBranchWritesOnlyTheRepo: deleting a task's branch (done,
// cancel, a rollback) in a clone whose refs/heads/atl, or packed-refs, a
// task made a symlink into a directory of the user's must not delete or
// rewrite the user's file there.
func TestDeleteBranchWritesOnlyTheRepo(t *testing.T) {
	ctx := context.Background()
	for _, del := range []struct {
		name string
		fn   func(repo, oid string) error
	}{
		{"DeleteBranch", func(repo, _ string) error { return DeleteBranch(ctx, repo, "atl/x") }},
		{"DeleteBranchIfAt", func(repo, oid string) error { return DeleteBranchIfAt(ctx, repo, "atl/x", oid) }},
	} {
		f := newFixture(t)
		tip := git(t, f.repo, "rev-parse", "HEAD")
		git(t, f.repo, "branch", "atl/x")
		victim := t.TempDir()
		writeFile(t, filepath.Join(victim, "x"), tip+"\n")
		atl := filepath.Join(f.repo, ".git", "refs", "heads", "atl")
		must(t, os.Rename(atl, atl+".saved"))
		must(t, os.Symlink(victim, atl))
		del.fn(f.repo, tip)
		if data, err := os.ReadFile(filepath.Join(victim, "x")); err != nil || string(data) != tip+"\n" {
			t.Errorf("%s, refs/heads/atl a symlink: the user's file is now %q, %v", del.name, data, err)
		}
		must(t, os.Remove(atl))
		must(t, os.Rename(atl+".saved", atl))

		// Packed, and packed-refs a symlink to the user's file.
		git(t, f.repo, "pack-refs", "--all")
		packed := filepath.Join(f.repo, ".git", "packed-refs")
		data, err := os.ReadFile(packed)
		must(t, err)
		users := filepath.Join(victim, "packed")
		writeFile(t, users, string(data))
		must(t, os.Remove(packed))
		must(t, os.Symlink(users, packed))
		del.fn(f.repo, tip)
		if got, _ := os.ReadFile(users); string(got) != string(data) {
			t.Errorf("%s, packed-refs a symlink: the user's file is now %q", del.name, got)
		}
		if fi, err := os.Lstat(packed); err == nil && fi.Mode()&os.ModeSymlink == 0 {
			// Replaced by a file of its own: the branch must be gone from it.
			if out := git(t, f.repo, "for-each-ref", "refs/heads/atl"); out != "" {
				t.Errorf("%s: branch left: %s", del.name, out)
			}
		}
	}
}

// TestDeleteBranchPacked: a packed branch (its peeled line too) leaves
// packed-refs, the other refs stay.
func TestDeleteBranchPacked(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	tip := git(t, f.repo, "rev-parse", "HEAD")
	git(t, f.repo, "branch", "atl/p")
	git(t, f.repo, "tag", "-a", "-m", "t", "v1")
	git(t, f.repo, "pack-refs", "--all")
	if err := DeleteBranchIfAt(ctx, f.repo, "atl/p", tip); err != nil {
		t.Fatal(err)
	}
	if out := git(t, f.repo, "for-each-ref", "--format=%(refname)"); strings.Contains(out, "atl/p") || !strings.Contains(out, "refs/tags/v1") || !strings.Contains(out, "refs/heads/main") {
		t.Errorf("refs after the delete:\n%s", out)
	}
	git(t, f.repo, "fsck", "--no-progress")
}

// reftableClone clones f's origin into a reftable repo and returns it, or
// skips t where git has no reftable.
func reftableClone(t *testing.T, f fixture) string {
	t.Helper()
	if _, err := exec.Command("git", "init", "-q", "--ref-format=reftable", t.TempDir()).CombinedOutput(); err != nil {
		t.Skip("git without reftable")
	}
	repo := filepath.Join(f.root, "rt")
	git(t, f.root, "clone", "-q", "--ref-format=reftable", f.origin, repo)
	return repo
}

// storeFetch is FetchOrigin up to the sync: git fetches into a store of
// repo's, which is returned for the test to sync.
func storeFetch(t *testing.T, ctx context.Context, repo string, origin Origin) *refStore {
	t.Helper()
	s, err := newRefStore(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	tr, err := newTransport(ctx, repo, origin, false)
	if err != nil {
		t.Fatal(err)
	}
	args := append(tr.args, "fetch", "--no-recurse-submodules", "--no-auto-gc", "--upload-pack="+packProgram(false, tr.local), tr.name)
	if err := runTransport(ctx, repo, io.Discard, s.env, args); err != nil {
		t.Fatal(err)
	}
	return s
}

// TestSyncKeepsRefsChangedMeanwhile: two fetches of a clone overlap (atl's
// gate runs each push or fetch as its own process). The one that started
// first, origin at X1, finishes last, after the other one, origin at X2:
// origin/main stays at X2, reported as changed meanwhile, not moved back.
// A ref the other one already put where this one would is no conflict.
func TestSyncKeepsRefsChangedMeanwhile(t *testing.T) {
	for _, format := range []string{"files", "reftable"} {
		t.Run(format, func(t *testing.T) {
			ctx := context.Background()
			f := newFixture(t)
			repo := f.repo
			if format == "reftable" {
				repo = reftableClone(t, f)
			}
			originMain := func() string { return git(t, repo, "rev-parse", "refs/remotes/origin/main") }

			// Both fetch the same tip.
			x := f.pushFromOtherClone(t, "a")
			s := storeFetch(t, ctx, repo, to(f.origin))
			if err := FetchOrigin(ctx, repo, to(f.origin), io.Discard); err != nil {
				t.Fatal(err)
			}
			if stale, err := s.sync(ctx, repo); err != nil || len(stale) > 0 {
				t.Errorf("sync after a fetch of the same tip: stale %v, %v", stale, err)
			}
			if got := originMain(); got != x {
				t.Errorf("origin/main = %s, want %s", got, x)
			}

			// The first one fetches X1, the second X2 and finishes first.
			x1 := f.pushFromOtherClone(t, "b")
			s = storeFetch(t, ctx, repo, to(f.origin))
			x2 := f.pushFromOtherClone(t, "c")
			if err := FetchOrigin(ctx, repo, to(f.origin), io.Discard); err != nil {
				t.Fatal(err)
			}
			stale, err := s.sync(ctx, repo)
			if err != nil {
				t.Fatal(err)
			}
			if got := originMain(); got != x2 {
				t.Errorf("origin/main = %s after the late sync, want %s (x1 %s)", got, x2, x1)
			}
			if len(stale) != 1 || stale[0] != "refs/remotes/origin/main" {
				t.Errorf("stale = %v, want refs/remotes/origin/main", stale)
			}
			if msg := staleError(stale).Error(); !strings.Contains(msg, "refs/remotes/origin/main changed meanwhile") || !strings.Contains(msg, "atl fetch") {
				t.Errorf("error = %q", msg)
			}
			if format == "files" {
				if _, err := os.Lstat(filepath.Join(repo, ".git", "refs", "remotes", "origin", "main.lock")); err == nil {
					t.Error("main.lock left behind")
				}
			}
			git(t, repo, "fsck", "--no-progress")
		})
	}
}

// TestFetchPrunesPackedRef: a prune deletes a remote-tracking ref whose
// loose file shadows an older packed value: the ref is gone, packed line
// too, not back at the older value.
func TestFetchPrunesPackedRef(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	other := filepath.Join(f.root, "o")
	git(t, f.root, "clone", "-q", f.origin, other)
	git(t, other, "push", "-q", "origin", "main:feature")
	if err := FetchOrigin(ctx, f.repo, to(f.origin), io.Discard); err != nil {
		t.Fatal(err)
	}
	git(t, f.repo, "pack-refs", "--all")
	commitFile(t, other, "f.txt", "f\n", "f")
	git(t, other, "push", "-q", "origin", "HEAD:feature")
	if err := FetchOrigin(ctx, f.repo, to(f.origin), io.Discard); err != nil {
		t.Fatal(err)
	}
	git(t, other, "push", "-q", "origin", ":feature")
	cfg := filepath.Join(f.root, "gitconfig")
	writeFile(t, cfg, "[fetch]\n\tprune = true\n")
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	if err := FetchOrigin(ctx, f.repo, to(f.origin), io.Discard); err != nil {
		t.Fatal(err)
	}
	if out := git(t, f.repo, "for-each-ref", "refs/remotes/origin/feature"); out != "" {
		t.Errorf("pruned ref still there: %s", out)
	}
	if data, err := os.ReadFile(filepath.Join(f.repo, ".git", "packed-refs")); err != nil || strings.Contains(string(data), "refs/remotes/origin/feature") {
		t.Errorf("packed-refs after the prune (%v):\n%s", err, data)
	}
	if out := git(t, f.repo, "for-each-ref", "--format=%(refname)", "refs/remotes/origin/main"); out != "refs/remotes/origin/main" {
		t.Errorf("origin/main: %q", out)
	}
	git(t, f.repo, "fsck", "--no-progress")
}

// TestFetchPruneReadsOnlyUserConfig: fetch's prune preferences in the
// repo's own config, and remote.origin.prune even in the user's, do not
// apply (docs/git.md says so); fetch.prune in the user's global config
// does.
func TestFetchPruneReadsOnlyUserConfig(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	other := filepath.Join(f.root, "o")
	git(t, f.root, "clone", "-q", f.origin, other)
	git(t, other, "push", "-q", "origin", "main:feature")
	if err := FetchOrigin(ctx, f.repo, to(f.origin), io.Discard); err != nil {
		t.Fatal(err)
	}
	git(t, other, "push", "-q", "origin", ":feature")
	git(t, f.repo, "config", "fetch.prune", "true")
	git(t, f.repo, "config", "remote.origin.prune", "true")
	cfg := filepath.Join(f.root, "gitconfig")
	writeFile(t, cfg, "[remote \"origin\"]\n\tprune = true\n")
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	if err := FetchOrigin(ctx, f.repo, to(f.origin), io.Discard); err != nil {
		t.Fatal(err)
	}
	if out := git(t, f.repo, "for-each-ref", "--format=%(refname)", "refs/remotes/origin/feature"); out != "refs/remotes/origin/feature" {
		t.Errorf("repo prune prefs applied: origin/feature = %q", out)
	}
	writeFile(t, cfg, "[fetch]\n\tprune = true\n")
	if err := FetchOrigin(ctx, f.repo, to(f.origin), io.Discard); err != nil {
		t.Fatal(err)
	}
	if out := git(t, f.repo, "for-each-ref", "refs/remotes/origin/feature"); out != "" {
		t.Errorf("global fetch.prune not applied: %s", out)
	}
}

// TestFetchPrunesDFConflict: a prune that swaps a remote-tracking ref for
// one where it was a directory (origin/a/b gone, origin/a new), or the
// other way round, deletes before it creates, as git does: the fetch
// succeeds and leaves only the new ref, whether the old one was loose or
// packed.
func TestFetchPrunesDFConflict(t *testing.T) {
	for _, tc := range []struct {
		name     string
		old, new string
		packed   bool
	}{
		{"loose", "a/b", "a", false},
		{"packed", "a/b", "a", true},
		{"file to dir", "a", "a/b", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFixture(t)
			other := filepath.Join(f.root, "o")
			git(t, f.root, "clone", "-q", f.origin, other)
			git(t, other, "push", "-q", "origin", "main:"+tc.old)
			if err := FetchOrigin(ctx, f.repo, to(f.origin), io.Discard); err != nil {
				t.Fatal(err)
			}
			if tc.packed {
				git(t, f.repo, "pack-refs", "--all")
			}
			git(t, other, "push", "-q", "origin", ":"+tc.old)
			git(t, other, "push", "-q", "origin", "main:"+tc.new)
			cfg := filepath.Join(f.root, "gitconfig")
			writeFile(t, cfg, "[fetch]\n\tprune = true\n")
			t.Setenv("GIT_CONFIG_GLOBAL", cfg)
			if err := FetchOrigin(ctx, f.repo, to(f.origin), io.Discard); err != nil {
				t.Fatal(err)
			}
			got := git(t, f.repo, "for-each-ref", "--format=%(refname)", "refs/remotes/origin/a", "refs/remotes/origin/a/b")
			if want := "refs/remotes/origin/" + tc.new; got != want {
				t.Errorf("refs after the prune: %q, want %q", got, want)
			}
			git(t, f.repo, "fsck", "--no-progress")
		})
	}
}

// TestDeleteBranchPackedThenAdvanced: a branch packed (git gc, pack-refs)
// that then got a commit has a loose ref ahead of its packed line. Deleting
// it at its tip, or forced, removes both and leaves the other refs; at the
// older, packed id it is refused.
func TestDeleteBranchPackedThenAdvanced(t *testing.T) {
	for _, tc := range []struct {
		name string
		del  func(ctx context.Context, repo, tip string) error
	}{
		{"DeleteBranchIfAt", func(ctx context.Context, repo, tip string) error { return DeleteBranchIfAt(ctx, repo, "atl/p", tip) }},
		{"DeleteBranch", func(ctx context.Context, repo, _ string) error { return DeleteBranch(ctx, repo, "atl/p") }},
	} {
		for _, format := range []string{"files", "reftable"} {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				ctx := context.Background()
				f := newFixture(t)
				if format == "reftable" {
					f.repo = reftableClone(t, f)
				}
				wt, _ := f.addWorktree(t, ctx, "p")
				commitFile(t, wt, "one.txt", "1\n", "one")
				old := git(t, wt, "rev-parse", "HEAD")
				git(t, f.repo, "tag", "-a", "-m", "t", "v1")
				git(t, f.repo, "pack-refs", "--all")
				commitFile(t, wt, "two.txt", "2\n", "two")
				tip := git(t, wt, "rev-parse", "HEAD")
				must(t, RemoveWorktree(ctx, f.repo, wt, false))
				packed := filepath.Join(f.repo, ".git", "packed-refs")
				if format == "files" {
					if data, _ := os.ReadFile(packed); !strings.Contains(string(data), old+" refs/heads/atl/p\n") {
						t.Fatalf("atl/p not packed at %s:\n%s", old, data)
					}
				}

				if err := DeleteBranchIfAt(ctx, f.repo, "atl/p", old); err == nil {
					t.Error("deleted at the packed, older id")
				}
				if got := git(t, f.repo, "rev-parse", "refs/heads/atl/p"); got != tip {
					t.Fatalf("atl/p = %s after the refused delete, want %s", got, tip)
				}
				if err := tc.del(ctx, f.repo, tip); err != nil {
					t.Fatal(err)
				}
				out := git(t, f.repo, "for-each-ref", "--format=%(refname)")
				for _, want := range []string{"refs/heads/main", "refs/remotes/origin/main", "refs/tags/v1"} {
					if !strings.Contains(out, want+"\n") && !strings.HasSuffix(out, want) {
						t.Errorf("%s gone; refs:\n%s", want, out)
					}
				}
				if strings.Contains(out, "atl/p") {
					t.Errorf("branch left; refs:\n%s", out)
				}
				if format == "files" {
					if data, _ := os.ReadFile(packed); strings.Contains(string(data), "atl/p") {
						t.Errorf("packed-refs still has it:\n%s", data)
					}
					for _, lock := range []string{"packed-refs.lock", "refs/heads/atl/p.lock"} {
						if _, err := os.Lstat(filepath.Join(f.repo, ".git", lock)); err == nil {
							t.Errorf("%s left behind", lock)
						}
					}
				}
				git(t, f.repo, "fsck", "--no-progress")
			})
		}
	}
}

// TestSyncShallowOnlyIfUnchanged: the shallow file of a shallow clone is
// replaced (or removed) only while it is what it was when the push or
// fetch started.
func TestSyncShallowOnlyIfUnchanged(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.pushFromOtherClone(t, "a")
	repo := filepath.Join(f.root, "shallow")
	git(t, f.root, "clone", "-q", "--depth", "1", "file://"+f.origin, repo)
	path := filepath.Join(repo, ".git", "shallow")
	orig, err := os.ReadFile(path)
	must(t, err)
	git(t, f.root, "clone", "-q", "--depth", "2", "file://"+f.origin, filepath.Join(f.root, "deeper"))
	deeper, err := os.ReadFile(filepath.Join(f.root, "deeper", ".git", "shallow"))
	must(t, err)
	meanwhile := "0123456789012345678901234567890123456789\n"

	s, err := newRefStore(ctx, repo)
	must(t, err)
	defer s.close()
	writeFile(t, filepath.Join(s.dir, "shallow"), string(deeper)) // git deepened it
	writeFile(t, path, meanwhile)
	stale, err := s.sync(ctx, repo)
	if err != nil || len(stale) != 1 || stale[0] != "shallow" {
		t.Errorf("sync, shallow changed meanwhile: stale %v, %v", stale, err)
	}
	if data, _ := os.ReadFile(path); string(data) != meanwhile {
		t.Errorf("shallow = %q, want %q", data, meanwhile)
	}

	writeFile(t, path, string(orig))
	if stale, err := s.sync(ctx, repo); err != nil || len(stale) > 0 {
		t.Errorf("sync: stale %v, %v", stale, err)
	}
	if data, _ := os.ReadFile(path); string(data) != string(deeper) {
		t.Errorf("shallow = %q, want %q", data, deeper)
	}

	writeFile(t, path, string(orig))
	must(t, os.Remove(filepath.Join(s.dir, "shallow"))) // git unshallowed it
	if stale, err := s.sync(ctx, repo); err != nil || len(stale) > 0 {
		t.Errorf("sync, unshallowed: stale %v, %v", stale, err)
	}
	if _, err := os.Lstat(path); err == nil {
		t.Error("shallow still there")
	}
	if _, err := os.Lstat(path + ".lock"); err == nil {
		t.Error("shallow.lock left behind")
	}
}

// TestFetchRetriesWhenRefsChangedMeanwhile: another fetch of the clone
// finishes while one is between git's fetch and its sync, moving
// origin/main to a newer tip (and origin moves on again). FetchOrigin's
// sync finds the ref changed meanwhile and fetches once more, from the
// refs as they are then: that one is clean, so the fetch succeeds,
// origin/main at origin's newest tip. A ref that changes meanwhile both
// times is reported, left at what the other fetch put there.
func TestFetchRetriesWhenRefsChangedMeanwhile(t *testing.T) {
	for _, format := range []string{"files", "reftable"} {
		t.Run(format, func(t *testing.T) {
			ctx := context.Background()
			f := newFixture(t)
			repo := f.repo
			if format == "reftable" {
				repo = reftableClone(t, f)
			}
			t.Cleanup(func() { beforeFetchSync = nil })
			var syncs, pushes int
			var fetched string // what the other fetch put in origin/main
			push := func() {
				pushes++
				f.pushFromOtherClone(t, fmt.Sprintf("other%d", pushes))
			}
			// The other fetch, overlapping the first times syncs: a whole
			// FetchOrigin, then origin moves on.
			overlap := func(times int) func() {
				return func() {
					if syncs++; syncs > times {
						return
					}
					hook := beforeFetchSync
					beforeFetchSync = nil
					defer func() { beforeFetchSync = hook }()
					push()
					if err := FetchOrigin(ctx, repo, to(f.origin), io.Discard); err != nil {
						t.Fatal(err)
					}
					fetched = git(t, repo, "rev-parse", "refs/remotes/origin/main")
					push()
				}
			}
			originMain := func() string { return git(t, repo, "rev-parse", "refs/remotes/origin/main") }

			push()
			beforeFetchSync = overlap(1)
			if err := FetchOrigin(ctx, repo, to(f.origin), io.Discard); err != nil {
				t.Errorf("fetch, a clean retry: %v", err)
			}
			if syncs != 2 {
				t.Errorf("synced %d times, want 2 (a retry)", syncs)
			}
			if got, want := originMain(), git(t, f.origin, "rev-parse", "main"); got != want {
				t.Errorf("origin/main = %s, want origin's newest %s", got, want)
			}

			syncs = 0
			push()
			beforeFetchSync = overlap(2)
			err := FetchOrigin(ctx, repo, to(f.origin), io.Discard)
			if err == nil || !strings.Contains(err.Error(), "refs/remotes/origin/main changed meanwhile") {
				t.Errorf("fetch, changed meanwhile twice: %v", err)
			}
			if syncs != 2 {
				t.Errorf("synced %d times, want 2 (one retry)", syncs)
			}
			if got := originMain(); got != fetched {
				t.Errorf("origin/main = %s, want the other fetch's %s", got, fetched)
			}
			git(t, repo, "fsck", "--no-progress")
		})
	}
}
