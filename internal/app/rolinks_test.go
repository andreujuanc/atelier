package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRemoveROLinks: removeROLinks removes a links dir of symlinks only
// (a missing one is no error); one that holds anything else, or that is
// itself a symlink, is left whole, with an error that names it, and
// nothing is removed through it.
func TestRemoveROLinks(t *testing.T) {
	taskDir := t.TempDir()
	links := filepath.Join(taskDir, roLinksDir)
	target := t.TempDir()
	mk := func(names ...string) {
		t.Helper()
		if err := os.MkdirAll(links, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, n := range names {
			if err := os.Symlink(target, filepath.Join(links, n)); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := removeROLinks(taskDir); err != nil {
		t.Errorf("missing: %v", err)
	}

	// Something of the user's among the links: all left.
	mk("api", "docs")
	if err := os.WriteFile(filepath.Join(links, "notes.md"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := removeROLinks(taskDir); err == nil || !strings.Contains(err.Error(), "left "+links+": it holds more than atl's links") {
		t.Errorf("with a file: %v", err)
	}
	for _, n := range []string{"api", "docs", "notes.md"} {
		if !exists(filepath.Join(links, n)) {
			t.Errorf("%s removed", n)
		}
	}
	// A directory there too.
	os.Remove(filepath.Join(links, "notes.md"))
	if err := os.Mkdir(filepath.Join(links, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := removeROLinks(taskDir); err == nil || !exists(filepath.Join(links, "api")) || !exists(filepath.Join(links, "sub")) {
		t.Errorf("with a directory: %v", err)
	}
	os.Remove(filepath.Join(links, "sub"))

	// Links only: gone, their targets untouched.
	if err := removeROLinks(taskDir); err != nil || exists(links) || !exists(target) {
		t.Errorf("links only: %v, links dir left %v", err, exists(links))
	}

	// The links dir a symlink: refused, its target untouched.
	other := t.TempDir()
	if err := os.Symlink(target, filepath.Join(other, "api")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, links); err != nil {
		t.Fatal(err)
	}
	if err := removeROLinks(taskDir); err == nil || !exists(filepath.Join(other, "api")) || !exists(links) {
		t.Errorf("a symlinked links dir: %v", err)
	}
}
