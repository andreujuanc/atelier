package workspace

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/andreujuanc/atelier/internal/harness"
)

// TestPlanAgents: a plan's ReposDir is absolute; Write records its Agents
// in state/agents, which Agents reads back (in harness order, unknown
// names dropped); no Agents, no record.
func TestPlanAgents(t *testing.T) {
	root := env(t)
	p, err := Prepare(root, "alpha", Config{Repos: "src"})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(os.Getenv("HOME"), "src"); p.ReposDir != want || p.ReposInside() {
		t.Errorf("repos %q inside %v, want %q", p.ReposDir, p.ReposInside(), want)
	}
	p.Agents = []harness.Name{harness.Antigravity, harness.Claude}
	if err := p.Write(); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(root, "alpha", "state")
	if got := Agents(state); !slices.Equal(got, []harness.Name{harness.Claude, harness.Antigravity}) {
		t.Errorf("agents %v", got)
	}
	if err := os.WriteFile(filepath.Join(state, AgentsFile), []byte("agy, gemini\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := Agents(state); !slices.Equal(got, []harness.Name{harness.Antigravity}) {
		t.Errorf("agents with an unknown name %v", got)
	}

	p, err = Prepare(root, "beta", Config{})
	if err != nil {
		t.Fatal(err)
	}
	if !p.ReposInside() || p.ReposDir != filepath.Join(root, "beta", "repos") {
		t.Errorf("default repos %q", p.ReposDir)
	}
	if err := p.Write(); err != nil {
		t.Fatal(err)
	}
	if got := Agents(filepath.Join(root, "beta", "state")); got != nil {
		t.Errorf("no agents chosen, recorded %v", got)
	}
}
