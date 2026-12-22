package gitx

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/andreujuanc/atelier/internal/nofollow"
)

// lfsStore is the storage directory (lfs.storage) git-lfs runs with, where
// atl runs: one of atl's own, never the repo's .git/lfs, which every task
// with the repo rw writes. git-lfs follows a symlink there, at any moment:
// it would write any file of the user's into a worktree as an object's
// content (it checks the size only), and when it ends it deletes the old
// files of its tmp/, whatever directory that is.
//
// For a checkout the objects it needs come from the repo's store (take),
// and those it downloaded go there (giveBack), without following a symlink.
type lfsStore struct {
	dir   string
	taken map[string]bool // object ids take put there
}

const lfsStorePrefix = "atl-lfs-"

// newLFSStore makes an empty store in scratch: a directory no task can
// write, best on the file system of the repos (objects are then linked,
// not copied); "" is the system's temporary one. It removes there what an
// atl that was killed left behind.
func newLFSStore(scratch string) (*lfsStore, error) {
	if scratch != "" {
		if err := os.MkdirAll(scratch, 0o700); err != nil {
			return nil, err
		}
		entries, _ := os.ReadDir(scratch)
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), lfsStorePrefix) {
				continue
			}
			if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > 7*24*time.Hour {
				os.RemoveAll(filepath.Join(scratch, e.Name()))
			}
		}
	}
	dir, err := os.MkdirTemp(scratch, lfsStorePrefix)
	if err != nil {
		return nil, err
	}
	return &lfsStore{dir: dir, taken: map[string]bool{}}, nil
}

func (s *lfsStore) close() { os.RemoveAll(s.dir) }

var (
	lfsPointer = regexp.MustCompile(`(?m)^oid sha256:([0-9a-f]{64})\nsize ([0-9]+)$`)
	lfsOID     = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// lfsObject is the path of object oid in a storage directory.
func lfsObject(oid string) string { return "objects/" + oid[:2] + "/" + oid[2:4] + "/" + oid }

// take puts in the store the objects that the git-lfs pointers in the index
// name and gitDir's lfs/ has, as regular files of the right size. git are
// git's arguments for the index of the checkout into wt. It is best effort:
// git-lfs downloads what is not there.
func (s *lfsStore) take(ctx context.Context, gitDir *nofollow.Dir, wt string, git []string) {
	list, err := output(ctx, wt, "", append(git, "ls-files", "--stage", "-z", "--", ":(attr:filter=lfs)")...)
	if err != nil {
		return
	}
	var ids strings.Builder
	for _, rec := range strings.Split(list, "\x00") {
		if f := strings.Fields(rec); len(f) > 1 { // <mode> <object> <stage> <path>
			ids.WriteString(f[1] + "\n")
		}
	}
	if ids.Len() == 0 {
		return
	}
	// A pointer is under 1024 bytes: a larger file is not one.
	sizes, err := output(ctx, wt, ids.String(), append(git, "cat-file", "--batch-check=%(objectname) %(objectsize)")...)
	if err != nil {
		return
	}
	ids.Reset()
	for _, line := range strings.Split(sizes, "\n") {
		id, size, _ := strings.Cut(line, " ")
		if n, err := strconv.Atoi(size); err == nil && n < 1024 {
			ids.WriteString(id + "\n")
		}
	}
	if ids.Len() == 0 {
		return
	}
	pointers, err := output(ctx, wt, ids.String(), append(git, "cat-file", "--batch")...)
	if err != nil {
		return
	}
	for _, m := range lfsPointer.FindAllStringSubmatch(pointers, -1) {
		oid, rel := m[1], "lfs/"+lfsObject(m[1])
		fi, err := gitDir.Lstat(rel)
		if err != nil || strconv.FormatInt(fi.Size(), 10) != m[2] || s.taken[oid] || ctx.Err() != nil {
			continue
		}
		dst := filepath.Join(s.dir, filepath.FromSlash(lfsObject(oid)))
		if os.MkdirAll(filepath.Dir(dst), 0o700) != nil {
			continue
		}
		if err = gitDir.LinkOut(rel, dst); err != nil {
			if err = copyOut(gitDir, rel, dst); err != nil {
				os.Remove(dst) // a part of it
			}
		}
		s.taken[oid] = err == nil
	}
}

// giveBack puts in gitDir's lfs/ the objects git-lfs downloaded into the
// store, for the next checkout. What is there under an object's name (a
// symlink, say) is replaced. Best effort, as take.
func (s *lfsStore) giveBack(gitDir *nofollow.Dir) {
	filepath.WalkDir(filepath.Join(s.dir, "objects"), func(path string, e fs.DirEntry, err error) error {
		oid := filepath.Base(path)
		if err != nil || !e.Type().IsRegular() || !lfsOID.MatchString(oid) || s.taken[oid] {
			return nil
		}
		rel := "lfs/" + lfsObject(oid)
		if gitDir.MkdirAll(rel[:len(rel)-len(oid)-1], 0o755) != nil {
			return nil
		}
		tmp := rel + "." + filepath.Base(s.dir)
		if err = gitDir.LinkIn(path, tmp); err != nil && !errors.Is(err, fs.ErrExist) {
			err = copyIn(gitDir, path, tmp)
		}
		if err == nil {
			err = gitDir.Rename(tmp, oid)
		}
		if err != nil {
			gitDir.Remove(tmp)
		}
		return nil
	})
}

// copyIn copies the file src to the new file rel of d, never through a
// symlink.
func copyIn(d *nofollow.Dir, src, rel string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	return d.CreateFrom(rel, in, fi.Mode().Perm())
}
