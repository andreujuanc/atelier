package gitx

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestCheckWorktree: only a real directory that is a worktree of the given
// clone passes.
func TestCheckWorktree(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	wt, _ := f.addWorktree(t, ctx, "x")
	if err := CheckWorktree(ctx, wt, f.repo); err != nil {
		t.Fatalf("a worktree of the clone: %v", err)
	}
	other := newFixture(t)
	otherWT, _ := other.addWorktree(t, ctx, "y")

	path := filepath.Join(t.TempDir(), "api")
	if err := CheckWorktree(ctx, path, f.repo); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: %v, want ErrNotExist", err)
	}
	for name, setup := range map[string]func(){
		"a symlink to the worktree itself": func() { must(t, os.Symlink(wt, path)) },
		"a symlink to another clone":       func() { must(t, os.Symlink(other.repo, path)) },
		"another clone's worktree":         func() { must(t, os.Symlink(otherWT, path)) },
		"a .git file pointing elsewhere": func() {
			must(t, os.Mkdir(path, 0o755))
			writeFile(t, filepath.Join(path, ".git"), "gitdir: "+filepath.Join(other.repo, ".git")+"\n")
		},
		"a plain directory": func() { must(t, os.Mkdir(path, 0o755)) },
		"a subdirectory of the worktree": func() {
			must(t, os.Mkdir(filepath.Join(wt, "sub"), 0o755))
			path = filepath.Join(wt, "sub")
		},
	} {
		saved := path
		setup()
		if err := CheckWorktree(ctx, path, f.repo); err == nil {
			t.Errorf("%s: passed", name)
		}
		os.RemoveAll(path)
		path = saved
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// TestWorktreeOddPaths: a path is git's output as it is, whitespace and
// newlines at its end included (the clone's own path too). A clone path
// that a plain alternates line cannot hold (newline, quote, backslash) is
// still read through the C-quoted line alternatesLine writes.
func TestWorktreeOddPaths(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"trailing space ", "trailing newline\n", " leading space", "new\nline", `quote"and\backslash`} {
		f := newFixture(t)
		repo := filepath.Join(f.root, "clone "+name)
		git(t, f.root, "clone", "-q", f.origin, repo)
		f.repo = repo
		base, err := RevParse(ctx, repo, "origin/main")
		if err != nil {
			t.Fatal(err)
		}
		wt := filepath.Join(f.root, "wt "+name)
		if err := AddWorktree(ctx, repo, wt, "atl/x", base, to(f.origin), testLock, ""); err != nil {
			t.Fatalf("%q: %v", name, err)
		}
		if !IsRepo(t.Context(), repo) || !IsRepo(t.Context(), wt) {
			t.Errorf("%q: IsRepo(clone) = %v, IsRepo(worktree) = %v", name, IsRepo(t.Context(), repo), IsRepo(t.Context(), wt))
		}
		if err := CheckWorktree(ctx, wt, repo); err != nil {
			t.Errorf("%q: %v", name, err)
		}
		if err := RemoveWorktree(ctx, repo, wt, false); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
}

// TestAlternatesLine: a path goes into objects/info/alternates as it is
// unless a plain line cannot hold it (git reads a leading quote as
// C-quoting, a leading # as a comment, a newline as the line's end): then
// it is C-quoted as git unquotes it, quote and backslash escaped and
// control characters in octal.
func TestAlternatesLine(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"/repos/api/.git/objects", "/repos/api/.git/objects"},
		{"/a b/#c/objects", "/a b/#c/objects"},
		{"#objects", `"#objects"`},
		{`/a"b\c/objects`, `"/a\"b\\c/objects"`},
		{"\"/a/objects\"", `"\"/a/objects\""`},
		{"/a\nb\rc\td\x7fe/objects", `"/a\012b\015c\011d\177e/objects"`},
	} {
		if got := alternatesLine(tc.in); got != tc.want {
			t.Errorf("alternatesLine(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

// TestReplaceRefsAreNotRead: a task writes the clone's git dir, refs/replace
// too. A replace ref for the task's base commit that is a symlink to a
// branch of another repo on the host (whose objects it has) would have
// atl's git on the host show that repo's history and files as the task's
// (atl diff, atl show: what the assistant reads).
func TestReplaceRefsAreNotRead(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	wt, base := f.addWorktree(t, ctx, "x")
	secret := filepath.Join(t.TempDir(), "secret")
	git(t, f.root, "init", "-q", "-b", "main", secret)
	commitFile(t, secret, "creds", "hunter2\n", "the user's private work")
	// Its objects in the clone (alternates are refused: TestHostGitReadsOnlyTheRepo).
	git(t, f.repo, "fetch", "-q", secret, "main")
	commitFile(t, wt, "work.txt", "work\n", "the task's work")
	head := git(t, wt, "rev-parse", "HEAD")
	for _, id := range []string{base, head} {
		replace := filepath.Join(f.repo, ".git", "refs", "replace", id)
		must(t, os.MkdirAll(filepath.Dir(replace), 0o755))
		must(t, os.Symlink(filepath.Join(secret, ".git", "refs", "heads", "main"), replace))
	}
	var out bytes.Buffer
	if err := Diff(ctx, wt, base, false, &out, ""); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "hunter2") {
		t.Errorf("diff shows another repo's file:\n%s", out.String())
	}
	if _, subject, _, err := LastCommit(ctx, wt); err != nil || strings.Contains(subject, "private") {
		t.Errorf("last commit = %q, %v", subject, err)
	}
}

// TestAddBranchWorktreeRefusesABranchInUse: as git does, a branch that
// another worktree is rebasing or bisecting is refused too.
func TestAddBranchWorktreeRefusesABranchInUse(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	git(t, f.repo, "branch", "atl/r")
	git(t, f.repo, "branch", "atl/b")
	git(t, f.repo, "branch", "atl/free")
	other, _ := f.addWorktree(t, ctx, "other")
	otherGit := git(t, other, "rev-parse", "--absolute-git-dir")
	writeFile(t, filepath.Join(f.repo, ".git", "rebase-merge", "head-name"), "refs/heads/atl/r\n")
	writeFile(t, filepath.Join(otherGit, "BISECT_START"), "atl/b\n")
	for _, b := range []string{"atl/r", "atl/b", "atl/other", "main"} {
		if err := AddBranchWorktree(ctx, f.repo, filepath.Join(f.root, "wt-"+filepath.Base(b)), b, to(f.origin), testLock, ""); err == nil {
			t.Errorf("%s, in use: added", b)
		}
	}
	if err := AddBranchWorktree(ctx, f.repo, filepath.Join(f.root, "wt-free"), "atl/free", to(f.origin), testLock, ""); err != nil {
		t.Errorf("a free branch: %v", err)
	}
}

// TestWorktreesInAReftableRepo: a clone whose refs are in reftable (git
// 3's default) gets working worktrees, and its branches push.
func TestWorktreesInAReftableRepo(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	if _, err := exec.Command("git", "init", "-q", "--ref-format=reftable", t.TempDir()).CombinedOutput(); err != nil {
		t.Skip("git without reftable")
	}
	repo := filepath.Join(f.root, "rt")
	git(t, f.root, "clone", "-q", "--ref-format=reftable", f.origin, repo)
	base, err := RevParse(ctx, repo, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(f.root, "wt-rt")
	if err := AddWorktree(ctx, repo, wt, "atl/rt", base, to(f.origin), testLock, ""); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(wt, "README.md")); err != nil || string(b) != "hello\n" {
		t.Fatalf("README.md = %q, %v", b, err)
	}
	if br := git(t, wt, "branch", "--show-current"); br != "atl/rt" {
		t.Errorf("branch %q", br)
	}
	if st := git(t, wt, "status", "--porcelain"); st != "" {
		t.Errorf("status:\n%s", st)
	}
	commitFile(t, wt, "w.txt", "w\n", "work")
	if err := PushBranch(ctx, repo, to(f.origin), "atl/rt", false, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got, want := git(t, f.origin, "rev-parse", "atl/rt"), git(t, wt, "rev-parse", "HEAD"); got != want {
		t.Errorf("origin atl/rt = %s, want %s", got, want)
	}
	if err := RemoveWorktree(ctx, repo, wt, false); err != nil {
		t.Fatal(err)
	}
	if err := AddBranchWorktree(ctx, repo, wt, "atl/rt", to(f.origin), testLock, ""); err != nil {
		t.Fatal(err)
	}
	if st := git(t, wt, "status", "--porcelain"); st != "" {
		t.Errorf("status after re-add:\n%s", st)
	}
}
