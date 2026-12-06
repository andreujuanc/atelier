package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	if _, _, err := create(root, "old", Config{Repos: srcRepos(t)}); err != nil {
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

func TestUnsetHarness(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"only key", "harness = \"claude\"\n", ""},
		{"after the header", "# atelier workspace w\nharness = \"antigravity\"\nrepos = \"r\"\n", "# atelier workspace w\nrepos = \"r\"\n"},
		{"comment above stays, own comment goes",
			"# about it\nharness = \"claude\" # mine\n\n[sandbox]\nimage = \"i\"\n",
			"# about it\n\n[sandbox]\nimage = \"i\"\n"},
		{"not the one in a multi-line string",
			"context = \"\"\"\nharness = \"claude\"\n\"\"\"\n'harness' = 'agy'\n",
			"context = \"\"\"\nharness = \"claude\"\n\"\"\"\n"},
		{"last line, no newline", "repos = \"r\"\nharness = \"claude\"", "repos = \"r\"\n"},
		{"CRLF", "# c\r\nharness = \"claude\"\r\nrepos = \"r\"\r\n", "# c\r\nrepos = \"r\"\r\n"},
		{"BOM", "\ufeffharness = \"claude\"\nrepos = \"r\"\n", "\ufeffrepos = \"r\"\n"},
	}
	for _, c := range cases {
		dir := t.TempDir()
		path := filepath.Join(dir, File)
		if err := os.WriteFile(path, []byte(c.in), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := UnsetHarness(dir); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got, _ := os.ReadFile(path)
		if string(got) != c.want {
			t.Errorf("%s:\n%q\nwant\n%q", c.name, got, c.want)
		}
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: mode %v %v", c.name, fi.Mode(), err)
		}
		if cfg, err := ReadConfig(dir); err != nil || cfg.Harness != "" {
			t.Errorf("%s: read back %q, %v", c.name, cfg.Harness, err)
		}
		if left, _ := filepath.Glob(filepath.Join(dir, tmpPrefix+"*")); len(left) > 0 {
			t.Errorf("%s: left %v", c.name, left)
		}
	}

	// No harness key: the file is not rewritten (not even its mtime).
	dir := t.TempDir()
	path := filepath.Join(dir, File)
	if err := os.WriteFile(path, []byte("# x\r\nrepos = \"r\"\r\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if err := UnsetHarness(dir); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(path); !fi.ModTime().Equal(old) {
		t.Errorf("rewritten without a harness key: %v", fi.ModTime())
	}

	// Set, then unset, through a symlink: the file it names changes.
	real := filepath.Join(t.TempDir(), "real.toml")
	if err := os.WriteFile(real, []byte("repos = \"r\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := t.TempDir()
	if err := os.Symlink(real, filepath.Join(link, File)); err != nil {
		t.Fatal(err)
	}
	if err := SetHarness(link, "claude"); err != nil {
		t.Fatal(err)
	}
	if err := UnsetHarness(link); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(real); string(got) != "repos = \"r\"\n" {
		t.Errorf("through a link: %q", got)
	}
	if fi, err := os.Lstat(filepath.Join(link, File)); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link was replaced: %v", err)
	}

	// A value over several lines, a broken file, no file: errors.
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, File), []byte("harness = \"\"\"\nclaude\"\"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := UnsetHarness(dir); err == nil || !strings.Contains(err.Error(), "by hand") {
		t.Errorf("multi-line value: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, File), []byte("repos = \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := UnsetHarness(dir); err == nil || !strings.Contains(err.Error(), "parse") {
		t.Errorf("a broken file: %v", err)
	}
	if err := UnsetHarness(t.TempDir()); err == nil {
		t.Error("no atelier.toml: no error")
	}
}

// TestEnableHarness: [harnesses.<name>] is appended at the end, after a
// blank line, the rest of the file as it was (comments, order, CRLF, a
// BOM); one there already (by any alias, quoted) is no change.
func TestEnableHarness(t *testing.T) {
	cases := []struct {
		name, in, want string
		added          bool
	}{
		{"empty", "", "[harnesses.antigravity]\n", true},
		{"after keys and comments",
			"# mine\nrepos = \"r\" # here\n\n[sandbox]\nimage = \"i\"\n",
			"# mine\nrepos = \"r\" # here\n\n[sandbox]\nimage = \"i\"\n\n[harnesses.antigravity]\n", true},
		{"after another harness", "[harnesses.claude]\n", "[harnesses.claude]\n\n[harnesses.antigravity]\n", true},
		{"no newline", "repos = \"r\"", "repos = \"r\"\n\n[harnesses.antigravity]\n", true},
		{"blank line kept, not doubled", "repos = \"r\"\n\n", "repos = \"r\"\n\n[harnesses.antigravity]\n", true},
		{"CRLF", "# c\r\nrepos = \"r\"\r\n", "# c\r\nrepos = \"r\"\r\n\r\n[harnesses.antigravity]\r\n", true},
		{"BOM", "\ufeffrepos = \"r\"\n", "\ufeffrepos = \"r\"\n\n[harnesses.antigravity]\n", true},
		{"there already", "[harnesses.antigravity] # yes\n", "[harnesses.antigravity] # yes\n", false},
		{"there by alias", "[harnesses.agy]\n", "[harnesses.agy]\n", false},
		{"there quoted", "[harnesses.\"antigravity\"]\nx = 1\n", "[harnesses.\"antigravity\"]\nx = 1\n", false},
	}
	for _, c := range cases {
		dir := t.TempDir()
		path := filepath.Join(dir, File)
		if err := os.WriteFile(path, []byte(c.in), 0o600); err != nil {
			t.Fatal(err)
		}
		added, err := EnableHarness(dir, "agy")
		if err != nil || added != c.added {
			t.Fatalf("%s: %v %v", c.name, added, err)
		}
		got, _ := os.ReadFile(path)
		if string(got) != c.want {
			t.Errorf("%s:\n%q\nwant\n%q", c.name, got, c.want)
		}
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: mode %v %v", c.name, fi.Mode(), err)
		}
	}
	if _, err := EnableHarness(t.TempDir(), "gemini"); err == nil || !strings.Contains(err.Error(), "unknown agent harness") {
		t.Errorf("unknown harness: %v", err)
	}
	// harnesses set without a [harnesses.<name>] header: a table after it
	// would not be valid TOML 1.0; left to the user.
	for _, in := range []string{"harnesses = {claude = {}}\n", "harnesses.claude = {}\n", "repos = \"r\"\nharnesses.claude.x = 1\n"} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, File), []byte(in), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := EnableHarness(dir, "agy"); err == nil || !strings.Contains(err.Error(), "add [harnesses.antigravity] by hand") {
			t.Errorf("%q: %v", in, err)
		}
		if got, _ := os.ReadFile(filepath.Join(dir, File)); string(got) != in {
			t.Errorf("%q changed: %q", in, got)
		}
	}
}

// TestDisableHarness: the table goes with its keys and own comments, by
// any alias; comments before the next table stay, and so does the rest of
// the file; none there is no change; a harness that is no header line of
// its own (an inline table) is left to edit by hand.
func TestDisableHarness(t *testing.T) {
	cases := []struct {
		name, in, want string
		removed        bool
	}{
		{"only table", "[harnesses.antigravity]\n", "", true},
		{"last table, blank lines before it go",
			"repos = \"r\"\n\n[harnesses.claude]\n\n[harnesses.agy] # it\nmodel = \"m\"\n",
			"repos = \"r\"\n\n[harnesses.claude]\n", true},
		{"between tables, the next one's comment stays",
			"# top\n[harnesses.antigravity]\nx = 1\n\n# about sandbox\n[sandbox]\nimage = \"i\"\n",
			"# top\n# about sandbox\n[sandbox]\nimage = \"i\"\n", true},
		{"its own comment above it goes, a blank line before keeps the rest",
			"# top\n\nrepos = \"r\"\n\n# Antigravity,\n# for reviews.\n[harnesses.antigravity]\n\n[sandbox]\n",
			"# top\n\nrepos = \"r\"\n\n[sandbox]\n", true},
		{"a comment right after other content stays (the table before's)",
			"[harnesses.claude]\nmodel = \"m\"\n# model = \"old\"\n[harnesses.agy]\n", "[harnesses.claude]\nmodel = \"m\"\n# model = \"old\"\n", true},
		{"its own comment after the file's header comment and a blank line goes",
			"# top\n\n# agy\n[harnesses.antigravity]\n\n[sandbox]\n", "# top\n\n[sandbox]\n", true},
		{"a header in a multi-line string is no header",
			"[harnesses.antigravity]\nnote = \"\"\"\n[sandbox]\n\"\"\"\n[harnesses.claude]\n",
			"[harnesses.claude]\n", true},
		{"quoted", "[harnesses.claude]\n[ harnesses . 'antigravity' ]\n", "[harnesses.claude]\n", true},
		{"CRLF", "[harnesses.claude]\r\n\r\n[harnesses.antigravity]\r\n\r\n[learn]\r\n", "[harnesses.claude]\r\n\r\n[learn]\r\n", true},
		{"none", "[harnesses.claude]\n", "[harnesses.claude]\n", false},
	}
	for _, c := range cases {
		dir := t.TempDir()
		path := filepath.Join(dir, File)
		if err := os.WriteFile(path, []byte(c.in), 0o600); err != nil {
			t.Fatal(err)
		}
		removed, err := DisableHarness(dir, "antigravity")
		if err != nil || removed != c.removed {
			t.Fatalf("%s: %v %v", c.name, removed, err)
		}
		got, _ := os.ReadFile(path)
		if string(got) != c.want {
			t.Errorf("%s:\n%q\nwant\n%q", c.name, got, c.want)
		}
	}
	dir := t.TempDir()
	in := "[harnesses]\nclaude = {}\nantigravity = {}\n"
	if err := os.WriteFile(filepath.Join(dir, File), []byte(in), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := DisableHarness(dir, "agy"); err == nil || !strings.Contains(err.Error(), "edit it by hand") {
		t.Errorf("inline table: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, File)); string(got) != in {
		t.Errorf("inline table changed: %q", got)
	}
	// Two tables for it, by its aliases: a clear error, nothing changed.
	in = "[harnesses.agy]\n\n[harnesses.antigravity]\n"
	if err := os.WriteFile(filepath.Join(dir, File), []byte(in), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := DisableHarness(dir, "antigravity"); err == nil || !strings.Contains(err.Error(), "2 tables for antigravity") {
		t.Errorf("two tables: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, File)); string(got) != in {
		t.Errorf("two tables changed: %q", got)
	}
}
