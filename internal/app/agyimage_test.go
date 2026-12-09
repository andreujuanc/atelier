package app

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/config"
)

// TestRememberAgyImageKeepsLatest: agyImagesFile keeps the latest
// maxAgyImages answers, the oldest dropped first; an answer given again
// replaces its line (moved to the end, never twice) and is read back.
func TestRememberAgyImageKeepsLatest(t *testing.T) {
	a := &App{Paths: config.Paths{StateDir: t.TempDir()}}
	var lines []string
	for i := range maxAgyImages {
		lines = append(lines, fmt.Sprintf("k%02d 1", i))
	}
	path := filepath.Join(a.Paths.StateDir, agyImagesFile)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.rememberAgyImage(map[string]bool{"k05": false, "new1": true, "new2": false})
	got := strings.Split(strings.TrimSuffix(readFile(t, path), "\n"), "\n")
	want := append(append([]string{}, lines[2:5]...), lines[6:]...)
	want = append(want, "k05 0", "new1 1", "new2 0")
	if len(want) != maxAgyImages || !slices.Equal(got, want) {
		t.Errorf("kept %d lines:\n%s\nwant %d:\n%s", len(got), strings.Join(got, "\n"), len(want), strings.Join(want, "\n"))
	}
	if m := a.readAgyImages(); len(m) != maxAgyImages || m["k05"] || !m["new1"] || m["k00"] || !m["k02"] {
		t.Errorf("read back %v", m)
	}
}
