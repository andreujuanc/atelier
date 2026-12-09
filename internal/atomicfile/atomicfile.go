// Package atomicfile replaces a file by path atomically: the new content
// goes to a temporary file next to it, which is synced to disk and then
// renamed over the target, so a reader (or atl after a crash) sees either
// the old file or the whole new one, never a partial or empty one.
//
// It is for atl's own files, in directories only the user writes (which may
// be symlinks). Under a directory a sandboxed task can write too, use
// nofollow.Dir.WriteFile instead.
package atomicfile

import (
	"bytes"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Write replaces path with a regular file holding data, mode perm (exactly,
// past the umask). Whatever was at path (a symlink included) is replaced,
// never written through. On an error path is left as it was and no
// temporary file remains.
func Write(path string, data []byte, perm fs.FileMode) error {
	return WriteFrom(path, bytes.NewReader(data), perm)
}

// WriteFrom is Write with the content read from r.
func WriteFrom(path string, r io.Reader, perm fs.FileMode) error {
	// The temporary name adds up to 15 bytes to base: cut base so that it
	// stays within NAME_MAX (255) for any valid base. CreateTemp's random
	// part and O_EXCL keep it unique.
	prefix := filepath.Base(path)
	if len(prefix) > 200 {
		prefix = prefix[:200]
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+prefix+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // a no-op after the rename
	werr := func() error {
		if _, err := io.Copy(f, r); err != nil {
			return err
		}
		if err := f.Chmod(perm.Perm()); err != nil {
			return err
		}
		return f.Sync()
	}()
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return werr
	}
	return os.Rename(tmp, path)
}
