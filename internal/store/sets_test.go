package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/model"
)

func TestInSet(t *testing.T) {
	if got, want := inSet("status", model.AllStatuses, model.Status.Open), `status IN ('backlog', 'active', 'review')`; got != want {
		t.Errorf("open statuses = %q, want %q", got, want)
	}
	if got, want := inSet("s", []string{"a", "b"}, func(string) bool { return false }), `s IN ()`; got != want {
		t.Errorf("empty set = %q, want %q", got, want)
	}
}

// TestLiveStateIsIndexWhere: the live states the model defines are the
// WHERE of the partial index sessions_live word for word, or the queries
// for the live sessions would no longer use it.
func TestLiveStateIsIndexWhere(t *testing.T) {
	if !strings.Contains(strings.Join(migrations, "\n"), "CREATE INDEX sessions_live ON sessions(id) WHERE "+liveState+";") {
		t.Fatalf("liveState %q is not the WHERE of the index sessions_live", liveState)
	}
}

// TestTaskStatusSetsFollowModel: what the store treats as an open or a
// closed task (adding a repo, reopening, taking a port offset) is exactly
// what model.Status.Open says, for every status.
func TestTaskStatusSetsFollowModel(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	port := mkTask(t, s, "port", model.StatusActive, 0)
	for i, st := range model.AllStatuses {
		task := mkTask(t, s, "t-"+string(st), model.StatusActive, (i+1)*100)
		if err := s.SetTaskStatus(ctx, task.ID, st); err != nil {
			t.Fatal(err)
		}
		err := s.AddTaskRepo(ctx, task.ID, model.TaskRepo{Name: "x", Mode: model.ModeRO})
		if st.Open() && err != nil {
			t.Errorf("%s: AddTaskRepo = %v, want nil", st, err)
		} else if !st.Open() && !errors.Is(err, ErrTaskClosed) {
			t.Errorf("%s: AddTaskRepo = %v, want ErrTaskClosed", st, err)
		}

		err = s.ReopenTask(ctx, task.ID, model.StatusActive, task.PortOffset, nil)
		if st.Open() && !errors.Is(err, ErrTaskOpen) {
			t.Errorf("%s: ReopenTask = %v, want ErrTaskOpen", st, err)
		} else if !st.Open() && err != nil {
			t.Errorf("%s: ReopenTask = %v, want nil", st, err)
		}
		if err := s.DeleteTask(ctx, task.ID); err != nil {
			t.Fatal(err)
		}

		// Port offset 0 is taken only while the task holding it is open.
		if err := s.SetTaskStatus(ctx, port.ID, st); err != nil {
			t.Fatal(err)
		}
		want := 0
		if st.Open() {
			want = 100
		}
		if off, err := s.NextPortOffset(ctx); err != nil || off != want {
			t.Errorf("%s: NextPortOffset = %d, %v; want %d", st, off, err, want)
		}
	}
}

// TestSessionStateSetsFollowModel: what the store treats as a live or an
// over session (listing launches, moving a Claude session id off it) is
// exactly what model.SessionState.Live says, for every state.
func TestSessionStateSetsFollowModel(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	task := mkTask(t, s, "t", model.StatusActive, 0)
	mk := func(ss *model.Session) *model.Session {
		t.Helper()
		ss.TaskID = task.ID
		if err := s.CreateSession(ctx, ss); err != nil {
			t.Fatal(err)
		}
		return ss
	}
	to := mk(&model.Session{State: model.StateIdle, Harness: "antigravity"})
	launched := map[int64]model.SessionState{}   // with a window: ListLaunchedLive
	unrecorded := map[int64]model.SessionState{} // named, no window: ListUnrecordedLaunches
	for _, st := range model.AllSessionStates {
		launched[mk(&model.Session{State: st, TmuxTarget: "@" + string(st)}).ID] = st
		unrecorded[mk(&model.Session{State: st, Name: "n-" + string(st)}).ID] = st

		from := mk(&model.Session{State: st, ClaudeSessionID: "c-" + string(st), Harness: "antigravity"})
		moved, err := s.MoveClaudeSessionID(ctx, from.ID, to.ID, from.ClaudeSessionID, time.UnixMilli(5_000_000))
		if err != nil || moved != !st.Live() {
			t.Errorf("%s: MoveClaudeSessionID = %v, %v; want %v", st, moved, err, !st.Live())
		}
	}

	ls, err := s.ListLaunchedLive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	listed := map[int64]bool{}
	for _, l := range ls {
		listed[l.ID] = true
	}
	us, err := s.ListUnrecordedLaunches(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range us {
		listed[u.ID] = true
	}
	for name, ids := range map[string]map[int64]model.SessionState{"ListLaunchedLive": launched, "ListUnrecordedLaunches": unrecorded} {
		for id, st := range ids {
			if listed[id] != st.Live() {
				t.Errorf("%s: %s session listed = %v, want %v", name, st, listed[id], st.Live())
			}
			delete(listed, id)
		}
	}
	if len(listed) != 0 {
		t.Errorf("listed other sessions: %v", listed)
	}
}
