package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/andreujuanc/atelier/internal/image"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/resource"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/store"
)

// hex64 is a full Docker ID made of p repeated.
func hex64(p string) string { return strings.Repeat(p, 64/len(p)+1)[:64] }

// The objects of resInventory.
var (
	invAgent   = hex64("a1")
	invDB      = hex64("a2")
	invBeta    = hex64("b1")
	invNet     = hex64("c1")
	invAnon    = hex64("3c9e1f")
	invPG      = "sha256:" + hex64("2b")
	invTaskImg = "sha256:" + hex64("1a")
	invAt      = time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
)

// resSlugs are the workspace's tasks of resInventory: gone (closed, with
// nothing left on Docker) is in no group, but pulled postgres:16 once.
var resSlugs = map[int64]string{1: "alpha", 2: "beta", 3: "old", 4: "gone"}

// resInventory is an inventory as package resource makes it: alpha runs,
// beta is suspended, old is finished, and the task image is shared.
func resInventory() resource.Inventory {
	const gib = 1 << 30
	alpha := resource.Task{ID: 1, Slug: "alpha", Status: model.StatusActive, SandboxID: "alpha-4a2f21", Live: 1, Ran: true}
	beta := resource.Task{ID: 2, Slug: "beta", Status: model.StatusReview, SandboxID: "beta-5b3e32", Ran: true}
	old := resource.Task{ID: 3, Slug: "old", Status: model.StatusDone, SandboxID: "old-6c4f43", Ran: true}
	pgUses := []resource.ImageRow{
		{TaskID: 1, ImageID: invPG, Ref: "docker.io/library/postgres:16", Kind: sandbox.LedgerPulled, At: invAt},
		{TaskID: 2, ImageID: invPG, Ref: "docker.io/library/postgres:16", Kind: sandbox.LedgerUsed, Seeded: true, At: invAt},
		{TaskID: 4, ImageID: invPG, Ref: "docker.io/library/postgres:16", Kind: sandbox.LedgerPulled, At: invAt},
	}
	pg := func(task int64) resource.Object {
		return resource.Object{Kind: resource.KindImage, ID: invPG, Name: "postgres:16", TaskID: task, Size: 459276288,
			Refs: []string{"postgres:16"}, Uses: pgUses, Created: invAt}
	}
	return resource.Inventory{
		Sandbox: true, ObjectsAt: invAt, StatsAt: invAt,
		Tasks: []resource.TaskResources{
			{Task: alpha, Group: resource.GroupTask, Objects: []resource.Object{
				{Kind: resource.KindContainer, ID: invAgent, Name: "atl-alpha-with-a-rather-long-name-4a2f21", TaskID: 1, Agent: true,
					State: "running", ImageID: invTaskImg, Image: "atelier-task-me", Created: invAt, Size: -1,
					Stats: &resource.Stats{CPU: 9, Mem: 1181116006, MemLimit: 16106127360, PIDs: 41, At: invAt}},
				{Kind: resource.KindContainer, ID: invDB, Name: "atl_4a2f21-db-1", TaskID: 1, State: "running", ImageID: invPG,
					Image: "postgres:16", Mounts: []string{invAnon}, Created: invAt, Size: -1,
					Stats: &resource.Stats{CPU: 3.1, Mem: 293601280, MemLimit: 16106127360, PIDs: 7, At: invAt}},
				{Kind: resource.KindNetwork, ID: invNet, Name: "atl_4a2f21_default", TaskID: 1, Size: -1, Created: invAt},
				{Kind: resource.KindVolume, ID: invAnon, Name: invAnon, TaskID: 1, Anonymous: true, Size: -1, Created: invAt},
				pg(1),
				{Kind: resource.KindWorktree, ID: "/tasks/alpha/atelier", Name: "atelier", TaskID: 1, Size: -1},
			}, Summary: resource.Summary{Containers: 2, Running: 2, CPU: 12.1, Mem: 1474717286, Volumes: 1, VolumeBytes: -1,
				Images: 1, Disk: -1, Freeable: -1}},
			{Task: beta, Group: resource.GroupTask, Rest: resource.RestSuspended, Objects: []resource.Object{
				{Kind: resource.KindContainer, ID: invBeta, Name: "beta-db", TaskID: 2, State: "exited", ImageID: invPG,
					Image: "postgres:16", Created: invAt, Size: 1932735283, SizeAt: invAt},
				pg(2),
				{Kind: resource.KindWorktree, ID: "/tasks/beta/web", Name: "web", TaskID: 2, Size: 52428800, SizeAt: invAt, Partial: true},
			}, Summary: resource.Summary{Containers: 1, Images: 1, VolumeBytes: 0, Disk: 52428800, Freeable: 1932735283, SizeAt: invAt}},
			{Task: old, Group: resource.GroupFinished, Objects: []resource.Object{
				{Kind: resource.KindVolume, ID: "atl_6c4f43_data", Name: "atl_6c4f43_data", TaskID: 3, Size: 2 * gib, SizeAt: invAt},
			}, Summary: resource.Summary{Volumes: 1, VolumeBytes: 2 * gib, Disk: 0, Freeable: 0, SizeAt: invAt}},
		},
		Shared: []resource.Object{
			{Kind: resource.KindImage, ID: invTaskImg, Name: "atelier-task-me:latest", Size: 3113851290,
				Refs: []string{"atelier-task-me:latest"}, Created: invAt},
		},
		Total: resource.Total{Tasks: 3, Containers: 3, Running: 2, CPU: 12.1, NCPU: 8, Mem: 1474717286, MemTotal: 16 * gib,
			Disk: 7610424211, Partial: true},
	}
}

// TestResTable: atl res's table has the TOTAL line, then each task with
// its objects, the finished ones and the shared images; with a task, that
// task only, without the TOTAL line. Off a terminal nothing is cut; on
// one no line is wider than it, names are cut with … and columns left out
// as it narrows.
func TestResTable(t *testing.T) {
	inv := resInventory()
	var b bytes.Buffer
	if err := (resView{inv: inv, slugs: resSlugs}).writeTable(&b, 0); err != nil {
		t.Fatal(err)
	}
	full := b.String()
	for _, want := range []string{
		"TOTAL  3 tasks · 3 containers (2 running) · CPU 1.5% of 8 · MEM 1.4G of 16G · DISK ≥7.1G ?\n\n",
		"TASK  ", "STATUS", "STATE", "CPU", "MEM", "SIZE",
		"\nalpha ", " active ", " running ", " 12% ", " 1.4G ",
		"\n  atl-alpha-with-a-rather-long-name-4a2f21 ", " task ctr ", " 9.0% ",
		"\n  atl_4a2f21-db-1 ", " container ", " 280M ",
		"\n  atl_4a2f21_default ", " network",
		"\n  " + invAnon + " ", " volume ", " anonymous ",
		"\n  postgres:16 ", " image ", " pulled · also beta ", " 438M",
		"\n  atelier ", " worktree ",
		"\nbeta ", " review ", " suspended · 1.8G freeable ",
		" used · also alpha ", " ≥50M",
		"\nFinished\nold ", " done ", " 2.0G",
		"\nShared\n  atelier-task-me:latest ", " 2.9G",
	} {
		if !strings.Contains(full, want) {
			t.Errorf("no %q in\n%s", want, full)
		}
	}
	if strings.Contains(full, "…") {
		t.Errorf("cut off a terminal:\n%s", full)
	}
	// alpha's total: a size is unknown. beta's: all known, one a lower bound.
	for _, l := range strings.Split(full, "\n") {
		switch {
		case strings.HasPrefix(l, "alpha "):
			if !strings.HasSuffix(l, "?") {
				t.Errorf("alpha's size: %q", l)
			}
		case strings.HasPrefix(l, "beta "):
			if !strings.HasSuffix(l, "≥2.3G") {
				t.Errorf("beta's size: %q", l)
			}
		}
	}

	for _, width := range []int{200, 120, 100, 80, 60, 40, 24, 12, 3} {
		b.Reset()
		if err := (resView{inv: inv, slugs: resSlugs}).writeTable(&b, width); err != nil {
			t.Fatal(err)
		}
		out := b.String()
		lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
		for _, l := range lines {
			if w := ansi.StringWidth(l); w > width {
				t.Errorf("width %d: a line of %d: %q", width, w, l)
			}
		}
		var header string
		for _, l := range lines {
			if strings.HasPrefix(l, "TASK") || strings.HasPrefix(l, "TA") && width < 6 {
				header = l
				break
			}
		}
		hasAll := func(s string, subs ...string) bool {
			for _, x := range subs {
				if !strings.Contains(s, x) {
					return false
				}
			}
			return true
		}
		switch {
		case width >= 125:
			if out != full {
				t.Errorf("width %d: not as off a terminal:\n%s", width, out)
			}
		case width >= 80:
			// Long names are cut; every column stays.
			if !hasAll(out, "TOTAL  3 tasks", "DISK ≥7.1G ?", "3c9e1f3c9e1f3c9e1f3c9e1f3c9e1", "…") ||
				!hasAll(header, "TASK", "STATUS", "STATE", "CPU", "MEM", "SIZE") {
				t.Errorf("width %d:\n%s", width, out)
			}
		case width == 60:
			// The TOTAL line is broken between its parts; CPU is left
			// out, the state cut.
			if !strings.HasPrefix(out, "TOTAL  3 tasks") || !hasAll(out, "\n       MEM 1.4G of 16G · DISK ≥7.1G ?", "suspended · 1…", "atl-alpha-with-a-…") ||
				strings.Contains(header, "CPU") || !hasAll(header, "STATE", "MEM", "SIZE") {
				t.Errorf("width 60:\n%s", out)
			}
		case width == 40:
			if strings.Contains(header, "STATE") || !hasAll(header, "TASK", "STATUS", "MEM", "SIZE") || !hasAll(out, "\n       DISK ≥7.1G ?", "438M") {
				t.Errorf("width 40:\n%s", out)
			}
		case width == 24:
			if !hasAll(header, "TASK", "SIZE") || strings.Contains(header, "MEM") || !strings.Contains(out, "\nbeta ") {
				t.Errorf("width 24:\n%s", out)
			}
		}
	}

	// One task: no TOTAL line, nor the other tasks; the shared images
	// its containers run.
	b.Reset()
	if err := (resView{inv: inv, only: 2, slugs: resSlugs}).writeTable(&b, 0); err != nil {
		t.Fatal(err)
	}
	one := b.String()
	if !strings.HasPrefix(one, "TASK ") || strings.Contains(one, "TOTAL") || strings.Contains(one, "\nalpha ") ||
		!strings.Contains(one, "\nbeta ") || !strings.Contains(one, "also alpha") || strings.Contains(one, "Shared") {
		t.Errorf("one task:\n%s", one)
	}
	b.Reset()
	if err := (resView{inv: inv, only: 1, slugs: resSlugs}).writeTable(&b, 0); err != nil {
		t.Fatal(err)
	}
	if one := b.String(); strings.Contains(one, "TOTAL") || strings.Contains(one, "\nbeta ") ||
		!strings.Contains(one, "\nShared\n  atelier-task-me:latest ") {
		t.Errorf("alpha:\n%s", one)
	}
}

// resGolden is atl res --json of resInventory.
const resGolden = `{
  "sandbox": true,
  "docker": {
    "reachable": true,
    "error": ""
  },
  "measured": {
    "objects": "2026-12-11T10:00:00Z",
    "stats": "2026-12-11T10:00:00Z",
    "disk": null
  },
  "total": {
    "tasks": 3,
    "containers": 3,
    "running": 2,
    "cpu_percent": 12.1,
    "ncpu": 8,
    "mem_bytes": 1474717286,
    "mem_total_bytes": 17179869184,
    "disk_bytes": 7610424211,
    "partial": true
  },
  "tasks": [
    {
      "slug": "alpha",
      "status": "active",
      "group": "task",
      "rest": "",
      "summary": {
        "containers": 2,
        "running": 2,
        "cpu_percent": 12.1,
        "mem_bytes": 1474717286,
        "volumes": 1,
        "volume_bytes": null,
        "images": 1,
        "disk_bytes": null,
        "freeable_bytes": null
      },
      "objects": [
        {
          "kind": "container",
          "id": "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1",
          "name": "atl-alpha-with-a-rather-long-name-4a2f21",
          "agent": true,
          "state": "running",
          "image": "atelier-task-me",
          "image_id": "sha256:1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a",
          "created": "2026-12-11T10:00:00Z",
          "size_bytes": null,
          "stats": {
            "cpu_percent": 9,
            "mem_bytes": 1181116006,
            "mem_limit_bytes": 16106127360,
            "pids": 41
          }
        },
        {
          "kind": "container",
          "id": "a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2",
          "name": "atl_4a2f21-db-1",
          "agent": false,
          "state": "running",
          "image": "postgres:16",
          "image_id": "sha256:2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b",
          "created": "2026-12-11T10:00:00Z",
          "size_bytes": null,
          "stats": {
            "cpu_percent": 3.1,
            "mem_bytes": 293601280,
            "mem_limit_bytes": 16106127360,
            "pids": 7
          }
        },
        {
          "kind": "network",
          "id": "c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1",
          "name": "atl_4a2f21_default"
        },
        {
          "kind": "volume",
          "id": "3c9e1f3c9e1f3c9e1f3c9e1f3c9e1f3c9e1f3c9e1f3c9e1f3c9e1f3c9e1f3c9e",
          "name": "3c9e1f3c9e1f3c9e1f3c9e1f3c9e1f3c9e1f3c9e1f3c9e1f3c9e1f3c9e1f3c9e",
          "anonymous": true,
          "size_bytes": null
        },
        {
          "kind": "image",
          "id": "sha256:2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b",
          "name": "postgres:16",
          "refs": [
            "postgres:16"
          ],
          "built": false,
          "uses": [
            {
              "task": "alpha",
              "task_id": 1,
              "kind": "pulled",
              "at": "2026-12-11T10:00:00Z",
              "seeded": false
            },
            {
              "task": "beta",
              "task_id": 2,
              "kind": "used",
              "at": "2026-12-11T10:00:00Z",
              "seeded": true
            },
            {
              "task": "gone",
              "task_id": 4,
              "kind": "pulled",
              "at": "2026-12-11T10:00:00Z",
              "seeded": false
            }
          ],
          "size_bytes": 459276288
        },
        {
          "kind": "worktree",
          "id": "/tasks/alpha/atelier",
          "name": "atelier",
          "partial": false,
          "size_bytes": null
        }
      ]
    },
    {
      "slug": "beta",
      "status": "review",
      "group": "task",
      "rest": "suspended",
      "summary": {
        "containers": 1,
        "running": 0,
        "cpu_percent": 0,
        "mem_bytes": 0,
        "volumes": 0,
        "volume_bytes": 0,
        "images": 1,
        "disk_bytes": 52428800,
        "freeable_bytes": 1932735283
      },
      "objects": [
        {
          "kind": "container",
          "id": "b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1",
          "name": "beta-db",
          "agent": false,
          "state": "exited",
          "image": "postgres:16",
          "image_id": "sha256:2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b",
          "created": "2026-12-11T10:00:00Z",
          "size_bytes": 1932735283,
          "stats": null
        },
        {
          "kind": "image",
          "id": "sha256:2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b",
          "name": "postgres:16",
          "refs": [
            "postgres:16"
          ],
          "built": false,
          "uses": [
            {
              "task": "alpha",
              "task_id": 1,
              "kind": "pulled",
              "at": "2026-12-11T10:00:00Z",
              "seeded": false
            },
            {
              "task": "beta",
              "task_id": 2,
              "kind": "used",
              "at": "2026-12-11T10:00:00Z",
              "seeded": true
            },
            {
              "task": "gone",
              "task_id": 4,
              "kind": "pulled",
              "at": "2026-12-11T10:00:00Z",
              "seeded": false
            }
          ],
          "size_bytes": 459276288
        },
        {
          "kind": "worktree",
          "id": "/tasks/beta/web",
          "name": "web",
          "partial": true,
          "size_bytes": 52428800
        }
      ]
    },
    {
      "slug": "old",
      "status": "done",
      "group": "finished",
      "rest": "",
      "summary": {
        "containers": 0,
        "running": 0,
        "cpu_percent": 0,
        "mem_bytes": 0,
        "volumes": 1,
        "volume_bytes": 2147483648,
        "images": 0,
        "disk_bytes": 0,
        "freeable_bytes": 0
      },
      "objects": [
        {
          "kind": "volume",
          "id": "atl_6c4f43_data",
          "name": "atl_6c4f43_data",
          "anonymous": false,
          "size_bytes": 2147483648
        }
      ]
    }
  ],
  "shared": [
    {
      "kind": "image",
      "id": "sha256:1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a",
      "name": "atelier-task-me:latest",
      "refs": [
        "atelier-task-me:latest"
      ],
      "built": false,
      "uses": [],
      "size_bytes": 3113851290
    }
  ]
}
`

// TestResJSON: atl res --json is stable: resGolden. Docker unreachable is
// told, and nothing is null that is a list. With a task: its own, the
// workspace's total all the same.
func TestResJSON(t *testing.T) {
	var b bytes.Buffer
	c := &cli{stdout: &b}
	if err := c.printJSON(resView{inv: resInventory(), slugs: resSlugs}.json()); err != nil {
		t.Fatal(err)
	}
	if b.String() != resGolden {
		t.Errorf("atl res --json:\n%s\nwant:\n%s", b.String(), resGolden)
	}

	b.Reset()
	down := resource.Inventory{Sandbox: true, Docker: os.ErrPermission, ObjectsAt: invAt,
		Tasks: []resource.TaskResources{{Task: resource.Task{ID: 1, Slug: "alpha", Status: model.StatusActive}, Group: resource.GroupTask,
			Objects: []resource.Object{{Kind: resource.KindWorktree, ID: "/tasks/alpha/api", Name: "api", TaskID: 1, Size: 5}}}},
		Total: resource.Total{Tasks: 1}}
	if err := c.printJSON(resView{inv: down, slugs: resSlugs}.json()); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Docker struct {
			Reachable bool   `json:"reachable"`
			Error     string `json:"error"`
		} `json:"docker"`
		Measured map[string]*string `json:"measured"`
		Total    map[string]any     `json:"total"`
		Tasks    []struct {
			Summary map[string]any `json:"summary"`
		} `json:"tasks"`
		Shared []any `json:"shared"`
	}
	if err := json.Unmarshal(b.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Docker.Reachable || got.Docker.Error != os.ErrPermission.Error() || len(got.Tasks) != 1 || got.Shared == nil ||
		got.Measured["stats"] != nil || got.Measured["disk"] != nil || got.Measured["objects"] == nil {
		t.Fatalf("docker down:\n%s", b.String())
	}
	for _, sum := range []map[string]any{got.Total, got.Tasks[0].Summary} {
		for _, k := range []string{"cpu_percent", "mem_bytes"} {
			if v, ok := sum[k]; !ok || v != nil {
				t.Errorf("docker down: %s is %v, want null", k, v)
			}
		}
	}
	b.Reset()
	if err := (resView{inv: down, slugs: resSlugs}).writeTable(&b, 0); err != nil || !strings.Contains(b.String(), "CPU ? · MEM ?") {
		t.Errorf("docker down, table: %v\n%s", err, b.String())
	}

	b.Reset()
	if err := c.printJSON(resView{inv: resInventory(), only: 3, slugs: resSlugs}.json()); err != nil {
		t.Fatal(err)
	}
	var one jsonRes
	if err := json.Unmarshal(b.Bytes(), &one); err != nil {
		t.Fatal(err)
	}
	if len(one.Tasks) != 1 || one.Tasks[0].Slug != "old" || len(one.Shared) != 0 || one.Total.Tasks != 3 {
		t.Errorf("one task:\n%s", b.String())
	}
}

// fakeResDocker puts a docker on PATH that logs its arguments to dir/log
// and answers the inventory's calls from files in dir: ps-task, ps-agent,
// <kind>-ls, images-task (image ls by label), obj-<ID or name> (each
// inspect --format '{{json .}}' line; with another format, the seeding's
// labels, null: it reads none of these), stats and df. With dir/down,
// every call fails as with the daemon gone. docker logs prints a line.
// Anything else fails.
func fakeResDocker(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
d='` + dir + `'
printf '%s\n' "$*" >> "$d/log"
if [ -e "$d/down" ]; then
	echo "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?" >&2
	exit 1
fi
case "$1" in
info) echo "8 17179869184" ;;
ps) case "$*" in *label=atelier.task*) cat "$d/ps-task" ;; *) cat "$d/ps-agent" ;; esac ;;
stats) cat "$d/stats" ;;
logs) echo "a log line" ;;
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
	ls) case "$1 $*" in image*label=*) cat "$d/images-task" ;; *) cat "$d/$1-ls" ;; esac ;;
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

// writeFiles writes each file of files (by name) in dir.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, s := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// resReadOnly are the docker commands atl res ls, logs and shell may run.
var resReadOnly = []string{
	"info", "ps", "stats", "logs", "system df", "container inspect", "network ls", "network inspect",
	"volume ls", "volume inspect", "image ls", "image inspect",
}

// TestResCommand: atl res lists the workspace's tasks' objects from
// docker, seeds the ledgers after, and runs only docker commands that
// read; logs passes the full ID; a subcommand wins over a task's name;
// docker unreachable is told on stderr and exits 0; inside a task
// container, and for the assistant, it is refused.
func TestResCommand(t *testing.T) {
	setup(t)
	for _, title := range []string{"alpha", "logs"} {
		if code, _, errs := atl(t, "new", title, "--repo", "api"); code != 0 {
			t.Fatalf("new %s: %d %s", title, code, errs)
		}
	}
	code, out, errs := atl(t, "show", "alpha", "--json")
	if code != 0 {
		t.Fatalf("show: %d %s", code, errs)
	}
	var shown struct {
		TaskDir string `json:"task_dir"`
	}
	if err := json.Unmarshal([]byte(out), &shown); err != nil {
		t.Fatal(err)
	}
	id := sandbox.ID("alpha", shown.TaskDir)

	d := fakeResDocker(t)
	agent, db, vol := hex64("a1"), hex64("a2"), hex64("c3")
	pg, taskImg := "sha256:"+hex64("2b"), "sha256:"+hex64("1a")
	agentName := sandbox.ContainerName(id)
	container := func(cid, name, imageID, ref string, labels map[string]string, mounts ...string) string {
		var ms []map[string]string
		for _, m := range mounts {
			ms = append(ms, map[string]string{"Type": "volume", "Name": m, "Destination": "/data"})
		}
		return jsonOf(t, map[string]any{
			"Id": cid, "Name": "/" + name, "Image": imageID, "Created": "2026-12-01T10:00:00Z",
			"State":  map[string]any{"Status": "running", "Running": true},
			"Config": map[string]any{"Image": ref, "Labels": labels}, "Mounts": ms,
		})
	}
	img := func(iid string, labels map[string]string, refs ...string) string {
		return jsonOf(t, map[string]any{"Id": iid, "RepoTags": refs, "Created": "2026-11-01T10:00:00Z", "Size": 100e6,
			"Config": map[string]any{"Labels": labels}})
	}
	stats := func(cid string) string {
		return jsonOf(t, map[string]string{"ID": cid, "CPUPerc": "3.00%", "MemUsage": "256MiB / 15GiB", "PIDs": "7"})
	}
	writeFiles(t, d, map[string]string{
		"ps-task":        db + "\t" + id + "\n" + hex64("0f") + "\tother-ffffff\n",
		"ps-agent":       agent + "\t" + id + "\n",
		"network-ls":     "",
		"volume-ls":      vol + "\t\nmydata\t\n",
		"image-ls":       pg + "\tpostgres:16\n" + taskImg + "\tatelier-task:latest\n",
		"images-task":    "",
		"stats":          stats(agent) + "\n" + stats(db) + "\n",
		"df":             `{"Containers":[{"ID":"` + agent[:12] + `","Size":"20MB"},{"ID":"` + db[:12] + `","Size":"30MB"}],"Images":[],"Volumes":[{"Name":"` + vol + `","Size":"1MB"}],"BuildCache":[]}`,
		"obj-" + agent:   container(agent, agentName, taskImg, "atelier-task", map[string]string{sandbox.LabelAgent: id}),
		"obj-" + db:      container(db, "atl_alpha-db-1", pg, "postgres:16", map[string]string{sandbox.LabelTask: id}, vol),
		"obj-" + vol:     jsonOf(t, map[string]any{"Name": vol, "CreatedAt": "2026-12-01T10:00:00Z", "Labels": nil}),
		"obj-" + pg:      img(pg, nil, "postgres:16"),
		"obj-" + taskImg: img(taskImg, map[string]string{image.TaskLayerLabel: "1"}, "atelier-task:latest"),
	})
	log := func() []string {
		b, err := os.ReadFile(filepath.Join(d, "log"))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}

	code, out, errs = atl(t, "res")
	if code != 0 || errs != "" {
		t.Fatalf("res: %d %q\n%s", code, errs, out)
	}
	for _, want := range []string{
		"TOTAL  2 tasks · 2 containers (2 running) · CPU 0.8% of 8 · MEM 512M of 16G · DISK ≥",
		"\nalpha ", "\n  " + agentName + " ", " task ctr ", "\n  atl_alpha-db-1 ", "\n  " + vol + " ", " anonymous ",
		"\n  api ", " worktree ", "\nlogs ", "\nShared\n  atelier-task:latest ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("res: no %q in\n%s", want, out)
		}
	}
	// postgres:16 is alpha's only once the ledger has it.
	if strings.Contains(out, "other") || strings.Contains(out, "mydata") || strings.Contains(out, "postgres") {
		t.Errorf("res shows what is not the workspace's:\n%s", out)
	}
	st, err := store.Open(testDB())
	if err != nil {
		t.Fatal(err)
	}
	seeded, err := st.LedgerSeeded(context.Background())
	st.Close()
	if err != nil || !seeded {
		t.Errorf("the ledgers are not seeded after atl res: %v, %v", seeded, err)
	}

	// The seeding recorded what alpha's container runs.
	code, out, errs = atl(t, "res", "--json", "--disk")
	var inv jsonRes
	if err := json.Unmarshal([]byte(out), &inv); code != 0 || err != nil {
		t.Fatalf("res --json --disk: %d %v %s\n%s", code, err, errs, out)
	}
	i := slices.IndexFunc(inv.Tasks, func(t jsonResTask) bool { return t.Slug == "alpha" })
	if !inv.Docker.Reachable || inv.Measured.Disk == nil || inv.Total.Partial || inv.Total.Containers != 2 || inv.Total.NCPU != 8 ||
		len(inv.Tasks) != 2 || i < 0 || inv.Tasks[i].Summary.FreeableBytes == nil || *inv.Tasks[i].Summary.FreeableBytes != 50e6 ||
		inv.Tasks[i].Summary.Images != 1 || len(inv.Shared) != 1 {
		t.Errorf("res --json --disk:\n%s", out)
	}
	var uses struct {
		Tasks []struct {
			Objects []struct {
				Name string       `json:"name"`
				Uses []jsonResUse `json:"uses"`
			} `json:"objects"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(out), &uses); err != nil {
		t.Fatal(err)
	}
	if i >= 0 {
		var pgUses []jsonResUse
		for _, o := range uses.Tasks[i].Objects {
			if o.Name == "postgres:16" {
				pgUses = o.Uses
			}
		}
		if len(pgUses) != 1 || pgUses[0].Task != "alpha" || pgUses[0].TaskID == 0 || pgUses[0].Kind != "used" || !pgUses[0].Seeded {
			t.Errorf("postgres:16's uses: %+v", pgUses)
		}
	}

	// With a task: that task, no TOTAL line. A subcommand wins over a
	// task's name.
	for ref, want := range map[string]string{"alpha": "\n  atl_alpha-db-1 ", "logs": "\nlogs "} {
		code, out, errs = atl(t, "res", "ls", ref)
		if code != 0 || strings.Contains(out, "TOTAL") || !strings.Contains(out, want) || strings.Count(out, " active ") != 1 {
			t.Errorf("res ls %s: %d %q\n%s", ref, code, errs, out)
		}
	}
	if code, _, errs = atl(t, "res", "alpha", "--json"); code != 0 {
		t.Errorf("res alpha --json: %d %s", code, errs)
	}
	if code, _, _ := atl(t, "res", "logs"); code != 2 {
		t.Errorf("res logs without a ref: %d; want the usage error of logs", code)
	}
	if code, _, errs := atl(t, "res", "nope"); code != 1 || !strings.Contains(errs, "nope") {
		t.Errorf("res nope: %d %q", code, errs)
	}

	// logs: docker logs of the full ID; only a container of the inventory.
	code, out, errs = atl(t, "res", "logs", "atl_alpha-db-1", "-f", "--tail", "5")
	if code != 0 || out != "a log line\n" {
		t.Errorf("res logs: %d %q %q", code, out, errs)
	}
	if l := log(); l[len(l)-1] != "logs --follow --tail 5 "+db {
		t.Errorf("res logs ran docker %s", l[len(l)-1])
	}
	if code, _, errs := atl(t, "res", "logs", agent[:12]); code != 0 || !slices.Contains(log(), "logs --tail 200 "+agent) {
		t.Errorf("res logs of the task container by a short ID: %d %q %q", code, errs, log())
	}
	for _, ref := range []string{vol, "mydata", hex64("0f"), "other"} {
		if code, _, errs := atl(t, "res", "logs", ref); code != 1 || !strings.Contains(errs, "no container") {
			t.Errorf("res logs %s: %d %q", ref, code, errs)
		}
	}
	if code, _, errs := atl(t, "res", "logs", "atl_alpha-db-1", "--tail", "-1"); code != 2 {
		t.Errorf("res logs --tail -1: %d %q", code, errs)
	}
	// shell: a terminal only.
	if code, _, errs := atl(t, "res", "shell", "atl_alpha-db-1"); code != 1 || !strings.Contains(errs, "needs a terminal") {
		t.Errorf("res shell off a terminal: %d %q", code, errs)
	}

	// Only docker commands that read.
	for _, l := range log() {
		f := strings.Fields(l)
		cmd := f[0]
		if len(f) > 1 && slices.Contains([]string{"container", "network", "volume", "image", "system"}, cmd) {
			cmd += " " + f[1]
		}
		if !slices.Contains(resReadOnly, cmd) {
			t.Errorf("docker %s: changes something", l)
		}
	}

	// Docker unreachable: what can be shown is, the error on stderr, exit 0.
	writeFiles(t, d, map[string]string{"down": ""})
	code, out, errs = atl(t, "res")
	if code != 0 || !strings.Contains(errs, "atl: docker cannot be reached: docker ps: Cannot connect") ||
		strings.Contains(errs, "warning") || !strings.HasPrefix(out, "TOTAL  2 tasks · 0 containers") || !strings.Contains(out, "\n  api ") {
		t.Errorf("res, docker down: %d %q\n%s", code, errs, out)
	}
	code, out, errs = atl(t, "res", "--json")
	if err := json.Unmarshal([]byte(out), &inv); code != 0 || err != nil || inv.Docker.Reachable || inv.Docker.Error == "" ||
		!strings.Contains(errs, "docker cannot be reached") {
		t.Errorf("res --json, docker down: %d %v %q\n%s", code, err, errs, out)
	}
	if code, _, errs := atl(t, "res", "logs", "atl_alpha-db-1"); code != 1 || !strings.Contains(errs, "docker cannot be reached") {
		t.Errorf("res logs, docker down: %d %q", code, errs)
	}

	// Not in a task container, not for the assistant.
	n := len(log())
	t.Setenv(sandbox.InEnv, id)
	for _, a := range [][]string{{"res"}, {"res", "logs", "atl_alpha-db-1"}, {"res", "shell", "atl_alpha-db-1"}} {
		if code, _, errs := atl(t, a...); code != 1 || !strings.Contains(errs, "does not work inside a task container") {
			t.Errorf("%v inside a task container: %d %q", a, code, errs)
		}
	}
	if len(log()) != n {
		t.Error("docker ran inside a task container")
	}
	for _, a := range [][]string{{"res"}, {"res", "ls"}, {"res", "logs", "x"}, {"res", "shell", "x"}} {
		if err := sandbox.CheckAssistantArgs(a); err == nil {
			t.Errorf("the assistant may run atl %v", a)
		}
	}
}

// TestResUnsampled: a running container with no stats sample makes the
// CPU and memory of its task and of the workspace unknown: ? in the
// table, null in --json; a task with nothing running keeps its 0.
func TestResUnsampled(t *testing.T) {
	inv := resInventory()
	inv.Tasks[0].Objects[1].Stats = nil // alpha's atl_4a2f21-db-1
	v := resView{inv: inv, slugs: resSlugs}
	var b bytes.Buffer
	if err := v.writeTable(&b, 0); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	if !strings.HasPrefix(out, "TOTAL  3 tasks · 3 containers (2 running) · CPU ? of 8 · MEM ? of 16G · DISK ≥7.1G ?\n") {
		t.Errorf("TOTAL line:\n%s", out)
	}
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		switch {
		case strings.HasPrefix(l, "alpha "):
			if !slices.Equal(f[3:], []string{"?", "?", "?"}) {
				t.Errorf("alpha: %q", l)
			}
		case strings.HasPrefix(l, "  atl_4a2f21-db-1 "):
			if !slices.Equal(f[3:], []string{"?", "?", "?"}) {
				t.Errorf("its container: %q", l)
			}
		}
	}

	b.Reset()
	if err := (&cli{stdout: &b}).printJSON(v.json()); err != nil {
		t.Fatal(err)
	}
	var got jsonRes
	if err := json.Unmarshal(b.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	alpha, beta := got.Tasks[0].Summary, got.Tasks[1].Summary
	if got.Total.CPUPercent != nil || got.Total.MemBytes != nil || alpha.CPUPercent != nil || alpha.MemBytes != nil ||
		beta.CPUPercent == nil || *beta.CPUPercent != 0 || beta.MemBytes == nil || *beta.MemBytes != 0 ||
		!strings.Contains(b.String(), `"cpu_percent": null`) {
		t.Errorf("--json:\n%s", b.String())
	}
}
