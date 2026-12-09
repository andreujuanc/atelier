package gitx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestReposInStopsGit: once ctx is done, ReposIn and IsRepo stop the git
// they started instead of waiting for it, and ReposIn returns ctx's error,
// not a directory taken for no repo because its git was stopped.
func TestReposInStopsGit(t *testing.T) {
	bin := t.TempDir()
	writeFile(t, filepath.Join(bin, "git"), "#!/bin/sh\nexec sleep 10\n") // a git that hangs
	if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Well under one hung git's 10s, with room for WaitDelay (2s).
	const deadline, limit = 200 * time.Millisecond, 8 * time.Second
	for _, n := range []int{1, 3} {
		dir := t.TempDir()
		for i := range n {
			if err := os.Mkdir(filepath.Join(dir, string(rune('a'+i))), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for _, first := range []bool{false, true} {
			ctx, cancel := context.WithTimeout(context.Background(), deadline)
			start := time.Now()
			names, err := ReposIn(ctx, dir, nil, first)
			cancel()
			if took := time.Since(start); took > limit {
				t.Errorf("%d dirs, first=%v: ReposIn took %v with a deadline of %v", n, first, took, deadline)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%d dirs, first=%v: ReposIn = %q, %v; want context.DeadlineExceeded", n, first, names, err)
			}
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	start := time.Now()
	if IsRepo(ctx, t.TempDir()) {
		t.Error("IsRepo with a hung git = true")
	}
	if took := time.Since(start); took > limit {
		t.Errorf("IsRepo took %v with a deadline of %v", took, deadline)
	}
}
