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

// fakeReleaseDocker puts on PATH a docker that answers a release below
// ReleaseDocker of the task of sandbox ID id, from files in dir (every
// argv logged to dir/log): dir/agent holds its task container's full ID
// (exited) when it has one; each dir/c-<full ID> a container the task
// created ("name state"); dir/volumes the names of its volumes, one a
// line, of which "busy" is in use. stop and rm change them; stop fails
// while dir/failstop exists. When
// dir/spawn exists, the first docker container inspect --size (what a
// plan measures) makes a running container the plan does not have. The
// rest fails.
func fakeReleaseDocker(t *testing.T, id string) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
d='` + dir + `'
id='` + id + `'
printf '%s\n' "$*" >> "$d/log"
case "$1" in
inspect)
	[ -e "$d/agent" ] || { echo "Error: No such container: $6" >&2; exit 1; }
	printf '%s false sha256:img {"atelier.agent":"%s"}\n' "$(cat "$d/agent")" "$id" ;;
ps)
	for f in "$d"/c-*; do
		[ -e "$f" ] || continue
		read -r name state < "$f"
		case " $* " in *" -a "*) ;; *) [ "$state" = running ] || continue ;; esac
		printf '%s\t%s\t%s\n' "${f##*/c-}" "$name" "$state"
	done ;;
stop)
	[ -e "$d/failstop" ] && { echo "Error response from daemon: cannot stop container $2" >&2; exit 1; }
	[ -e "$d/c-$2" ] && { read -r name state < "$d/c-$2"; echo "$name exited" > "$d/c-$2"; }
	echo "$2" ;;
rm)
	if [ -e "$d/c-$3" ]; then rm "$d/c-$3"
	elif [ -e "$d/agent" ] && [ "$(cat "$d/agent")" = "$3" ]; then rm "$d/agent"
	else echo "Error response from daemon: No such container: $3" >&2; exit 1; fi ;;
container)
	if [ -e "$d/spawn" ]; then rm "$d/spawn"; echo "web-1 running" > "$d/c-` + hex64("9") + `"; fi
	shift 5
	for x in "$@"; do printf '%s\t1048576\n' "$x"; done ;;
volume)
	case "$2" in
	ls) cat "$d/volumes" ;;
	inspect)
		grep -qx "$5" "$d/volumes" || { echo "Error response from daemon: get $5: no such volume" >&2; exit 1; }
		printf '{"atelier.task":"%s"}\n' "$id" ;;
	rm)
		[ "$3" = busy ] && { echo "Error response from daemon: remove busy: volume is in use - [abc]" >&2; exit 1; }
		grep -vx "$3" "$d/volumes" > "$d/volumes.new"; mv "$d/volumes.new" "$d/volumes" ;;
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

// TestSuspendAndFree: atl suspend and atl res free follow atl status:
// their plan on stderr, a question there, --yes off a terminal (declined
// or refused: nothing changes, exit 1). suspend stops the containers that
// run (kept), and on a task where nothing runs asks nothing and says so;
// free suspends first in the same action, then removes the containers
// (rm -v, never -f), the volumes only with --volumes (one in use kept),
// and prints what it freed, or as JSON. A task that changed since the plan
// is refused with nothing done; a closed task, a task container and the
// assistant are refused.
func TestSuspendAndFree(t *testing.T) {
	setup(t)
	t.Setenv("ATL_SANDBOX", "docker")
	if code, _, errs := atl(t, "new", "shop", "--repo", "api"); code != 0 {
		t.Fatalf("new: %d %s", code, errs)
	}
	code, out, errs := atl(t, "show", "shop", "--json")
	if code != 0 {
		t.Fatalf("show: %d %s", code, errs)
	}
	var shown struct {
		TaskDir string `json:"task_dir"`
	}
	if err := json.Unmarshal([]byte(out), &shown); err != nil {
		t.Fatal(err)
	}
	id := sandbox.ID("shop", shown.TaskDir)
	d := fakeReleaseDocker(t, id)
	agent, db, web := hex64("a"), hex64("1"), hex64("2")
	reset := func() {
		t.Helper()
		for _, f := range []string{"c-" + hex64("9"), "spawn", "failstop"} {
			os.Remove(filepath.Join(d, f))
		}
		writeFiles(t, d, map[string]string{"agent": agent, "c-" + db: "shop-db-1 running", "c-" + web: "shop-web-1 exited",
			"volumes": "shop_pgdata\nbusy\n", "log": ""})
	}
	changes := func() []string {
		b, err := os.ReadFile(filepath.Join(d, "log"))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			f := strings.Fields(l)
			if len(f) > 0 && (f[0] == "stop" || f[0] == "rm" || f[0] == "volume" && f[1] == "rm") {
				out = append(out, l)
			}
		}
		return out
	}
	run := func(want []string, wantCode int, wantOut, wantErr string, args ...string) {
		t.Helper()
		code, out, errs := atl(t, args...)
		if code != wantCode || !strings.Contains(out, wantOut) || !strings.Contains(errs, wantErr) {
			t.Errorf("%q: %d %q %q; want %d, %q, %q", args, code, out, errs, wantCode, wantOut, wantErr)
		}
		if got := changes(); !slices.Equal(got, want) {
			t.Errorf("%q ran %q; want %q", args, got, want)
		}
		for _, c := range changes() {
			if slices.Contains(strings.Fields(c), "-f") {
				t.Errorf("%q: forced: %q", args, c)
			}
		}
	}

	// suspend: off a terminal only with --yes, the plan on stderr.
	reset()
	run(nil, 1, "", "  stop 1 running container: shop-db-1 (kept)", "suspend", "shop")
	run(nil, 1, "", "atl suspend shop needs confirming, and stdin is not a terminal: pass --yes", "suspend", "shop")
	run([]string{"stop " + db}, 0, "suspended shop: 1 container stopped (kept)\n", "shop: stop its gate and containers", "suspend", "shop", "--yes")
	// A stop that fails: what was done, then the error.
	reset()
	writeFiles(t, d, map[string]string{"failstop": ""})
	run([]string{"stop " + db}, 1, "suspended shop: 1 failed\n",
		"atl: task shop: stop container shop-db-1: ", "suspend", "shop", "--yes")
	os.Remove(filepath.Join(d, "failstop"))
	reset()
	run([]string{"stop " + db}, 0, "", "", "suspend", "shop", "--yes")

	// Nothing runs now: no question, and it says so.
	writeFiles(t, d, map[string]string{"log": ""})
	run(nil, 0, "suspended shop: nothing ran\n", "", "suspend", "shop")

	// free: suspends first, one question; the volumes stay.
	reset()
	run(nil, 1, "", "atl res free shop needs confirming", "res", "free", "shop")
	run([]string{"stop " + db, "rm -v " + agent, "rm -v " + db, "rm -v " + web}, 0,
		"freed 3.0M from shop: 3 containers removed; volumes, worktrees, conversations and images kept\n",
		"  stop 1 running container: shop-db-1\n  remove 3 containers and what was installed in them", "res", "free", "shop", "--yes")
	// Nothing left to free: no question.
	writeFiles(t, d, map[string]string{"log": ""})
	run(nil, 0, "nothing to free in shop: nothing removed\n", "", "res", "free", "shop")

	// --volumes: they go too (the one in use is kept), with only --yes.
	reset()
	run([]string{"stop " + db, "rm -v " + agent, "rm -v " + db, "rm -v " + web, "volume rm shop_pgdata", "volume rm busy"}, 0,
		"freed at least 3.0M from shop: 3 containers and 1 volume removed; worktrees, conversations and images kept; 1 volume in use, kept\n",
		"  remove 2 volumes and their data: shop_pgdata, busy", "res", "free", "shop", "--volumes", "--yes")

	// --json: the prune's shape.
	reset()
	code, out, errs = atl(t, "res", "free", "shop", "--volumes", "--yes", "--json")
	var res jsonPrune
	if err := json.Unmarshal([]byte(out), &res); code != 0 || err != nil {
		t.Fatalf("free --json: %d %v %q\n%s", code, err, errs, out)
	}
	var removed []string
	for _, o := range res.Removed {
		m := o.(map[string]any)
		removed = append(removed, m["kind"].(string)+" "+m["name"].(string))
	}
	want := []string{"container " + sandbox.ContainerName(id), "container shop-db-1", "container shop-web-1", "volume shop_pgdata"}
	if !slices.Equal(removed, want) || res.DryRun || len(res.Kept) != 1 || res.Kept[0].Reason != "in use" ||
		len(res.Skipped) != 0 || len(res.Failed) != 0 || res.FreedBytes != 3<<20 {
		t.Errorf("free --json: removed %q, %+v\n%s", removed, res, out)
	}
	for _, k := range []string{`"skipped": []`, `"failed": []`, `"dry_run": false`} {
		if !strings.Contains(out, k) {
			t.Errorf("free --json lacks %s:\n%s", k, out)
		}
	}

	// A container made after the plan: refused, nothing done.
	reset()
	writeFiles(t, d, map[string]string{"spawn": ""})
	run(nil, 1, "", "atl: task shop changed since the plan (container web-1 runs; container web-1 is there): nothing was done; run it again",
		"res", "free", "shop", "--yes")

	// Refused: usage, an unknown task, a closed task, in a task
	// container, for the assistant.
	run(nil, 2, "", "", "suspend")
	run(nil, 2, "", "", "res", "free")
	run(nil, 1, "", "nope", "suspend", "nope")
	for _, args := range [][]string{{"suspend", "shop"}, {"res", "free", "shop"}} {
		if err := sandbox.CheckAssistantArgs(args); err == nil {
			t.Errorf("the assistant may run atl %q", args)
		}
	}
	t.Setenv(sandbox.InEnv, id)
	run(nil, 1, "", "does not work inside a task container", "suspend", "shop", "--yes")
	run(nil, 1, "", "does not work inside a task container", "res", "free", "shop", "--yes")
	t.Setenv(sandbox.InEnv, "")
	st, err := store.Open(testDB())
	if err != nil {
		t.Fatal(err)
	}
	shop, err := st.ResolveTask(context.Background(), "shop")
	if err == nil {
		err = st.SetTaskStatus(context.Background(), shop.ID, model.StatusDone)
	}
	st.Close()
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, d, map[string]string{"log": ""})
	run(nil, 1, "", "only an open task can be suspended", "suspend", "shop", "--yes")
	run(nil, 1, "", "only an open task can be suspended", "res", "free", "shop", "--yes")
	// --volumes: refused before its disk pass, which runs no docker command.
	run(nil, 1, "", "only an open task can be suspended", "res", "free", "shop", "--volumes", "--yes")
	if b, err := os.ReadFile(filepath.Join(d, "log")); err != nil || len(b) != 0 {
		t.Errorf("a refused free --volumes ran docker: %q %v", b, err)
	}
}
