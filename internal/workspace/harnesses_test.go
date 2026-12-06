package workspace

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/harness"
)

// TestConfigHarnesses: the [harnesses.*] tables read back in harness
// order, aliases accepted; a file without them enables none; an unknown
// name is refused.
func TestConfigHarnesses(t *testing.T) {
	for _, c := range []struct {
		in   string
		want []harness.Name
		err  string
	}{
		{"repos = \"r\"\n", nil, ""},
		{"[harnesses.agy]\n[harnesses.claude]\n", []harness.Name{harness.Claude, harness.Antigravity}, ""},
		{"[harnesses.claude-code]\n", []harness.Name{harness.Claude}, ""},
		{"[harnesses]\nantigravity = {}\n", []harness.Name{harness.Antigravity}, ""},
		{"[harnesses.codex]\n", nil, "[harnesses.codex]: unknown agent harness"},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, File), []byte(c.in), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := ReadConfig(dir)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%q: %v", c.in, err)
			}
			continue
		}
		if err != nil || !slices.Equal(cfg.Enabled(), c.want) {
			t.Errorf("%q: %v %v", c.in, cfg.Enabled(), err)
		}
	}
}

// TestImage: a workspace under the root whose name is a Docker path
// component is named as is; another name, or a workspace given by path
// outside the root, gets a valid name plus a hash of its dir (so two of the
// same name differ); no workspace is the shared image.
func TestImage(t *testing.T) {
	root := t.TempDir()
	t.Setenv(RootVar, root)
	other := filepath.Join(t.TempDir(), "alpha")
	for _, c := range []struct{ name, dir, want string }{
		{"alpha", filepath.Join(root, "alpha"), "atelier-task-alpha"},
		{"a.b_c-d", filepath.Join(root, "a.b_c-d"), "atelier-task-a.b_c-d"},
		{"", "", "atelier-task"},
	} {
		if got := Image(c.name, c.dir); got != c.want {
			t.Errorf("Image(%q, %q) = %q, want %q", c.name, c.dir, got, c.want)
		}
	}
	valid := regexp.MustCompile(`^atelier-task-[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$`)
	seen := map[string]bool{"atelier-task-alpha": true}
	for _, c := range []struct{ name, dir, prefix string }{
		{"foo-", filepath.Join(root, "foo-"), "atelier-task-foo-"},
		{"foo_", filepath.Join(root, "foo_"), "atelier-task-foo-"},
		{"a___b", filepath.Join(root, "a___b"), "atelier-task-a-b-"},
		{"a_-b", filepath.Join(root, "a_-b"), "atelier-task-a-b-"},
		{"alpha", other, "atelier-task-alpha-"},
		{"___", filepath.Join(root, "___"), "atelier-task-ws-"},
	} {
		got := Image(c.name, c.dir)
		if !valid.MatchString(got) || !strings.HasPrefix(got, c.prefix) || len(got) != len(c.prefix)+6 || seen[got] {
			t.Errorf("Image(%q, %q) = %q, want %s<hash>, a valid name used once", c.name, c.dir, got, c.prefix)
		}
		seen[got] = true
	}
	if NewImage("alpha") != "atelier-task-alpha" {
		t.Errorf("NewImage = %q", NewImage("alpha"))
	}

	// Symlinks are resolved: the same workspace has one name however it
	// is reached, with $ATL_WORKSPACES the real root or a link to it.
	links := t.TempDir()
	rootLink, wsLink, otherLink := filepath.Join(links, "root"), filepath.Join(links, "ws"), filepath.Join(links, "other")
	for _, d := range []string{filepath.Join(root, "alpha"), other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{rootLink: root, wsLink: filepath.Join(root, "alpha"), otherLink: other} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	otherImage := Image("alpha", other)
	for _, r := range []string{root, rootLink} {
		t.Setenv(RootVar, r)
		for _, d := range []string{filepath.Join(root, "alpha"), filepath.Join(rootLink, "alpha"), wsLink} {
			if got := Image("alpha", d); got != "atelier-task-alpha" {
				t.Errorf("root %s: Image(alpha, %s) = %q", r, d, got)
			}
		}
		if got := Image("alpha", otherLink); got != otherImage {
			t.Errorf("root %s: Image(alpha, %s) = %q, want %q (its target's)", r, otherLink, got, otherImage)
		}
		if got := NewImage("beta"); got != "atelier-task-beta" {
			t.Errorf("root %s: NewImage(beta) = %q", r, got)
		}
	}
}

// TestPlanHarnesses: a plan's ReposDir is absolute (with the repos
// found); Write enables its Agents as [harnesses.*] tables (in harness
// order), which read back; no Agents, no table. state/agents is not
// written.
func TestPlanHarnesses(t *testing.T) {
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
	dir := filepath.Join(root, "alpha")
	cfg, err := ReadConfig(dir)
	if err != nil || !slices.Equal(cfg.Enabled(), []harness.Name{harness.Claude, harness.Antigravity}) {
		t.Errorf("enabled %v, %v", cfg.Enabled(), err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, File))
	if !strings.HasSuffix(string(data), "\n[harnesses.claude]\n\n[harnesses.antigravity]\n") {
		t.Errorf("atelier.toml:\n%s", data)
	}
	if _, err := os.Stat(filepath.Join(dir, "state", "agents")); err == nil {
		t.Error("state/agents written")
	}

	p, err = Prepare(root, "beta", Config{Repos: src})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Write(); err != nil {
		t.Fatal(err)
	}
	if cfg, _ := ReadConfig(filepath.Join(root, "beta")); cfg.Enabled() != nil {
		t.Errorf("no agents chosen, enabled %v", cfg.Enabled())
	}
}
