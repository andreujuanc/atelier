package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/store"
)

// fakeActDocker puts a docker on PATH as fakeResDocker does (the
// inventory's calls answered from files in dir, every argv logged to
// dir/log) that also takes what changes Docker: stop, start, rm (which
// removes the obj- file of each container named), volume, network and
// image rm, network disconnect; and the calls of a release at
// ReleaseDocker: the task container is never there, ps -aq answers
// dir/ps-aq, and the other listings by a task's label (sandbox.Running's
// included: nothing runs) answer nothing.
func fakeActDocker(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
d='` + dir + `'
printf '%s\n' "$*" >> "$d/log"
case "$1" in
info) echo "8 17179869184" ;;
stop|start) echo "$2" ;;
rm) for x in "$@"; do rm -f "$d/obj-$x"; done ;;
inspect) echo "Error: No such container: $6" >&2; exit 1 ;;
ps) case "$*" in *-aq*) cat "$d/ps-aq" ;; *ancestor=*|*"{{.Names}}"*) ;; *label=atelier.task*) cat "$d/ps-task" ;; *) cat "$d/ps-agent" ;; esac ;;
stats) cat "$d/stats" ;;
system) cat "$d/df" ;;
container|network|volume|image)
	case "$2" in
	inspect)
		f=$4
		shift 4
		for x in "$@"; do
			[ -e "$d/obj-$x" ] || { echo "Error: No such object: $x" >&2; exit 1; }
			if [ "$f" = '{{json .}}' ]; then cat "$d/obj-$x"; echo; else echo null; fi
		done ;;
	ls) case "$1 $*" in *label=atelier.task=*) ;; image*label=*) cat "$d/images-task" ;; *) cat "$d/$1-ls" ;; esac ;;
	rm|disconnect) ;;
	*) echo "unexpected docker $*" >&2; exit 1 ;;
	esac ;;
*) echo "unexpected docker $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

// TestResActions: atl res stop and start act with no question, rm and
// prune follow atl status (the plan on stderr, --yes off a terminal),
// each by full IDs; --dry-run changes nothing; nothing is forced but a
// prune's release of a finished task (as its status change runs it); the
// task container is refused.
func TestResActions(t *testing.T) {
	setup(t)
	ids := map[string]string{}
	for _, title := range []string{"alpha", "beta"} {
		if code, _, errs := atl(t, "new", title, "--repo", "api"); code != 0 {
			t.Fatalf("new %s: %d %s", title, code, errs)
		}
		code, out, errs := atl(t, "show", title, "--json")
		if code != 0 {
			t.Fatalf("show: %d %s", code, errs)
		}
		var shown struct {
			TaskDir string `json:"task_dir"`
		}
		if err := json.Unmarshal([]byte(out), &shown); err != nil {
			t.Fatal(err)
		}
		ids[title] = sandbox.ID(title, shown.TaskDir)
	}
	st, err := store.Open(testDB())
	if err != nil {
		t.Fatal(err)
	}
	beta, err := st.ResolveTask(context.Background(), "beta")
	if err == nil {
		err = st.SetTaskStatus(context.Background(), beta.ID, model.StatusDone)
	}
	st.Close()
	if err != nil {
		t.Fatal(err)
	}

	d := fakeActDocker(t)
	agent, db, web, old := hex64("a1"), hex64("a2"), hex64("a3"), hex64("b1")
	img := "sha256:" + hex64("2b")
	container := func(cid, name string, running bool, labels map[string]string) string {
		state := "exited"
		if running {
			state = "running"
		}
		return jsonOf(t, map[string]any{
			"Id": cid, "Name": "/" + name, "Image": img, "Created": "2026-12-01T10:00:00Z",
			"State":  map[string]any{"Status": state, "Running": running},
			"Config": map[string]any{"Image": "postgres:16", "Labels": labels}, "Mounts": []any{},
		})
	}
	task := func(id string) map[string]string { return map[string]string{sandbox.LabelTask: id} }
	writeFiles(t, d, map[string]string{
		"ps-task":     db + "\t" + ids["alpha"] + "\n" + web + "\t" + ids["alpha"] + "\n" + old + "\t" + ids["beta"] + "\n",
		"ps-agent":    agent + "\t" + ids["alpha"] + "\n",
		"ps-aq":       old + "\n",
		"network-ls":  "",
		"volume-ls":   "",
		"image-ls":    img + "\tpostgres:16\n",
		"images-task": "",
		"stats":       "",
		"df":          `{"Containers":[],"Images":[],"Volumes":[],"BuildCache":[]}`,
		"obj-" + agent: container(agent, sandbox.ContainerName(ids["alpha"]), false,
			map[string]string{sandbox.LabelAgent: ids["alpha"]}),
		"obj-" + db:  container(db, "atl_alpha-db-1", true, task(ids["alpha"])),
		"obj-" + web: container(web, "atl_alpha-web-1", false, task(ids["alpha"])),
		"obj-" + old: container(old, "beta-old-1", false, task(ids["beta"])),
		"obj-" + img: jsonOf(t, map[string]any{"Id": img, "RepoTags": []string{"postgres:16"}, "Created": "2026-11-01T10:00:00Z", "Size": 1e8,
			"Config": map[string]any{"Labels": nil}}),
	})
	logged := func() []string {
		b, err := os.ReadFile(filepath.Join(d, "log"))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	changes := func(from int) []string {
		var out []string
		for _, l := range logged()[from:] {
			f := strings.Fields(l)
			switch {
			case f[0] == "stop", f[0] == "start", f[0] == "rm",
				len(f) > 1 && slices.Contains([]string{"volume", "network", "image"}, f[0]) && (f[1] == "rm" || f[1] == "disconnect"):
				out = append(out, l)
			}
		}
		return out
	}
	run := func(want []string, wantCode int, wantOut, wantErr string, args ...string) {
		t.Helper()
		n := len(logged())
		code, out, errs := atl(t, args...)
		if code != wantCode || !strings.Contains(out, wantOut) || !strings.Contains(errs, wantErr) {
			t.Errorf("%q: %d %q %q; want %d, %q, %q", args, code, out, errs, wantCode, wantOut, wantErr)
		}
		if got := changes(n); !slices.Equal(got, want) {
			t.Errorf("%q ran %q; want %q", args, got, want)
		}
	}

	run([]string{"stop " + db}, 0, "stopped container atl_alpha-db-1\n", "", "res", "stop", "atl_alpha-db-1")
	if !slices.Contains(logged(), "container inspect --format {{json .}} "+db) {
		t.Errorf("stop: no inspect by full ID: %q", logged())
	}
	run([]string{"start " + web}, 0, "started container atl_alpha-web-1\n", "", "res", "start", web[:12], "--kind", "container")
	run(nil, 1, "", "is task alpha's own container: use atl", "res", "stop", agent[:12])
	run(nil, 1, "", "task beta is finished (done, no live session)", "res", "start", "beta-old-1")
	run(nil, 2, "", "--kind", "res", "stop", "atl_alpha-db-1", "--kind", "box")
	run(nil, 1, "", "no object", "res", "rm", "nope", "--yes")

	// rm: off a terminal only with --yes; the plan on stderr.
	run(nil, 1, "", "atl res rm needs confirming, and stdin is not a terminal: pass --yes", "res", "rm", "atl_alpha-web-1")
	run([]string{"rm -v " + web}, 0, "removed container atl_alpha-web-1\n",
		"  remove container atl_alpha-web-1 (task alpha)", "res", "rm", "atl_alpha-web-1", "--yes")
	n := len(logged())
	for _, l := range logged() {
		if slices.Contains(strings.Fields(l), "-f") {
			t.Errorf("docker %s: forced", l)
		}
	}

	// prune: with the sandbox off, a finished task with no run dir is
	// skipped (its release would not touch Docker).
	run(nil, 0, "skip task beta (done): the sandbox is off and it has no run dir", "", "res", "prune")
	t.Setenv("ATL_SANDBOX", "docker")
	// --dry-run only lists; off a terminal it needs --yes.
	run(nil, 0, "task beta (done), what it has on Docker removed as its status change would:\n  remove containers: beta-old-1 (exited)\n", "", "res", "prune", "--dry-run")
	code, out, errs := atl(t, "res", "prune", "--dry-run", "--json")
	var dry jsonPrune
	if err := json.Unmarshal([]byte(out), &dry); code != 0 || err != nil || !dry.DryRun || len(dry.Removed) != 1 || len(dry.Failed) != 0 {
		t.Errorf("prune --dry-run --json: %d %v %q\n%s", code, err, errs, out)
	}
	run(nil, 1, "", "atl res prune needs confirming, and stdin is not a terminal: pass --yes", "res", "prune")
	if got := changes(n); len(got) != 0 {
		t.Errorf("a prune not done ran %q", got)
	}
	code, out, errs = atl(t, "res", "prune", "--yes", "--json")
	var res jsonPrune
	if err := json.Unmarshal([]byte(out), &res); code != 0 || err != nil || res.DryRun || len(res.Removed) != 1 || len(res.Failed) != 0 ||
		!strings.Contains(errs, "  task beta (done), what it has on Docker removed") {
		t.Errorf("prune --yes --json: %d %v %q\n%s", code, err, errs, out)
	}
	if got, want := changes(n), []string{"rm -f -v " + old}; !slices.Equal(got, want) {
		t.Errorf("prune ran %q; want %q", got, want)
	}
	writeFiles(t, d, map[string]string{"ps-task": db + "\t" + ids["alpha"] + "\n", "ps-aq": ""})
	code, out, _ = atl(t, "res", "prune")
	if code != 0 || out != "nothing to prune\n" {
		t.Errorf("prune with nothing to do: %d %q", code, out)
	}
}
