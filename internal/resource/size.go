package resource

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// DirSize is the disk path uses, as du counts it: the blocks of each file
// and directory, a file with several links once. It follows no symlink,
// stays on path's device, and skips the .git file at the top of a
// worktree (its repository is the canonical clone's, not the task's). What
// cannot be read is left out and makes the size partial, a lower bound;
// so does ctx's end, which is also the error. An error with nothing
// counted is path's own (os.ErrNotExist when it is gone).
func DirSize(ctx context.Context, path string) (int64, bool, error) {
	path = filepath.Clean(path)
	root, err := os.Lstat(path)
	if err != nil {
		return 0, false, err
	}
	dev, ok := device(root)
	if !ok {
		return 0, false, &fs.PathError{Op: "stat", Path: path, Err: syscall.ENOTSUP}
	}
	var size int64
	partial := false
	type inode struct{ dev, ino uint64 }
	linked := map[inode]bool{}
	n := 0
	err = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if n++; n%256 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			partial = true
			if d != nil && d.IsDir() && p != path {
				return fs.SkipDir
			}
			return nil
		}
		if filepath.Dir(p) == path && d.Name() == ".git" && !d.IsDir() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			partial = true
			return nil
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			partial = true
			return nil
		}
		if d.IsDir() && uint64(st.Dev) != dev {
			return fs.SkipDir // another file system mounted here
		}
		if uint64(st.Nlink) > 1 && !d.IsDir() {
			k := inode{uint64(st.Dev), uint64(st.Ino)}
			if linked[k] {
				return nil
			}
			linked[k] = true
		}
		size += int64(st.Blocks) * 512
		return nil
	})
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return size, true, err
	}
	return size, partial, nil
}

// device is the device fi is on.
func device(fi fs.FileInfo) (uint64, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true
}

// Bytes is n bytes for a narrow column, in binary units with at most
// three digits: "512B", "9.5K", "280M", "1.4G"; "?" when n is unknown
// (negative).
func Bytes(n int64) string {
	if n < 0 {
		return "?"
	}
	if n < 1000 {
		return strconv.FormatInt(n, 10) + "B"
	}
	const units = "KMGTPE"
	v, i := float64(n)/1024, 0
	for v >= 999.5 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if v < 9.95 {
		return strconv.FormatFloat(v, 'f', 1, 64) + units[i:i+1]
	}
	return strconv.FormatFloat(v, 'f', 0, 64) + units[i:i+1]
}
