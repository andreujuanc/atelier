package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/harness"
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
// its own (an inline table) is left to edit by hand. The default goes
// with it when it names it (by any alias), with or without its table;
// when either is refused, neither goes.
func TestDisableHarness(t *testing.T) {
	cases := []struct {
		name, in, want   string
		removed, cleared bool
	}{
		{"only table", "[harnesses.antigravity]\n", "", true, false},
		{"last table, blank lines before it go",
			"repos = \"r\"\n\n[harnesses.claude]\n\n[harnesses.agy] # it\nmodel = \"m\"\n",
			"repos = \"r\"\n\n[harnesses.claude]\n", true, false},
		{"between tables, the next one's comment stays",
			"# top\n[harnesses.antigravity]\nx = 1\n\n# about sandbox\n[sandbox]\nimage = \"i\"\n",
			"# top\n# about sandbox\n[sandbox]\nimage = \"i\"\n", true, false},
		{"its own comment above it goes, a blank line before keeps the rest",
			"# top\n\nrepos = \"r\"\n\n# Antigravity,\n# for reviews.\n[harnesses.antigravity]\n\n[sandbox]\n",
			"# top\n\nrepos = \"r\"\n\n[sandbox]\n", true, false},
		{"a comment right after other content stays (the table before's)",
			"[harnesses.claude]\nmodel = \"m\"\n# model = \"old\"\n[harnesses.agy]\n", "[harnesses.claude]\nmodel = \"m\"\n# model = \"old\"\n", true, false},
		{"its own comment after the file's header comment and a blank line goes",
			"# top\n\n# agy\n[harnesses.antigravity]\n\n[sandbox]\n", "# top\n\n[sandbox]\n", true, false},
		{"a header in a multi-line string is no header",
			"[harnesses.antigravity]\nnote = \"\"\"\n[sandbox]\n\"\"\"\n[harnesses.claude]\n",
			"[harnesses.claude]\n", true, false},
		{"quoted", "[harnesses.claude]\n[ harnesses . 'antigravity' ]\n", "[harnesses.claude]\n", true, false},
		{"CRLF", "[harnesses.claude]\r\n\r\n[harnesses.antigravity]\r\n\r\n[learn]\r\n", "[harnesses.claude]\r\n\r\n[learn]\r\n", true, false},
		{"none", "[harnesses.claude]\n", "[harnesses.claude]\n", false, false},
		{"the default (an alias) goes with it, the comment above it stays",
			"# top\n# mine\nharness = \"agy\" # it\nrepos = \"r\"\n\n[harnesses.claude]\n\n# agy\n[harnesses.antigravity]\n",
			"# top\n# mine\nrepos = \"r\"\n\n[harnesses.claude]\n", true, true},
		{"the default right above it",
			"'harness' = 'antigravity'\n[harnesses.antigravity]\n[harnesses.claude]\n", "[harnesses.claude]\n", true, true},
		{"another default stays",
			"harness = \"claude\"\n\n[harnesses.claude]\n\n[harnesses.antigravity]\n",
			"harness = \"claude\"\n\n[harnesses.claude]\n", true, false},
		{"the default without its table goes",
			"harness = \"antigravity\"\n\n[harnesses.claude]\n", "\n[harnesses.claude]\n", false, true},
		{"CRLF default", "harness = \"agy\"\r\n\r\n[harnesses.antigravity]\r\n", "", true, true},
	}
	for _, c := range cases {
		dir := t.TempDir()
		path := filepath.Join(dir, File)
		if err := os.WriteFile(path, []byte(c.in), 0o600); err != nil {
			t.Fatal(err)
		}
		removed, cleared, err := DisableHarness(dir, "antigravity")
		if err != nil || removed != c.removed || cleared != c.cleared {
			t.Fatalf("%s: %v %v %v", c.name, removed, cleared, err)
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
	if _, _, err := DisableHarness(dir, "agy"); err == nil || !strings.Contains(err.Error(), "edit it by hand") {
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
	if _, _, err := DisableHarness(dir, "antigravity"); err == nil || !strings.Contains(err.Error(), "2 tables for antigravity") {
		t.Errorf("two tables: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, File)); string(got) != in {
		t.Errorf("two tables changed: %q", got)
	}
	// The default or the table refused: neither goes (one rewrite).
	for _, in := range []string{
		"harness = \"\"\"\nagy\"\"\"\n\n[harnesses.claude]\n\n[harnesses.antigravity]\n",
		"harness = \"agy\"\n\n[harnesses.agy]\n\n[harnesses.antigravity]\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, File), []byte(in), 0o644); err != nil {
			t.Fatal(err)
		}
		if removed, cleared, err := DisableHarness(dir, "antigravity"); err == nil || removed || cleared {
			t.Errorf("%q: %v %v %v", in, removed, cleared, err)
		}
		if got, _ := os.ReadFile(filepath.Join(dir, File)); string(got) != in {
			t.Errorf("%q changed: %q", in, got)
		}
	}
}

// TestSetHarnessSettings: each setting that changes is replaced where it
// is (over several lines too, its comment kept), added after the table's
// last key when new (the comments before the next table stay there), and
// removed when unset; what does not change, the other tables, comments,
// CRLF and a BOM are kept. Values are written on one line, quoted as TOML.
func TestSetHarnessSettings(t *testing.T) {
	type S = harness.Settings
	cases := []struct {
		name, in string
		s        S
		want     string
	}{
		{"added to an empty table", "repos = \"r\"\n\n[harnesses.claude]\n",
			S{Model: "opus", Args: []string{"--verbose"}, Env: map[string]string{"B": "2", "A": "x \"y\"\\"}},
			"repos = \"r\"\n\n[harnesses.claude]\nmodel = \"opus\"\nargs = [\"--verbose\"]\nenv = { A = \"x \\\"y\\\"\\\\\", B = \"2\" }\n"},
		{"no newline at the end", "[harnesses.claude]", S{Model: "m"}, "[harnesses.claude]\nmodel = \"m\"\n"},
		{"after the last key, before the next table's comment",
			"[harnesses.claude]\n# the model\nmodel = \"a\"\n\n# agy\n[harnesses.antigravity]\n",
			S{Model: "a", Args: []string{"-x"}},
			"[harnesses.claude]\n# the model\nmodel = \"a\"\nargs = [\"-x\"]\n\n# agy\n[harnesses.antigravity]\n"},
		{"replaced in place, comment kept",
			"[harnesses.claude]\n  model = 'a'   # mine\nargs = [\"-x\"]\n",
			S{Model: "b", Args: []string{"-x"}},
			"[harnesses.claude]\n  model = \"b\" # mine\nargs = [\"-x\"]\n"},
		{"a value over lines replaced",
			"[harnesses.claude]\nargs = [\n  \"--a\", # one\n  \"--b\",\n] # end\nmodel = \"m\"\n",
			S{Model: "m", Args: []string{"--cc"}},
			"[harnesses.claude]\nargs = [\"--cc\"] # end\nmodel = \"m\"\n"},
		{"removed, the comment above stays",
			"[harnesses.claude]\n# opus for this one\nmodel = \"opus\" # x\nenv = { A = \"1\" }\n[learn]\n",
			S{Env: map[string]string{"A": "1"}},
			"[harnesses.claude]\n# opus for this one\nenv = { A = \"1\" }\n[learn]\n"},
		{"everything removed: the table stays",
			"[harnesses.claude]\nmodel = \"m\"\nargs = [\n\"-x\",\n]\nenv = { A = \"1\" }\n", S{}, "[harnesses.claude]\n"},
		{"order in the file kept, several changes",
			"[harnesses.claude]\nenv = { A = \"1\" }\nargs = [\"-x\"]\nmodel = \"m\"\n",
			S{Model: "n", Env: map[string]string{"A": "2"}},
			"[harnesses.claude]\nenv = { A = \"2\" }\nmodel = \"n\"\n"},
		{"by alias, the other harness untouched",
			"[harnesses.agy]\nmodel = \"g\"\n\n[harnesses.claude-code]\n", S{Model: "opus"},
			"[harnesses.agy]\nmodel = \"g\"\n\n[harnesses.claude-code]\nmodel = \"opus\"\n"},
		{"a key in a multi-line string is no key",
			"[harnesses.claude]\nenv = { NOTE = \"\"\"\nmodel = \"x\"\n\"\"\" }\n", S{Model: "m", Env: map[string]string{"NOTE": "model = \"x\"\n"}},
			"[harnesses.claude]\nenv = { NOTE = \"\"\"\nmodel = \"x\"\n\"\"\" }\nmodel = \"m\"\n"},
		{"control characters escaped", "[harnesses.claude]\n", S{Env: map[string]string{"A": "a\tb\nc\x01"}},
			"[harnesses.claude]\nenv = { A = \"a\\tb\\nc\\u0001\" }\n"},
		{"CRLF", "[harnesses.claude]\r\nmodel = \"a\"\r\n\r\n[learn]\r\n", S{Model: "b", Args: []string{"-x"}},
			"[harnesses.claude]\r\nmodel = \"b\"\r\nargs = [\"-x\"]\r\n\r\n[learn]\r\n"},
		{"BOM", "\ufeff[harnesses.claude]\n", S{Model: "m"}, "\ufeff[harnesses.claude]\nmodel = \"m\"\n"},
		{"no change", "[harnesses.claude]\nmodel   =   \"m\"\n", S{Model: "m"}, "[harnesses.claude]\nmodel   =   \"m\"\n"},
	}
	for _, c := range cases {
		dir := t.TempDir()
		path := filepath.Join(dir, File)
		if err := os.WriteFile(path, []byte(c.in), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := SetHarnessSettings(dir, "claude", c.s); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got, _ := os.ReadFile(path)
		if string(got) != c.want {
			t.Errorf("%s:\n%q\nwant\n%q", c.name, got, c.want)
		}
		if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o640 {
			t.Errorf("%s: mode %v", c.name, fi.Mode())
		}
		cfg, err := ReadConfig(dir)
		if err != nil || !cfg.Settings(harness.Claude).Equal(c.s) {
			t.Errorf("%s: reads back %+v, %v", c.name, cfg.Settings(harness.Claude), err)
		}
	}
	// Shapes atl does not edit: a clear error, nothing changed.
	for _, c := range []struct{ name, in, want string }{
		{"no table", "[harnesses.antigravity]\n", "no [harnesses.claude] table: enable Claude Code (claude) first"},
		{"inline table", "[harnesses]\nclaude = { model = \"a\" }\n", "without a [harnesses.claude] header line of its own; edit its settings by hand"},
		{"env table of its own", "[harnesses.claude]\n[harnesses.claude.env]\nA = \"1\"\n", "set outside its table"},
		{"dotted env keys", "[harnesses.claude]\nenv.A = \"1\"\n", "[harnesses.claude] env: cannot find the line that sets it (dotted keys?)"},
		{"two tables", "[harnesses.claude]\n[harnesses.claude-code]\n", "2 tables for claude"},
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, File)
		if err := os.WriteFile(path, []byte(c.in), 0o644); err != nil {
			t.Fatal(err)
		}
		err := SetHarnessSettings(dir, "claude", harness.Settings{Model: "b", Env: map[string]string{"B": "2"}})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
		if got, _ := os.ReadFile(path); string(got) != c.in {
			t.Errorf("%s: changed: %q", c.name, got)
		}
	}
}

// TestConfigHarnessSettings: ReadConfig reads each table's settings and
// refuses what atl would not apply (harness.CheckSettings), a key it does
// not know, a value of the wrong type, and two tables for one harness.
func TestConfigHarnessSettings(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, File), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("[harnesses.claude]\nmodel = \"opus\"\nargs = [\"--verbose\"]\n[harnesses.claude.env]\nX = \"1\"\n[harnesses.agy]\nmodel = \"g\"\n")
	c, err := ReadConfig(dir)
	want := harness.Settings{Model: "opus", Args: []string{"--verbose"}, Env: map[string]string{"X": "1"}}
	if err != nil || !c.Settings(harness.Claude).Equal(want) || c.Settings(harness.Antigravity).Model != "g" {
		t.Fatalf("%+v %v", c.Harnesses, err)
	}
	for in, msg := range map[string]string{
		// Removing it comes first: the reason, and what to do instead,
		// after.
		"[harnesses.claude]\nenv = { ANTHROPIC_API_KEY = \"sk\" }\n": "[harnesses.claude] env.ANTHROPIC_API_KEY: remove it from " + filepath.Join(dir, File) +
			" (by hand, or with atl harness config claude --unset env.ANTHROPIC_API_KEY): part of Claude Code's login",
		"[harnesses.agy]\nenv = { ATL_X = \"1\" }\n":    "[harnesses.agy] env.ATL_X: remove it from",
		"[harnesses.claude]\nargs = [\"--resume\"]\n":   "[harnesses.claude] args: remove it from " + filepath.Join(dir, File) + " (by hand, or with atl harness config claude --unset args): --resume",
		"[harnesses.claude]\nversion = \"1\"\n":         "unknown keys: harnesses.claude.version",
		"[harnesses.claude]\nargs = \"--verbose\"\n":    "harnesses.claude.args",
		"[harnesses.claude]\n[harnesses.claude-code]\n": "[harnesses.claude] and [harnesses.claude-code] are both Claude Code (claude): keep one",
	} {
		write(in)
		if _, err := ReadConfig(dir); err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("%q: %v, want %q", in, err, msg)
		}
	}
}

// TestSettingsError: a setting ReadConfig refuses is a *SettingsError
// naming the workspace, the table and the setting; UncheckedSettings
// still reads it, and SetHarnessSettings (which does not check) removes
// it, after which the file reads again.
func TestSettingsError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, File)
	if err := os.WriteFile(path, []byte("[harnesses.claude-code]\nmodel = \"opus\"\nenv = { ANTHROPIC_API_KEY = \"sk\", X = \"1\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(dir)
	var se *SettingsError
	if !errors.As(err, &se) || se.Dir != dir || se.Path != path || se.Table != "claude-code" || se.Setting != "env.ANTHROPIC_API_KEY" {
		t.Fatalf("%#v", err)
	}
	s, err := UncheckedSettings(dir, harness.Claude)
	if err != nil || s.Env["ANTHROPIC_API_KEY"] != "sk" {
		t.Fatalf("%+v %v", s, err)
	}
	delete(s.Env, "ANTHROPIC_API_KEY")
	if err := SetHarnessSettings(dir, "claude", s); err != nil {
		t.Fatal(err)
	}
	c, err := ReadConfig(dir)
	if want := (harness.Settings{Model: "opus", Env: map[string]string{"X": "1"}}); err != nil || !c.Settings(harness.Claude).Equal(want) {
		t.Fatalf("%+v %v", c.Harnesses, err)
	}
}

// TestRewriteTOMLConcurrent: edits of one atelier.toml at the same time
// (the TUI's and atl harness config's) are serialized: none is lost.
func TestRewriteTOMLConcurrent(t *testing.T) {
	for range 50 {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, File), []byte("[harnesses.claude]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Go(func() { errs[0] = SetKey(dir, "context", "x") })
		wg.Go(func() { errs[1] = SetHarnessSettings(dir, "claude", harness.Settings{Model: "opus"}) })
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
		c, err := ReadConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		if c.Context != "x" || c.Harnesses["claude"].Model != "opus" {
			got, _ := os.ReadFile(filepath.Join(dir, File))
			t.Fatalf("an edit was lost: %q", got)
		}
	}
}

// TestRewriteTOMLLocked: an edit waits for the lock on the file's
// directory and, past tomlLockWait, fails without touching the file.
func TestRewriteTOMLLocked(t *testing.T) {
	old := tomlLockWait
	tomlLockWait = 50 * time.Millisecond
	t.Cleanup(func() { tomlLockWait = old })
	dir := t.TempDir()
	path := filepath.Join(dir, File)
	if err := os.WriteFile(path, []byte("repos = \"r\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := SetKey(dir, "context", "x"); err == nil || !strings.Contains(err.Error(), "being edited by another atl") {
		t.Errorf("locked: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "repos = \"r\"\n" {
		t.Errorf("changed while locked: %q", got)
	}
	unlock()
	if err := SetKey(dir, "context", "x"); err != nil {
		t.Errorf("unlocked: %v", err)
	}
}
