package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetHarness(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"header only", "# atelier workspace w\n", "# atelier workspace w\nharness = \"antigravity\"\n"},
		{"no newline", "# atelier workspace w", "# atelier workspace w\nharness = \"antigravity\"\n"},
		{"empty", "", "harness = \"antigravity\"\n"},
		{"before tables",
			"# atelier workspace w\nrepos = \"r\"\n\n[sandbox]\nimage = \"i\"\n",
			"# atelier workspace w\nharness = \"antigravity\"\nrepos = \"r\"\n\n[sandbox]\nimage = \"i\"\n"},
		{"replaced",
			"# c\ncontext = \"\"\"\nharness = \"claude\"\n\"\"\"\nharness = \"claude\" # mine\n[sandbox]\nimage = \"i\"\n",
			"# c\ncontext = \"\"\"\nharness = \"claude\"\n\"\"\"\nharness = \"antigravity\" # mine\n[sandbox]\nimage = \"i\"\n"},
		{"replaced, literal and quoted", "'harness'\t=\t'claude'  # x \"y\"\n", "'harness'\t=\t\"antigravity\"  # x \"y\"\n"},
		{"replaced empty", "harness = \"\"\n", "harness = \"antigravity\"\n"},
		{"a multi-line delimiter in a one-line string",
			"context = '''a \"\"\" b'''\nharness = \"claude\"\n",
			"context = '''a \"\"\" b'''\nharness = \"antigravity\"\n"},
		{"a one-line string, then a multi-line one",
			"context = 'a \"\"\" b'\ngit_config = \"\"\"\nharness = \"claude\"\n\"\"\"\nharness = \"\"\n",
			"context = 'a \"\"\" b'\ngit_config = \"\"\"\nharness = \"claude\"\n\"\"\"\nharness = \"antigravity\"\n"},
		{"CRLF insert", "# c\r\n\r\nrepos = \"r\"\r\n", "# c\r\n\r\nharness = \"antigravity\"\r\nrepos = \"r\"\r\n"},
		{"CRLF replace", "# c\r\nharness = \"claude\"\r\nrepos = \"r\"\r\n", "# c\r\nharness = \"antigravity\"\r\nrepos = \"r\"\r\n"},
		{"BOM", "\ufeff# atelier workspace w\nrepos = \"r\"\n", "\ufeff# atelier workspace w\nharness = \"antigravity\"\nrepos = \"r\"\n"},
		{"BOM, no comment", "\ufeffrepos = \"r\"\n", "\ufeffharness = \"antigravity\"\nrepos = \"r\"\n"},
		{"a comment stays with its key",
			"# notes\n\n# about repos\nrepos = \"r\"\n",
			"# notes\n\nharness = \"antigravity\"\n# about repos\nrepos = \"r\"\n"},
		{"only comments", "# a\n# b\n", "# a\n# b\nharness = \"antigravity\"\n"},
	}
	for _, c := range cases {
		dir := t.TempDir()
		path := filepath.Join(dir, File)
		if err := os.WriteFile(path, []byte(c.in), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := SetHarness(dir, "agy"); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got, _ := os.ReadFile(path)
		if string(got) != c.want {
			t.Errorf("%s:\n%s\nwant\n%s", c.name, got, c.want)
		}
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: mode %v %v", c.name, fi.Mode(), err)
		}
		cfg, err := ReadConfig(dir)
		if err != nil || cfg.Harness != "antigravity" {
			t.Errorf("%s: read back %q, %v", c.name, cfg.Harness, err)
		}
		if left, _ := filepath.Glob(filepath.Join(dir, tmpPrefix+"*")); len(left) > 0 {
			t.Errorf("%s: left %v", c.name, left)
		}
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, File), []byte("repos = \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SetHarness(dir, "claude"); err == nil || !strings.Contains(err.Error(), "parse") {
		t.Errorf("a broken file: %v", err)
	}
	if err := SetHarness(dir, "gemini"); err == nil || !strings.Contains(err.Error(), "unknown agent harness") {
		t.Errorf("unknown harness: %v", err)
	}
	if err := SetHarness(t.TempDir(), "claude"); err == nil {
		t.Error("no atelier.toml: no error")
	}
}

// TestSetHarnessAdopted: in the atelier.toml of an adopted box, whose
// first key is tmux_socket with a comment above it, the harness goes
// right after the header, leaving the comment with its key.
func TestSetHarnessAdopted(t *testing.T) {
	root := env(t)
	dir := filepath.Join(root, "old")
	if err := os.MkdirAll(filepath.Join(dir, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data", "atelier.db"), []byte("db"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(Var, "old") // in old's box
	if _, _, err := create(root, "old", Config{}); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(dir, File))
	if !strings.Contains(string(before), tmuxDefaultComment+"tmux_socket = \"default\"\n") {
		t.Fatalf("adopted:\n%s", before)
	}
	if err := SetHarness(dir, "agy"); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, File))
	header, rest, _ := strings.Cut(string(before), "\n")
	if want := header + "\nharness = \"antigravity\"\n" + rest; string(got) != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}
