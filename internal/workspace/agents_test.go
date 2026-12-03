package workspace

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/andreujuanc/atelier/internal/harness"
)

// TestPlanAgents: a plan's ReposDir is absolute (with the repos found);
// Write records its Agents in state/agents, which Agents reads back (in
// harness order, unknown names dropped); no Agents, no record.
func TestPlanAgents(t *testing.T) {
	root := env(t)
	src := gitRepos(t, filepath.Join(os.Getenv("HOME"), "src"), "api", "web")
	p, err := Prepare(root, "alpha", Config{Repos: "src"})
	if err != nil {
		t.Fatal(err)
	}
	if p.ReposDir != src || !slices.Equal(p.ReposFound, []string{"api", "web"}) {
		t.Errorf("repos %q found %v, want %q", p.ReposDir, p.ReposFound, src)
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

	p, err = Prepare(root, "beta", Config{Repos: src})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Write(); err != nil {
		t.Fatal(err)
	}
	if got := Agents(filepath.Join(root, "beta", "state")); got != nil {
		t.Errorf("no agents chosen, recorded %v", got)
	}
}
