package gitx

import (
	"context"
	"os"
	"path/filepath"
	"sync"
)

// ReposIn returns the names, sorted, of the direct subdirectories of dir
// (symlinks to directories included) that are git repositories (IsRepo)
// and whose names keep accepts (nil: every name). With first it stops at
// the first one, in name order, and returns at most that one. An error
// reading dir is returned as it is; if ctx is done before the answer is
// known, the git it runs is stopped and ctx's error is returned.
func ReposIn(ctx context.Context, dir string, keep func(name string) bool, first bool) ([]string, error) {
	entries, err := os.ReadDir(dir) // sorted by name
	if err != nil {
		return nil, err
	}
	var cands []string
	for _, e := range entries {
		name := e.Name()
		if keep != nil && !keep(name) {
			continue
		}
		if !e.IsDir() && e.Type()&os.ModeSymlink == 0 {
			continue
		}
		cands = append(cands, name)
	}
	names := []string{}
	if first {
		for _, name := range cands {
			if IsRepo(ctx, filepath.Join(dir, name)) {
				return append(names, name), nil
			}
			// Not a repo, or git was stopped: say which.
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		return names, nil
	}
	// IsRepo runs git twice per directory: check several at once.
	ok := make([]bool, len(cands))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, name := range cands {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, path string) {
			defer func() { <-sem; wg.Done() }()
			ok[i] = IsRepo(ctx, path) // follows symlinks (os.Stat)
		}(i, filepath.Join(dir, name))
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for i, name := range cands {
		if ok[i] {
			names = append(names, name)
		}
	}
	return names, nil
}
