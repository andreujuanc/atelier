package gitx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// logGit puts a git first on PATH that logs its arguments, a line per run,
// then runs the real git. The returned func counts the runs since logGit
// whose arguments contain each of args, in order and adjacent.
func logGit(t *testing.T) func(args ...string) int {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	writeFile(t, filepath.Join(bin, "git"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '"+log+"'\nexec '"+real+"' \"$@\"\n")
	if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func(args ...string) int {
		t.Helper()
		data, err := os.ReadFile(log)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		n := 0
		for _, line := range strings.Split(string(data), "\n") {
			if strings.Contains(line+" ", " "+strings.Join(args, " ")+" ") {
				n++
			}
		}
		return n
	}
}

// TestGitRunsOnce: what one git run says is not asked for again.
func TestGitRunsOnce(t *testing.T) {
	ctx := context.Background()
	for _, reftable := range []bool{false, true} {
		f := newFixture(t)
		if reftable {
			if _, err := exec.Command("git", "init", "--ref-format=reftable", t.TempDir()).CombinedOutput(); err != nil {
				t.Log("git cannot make reftable repos:", err)
				continue
			}
			f.repo = filepath.Join(f.root, "reftable")
			git(t, f.root, "clone", "-q", "--ref-format=reftable", f.origin, f.repo)
		}
		base, err := RevParse(ctx, f.repo, "origin/main")
		if err != nil {
			t.Fatal(err)
		}
		count := logGit(t)
		wt := filepath.Join(f.root, "wt")
		if err := AddWorktree(ctx, f.repo, wt, "atl/x", base, to(f.origin), testLock, ""); err != nil {
			t.Fatal(err)
		}
		if n := count("rev-parse", "--show-ref-format"); n != 1 {
			t.Errorf("reftable=%v: AddWorktree asked for the ref format %d times, want 1", reftable, n)
		}
		if n := count("config", "--get") + count("config", "-z", "--get-regexp"); n != 1 {
			t.Errorf("reftable=%v: AddWorktree read the repo's checkout settings in %d runs, want 1", reftable, n)
		}

		count = logGit(t)
		if _, _, _, err := LastCommit(ctx, wt); err != nil {
			t.Fatal(err)
		}
		if n := count("rev-parse", "--show-ref-format"); n != 1 {
			t.Errorf("reftable=%v: LastCommit asked for the ref format %d times, want 1", reftable, n)
		}
		if n, all := count("--absolute-git-dir", "--git-common-dir"), count("--git-common-dir"); n != 1 || all != 1 {
			t.Errorf("reftable=%v: LastCommit asked for the git dirs in %d runs, %d together; want 1, together", reftable, all, n)
		}

		count = logGit(t)
		if b, err := IntegrationBranch(ctx, f.repo); err != nil || b != "main" {
			t.Fatalf("IntegrationBranch = %q, %v", b, err)
		}
		if n := count("remote"); n != 1 {
			t.Errorf("reftable=%v: IntegrationBranch listed remotes %d times, want 1", reftable, n)
		}
	}
}

// TestCheckGitDirsOddPaths: the git dir and common git dir come out right
// from the one git run, and from one run each where a path has a newline
// in it.
func TestCheckGitDirsOddPaths(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"plain", "trailing space ", "new\nline", "trailing newline\n"} {
		f := newFixture(t)
		repo := filepath.Join(f.root, "clone "+name)
		git(t, f.root, "clone", "-q", f.origin, repo)
		wt := filepath.Join(f.root, "wt "+name)
		git(t, repo, "worktree", "add", "-q", "-b", "x", wt)
		common := filepath.Join(repo, ".git")
		ids, err := os.ReadDir(filepath.Join(common, "worktrees"))
		if err != nil || len(ids) != 1 {
			t.Fatalf("%q: worktrees %v, %v", name, ids, err)
		}
		for dir, want := range map[string]string{repo: common, wt: filepath.Join(common, "worktrees", ids[0].Name())} {
			gitDir, gotCommon, err := checkGitDirs(ctx, dir)
			if err != nil {
				t.Fatalf("%q: %v", dir, err)
			}
			if !samePath(gitDir, want) || !samePath(gotCommon, common) || gitDir != filepath.Clean(gitDir) {
				t.Errorf("checkGitDirs(%q) = %q, %q; want %q, %q", dir, gitDir, gotCommon, want, common)
			}
		}
	}
}

// TestAddWorktreeCopiesCheckoutSettings: the repo's checkout settings are
// copied as git reads them: the last value of each, one from a file the
// user's config includes too, and none for one whose last value is empty
// (set with no "=").
func TestAddWorktreeCopiesCheckoutSettings(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	base := git(t, f.repo, "rev-parse", "HEAD")
	global, inc := filepath.Join(f.root, "global"), filepath.Join(f.root, "inc")
	writeFile(t, inc, "[core]\n\teol = crlf\n")
	writeFile(t, global, "[core]\n\tautocrlf = false\n\teol = lf\n[include]\n\tpath = "+inc+"\n")
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	git(t, f.repo, "config", "--add", "core.autocrlf", "input")
	git(t, f.repo, "config", "--add", "core.autocrlf", "true")
	cfg := filepath.Join(f.repo, ".git", "config")
	data, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, cfg, string(data)+"[core]\n\tsymlinks = false\n\tsymlinks\n")

	vals := configValues(ctx, f.repo, checkoutKeys...)
	for _, k := range checkoutKeys {
		if got, want := vals[k], ConfigValue(ctx, f.repo, k); got != want {
			t.Errorf("configValues[%s] = %q, ConfigValue = %q", k, got, want)
		}
	}
	if vals["core.autocrlf"] != "true" || vals["core.eol"] != "crlf" || vals["core.symlinks"] != "" {
		t.Errorf("configValues = %q", vals)
	}

	wt := filepath.Join(f.root, "wt")
	if err := AddWorktree(ctx, f.repo, wt, "atl/x", base, to(f.origin), testLock, ""); err != nil {
		t.Fatal(err)
	}
	// core.autocrlf true, the last value: CRLF.
	if got, err := os.ReadFile(filepath.Join(wt, "README.md")); err != nil || string(got) != "hello\r\n" {
		t.Errorf("README.md = %q, %v; want %q", got, err, "hello\r\n")
	}
}
