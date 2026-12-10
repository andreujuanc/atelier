package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/nofollow"
)

// TestSeedCopyForbiddenNamesStartingWithDots: what is under a forbidden
// source is never copied, even when its name starts with "..", which a
// path relative to the forbidden source then starts with too.
func TestSeedCopyForbiddenNamesStartingWithDots(t *testing.T) {
	user := t.TempDir()
	secret := filepath.Join(user, "projects", "..odd", "s.jsonl")
	if err := os.MkdirAll(filepath.Dir(secret), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte("SECRET-TRANSCRIPT"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(user, "skills"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(user, "projects", "..odd"), filepath.Join(user, "skills", "odd")); err != nil {
		t.Fatal(err)
	}
	// Next to a forbidden source, not under it: copied.
	if err := os.WriteFile(filepath.Join(user, "skills", "..fine.md"), []byte("fine"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	d, err := nofollow.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	c := newSeedCopy(user, d)
	if err := c.refresh(filepath.Join(user, "skills"), "skills"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "skills", "odd")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a transcript under projects/ was carried over: %v", err)
	}
	if got := readFile(t, filepath.Join(dst, "skills", "..fine.md")); got != "fine" {
		t.Errorf("skills/..fine.md = %q", got)
	}
}

// TestSeedCopyFollowsSymlinksNotIntoUserDir: symlinks in a copied
// directory are followed out of the user's Claude dir, and into it only to
// what is copied anyway (a top-level entry that is a symlink in it, too);
// never to anything else Claude Code keeps there (the input history, IDE
// lock files).
func TestSeedCopyFollowsSymlinksNotIntoUserDir(t *testing.T) {
	user := t.TempDir()
	outside := t.TempDir()
	files := map[string]string{
		filepath.Join(user, "history.jsonl"):             "SECRET-HISTORY",
		filepath.Join(user, "ide", "1.lock"):             "SECRET-IDE-TOKEN",
		filepath.Join(user, "skills", "own", "SKILL.md"): "own",
		filepath.Join(user, "my-agents", "a.md"):         "agent",
		filepath.Join(outside, "skill", "SKILL.md"):      "ext",
	}
	for p, s := range files {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	links := map[string]string{
		filepath.Join(user, "skills", "h"):   "../history.jsonl",
		filepath.Join(user, "skills", "i"):   "../ide",
		filepath.Join(user, "skills", "dup"): "own",
		filepath.Join(user, "skills", "ext"): filepath.Join(outside, "skill"),
		filepath.Join(user, "agents"):        "my-agents",
	}
	for p, target := range links {
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
	}
	dst := t.TempDir()
	d, err := nofollow.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	c := newSeedCopy(user, d)
	for _, name := range []string{"skills", "agents"} {
		if err := c.refresh(filepath.Join(user, name), name); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{"skills/h", "skills/i"} {
		if _, err := os.Lstat(filepath.Join(dst, p)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s (elsewhere in the user's Claude dir) was carried over: %v", p, err)
		}
	}
	for p, want := range map[string]string{"skills/ext/SKILL.md": "ext", "skills/own/SKILL.md": "own", "skills/dup/SKILL.md": "own", "agents/a.md": "agent"} {
		if got := readFile(t, filepath.Join(dst, p)); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
}

// TestPruneClaudeDirPastUnreadableDir: a directory in projects/ that
// cannot be read does not stop the prune: a symlink further on goes all
// the same, with a warning.
func TestPruneClaudeDirPastUnreadableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	root := t.TempDir()
	var out bytes.Buffer
	a := &App{Paths: config.Paths{Workspace: root, StateDir: filepath.Join(root, "state")}, Out: &out}
	task := &model.Task{Slug: "pruned"}
	dir := a.Paths.ClaudeDir(task.Slug)
	locked := filepath.Join(dir, "projects", "a")
	keep := filepath.Join(dir, "projects", "b", "t.jsonl")
	link := filepath.Join(dir, "projects", "b", "link.jsonl")
	for _, d := range []string{locked, filepath.Dir(keep)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(keep, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", link); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) })

	a.pruneClaudeDir(context.Background(), task)
	if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("symlink left in projects/: %v", err)
	}
	if readFile(t, keep) != "{}\n" {
		t.Error("transcript removed")
	}
	if !bytes.Contains(out.Bytes(), []byte("warning: task pruned:")) {
		t.Errorf("no warning for the unreadable dir: %q", out.String())
	}
}

// TestPruneClaudeDirKeepsHistory: closing a task keeps its input history
// (atl learn tells pasted text from typed with it) as a plain file, and
// removes the rest of the Claude dir but projects/; a history.jsonl that is
// a symlink goes.
func TestPruneClaudeDirKeepsHistory(t *testing.T) {
	root := t.TempDir()
	var out bytes.Buffer
	a := &App{Paths: config.Paths{Workspace: root, StateDir: filepath.Join(root, "state")}, Out: &out}
	for _, c := range []struct {
		slug string
		link bool
	}{{"plain", false}, {"linked", true}} {
		task := &model.Task{Slug: c.slug}
		dir := a.Paths.ClaudeDir(task.Slug)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		hist := filepath.Join(dir, "history.jsonl")
		if c.link {
			if err := os.Symlink("/etc/passwd", hist); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(hist, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		other := filepath.Join(dir, ".claude.json")
		if err := os.WriteFile(other, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		a.pruneClaudeDir(context.Background(), task)
		_, err := os.Lstat(hist)
		if c.link && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: symlinked history.jsonl kept: %v", c.slug, err)
		}
		if !c.link && readFile(t, hist) != "{}\n" {
			t.Errorf("%s: history.jsonl removed", c.slug)
		}
		if _, err := os.Lstat(other); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: .claude.json kept: %v", c.slug, err)
		}
	}
}

// TestWriteClaudeStateTrustsEach: each dir given is trusted, by its path
// and by its resolved one when that differs (an ro repo whose path is a
// symlink); what Claude Code set for a project is kept.
func TestWriteClaudeStateTrustsEach(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir()) // only docs is a symlink
	if err != nil {
		t.Fatal(err)
	}
	taskDir := filepath.Join(root, "task")
	real := filepath.Join(root, "real-docs")
	docs := filepath.Join(root, "docs")
	for _, d := range []string{taskDir, real} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(real, docs); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := os.WriteFile(filepath.Join(dst, ".claude.json"), []byte(`{"projects":{"`+docs+`":{"allowedTools":["x"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := nofollow.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := writeClaudeState(d, []string{taskDir, docs}, "", ""); err != nil {
		t.Fatal(err)
	}
	var st struct {
		Projects map[string]struct {
			Trusted bool  `json:"hasTrustDialogAccepted"`
			Tools   []any `json:"allowedTools"`
		} `json:"projects"`
	}
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(dst, ".claude.json"))), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Projects) != 3 || !st.Projects[taskDir].Trusted || !st.Projects[docs].Trusted || !st.Projects[real].Trusted ||
		len(st.Projects[docs].Tools) != 1 {
		t.Errorf("projects: %+v", st.Projects)
	}
}

// TestSecretEnvName: the names of the settings' env block that look like
// they hold a secret, in any case; the others are kept.
func TestSecretEnvName(t *testing.T) {
	for _, name := range []string{
		"GITHUB_TOKEN", "MY_API_KEY", "NPM_SECRET", "Db_Password", "PGPASSWD", "GOOGLE_APPLICATION_CREDENTIALS",
		"OAUTH_CLIENT", "aws_profile", "ANTHROPIC_CUSTOM_HEADERS", "OTEL_EXPORTER_OTLP_HEADERS",
		"OTEL_EXPORTER_OTLP_LOGS_HEADERS", "DATABASE_URL", "app_database_url", "SENTRY_DSN", "DB_PASS",
		"MYSQL_PWD", "SESSION_COOKIE",
	} {
		if !secretEnvName(name) {
			t.Errorf("secretEnvName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"EDITOR", "NODE_OPTIONS", "PWD", "ANTHROPIC_BASE_URL", "HTTPS_PROXY", "DATABASE", "PASSAGE"} {
		if secretEnvName(name) {
			t.Errorf("secretEnvName(%q) = true, want false", name)
		}
	}
}

// TestDropSettingsURLCredentials: an env variable whose value is a URL with
// a password in it is dropped whatever its name; a URL without one, or
// with a user only, and a value that is not a string are kept.
func TestDropSettingsURLCredentials(t *testing.T) {
	in := `{"env":{"HTTPS_PROXY":"http://u:SECRET@proxy:3128","ANTHROPIC_BASE_URL":" https://me:SECRET@gw.example/v1",` +
		`"NO_PROXY":"localhost","HTTP_PROXY":"http://proxy:3128","GIT_URL":"ssh://git@github.com/x","DEBUG":1}}`
	var got struct{ Env map[string]any }
	if err := json.Unmarshal(dropSettings([]byte(in)), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"NO_PROXY": "localhost", "HTTP_PROXY": "http://proxy:3128", "GIT_URL": "ssh://git@github.com/x", "DEBUG": float64(1)}
	if len(got.Env) != len(want) {
		t.Errorf("env = %v, want %v", got.Env, want)
	}
	for k, v := range want {
		if got.Env[k] != v {
			t.Errorf("env[%s] = %v, want %v", k, got.Env[k], v)
		}
	}
}
