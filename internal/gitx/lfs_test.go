package gitx

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/nofollow"
)

const lfsFilterConfig = "[filter \"lfs\"]\n\tclean = git-lfs clean -- %f\n\tsmudge = git-lfs smudge -- %f\n\tprocess = git-lfs filter-process\n\trequired = true\n"

// lfsOn turns git-lfs on in the user's config, as `git lfs install` does.
func lfsOn(t *testing.T) {
	t.Helper()
	global := filepath.Join(t.TempDir(), "gitconfig")
	writeFile(t, global, lfsFilterConfig)
	t.Setenv("GIT_CONFIG_GLOBAL", global)
}

func lfsID(content string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(content))) }

// commitPointers commits to dir a git-lfs pointer <name>.bin per content,
// written as they are (no filter runs), with .gitattributes.
func commitPointers(t *testing.T, dir string, contents map[string]string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, ".gitattributes"), "*.bin filter=lfs -text\n")
	for name, c := range contents {
		writeFile(t, filepath.Join(dir, name+".bin"),
			fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", lfsID(c), len(c)))
	}
	off := []string{"-c", "filter.lfs.process=", "-c", "filter.lfs.clean=", "-c", "filter.lfs.required=false"}
	git(t, dir, append(off, "add", ".")...)
	git(t, dir, append(off, "commit", "-q", "-m", "pointers")...)
}

// TestLFSStorageIsNotTheRepos: git-lfs runs with a storage directory of
// atl's own in scratch, whatever the repo's config says, and finds no way
// to the repo's through the alternates; the directory is then gone.
func TestLFSStorageIsNotTheRepos(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	bin, scratch := t.TempDir(), filepath.Join(t.TempDir(), "run")
	log := filepath.Join(bin, "log")
	writeFile(t, filepath.Join(bin, "git-lfs"), `#!/bin/sh
s=$(git config lfs.storage)
[ -d "$s" ] || s="missing $s"
printf '%s\n' "$s" >> '`+log+`'
o=$(cat "$(git rev-parse --git-path objects)/info/alternates" 2>/dev/null) &&
[ -d "$(dirname "$o")/lfs" ] && echo "alternate $o" >> '`+log+`'
exit 1
`)
	must(t, os.Chmod(filepath.Join(bin, "git-lfs"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	commitPointers(t, f.repo, map[string]string{"a": "content"})
	must(t, os.MkdirAll(filepath.Join(f.repo, ".git", "lfs", "objects"), 0o755))
	lfsOn(t)
	check := func(what string) {
		t.Helper()
		data, err := os.ReadFile(log)
		if err != nil {
			t.Fatalf("%s: git-lfs did not run: %v", what, err)
		}
		for _, l := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if filepath.Dir(l) != scratch {
				t.Errorf("%s: lfs.storage %q, want a directory in %s", what, l, scratch)
			}
		}
		if left, err := os.ReadDir(scratch); err != nil || len(left) != 0 {
			t.Errorf("%s: left in scratch: %v, %v", what, left, err)
		}
		os.Remove(log)
	}

	AddWorktree(ctx, f.repo, filepath.Join(f.root, "wt"), "atl/x", "HEAD", to(f.origin), testLock, scratch) // fails, as the filter
	check("AddWorktree")

	git(t, f.repo, "config", "lfs.storage", t.TempDir()) // a checkout refuses it
	writeFile(t, filepath.Join(f.repo, "a.bin"), "changed")
	Diff(ctx, f.repo, "HEAD", false, &bytes.Buffer{}, scratch)
	check("Diff")
}

// TestLFSStoreTake: the objects the index's pointers name come from the
// repo's .git/lfs as regular files only, through no symlink.
func TestLFSStoreTake(t *testing.T) {
	ctx := context.Background()
	const secret = "the user's secret"
	for _, link := range []string{"", "object", "aa", "objects", "lfs"} {
		t.Run("symlink "+link, func(t *testing.T) {
			f := newFixture(t)
			victim := t.TempDir()
			lfs := filepath.Join(f.repo, ".git", "lfs")
			oid := lfsID(secret)
			// Where the file is, as seen from the symlink.
			at := map[string]string{"": filepath.Join(lfs, lfsObject(oid)), "object": filepath.Join(victim, "key"),
				"aa": filepath.Join(victim, oid[2:4], oid), "objects": filepath.Join(victim, oid[:2], oid[2:4], oid),
				"lfs": filepath.Join(victim, lfsObject(oid))}[link]
			writeFile(t, at, secret)
			switch from := map[string]string{"object": lfsObject(oid), "aa": "objects/" + oid[:2], "objects": "objects", "lfs": "."}[link]; link {
			case "":
			case "object":
				must(t, os.MkdirAll(filepath.Dir(filepath.Join(lfs, from)), 0o755))
				must(t, os.Symlink(at, filepath.Join(lfs, from)))
			default:
				must(t, os.MkdirAll(filepath.Dir(filepath.Join(lfs, from)), 0o755))
				must(t, os.Symlink(victim, filepath.Join(lfs, from)))
			}
			// Another object, cut short, and one that is not there.
			if link == "" {
				writeFile(t, filepath.Join(lfs, lfsObject(lfsID("short"))), "sho")
			}
			commitPointers(t, f.repo, map[string]string{"a": secret, "same": secret, "b": "short", "c": "absent"})
			writeFile(t, filepath.Join(f.repo, "big.bin"), strings.Repeat("not a pointer\n", 1000))
			git(t, f.repo, "add", ".")

			gitDir, err := nofollow.Open(filepath.Join(f.repo, ".git"))
			must(t, err)
			defer gitDir.Close()
			s, err := newLFSStore("")
			must(t, err)
			defer s.close()
			s.take(ctx, gitDir, f.repo, nil)
			var got []string
			filepath.WalkDir(s.dir, func(path string, e os.DirEntry, _ error) error {
				if !e.IsDir() {
					got = append(got, path)
				}
				return nil
			})
			var want []string
			if link == "" {
				want = []string{filepath.Join(s.dir, lfsObject(oid))}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("store holds %q, want %q", got, want)
			}
			if link == "" {
				if data, err := os.ReadFile(got[0]); err != nil || string(data) != secret {
					t.Errorf("object = %q, %v", data, err)
				}
			}
		})
	}
}

// TestLFSStoreGiveBack: what git-lfs downloaded goes into the repo's
// .git/lfs, in place of a symlink there and never through one.
func TestLFSStoreGiveBack(t *testing.T) {
	repo, victim := t.TempDir(), t.TempDir()
	s, err := newLFSStore("")
	must(t, err)
	defer s.close()
	oid := lfsID("downloaded")
	writeFile(t, filepath.Join(s.dir, lfsObject(oid)), "downloaded")
	writeFile(t, filepath.Join(s.dir, "objects", "note"), "not an object")
	key := filepath.Join(victim, "key")
	writeFile(t, key, "mine")
	d, err := nofollow.Open(repo)
	must(t, err)
	defer d.Close()

	must(t, os.Symlink(victim, filepath.Join(repo, "lfs")))
	s.giveBack(d)
	if ents, _ := os.ReadDir(victim); len(ents) != 1 {
		t.Errorf("written through .git/lfs: %v", ents)
	}

	must(t, os.Remove(filepath.Join(repo, "lfs")))
	obj := filepath.Join(repo, "lfs", lfsObject(oid))
	must(t, os.MkdirAll(filepath.Dir(obj), 0o755))
	must(t, os.Symlink(key, obj))
	s.giveBack(d)
	if fi, err := os.Lstat(obj); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("object: %v, %v", fi, err)
	}
	if data, _ := os.ReadFile(obj); string(data) != "downloaded" {
		t.Errorf("object = %q", data)
	}
	if data, _ := os.ReadFile(key); string(data) != "mine" {
		t.Errorf("the symlink's target = %q", data)
	}
	if ents, _ := os.ReadDir(filepath.Dir(obj)); len(ents) != 1 {
		t.Errorf("left beside the object: %v", ents)
	}

	// Where they cannot be linked (another file system), copied.
	must(t, copyIn(d, filepath.Join(s.dir, lfsObject(oid)), "lfs/copy"))
	if data, _ := os.ReadFile(filepath.Join(repo, "lfs", "copy")); string(data) != "downloaded" {
		t.Errorf("copy = %q", data)
	}
}

// TestNewLFSStoreSweeps: what a killed atl left in scratch goes, once old;
// nothing else does.
func TestNewLFSStoreSweeps(t *testing.T) {
	scratch := t.TempDir()
	old := time.Now().Add(-8 * 24 * time.Hour)
	for _, n := range []string{"atl-lfs-old", "atl-lfs-new", "other"} {
		writeFile(t, filepath.Join(scratch, n, "f"), "")
		if n != "atl-lfs-new" {
			must(t, os.Chtimes(filepath.Join(scratch, n), old, old))
		}
	}
	s, err := newLFSStore(scratch)
	must(t, err)
	s.close()
	var got []string
	ents, _ := os.ReadDir(scratch)
	for _, e := range ents {
		got = append(got, e.Name())
	}
	if want := []string{"atl-lfs-new", "other"}; !slices.Equal(got, want) {
		t.Errorf("scratch holds %q, want %q", got, want)
	}
}

// TestWithGitLFS runs the real git-lfs: a checkout uses the objects in the
// repo's .git/lfs, downloads the others from origin and keeps them there,
// and neither it nor a diff follows a symlink a task planted there.
func TestWithGitLFS(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("no git-lfs")
	}
	ctx := context.Background()
	f := newFixture(t)
	t.Setenv("HOME", t.TempDir())
	lfsOn(t)
	lfs := filepath.Join(f.repo, ".git", "lfs")
	victim := t.TempDir()
	key, old := filepath.Join(victim, "key"), filepath.Join(victim, "old")
	const secret = "the user's secret"
	writeFile(t, key, secret)
	writeFile(t, old, "precious")
	past := time.Now().Add(-48 * time.Hour)
	must(t, os.Chtimes(old, past, past))

	writeFile(t, filepath.Join(lfs, lfsObject(lfsID("local"))), "local")
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/remote" {
			io.WriteString(w, "remote")
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/vnd.git-lfs+json")
		if !strings.Contains(string(body), lfsID("remote")) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprintf(w, `{"objects":[{"oid":%q,"size":6,"actions":{"download":{"href":%q}}}]}`, lfsID("remote"), srv.URL+"/remote")
	}))
	defer srv.Close()
	origin := to(srv.URL + "/r.git")
	git(t, f.repo, "remote", "set-url", "origin", origin.URLs[0])
	commitPointers(t, f.repo, map[string]string{"local": "local", "remote": "remote"})
	base := git(t, f.repo, "rev-parse", "HEAD")
	must(t, os.Symlink(victim, filepath.Join(lfs, "tmp")))
	wt := filepath.Join(f.root, "wt")
	must(t, AddWorktree(ctx, f.repo, wt, "atl/x", base, origin, testLock, ""))
	for _, c := range []string{"local", "remote"} {
		if data, err := os.ReadFile(filepath.Join(wt, c+".bin")); err != nil || string(data) != c {
			t.Errorf("%s.bin = %q, %v", c, data, err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(lfs, lfsObject(lfsID("remote")))); err != nil || string(data) != "remote" {
		t.Errorf("downloaded object in .git/lfs = %q, %v", data, err)
	}

	writeFile(t, filepath.Join(wt, "local.bin"), "changed")
	var out bytes.Buffer
	if err := Diff(ctx, wt, base, false, &out, ""); err != nil || !strings.Contains(out.String(), "+oid sha256:"+lfsID("changed")) {
		t.Errorf("diff: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(old); err != nil {
		t.Errorf("a file outside the repo was deleted: %v", err)
	}

	writeFile(t, filepath.Join(f.repo, ".lfsconfig"), "[lfs]\n\tskipdownloaderrors = true\n")
	commitPointers(t, f.repo, map[string]string{"key": secret})
	obj := filepath.Join(lfs, lfsObject(lfsID(secret)))
	must(t, os.MkdirAll(filepath.Dir(obj), 0o755))
	must(t, os.Symlink(key, obj))
	wt = filepath.Join(f.root, "wt2")
	must(t, AddWorktree(ctx, f.repo, wt, "atl/y", "HEAD", origin, testLock, ""))
	if data, err := os.ReadFile(filepath.Join(wt, "key.bin")); err != nil || strings.Contains(string(data), secret) {
		t.Errorf("key.bin = %q, %v", data, err)
	}
}
