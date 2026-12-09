package atomicfile

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// only fails unless dir holds exactly names (no temporary file left).
func only(t *testing.T, dir string, names ...string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	must(t, err)
	var got []string
	for _, e := range ents {
		got = append(got, e.Name())
	}
	if strings.Join(got, ",") != strings.Join(names, ",") {
		t.Errorf("%s holds %q, want %q", dir, got, names)
	}
}

func check(t *testing.T, path, want string, mode fs.FileMode) {
	t.Helper()
	fi, err := os.Lstat(path)
	must(t, err)
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != mode {
		t.Errorf("%s: mode %v, want a regular file, %v", path, fi.Mode(), mode)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Errorf("%s = %q, %v; want %q", path, got, err, want)
	}
}

// The file gets exactly perm, past the umask, both new and replaced.
func TestWriteMode(t *testing.T) {
	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	must(t, Write(path, []byte("one\n"), 0o644))
	check(t, path, "one\n", 0o644)
	must(t, Write(path, []byte("two\n"), 0o600))
	check(t, path, "two\n", 0o600)
	must(t, Write(path, []byte("three\n"), 0o755))
	check(t, path, "three\n", 0o755)
	only(t, dir, "f")
}

// A symlink at path is replaced, not written through.
func TestWriteReplacesSymlink(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	victim := filepath.Join(outside, "victim")
	must(t, os.WriteFile(victim, []byte("the user's\n"), 0o644))
	path := filepath.Join(dir, "f")
	must(t, os.Symlink(victim, path))
	must(t, Write(path, []byte("new\n"), 0o600))
	check(t, path, "new\n", 0o600)
	if got, err := os.ReadFile(victim); err != nil || string(got) != "the user's\n" {
		t.Errorf("victim = %q, %v; want it untouched", got, err)
	}
}

type failReader struct{}

func (failReader) Read(p []byte) (int, error) {
	n := copy(p, "partial")
	return n, syscall.ENOSPC
}

// A failed write (a full disk) leaves the old file whole and no temp file.
func TestWriteFromFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	must(t, os.WriteFile(path, []byte("old\n"), 0o644))
	if err := WriteFrom(path, failReader{}, 0o644); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("WriteFrom = %v, want ENOSPC", err)
	}
	check(t, path, "old\n", 0o644)
	only(t, dir, "f")
}

// A failed rename (a directory at path) leaves no temp file behind.
func TestWriteRenameFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "d")
	must(t, os.MkdirAll(filepath.Join(path, "x"), 0o755))
	if err := Write(path, []byte("x"), 0o644); err == nil {
		t.Fatal("Write over a non-empty directory succeeded")
	}
	only(t, dir, "d")
}

// A directory atl cannot write in is an error, nothing created.
func TestWriteUnwritableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	dir := t.TempDir()
	must(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	if err := Write(filepath.Join(dir, "f"), []byte("x"), 0o644); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("Write = %v, want a permission error", err)
	}
	only(t, dir)
}

// A target whose name is NAME_MAX long still gets a temporary name that
// fits.
func TestWriteLongName(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, strings.Repeat("a", 255))
	must(t, Write(path, []byte("long\n"), 0o644))
	check(t, path, "long\n", 0o644)
	only(t, dir, filepath.Base(path))
}

// WriteFrom streams r into the file.
func TestWriteFrom(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bin")
	data := strings.Repeat("0123456789abcdef", 1<<14) // 256 KiB
	must(t, WriteFrom(path, io.MultiReader(strings.NewReader(data[:1000]), strings.NewReader(data[1000:])), 0o755))
	check(t, path, data, 0o755)
}
