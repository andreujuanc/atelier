package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// queryPlan returns the detail lines of query's EXPLAIN QUERY PLAN, with
// args, or zeros for each of its parameters if args is nil.
func queryPlan(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	if args == nil {
		args = make([]any, strings.Count(query, "?"))
		for i := range args {
			args[i] = 0
		}
	}
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain %q: %v", query, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		out = append(out, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestRecoverQueriesUseIndexes: what Recover (every atl command, every few
// seconds in the TUI) and task creation look up goes through an index, not
// a scan of every session or task ever made.
func TestRecoverQueriesUseIndexes(t *testing.T) {
	s, _ := openTest(t)
	portQuery, portArgs := openPortOffsetsQuery()
	for _, c := range []struct {
		name, query string
		args        []any
		index       string
	}{
		{"ListLaunchedLive", launchedLiveQuery, nil, "sessions_live"},
		{"ListUnrecordedLaunches", unrecordedLaunchesQuery, nil, "sessions_live"},
		{"EndHookAgySessions", endHookAgyQuery, nil, "sessions_live"},
		{"EndStaleHookSessions", endStaleHookQuery, nil, "sessions_live"},
		{"nextPortOffset", portQuery, portArgs, "tasks_status"},
	} {
		plan := queryPlan(t, s.db, c.query, c.args...)
		joined := strings.Join(plan, "; ")
		if !strings.Contains(joined, "USING INDEX "+c.index) && !strings.Contains(joined, "USING COVERING INDEX "+c.index) {
			t.Errorf("%s: plan %q does not use index %s", c.name, joined, c.index)
		}
		for _, d := range plan {
			if strings.HasPrefix(d, "SCAN ") && !strings.Contains(d, " USING ") {
				t.Errorf("%s: plan %q scans a whole table", c.name, joined)
			}
		}
	}
}

// TestMigrationV16 adds the indexes to a database an older atl left, whose
// live sessions the partial index then holds.
func TestMigrationV16(t *testing.T) {
	path := filepath.Join(t.TempDir(), "atelier.db")
	makeAtVersion(t, path, 15)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO tasks (id, slug, title, status, branch, port_offset, created_at, updated_at) VALUES (1, 'one', 'One', 'active', 'atl/one', 0, 1000, 1000), (2, 'two', 'Two', 'done', 'atl/two', 100, 1000, 1000)`,
		`INSERT INTO sessions (id, task_id, tmux_target, name, state, created_at, last_event_at) VALUES
			(1, 1, '@1', 'a', 'running', 1000, 1000),
			(2, 1, '@2', 'b', 'ended', 1000, 1000),
			(3, 1, '@3', 'c', 'idle', 1000, 1000),
			(4, 2, '@4', 'd', 'stopped', 1000, 1000)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var names []string
	rows, err := s.db.Query(`SELECT name FROM sqlite_master WHERE type = 'index' AND name IN ('sessions_live', 'tasks_status') ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	rows.Close()
	if want := []string{"sessions_live", "tasks_status"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("indexes %v, want %v", names, want)
	}

	ctx := context.Background()
	live, err := s.ListLaunchedLive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []Launch{{ID: 1, Target: "@1"}, {ID: 3, Target: "@3"}}
	if !reflect.DeepEqual(live, want) {
		t.Errorf("ListLaunchedLive = %+v, want %+v", live, want)
	}
	if ok, err := s.MarkStoppedIfLaunch(ctx, want[0], time.UnixMilli(2000)); err != nil || !ok {
		t.Fatalf("MarkStoppedIfLaunch = %v, %v", ok, err)
	}
	if live, err = s.ListLaunchedLive(ctx); err != nil || !reflect.DeepEqual(live, want[1:]) {
		t.Errorf("after stopping 1: ListLaunchedLive = %+v, %v; want %+v", live, err, want[1:])
	}
	if off, err := s.NextPortOffset(ctx); err != nil || off != 100 {
		t.Errorf("NextPortOffset = %d, %v; want 100", off, err)
	}
}
