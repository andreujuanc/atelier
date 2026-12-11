package store

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/model"
)

func TestAddTaskRepo(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	task := mkTask(t, s, "fix", model.StatusActive, 0,
		model.TaskRepo{Name: "zeta", Mode: model.ModeRW, BaseBranch: "main", BaseCommit: "abc"},
		model.TaskRepo{Name: "alpha", Mode: model.ModeRO})
	other := mkTask(t, s, "other", model.StatusActive, 100)
	before, err := s.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)

	add := model.TaskRepo{Name: "mid", Mode: model.ModeRW, BaseBranch: "trunk", BaseCommit: "def"}
	if err := s.AddTaskRepo(ctx, task.ID, add); err != nil {
		t.Fatal(err)
	}
	if err := s.AddTaskRepo(ctx, task.ID, model.TaskRepo{Name: "docs", Mode: model.ModeRO}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := []model.TaskRepo{before.Repos[0], before.Repos[1], add, {Name: "docs", Mode: model.ModeRO}}
	if !reflect.DeepEqual(got.Repos, want) {
		t.Fatalf("repos = %+v\nwant %+v", got.Repos, want)
	}
	if !got.UpdatedAt.After(before.UpdatedAt) {
		t.Error("updated_at not bumped")
	}

	// First repo of a task without repos gets position 0; repos of other
	// tasks are untouched.
	if err := s.AddTaskRepo(ctx, other.ID, model.TaskRepo{Name: "mid", Mode: model.ModeRO}); err != nil {
		t.Fatal(err)
	}
	var pos int
	if err := s.db.QueryRowContext(ctx, `SELECT position FROM task_repos WHERE task_id = ? AND name = 'mid'`, other.ID).Scan(&pos); err != nil || pos != 0 {
		t.Fatalf("position %d, %v", pos, err)
	}

	// Duplicate (either mode) is rejected and changes nothing, not even
	// updated_at.
	time.Sleep(5 * time.Millisecond)
	if err := s.AddTaskRepo(ctx, task.ID, model.TaskRepo{Name: "alpha", Mode: model.ModeRW}); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate err = %v", err)
	}
	if g, _ := s.GetTask(ctx, task.ID); !reflect.DeepEqual(g.Repos, want) {
		t.Fatalf("duplicate changed repos: %+v", g.Repos)
	} else if !g.UpdatedAt.Equal(got.UpdatedAt) {
		t.Errorf("duplicate bumped updated_at: %v -> %v", got.UpdatedAt, g.UpdatedAt)
	}

	if err := s.AddTaskRepo(ctx, 9999, model.TaskRepo{Name: "x", Mode: model.ModeRW}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown task err = %v", err)
	}
	if err := s.AddTaskRepo(ctx, task.ID, model.TaskRepo{Name: "", Mode: model.ModeRW}); err == nil {
		t.Error("empty name accepted")
	}
	if err := s.AddTaskRepo(ctx, task.ID, model.TaskRepo{Name: "y", Mode: "rx"}); err == nil {
		t.Error("invalid mode accepted")
	}
}

func TestAddTaskRepoClosedTask(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	for _, st := range []model.Status{model.StatusDone, model.StatusCancelled} {
		task := mkTask(t, s, "closed-"+string(st), model.StatusActive, 0)
		if err := s.SetTaskStatus(ctx, task.ID, st); err != nil {
			t.Fatal(err)
		}
		err := s.AddTaskRepo(ctx, task.ID, model.TaskRepo{Name: "x", Mode: model.ModeRO})
		if !errors.Is(err, ErrTaskClosed) || errors.Is(err, ErrNotFound) {
			t.Fatalf("%s: err = %v, want ErrTaskClosed", st, err)
		}
		if g, _ := s.GetTask(ctx, task.ID); len(g.Repos) != 0 {
			t.Fatalf("%s: repo added to closed task: %+v", st, g.Repos)
		}

		// A closed task that already has the repo is ErrTaskClosed too, as
		// in UpgradeTaskRepo and RemoveTaskRepo, not ErrDuplicate.
		dup := mkTask(t, s, "closed-dup-"+string(st), model.StatusActive, 0, model.TaskRepo{Name: "x", Mode: model.ModeRO})
		if err := s.SetTaskStatus(ctx, dup.ID, st); err != nil {
			t.Fatal(err)
		}
		err = s.AddTaskRepo(ctx, dup.ID, model.TaskRepo{Name: "x", Mode: model.ModeRW})
		if !errors.Is(err, ErrTaskClosed) || errors.Is(err, ErrDuplicate) {
			t.Fatalf("%s: existing repo err = %v, want ErrTaskClosed", st, err)
		}
	}
	for _, st := range []model.Status{model.StatusBacklog, model.StatusReview} {
		task := mkTask(t, s, "open-"+string(st), st, 0)
		if err := s.AddTaskRepo(ctx, task.ID, model.TaskRepo{Name: "x", Mode: model.ModeRO}); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
}

func TestUpgradeTaskRepo(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	task := mkTask(t, s, "fix", model.StatusActive, 0,
		model.TaskRepo{Name: "zeta", Mode: model.ModeRW, BaseBranch: "main", BaseCommit: "abc"},
		model.TaskRepo{Name: "alpha", Mode: model.ModeRO},
		model.TaskRepo{Name: "beta", Mode: model.ModeRO})
	before, err := s.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)

	up := model.TaskRepo{Name: "alpha", Mode: model.ModeRW, BaseBranch: "dev", BaseCommit: "def"}
	if err := s.UpgradeTaskRepo(ctx, task.ID, up); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Same position, other repos untouched.
	want := []model.TaskRepo{before.Repos[0], up, before.Repos[2]}
	if !reflect.DeepEqual(got.Repos, want) {
		t.Fatalf("repos = %+v\nwant %+v", got.Repos, want)
	}
	if !got.UpdatedAt.After(before.UpdatedAt) {
		t.Error("updated_at not bumped")
	}

	for name, tc := range map[string]struct {
		id  int64
		r   model.TaskRepo
		err error
	}{
		"already rw":   {task.ID, model.TaskRepo{Name: "zeta", Mode: model.ModeRW}, ErrNotFound},
		"not in task":  {task.ID, model.TaskRepo{Name: "nope", Mode: model.ModeRW}, ErrNotFound},
		"unknown task": {9999, model.TaskRepo{Name: "beta", Mode: model.ModeRW}, ErrNotFound},
		"to ro":        {task.ID, model.TaskRepo{Name: "beta", Mode: model.ModeRO}, nil},
	} {
		err := s.UpgradeTaskRepo(ctx, tc.id, tc.r)
		if err == nil || (tc.err != nil && !errors.Is(err, tc.err)) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.err)
		}
	}
	if g, _ := s.GetTask(ctx, task.ID); !reflect.DeepEqual(g.Repos, want) {
		t.Fatalf("failed upgrades changed repos: %+v", g.Repos)
	}

	if err := s.SetTaskStatus(ctx, task.ID, model.StatusDone); err != nil {
		t.Fatal(err)
	}
	if err := s.UpgradeTaskRepo(ctx, task.ID, model.TaskRepo{Name: "beta", Mode: model.ModeRW}); !errors.Is(err, ErrTaskClosed) {
		t.Errorf("closed task err = %v", err)
	}
}

func TestRemoveTaskRepo(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	task := mkTask(t, s, "fix", model.StatusActive, 0,
		model.TaskRepo{Name: "zeta", Mode: model.ModeRW, BaseBranch: "main", BaseCommit: "abc"},
		model.TaskRepo{Name: "alpha", Mode: model.ModeRO},
		model.TaskRepo{Name: "beta", Mode: model.ModeRW, BaseBranch: "dev", BaseCommit: "def"})
	other := mkTask(t, s, "other", model.StatusActive, 100, model.TaskRepo{Name: "alpha", Mode: model.ModeRO})
	before, err := s.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)

	if err := s.RemoveTaskRepo(ctx, task.ID, "alpha"); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := []model.TaskRepo{before.Repos[0], before.Repos[2]}
	if !reflect.DeepEqual(got.Repos, want) {
		t.Fatalf("repos = %+v\nwant %+v", got.Repos, want)
	}
	if !got.UpdatedAt.After(before.UpdatedAt) {
		t.Error("updated_at not bumped")
	}
	// Another task's repo of the same name is untouched.
	if g, _ := s.GetTask(ctx, other.ID); len(g.Repos) != 1 {
		t.Fatalf("other task's repos: %+v", g.Repos)
	}
	// Added again: it goes last.
	if err := s.AddTaskRepo(ctx, task.ID, model.TaskRepo{Name: "alpha", Mode: model.ModeRW}); err != nil {
		t.Fatal(err)
	}
	if g, _ := s.GetTask(ctx, task.ID); len(g.Repos) != 3 || g.Repos[2].Name != "alpha" || g.Repos[2].Mode != model.ModeRW {
		t.Fatalf("re-added: %+v", g.Repos)
	}

	for name, tc := range map[string]struct {
		id   int64
		repo string
	}{
		"not in task":  {task.ID, "nope"},
		"unknown task": {9999, "zeta"},
	} {
		if err := s.RemoveTaskRepo(ctx, tc.id, tc.repo); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: err = %v, want ErrNotFound", name, err)
		}
	}

	if err := s.SetTaskStatus(ctx, task.ID, model.StatusDone); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveTaskRepo(ctx, task.ID, "beta"); !errors.Is(err, ErrTaskClosed) || errors.Is(err, ErrNotFound) {
		t.Errorf("closed task err = %v", err)
	}
	if g, _ := s.GetTask(ctx, task.ID); len(g.Repos) != 3 {
		t.Fatalf("removed from a closed task: %+v", g.Repos)
	}
}

func TestReopenTask(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	task := mkTask(t, s, "fix", model.StatusDone, 0,
		model.TaskRepo{Name: "api", Mode: model.ModeRW, BaseBranch: "main", BaseCommit: "abc"},
		model.TaskRepo{Name: "lib", Mode: model.ModeRW, BaseBranch: "main", BaseCommit: "abc"},
		model.TaskRepo{Name: "docs", Mode: model.ModeRO})
	before, err := s.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Not an open status, or a repo that is not rw: nothing changes.
	if err := s.ReopenTask(ctx, task.ID, model.StatusCancelled, 200, nil); err == nil {
		t.Fatal("reopened as cancelled")
	}
	bad := []model.TaskRepo{{Name: "api", Mode: model.ModeRW, BaseBranch: "dev", BaseCommit: "def"}, {Name: "docs", BaseBranch: "x"}}
	if err := s.ReopenTask(ctx, task.ID, model.StatusActive, 200, bad); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ro repo err = %v", err)
	}
	// The port offset of an open task.
	mkTask(t, s, "other", model.StatusActive, 300)
	if err := s.ReopenTask(ctx, task.ID, model.StatusActive, 300, nil); !errors.Is(err, ErrPortTaken) {
		t.Fatalf("taken port err = %v", err)
	}
	if g, _ := s.GetTask(ctx, task.ID); g.Status != model.StatusDone || !reflect.DeepEqual(g.Repos, before.Repos) {
		t.Fatalf("failed reopen changed the task: %+v", g)
	}

	rebased := model.TaskRepo{Name: "lib", Mode: model.ModeRW, BaseBranch: "dev", BaseCommit: "def"}
	if err := s.ReopenTask(ctx, task.ID, model.StatusReview, 200, []model.TaskRepo{rebased}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := []model.TaskRepo{before.Repos[0], rebased, before.Repos[2]}
	if got.Status != model.StatusReview || got.PortOffset != 200 || !reflect.DeepEqual(got.Repos, want) {
		t.Fatalf("task = %+v\nwant repos %+v", got, want)
	}
	if err := s.ReopenTask(ctx, task.ID, model.StatusActive, 200, nil); !errors.Is(err, ErrTaskOpen) {
		t.Fatalf("open task err = %v", err)
	}
	if err := s.ReopenTask(ctx, 9999, model.StatusActive, 200, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown task err = %v", err)
	}
}
