package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/resource"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// TestReleaseReport: ReleaseReport tells what a release below
// ReleaseDocker did: the containers and volumes it removed, with their
// sizes of the plan, and what that freed; a volume in use kept; what came
// after the plan kept; a failure on an object once, and the others the
// task's; nothing for a refused release. Summary says it in a line.
func TestReleaseReport(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	fd := sandboxTaskEnv(t, e)
	f := &taskDocker{next: fd.run}
	e.app.Docker = f.run
	names := func(objs []resource.Object) []string {
		var out []string
		for _, o := range objs {
			out = append(out, string(o.Kind)+" "+o.Name)
		}
		return out
	}

	// A suspend: what ended and stopped.
	task, _ := releaseFixture(t, e, f, fd, "suspended")
	p, err := e.app.PlanRelease(ctx, task, ReleaseRuntime, ReleaseOpts{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.app.ReleaseReport(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if res.Ended != 1 || res.Stopped != 2 || len(res.Removed)+len(res.Kept)+len(res.Failed) != 0 ||
		res.Summary() != "suspended suspended: 1 session ended (resumable), 2 containers stopped (kept)" {
		t.Errorf("suspend: %+v, %q", res, res.Summary())
	}
	if p, err = e.app.PlanRelease(ctx, task, ReleaseRuntime, ReleaseOpts{}); err != nil {
		t.Fatal(err)
	}
	if res, err = e.app.ReleaseReport(ctx, p); err != nil || res.Summary() != "suspended suspended: nothing ran" {
		t.Errorf("suspend again: %v, %q", err, res.Summary())
	}

	// A free with the volumes: one in use is kept; the sizes are the
	// plan's (one volume never measured: a lower bound).
	task, _ = releaseFixture(t, e, f, fd, "freed")
	e.app.res.collected = &resource.Inventory{Tasks: []resource.TaskResources{{Objects: []resource.Object{
		{Kind: resource.KindVolume, ID: "pgdata", Size: 3 << 20, SizeAt: time.Now()},
	}}}}
	if p, err = e.app.PlanRelease(ctx, task, ReleaseContainers, ReleaseOpts{Volumes: true}); err != nil {
		t.Fatal(err)
	}
	if res, err = e.app.ReleaseReport(ctx, p); err != nil {
		t.Fatal(err)
	}
	agent := sandbox.ContainerName(e.app.sandboxID(task))
	want := []string{"container " + agent, "container db-1", "container migrate-1", "volume pgdata", "volume " + hex64("a")}
	if got := names(res.Removed); !slices.Equal(got, want) || res.Freed != 5<<20 || !res.Partial || res.Removed[3].Size != 3<<20 {
		t.Errorf("free: removed %q, freed %d, partial %v", got, res.Freed, res.Partial)
	}
	if len(res.Kept) != 1 || res.Kept[0].Object.Name != hex64("b") || res.Kept[0].Reason != KeptInUse || len(res.Failed) != 0 {
		t.Errorf("free: kept %+v, failed %+v", res.Kept, res.Failed)
	}
	if got := res.Summary(); got != "freed at least 5.0M from freed: 3 containers and 2 volumes removed; worktrees, conversations and images kept; 1 volume in use, kept" {
		t.Errorf("free: %q", got)
	}

	// Without the volumes; what the task makes after the plan is kept;
	// a removal that fails is the object's, once.
	task, _ = releaseFixture(t, e, f, fd, "late")
	if p, err = e.app.PlanRelease(ctx, task, ReleaseContainers, ReleaseOpts{}); err != nil {
		t.Fatal(err)
	}
	f.onStop = func(f *taskDocker) { f.created = append(f.created, fakeCreated{hex64("3"), "web-1", false, 0}) }
	broken := errors.New("docker rm: Error response from daemon: driver failed")
	e.app.Docker = func(ctx context.Context, args ...string) (string, error) {
		if args[0] == "rm" && args[len(args)-1] == hex64("2") {
			return "", broken
		}
		return f.run(ctx, args...)
	}
	res, err = e.app.ReleaseReport(ctx, p)
	if err == nil || !errors.Is(err, broken) || !strings.Contains(err.Error(), "remove container migrate-1: ") {
		t.Fatalf("free with a failure: %v", err)
	}
	if got := names(res.Removed); !slices.Equal(got, []string{"container " + sandbox.ContainerName(e.app.sandboxID(task)), "container db-1"}) || res.Freed != 1<<20+1<<19 || res.Partial {
		t.Errorf("free with a failure: removed %q, freed %d, partial %v", got, res.Freed, res.Partial)
	}
	if len(res.Kept) != 1 || res.Kept[0].Object.Name != "web-1" || res.Kept[0].Reason != KeptNotPlanned {
		t.Errorf("free with a failure: kept %+v", res.Kept)
	}
	if len(res.Failed) != 1 || res.Failed[0].Object == nil || res.Failed[0].Object.Name != "migrate-1" || !errors.Is(res.Failed[0].Err, broken) {
		t.Errorf("free with a failure: failed %+v", res.Failed)
	}
	if got := res.Summary(); got != "freed 1.5M from late: 2 containers removed; volumes, worktrees, conversations and images kept; 1 made after the plan, kept; 1 failed" {
		t.Errorf("free with a failure: %q", got)
	}

	// A failure that is no object's is the task's.
	r := &ReleaseResult{Task: *task}
	r.failedTask(errors.Join(&objectFailure{broken}, fmt.Errorf("list its volumes: %w", broken)))
	if len(r.Failed) != 1 || r.Failed[0].Object != nil || r.Failed[0].Task != task.Slug || r.Failed[0].Err.Error() != "list its volumes: "+broken.Error() {
		t.Errorf("the task's failure: %+v", r.Failed)
	}

	// Refused (the task changed since the plan): no result.
	e.app.Docker = f.run
	task, _ = releaseFixture(t, e, f, fd, "changed")
	if p, err = e.app.PlanRelease(ctx, task, ReleaseContainers, ReleaseOpts{}); err != nil {
		t.Fatal(err)
	}
	f.created = append(f.created, fakeCreated{hex64("4"), "new-1", true, 0})
	if res, err = e.app.ReleaseReport(ctx, p); res != nil || err == nil || !strings.Contains(err.Error(), "changed since the plan") {
		t.Errorf("a refused release: %+v, %v", res, err)
	}

	// Nothing to remove.
	r = &ReleaseResult{Task: *task, Level: ReleaseContainers}
	if got := r.Summary(); got != "nothing to free in changed: nothing removed" {
		t.Errorf("nothing: %q", got)
	}
}
