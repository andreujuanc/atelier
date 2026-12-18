package cli

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepoLsAndAdd(t *testing.T) {
	root := setup(t)
	repos := filepath.Join(root, "repos")
	// A second repo (a clone of the same origin) and a plain dir.
	git(t, repos, "clone", "-q", filepath.Join(root, "origin.git"), "docs")
	if err := os.MkdirAll(filepath.Join(repos, "notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, repos, "clone", "-q", filepath.Join(root, "origin.git"), "web")

	if code, out, errs := atl(t, "repo", "ls"); code != 0 || out != "api\ndocs\nweb\n" {
		t.Fatalf("repos: %d %q %s", code, out, errs)
	}
	if code, _, _ := atl(t, "repo", "ls", "extra"); code != 2 {
		t.Fatalf("repos extra arg: %d", code)
	}

	if code, _, errs := atl(t, "new", "Fix", "--repo", "api", "--no-fetch"); code != 0 {
		t.Fatalf("new: %d %s", code, errs)
	}
	dir := filepath.Join(root, "tasks", "fix")

	code, out, errs := atl(t, "repo", "add", "fix", "docs:ro")
	if code != 0 || out != "fix\tdocs\tro\t"+filepath.Join(repos, "docs")+"\n" {
		t.Fatalf("add ro: %d %q %s", code, out, errs)
	}
	if !strings.Contains(errs, "added docs (ro) to fix") {
		t.Fatalf("add ro note: %q", errs)
	}
	code, out, errs = atl(t, "repo", "add", "fi", "web", "--no-fetch")
	if code != 0 || out != "fix\tweb\trw\t"+filepath.Join(dir, "web")+"\n" {
		t.Fatalf("add rw: %d %q %s", code, out, errs)
	}
	if strings.Contains(errs, "fetching") {
		t.Fatalf("--no-fetch fetched: %s", errs)
	}
	if _, err := os.Stat(filepath.Join(dir, "web", ".git")); err != nil {
		t.Fatalf("no worktree: %v", err)
	}
	md, err := os.ReadFile(filepath.Join(dir, "CLAUDE.md"))
	if err != nil || !strings.Contains(string(md), "**web**") || !strings.Contains(string(md), "**docs**") {
		t.Fatalf("CLAUDE.md: %v\n%s", err, md)
	}

	// Usage errors: exit 2.
	for _, a := range [][]string{
		{"repo", "add", "fix"},
		{"repo", "add", "fix", "web:rx"},
		{"repo", "add", "fix", ":ro"},
		{"repo", "add", "fix", "web", "--bogus"},
	} {
		if code, _, errs := atl(t, a...); code != 2 {
			t.Errorf("%v: exit %d %s", a, code, errs)
		}
	}
	// Failures: exit 1.
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"repo", "add", "fix", "web"}, "already has repo web"},
		{[]string{"repo", "add", "fix", "notes:ro"}, "not a git repository"},
		{[]string{"repo", "add", "nope", "docs"}, "not found"},
		{[]string{"repo", "add", "fix", "web", "more"}, "more does not exist"}, // several repos: each reported
	} {
		if code, _, errs := atl(t, c.args...); code != 1 || !strings.Contains(errs, c.want) {
			t.Errorf("%v: exit %d %s", c.args, code, errs)
		}
	}
	if code, _, errs := atl(t, "status", "fix", "done", "--yes"); code != 0 {
		t.Fatalf("done: %d %s", code, errs)
	}
	if code, _, errs := atl(t, "repo", "add", "fix", "docs"); code != 1 || !strings.Contains(errs, "is done") {
		t.Fatalf("add to done task: %d %s", code, errs)
	}
}

// TestRepoRm: atl repo rm removes ro repos without asking; removing an rw
// repo shows its counts on stderr and asks, which off a terminal needs
// --yes; work it would delete needs --force. On a terminal a no removes
// nothing (exit 1), a yes removes it. The old top-level commands are gone.
func TestRepoRm(t *testing.T) {
	root := setup(t)
	old := promptable
	t.Cleanup(func() { promptable = old })
	tty := false
	promptable = func(io.Reader, io.Writer) bool { return tty }
	rm := func(input string, args ...string) (int, string, string) {
		t.Helper()
		var out, errb bytes.Buffer
		code := runIn(context.Background(), append([]string{"repo", "rm"}, args...), strings.NewReader(input), &out, &errb)
		return code, out.String(), errb.String()
	}
	repos := filepath.Join(root, "repos")
	git(t, repos, "clone", "-q", filepath.Join(root, "origin.git"), "docs")
	git(t, repos, "clone", "-q", filepath.Join(root, "origin.git"), "web")
	git(t, repos, "clone", "-q", filepath.Join(root, "origin.git"), "site")
	if code, _, errs := atl(t, "new", "Fix", "--repo", "api", "--repo", "web", "--repo", "site", "--repo", "docs:ro", "--no-fetch"); code != 0 {
		t.Fatalf("new: %d %s", code, errs)
	}
	dir := filepath.Join(root, "tasks", "fix")

	if code, out, errs := rm("", "fix", "docs"); code != 0 || out != "fix\tdocs\tro\n" || !strings.Contains(errs, "removed docs (ro) from fix") {
		t.Fatalf("ro: %d %q %s", code, out, errs)
	}
	if code, _, errs := rm("", "fix", "web"); code != 1 || !strings.Contains(errs, "\nweb  nothing uncommitted or unpushed\n") ||
		!strings.Contains(errs, "removing web from task fix needs confirming, and stdin is not a terminal: pass --yes") {
		t.Fatalf("off a terminal: %d %q", code, errs)
	}
	if code, out, errs := rm("", "fix", "site", "--yes"); code != 0 || out != "fix\tsite\trw\n" ||
		!strings.Contains(errs, "\nsite  nothing uncommitted or unpushed\n") || strings.Contains(errs, "?") {
		t.Fatalf("--yes off a terminal: %d %q %s", code, out, errs)
	}
	if _, err := os.Stat(filepath.Join(dir, "site")); !os.IsNotExist(err) {
		t.Fatalf("worktree left: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "web", "wip.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := rm("", "fix", "web", "--yes"); code != 1 || !strings.Contains(errs, "\nweb  1 uncommitted file\n") || !strings.Contains(errs, "pass --force") {
		t.Fatalf("lost work: %d %q", code, errs)
	}
	tty = true
	if code, _, errs := rm("n\n", "fix", "web", "--force"); code != 1 || !strings.Contains(errs, `Remove web from "Fix"? [y/N] `) ||
		!strings.Contains(errs, "nothing removed from task fix") {
		t.Fatalf("declined: %d %q", code, errs)
	}
	if _, err := os.Stat(filepath.Join(dir, "web", "wip.txt")); err != nil {
		t.Fatalf("a refused removal deleted work: %v", err)
	}
	if code, out, errs := rm("y\n", "fix", "web", "--force"); code != 0 || out != "fix\tweb\trw\n" {
		t.Fatalf("confirmed: %d %q %s", code, out, errs)
	}
	if _, err := os.Stat(filepath.Join(dir, "web")); !os.IsNotExist(err) {
		t.Fatalf("worktree left: %v", err)
	}
	md, err := os.ReadFile(filepath.Join(dir, "CLAUDE.md"))
	if err != nil || strings.Contains(string(md), "**web**") || strings.Contains(string(md), "docs") {
		t.Fatalf("CLAUDE.md: %v\n%s", err, md)
	}

	for _, a := range [][]string{
		{"repo", "rm", "fix"},
		{"repo", "rm", "fix", "web:rw"},
		{"repo", "rm", "fix", "web", "--bogus"},
		{"repo", "nope"},
		{"rm", "fix", "api"}, {"add", "fix", "web"}, {"repos"}, {"pin", "api"},
	} {
		if code, _, errs := atl(t, a...); code != 2 {
			t.Errorf("%v: exit %d %s", a, code, errs)
		}
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"repo", "rm", "fix", "web"}, "has no repo web"},
		{[]string{"repo", "rm", "fix", "api"}, "would have no repo left"},
		{[]string{"repo", "rm", "nope", "api"}, "not found"},
	} {
		if code, _, errs := atl(t, c.args...); code != 1 || !strings.Contains(errs, c.want) {
			t.Errorf("%v: exit %d %s", c.args, code, errs)
		}
	}
}

// TestRestartUsage: atl restart takes tasks or --stale, one of them; with
// the sandbox off (TestMain) there is no container to restart.
func TestRestartUsage(t *testing.T) {
	setup(t)
	if code, _, errs := atl(t, "new", "Fix", "--repo", "api", "--no-fetch"); code != 0 {
		t.Fatalf("new: %d %s", code, errs)
	}
	for _, a := range [][]string{{"restart"}, {"restart", "fix", "--stale"}, {"restart", "fix", "--bogus"}} {
		if code, _, errs := atl(t, a...); code != 2 {
			t.Errorf("%v: exit %d %s", a, code, errs)
		}
	}
	if code, out, errs := atl(t, "restart", "fix"); code != 1 || out != "" || !strings.Contains(errs, "the sandbox is off") {
		t.Errorf("restart with the sandbox off: %d %q %s", code, out, errs)
	}
	if code, out, errs := atl(t, "restart", "--stale"); code != 1 || out != "" || !strings.Contains(errs, "the sandbox is off") {
		t.Errorf("restart --stale with the sandbox off: %d %q %s", code, out, errs)
	}
}

// fakeRestartDocker puts a docker on PATH for atl restart, logging its
// arguments to dir/log. Task containers are files in dir: c-<slug> holds
// the ID of the image the container was made from (every image name has
// sha256:new now); busy-<slug> makes the activity probe find a dev server
// left running; docker rm leaves rm-<slug>. A container's ID is the
// sha256 of its slug, its name atl-<sandbox.ID of the task>; docker ps
// lists them all, docker inspect takes either.
func fakeRestartDocker(t *testing.T) (dir string) {
	t.Helper()
	dir = t.TempDir()
	script := `#!/bin/sh
d="` + dir + `"
printf '%s\n' "$*" >> "$d/log"
sha256() { if command -v sha256sum > /dev/null; then sha256sum; else shasum -a 256; fi; } # macOS: shasum
cid() { printf '%s' "$1" | sha256 | cut -c1-64; }
agent() { printf '%s-%s' "$1" "$(printf '%s' "$ATL_TASKS/$1" | sha256 | cut -c1-6)"; }
for a; do last=$a; done
case $1 in
version) echo 29.0.0 ;;
ps)
	case "$*" in *label=atelier.agent*) ;; *) echo "unexpected docker $*" >&2; exit 1 ;; esac
	for f in "$d"/c-*; do
		slug=${f##*/c-}
		if [ -e "$f" ] && [ ! -e "$d/rm-$slug" ]; then echo "$(cid "$slug") atl-$(agent "$slug")"; fi
	done ;;
inspect)
	shift 5 # --type container --format F
	for x; do
		slug=
		for f in "$d"/c-*; do
			s=${f##*/c-}
			if [ "$x" = "atl-$(agent "$s")" ] || [ "$x" = "$(cid "$s")" ]; then slug=$s; fi
		done
		if [ -z "$slug" ] || [ -e "$d/rm-$slug" ]; then echo "Error: No such container: $x" >&2; exit 1; fi
		echo "$(cid "$slug") true $(cat "$d/c-$slug") {\"atelier.agent\":\"$(agent "$slug")\"}"
	done ;;
image) echo sha256:new ;;
exec|rm)
	for f in "$d"/c-*; do
		slug=${f##*/c-}
		[ "$(cid "$slug")" = "$2" ] || [ "$(cid "$slug")" = "$last" ] || continue
		if [ "$1" = rm ]; then touch "$d/rm-$slug"
		elif [ -e "$d/busy-$slug" ]; then printf '1\t0\t\t/sbin/docker-init -- sleep infinity\n30\t1\t\tpython3 -m http.server\n'
		fi
	done ;;
*) echo "unexpected docker $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

// TestRestartSandbox: atl restart with the sandbox on prints slug and
// sessions resumed per task restarted; lists the busy ones with the
// command to run later, and exits 1, restarting the rest; --stale takes the
// tasks whose container is on an older image; a bad ref does not stop
// the others, and a task named twice restarts once.
func TestRestartSandbox(t *testing.T) {
	setup(t)
	for _, title := range []string{"alpha", "beta", "gamma", "delta"} {
		if code, _, errs := atl(t, "new", title, "--repo", "api", "--no-fetch"); code != 0 {
			t.Fatalf("new %s: %d %s", title, code, errs)
		}
	}
	dir := fakeRestartDocker(t)
	t.Setenv("ATL_SANDBOX", "")
	t.Setenv("ATL_SANDBOX_ID", "")
	put := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("c-alpha", "sha256:old") // stale, idle
	put("c-beta", "sha256:old")  // stale, a dev server runs
	put("busy-beta", "")
	put("c-gamma", "sha256:new") // current; delta has none
	removed := func(slug string) bool {
		_, err := os.Stat(filepath.Join(dir, "rm-"+slug))
		return err == nil
	}

	code, out, errs := atl(t, "restart", "--stale")
	if code != 1 || out != "alpha\t0\n" || !strings.Contains(errs, "cannot restart task beta now: things are running in it: process 30: python3 -m http.server") ||
		!strings.Contains(errs, " restart beta (or pass --force-restart to end them)") {
		t.Fatalf("restart --stale: %d %q\n%s", code, out, errs)
	}
	if !removed("alpha") || removed("beta") || removed("gamma") {
		t.Fatalf("removed: alpha %v beta %v gamma %v", removed("alpha"), removed("beta"), removed("gamma"))
	}

	code, out, errs = atl(t, "restart", "gamma", "nope", "gam", "delta")
	if code != 1 || out != "gamma\t0\ndelta\t0\n" || !strings.Contains(errs, "nope") || !strings.Contains(errs, "delta has no container nor live session: nothing to restart") {
		t.Fatalf("restart gamma nope gam delta: %d %q\n%s", code, out, errs)
	}
	log, _ := os.ReadFile(filepath.Join(dir, "log"))
	if n := strings.Count(string(log), "\nrm -f "); !removed("gamma") || n != 2 { // alpha's, gamma's once
		t.Fatalf("gamma removed %v, %d docker rm:\n%s", removed("gamma"), n, log)
	}

	if code, out, errs := atl(t, "restart", "beta", "--force-restart"); code != 0 || out != "beta\t0\n" || !removed("beta") {
		t.Fatalf("restart beta --force-restart: %d %q\n%s", code, out, errs)
	}
	if code, out, errs := atl(t, "restart", "--stale"); code != 0 || out != "" || !strings.Contains(errs, "no task's container is on an old image") {
		t.Fatalf("restart --stale, none left: %d %q\n%s", code, out, errs)
	}
}

// TestOfferRestart: asked after an image rebuild, a yes restarts the
// tasks still on the old image (as atl restart --stale, never forced):
// one line per task restarted, the busy ones listed with the command to
// run later in the error; a no restarts none and names that command.
func TestOfferRestart(t *testing.T) {
	setup(t)
	for _, title := range []string{"alpha", "beta"} {
		if code, _, errs := atl(t, "new", title, "--repo", "api", "--no-fetch"); code != 0 {
			t.Fatalf("new %s: %d %s", title, code, errs)
		}
	}
	dir := fakeRestartDocker(t)
	t.Setenv("ATL_SANDBOX", "")
	t.Setenv("ATL_SANDBOX_ID", "")
	for name, content := range map[string]string{"c-alpha": "sha256:old", "c-beta": "sha256:old", "busy-beta": ""} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	removed := func(slug string) bool {
		_, err := os.Stat(filepath.Join(dir, "rm-"+slug))
		return err == nil
	}
	offer := func(answer string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		c := &cli{stdout: &out, stderr: io.Discard, ctx: context.Background()}
		ap, err := c.App()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ap.Close(); c.ws.Undo() })
		err = c.offerRestart(context.Background(), ap, bufio.NewReader(strings.NewReader(answer)), true)
		return out.String(), err
	}

	out, err := offer("n\n")
	first, _, _ := strings.Cut(out, "\n")
	if err != nil || (first != "Tasks still on the old image: alpha, beta." && first != "Tasks still on the old image: beta, alpha.") ||
		!strings.Contains(out, "Later: atl") || !strings.HasSuffix(out, " restart --stale\n") || removed("alpha") || removed("beta") {
		t.Fatalf("no: %v %q", err, out)
	}

	out, err = offer("y\n")
	if err == nil || !strings.HasSuffix(out, "? [y/N] restarted alpha (0 session(s) resumed)\n") ||
		!strings.Contains(err.Error(), "cannot restart task beta now: things are running in it") ||
		!strings.Contains(err.Error(), " restart beta (or pass --force-restart to end them)") ||
		!removed("alpha") || removed("beta") {
		t.Fatalf("yes: %v %q", err, out)
	}
}
