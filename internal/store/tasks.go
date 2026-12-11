package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/andreujuanc/atelier/internal/model"
)

const taskCols = `id, slug, title, description, status, project, branch, port_offset, base, created_at, updated_at`

// statusOrder sorts tasks in model.AllStatuses order.
var statusOrder = func() string {
	var b strings.Builder
	b.WriteString("CASE status")
	for i, st := range model.AllStatuses {
		fmt.Fprintf(&b, " WHEN '%s' THEN %d", st, i)
	}
	fmt.Fprintf(&b, " ELSE %d END", len(model.AllStatuses))
	return b.String()
}()

// openStatus and closedStatus are the conditions on tasks that a task is
// open (model.Status.Open: backlog, active, review) or closed (done,
// cancelled).
var (
	openStatus   = inSet("status", model.AllStatuses, model.Status.Open)
	closedStatus = inSet("status", model.AllStatuses, func(st model.Status) bool { return !st.Open() })
)

func scanTask(sc scanner) (*model.Task, error) {
	var t model.Task
	var status string
	var created, updated int64
	if err := sc.Scan(&t.ID, &t.Slug, &t.Title, &t.Description, &status, &t.Project,
		&t.Branch, &t.PortOffset, &t.Base, &created, &updated); err != nil {
		return nil, err
	}
	t.Status = model.Status(status)
	t.CreatedAt = msTime(created)
	t.UpdatedAt = msTime(updated)
	return &t, nil
}

// CreateTask inserts t and its repos in one transaction, setting t.ID and
// filling zero CreatedAt/UpdatedAt with now.
func (s *Store) CreateTask(ctx context.Context, t *model.Task) error {
	if err := validateTask(t); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insertTask(ctx, tx, t); err != nil {
		return err
	}
	return tx.Commit()
}

// Avoid is what CreateTaskAutoPort keeps clear of besides this database's
// own tasks.
type Avoid struct {
	// PortOffsets are offsets in use elsewhere (the open tasks of other
	// workspaces).
	PortOffsets []int
	// SlugTaken, if not nil, reports whether a candidate slug is taken
	// outside the database (its task dir or branch exists, say). It is
	// called inside the write transaction for each candidate the database
	// leaves free, so it must be fast and must not block (no subprocesses:
	// other writers, hooks included, wait on the lock meanwhile); an error
	// aborts the insert.
	SlugTaken func(slug string) (bool, error)
}

// CreateTaskAutoPort inserts t and its repos like CreateTask, but first
// allocates, inside the same BEGIN IMMEDIATE transaction, the lowest port
// offset free of this database's open tasks and of avoid.PortOffsets (as
// NextPortOffset) and a unique slug derived from t.Slug (as uniqueSlug,
// also skipping the slugs avoid.SlugTaken reports), so concurrent callers
// on this database never get the same slug or offset. It sets t.ID,
// t.Slug, t.Branch ("atl/"+slug), t.PortOffset and timestamps.
func (s *Store) CreateTaskAutoPort(ctx context.Context, t *model.Task, avoid Avoid) error {
	if err := validateTask(t); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil) // BEGIN IMMEDIATE (_txlock): takes the write lock now
	if err != nil {
		return err
	}
	defer tx.Rollback()
	slug, err := uniqueSlug(ctx, tx, t.Slug, avoid.SlugTaken)
	if err != nil {
		return err
	}
	port, err := nextPortOffset(ctx, tx, avoid.PortOffsets)
	if err != nil {
		return err
	}
	cp := *t
	cp.Slug, cp.Branch, cp.PortOffset = slug, "atl/"+slug, port
	if err := insertTask(ctx, tx, &cp); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	*t = cp
	return nil
}

// DeleteTask deletes a task; its repos and sessions go with it (ON DELETE
// CASCADE).
func (s *Store) DeleteTask(ctx context.Context, id int64) error {
	return s.execOne(ctx, "task", id, `DELETE FROM tasks WHERE id = ?`, id)
}

func validateTask(t *model.Task) error {
	if t.Slug == "" {
		return errors.New("store: task slug is empty")
	}
	if !t.Status.Valid() {
		return fmt.Errorf("store: invalid task status %q", t.Status)
	}
	for _, r := range t.Repos {
		if r.Name == "" {
			return errors.New("store: task repo name is empty")
		}
		if !r.Mode.Valid() {
			return fmt.Errorf("store: invalid mode %q for repo %q", r.Mode, r.Name)
		}
	}
	return nil
}

// insertTask inserts t and its repos within tx and sets t.ID and timestamps.
func insertTask(ctx context.Context, tx *sql.Tx, t *model.Task) error {
	created, updated := normTime(t.CreatedAt), normTime(t.UpdatedAt)
	res, err := tx.ExecContext(ctx, `INSERT INTO tasks
		(slug, title, description, status, project, branch, port_offset, base, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.Slug, t.Title, t.Description, string(t.Status), t.Project, t.Branch, t.PortOffset, t.Base,
		toMS(created), toMS(updated))
	if err != nil {
		return fmt.Errorf("store: insert task %q: %w", t.Slug, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	for i, r := range t.Repos {
		if _, err := tx.ExecContext(ctx, `INSERT INTO task_repos
			(task_id, name, mode, base_branch, base_commit, base_local, position) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id, r.Name, string(r.Mode), r.BaseBranch, r.BaseCommit, r.BaseLocal, i); err != nil {
			return fmt.Errorf("store: insert repo %q for task %q: %w", r.Name, t.Slug, err)
		}
	}
	t.ID, t.CreatedAt, t.UpdatedAt = id, created, updated
	return nil
}

// querier is satisfied by *sql.DB and *sql.Tx.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// readTx begins a read-only transaction: a plain (deferred) BEGIN, not
// BEGIN IMMEDIATE, so it never takes the write lock, and its queries all
// read one snapshot of the database.
func (s *Store) readTx(ctx context.Context) (*sql.Tx, error) {
	return s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
}

// getTask loads one task matching where/args, with repos, from one snapshot.
func (s *Store) getTask(ctx context.Context, desc, where string, args ...any) (*model.Task, error) {
	tx, err := s.readTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	t, err := getTaskBrief(ctx, tx, desc, where, args...)
	if err != nil {
		return nil, err
	}
	if err := loadRepos(ctx, tx, []*model.Task{t}, "task_id = ?", t.ID); err != nil {
		return nil, err
	}
	return t, nil
}

// loadRepos fills Repos for tasks, querying task_repos rows matching where.
func loadRepos(ctx context.Context, q querier, tasks []*model.Task, where string, args ...any) error {
	if len(tasks) == 0 {
		return nil
	}
	byID := make(map[int64]*model.Task, len(tasks))
	for _, t := range tasks {
		t.Repos = []model.TaskRepo{}
		byID[t.ID] = t
	}
	rows, err := q.QueryContext(ctx, `SELECT task_id, name, mode, base_branch, base_commit, base_local
		FROM task_repos WHERE `+where+` ORDER BY task_id, position`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var r model.TaskRepo
		var mode string
		if err := rows.Scan(&id, &r.Name, &mode, &r.BaseBranch, &r.BaseCommit, &r.BaseLocal); err != nil {
			return err
		}
		r.Mode = model.Mode(mode)
		if t, ok := byID[id]; ok {
			t.Repos = append(t.Repos, r)
		}
	}
	return rows.Err()
}

// GetTask returns the task with the given id, including its repos.
func (s *Store) GetTask(ctx context.Context, id int64) (*model.Task, error) {
	return s.getTask(ctx, strconv.FormatInt(id, 10), "id = ?", id)
}

// GetTaskBySlug returns the task with the given slug, including its repos.
func (s *Store) GetTaskBySlug(ctx context.Context, slug string) (*model.Task, error) {
	return s.getTask(ctx, strconv.Quote(slug), "slug = ?", slug)
}

// GetTaskBrief returns the task with the given id without its repos (Repos
// is nil): one query, for hot paths such as `atl statusline`.
func (s *Store) GetTaskBrief(ctx context.Context, id int64) (*model.Task, error) {
	return getTaskBrief(ctx, s.db, strconv.FormatInt(id, 10), "id = ?", id)
}

// GetTaskBriefBySlug is GetTaskBrief by slug.
func (s *Store) GetTaskBriefBySlug(ctx context.Context, slug string) (*model.Task, error) {
	return getTaskBrief(ctx, s.db, strconv.Quote(slug), "slug = ?", slug)
}

func getTaskBrief(ctx context.Context, q querier, desc, where string, args ...any) (*model.Task, error) {
	t, err := scanTask(q.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE `+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("task %s: %w", desc, ErrNotFound)
	}
	return t, err
}

// ResolveTask finds a task by user-supplied reference: exact slug, else
// numeric id (if ref is all digits), else unique slug prefix. Returns
// ErrAmbiguous if several slugs share the prefix, ErrNotFound if none.
func (s *Store) ResolveTask(ctx context.Context, ref string) (*model.Task, error) {
	if ref == "" {
		return nil, fmt.Errorf("task %q: %w", ref, ErrNotFound)
	}
	t, err := s.GetTaskBySlug(ctx, ref)
	if !errors.Is(err, ErrNotFound) {
		return t, err
	}
	if isDigits(ref) {
		if id, perr := strconv.ParseInt(ref, 10, 64); perr == nil {
			t, err := s.GetTask(ctx, id)
			if !errors.Is(err, ErrNotFound) {
				return t, err
			}
		}
		// No such id (or out of range): fall through to prefix matching.
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, slug FROM tasks WHERE substr(slug, 1, length(?1)) = ?1 ORDER BY slug LIMIT 5`, ref)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	var slugs []string
	for rows.Next() {
		var id int64
		var slug string
		if err := rows.Scan(&id, &slug); err != nil {
			return nil, err
		}
		ids = append(ids, id)
		slugs = append(slugs, slug)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	switch len(ids) {
	case 0:
		return nil, fmt.Errorf("task %q: %w", ref, ErrNotFound)
	case 1:
		return s.GetTask(ctx, ids[0])
	default:
		return nil, fmt.Errorf("task %q matches %s: %w", ref, strings.Join(slugs, ", "), ErrAmbiguous)
	}
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// ListTasks returns tasks with any of the given statuses (all tasks if none
// given), ordered by status (model.AllStatuses order) then updated_at desc,
// with repos loaded, all from one snapshot.
func (s *Store) ListTasks(ctx context.Context, statuses ...model.Status) ([]model.Task, error) {
	where := "1"
	var args []any
	if len(statuses) > 0 {
		for _, st := range statuses {
			if !st.Valid() {
				return nil, fmt.Errorf("store: invalid task status %q", st)
			}
			args = append(args, string(st))
		}
		where = "status IN (" + placeholders(len(statuses)) + ")"
	}
	tx, err := s.readTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE `+where+
		` ORDER BY `+statusOrder+`, updated_at DESC, id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ptrs []*model.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		ptrs = append(ptrs, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if err := loadRepos(ctx, tx, ptrs, "task_id IN (SELECT id FROM tasks WHERE "+where+")", args...); err != nil {
		return nil, err
	}
	out := make([]model.Task, len(ptrs))
	for i, t := range ptrs {
		out[i] = *t
	}
	return out, nil
}

// SetTaskStatus sets a task's status and bumps updated_at.
func (s *Store) SetTaskStatus(ctx context.Context, id int64, st model.Status) error {
	if !st.Valid() {
		return fmt.Errorf("store: invalid task status %q", st)
	}
	return s.execOne(ctx, "task", id, `UPDATE tasks SET status = ?, updated_at = ? WHERE id = ?`,
		string(st), toMS(now()), id)
}

// ErrTaskOpen is returned (wrapped) by ReopenTask when the task is not
// closed (any more).
var ErrTaskOpen = errors.New("task is open")

// ErrPortTaken is returned (wrapped) by ReopenTask when an open task has
// the port offset asked for.
var ErrPortTaken = errors.New("an open task has that port offset")

// ReopenTask sets closed (done or cancelled) task id to the open status to
// with port offset port and, in the same transaction, the base branch and
// commit of each of its rw repos named in rebased. A task that is not
// closed is ErrTaskOpen, an unknown one ErrNotFound, a port offset an open
// task has ErrPortTaken, and nothing changes.
func (s *Store) ReopenTask(ctx context.Context, id int64, to model.Status, port int, rebased []model.TaskRepo) error {
	if !to.Open() {
		return fmt.Errorf("store: reopen task %d as %q: not an open status", id, to)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE tasks SET status = ?, port_offset = ?, updated_at = ?
		WHERE id = ? AND `+closedStatus, string(to), port, toMS(now()), id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		var st string
		err := tx.QueryRowContext(ctx, `SELECT status FROM tasks WHERE id = ?`, id).Scan(&st)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("task %d: %w", id, ErrNotFound)
		case err != nil:
			return err
		}
		return fmt.Errorf("store: task %d is %s: %w", id, st, ErrTaskOpen)
	}
	var taken int
	switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM tasks WHERE port_offset = ? AND id != ? AND `+openStatus+` LIMIT 1`, port, id).Scan(&taken); {
	case err == nil:
		return fmt.Errorf("store: port offset %d: %w", port, ErrPortTaken)
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	for _, r := range rebased {
		res, err := tx.ExecContext(ctx, `UPDATE task_repos SET base_branch = ?, base_commit = ?, base_local = ?
			WHERE task_id = ? AND name = ? AND mode = 'rw'`, r.BaseBranch, r.BaseCommit, r.BaseLocal, id, r.Name)
		if err != nil {
			return fmt.Errorf("store: set base of repo %q for task %d: %w", r.Name, id, err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return fmt.Errorf("store: rw repo %q of task %d: %w", r.Name, id, ErrNotFound)
		}
	}
	return tx.Commit()
}

// UpdateTaskTitle sets a task's title and bumps updated_at; nothing else
// changes (slug, branch and dirs keep the original name). The title must
// already be in its stored form: model.NormalizeTitle must return it
// unchanged.
func (s *Store) UpdateTaskTitle(ctx context.Context, id int64, title string) error {
	if t, err := model.NormalizeTitle(title); err != nil {
		return fmt.Errorf("store: %w", err)
	} else if t != title {
		return fmt.Errorf("store: title %q is not normalized", title)
	}
	return s.execOne(ctx, "task", id, `UPDATE tasks SET title = ?, updated_at = ? WHERE id = ?`,
		title, toMS(now()), id)
}

// uniqueSlug returns base if no task in q uses it, else the first free of
// base-2, base-3, ...; a slug for which also (if not nil) returns true is
// taken too. Results never exceed 40 chars: base is trimmed (along with any
// trailing "-") to make room for the suffix.
func uniqueSlug(ctx context.Context, q querier, base string, also func(string) (bool, error)) (string, error) {
	taken := func(slug string) (bool, error) {
		var one int
		err := q.QueryRowContext(ctx, `SELECT 1 FROM tasks WHERE slug = ?`, slug).Scan(&one)
		switch {
		case err == nil:
			return true, nil
		case !errors.Is(err, sql.ErrNoRows):
			return false, err
		case also == nil:
			return false, nil
		}
		return also(slug)
	}
	c := trimSlug(base, model.MaxSlugLen)
	for i := 1; ; i++ {
		if i > 1 {
			suffix := fmt.Sprintf("-%d", i)
			c = trimSlug(base, model.MaxSlugLen-len(suffix)) + suffix
		}
		t, err := taken(c)
		if err != nil {
			return "", err
		}
		if !t {
			return c, nil
		}
	}
}

// trimSlug cuts slug to at most n bytes and drops any trailing "-".
func trimSlug(slug string, n int) string {
	if len(slug) > n {
		slug = strings.TrimRight(slug[:n], "-")
	}
	return slug
}

// NextPortOffset returns the lowest multiple of 100 (from 0) not used by an
// open (backlog/active/review) task and not in reserved.
func (s *Store) NextPortOffset(ctx context.Context, reserved ...int) (int, error) {
	return nextPortOffset(ctx, s.db, reserved)
}

// openPortOffsetsQuery is nextPortOffset's query, the port offsets of the
// open tasks.
var openPortOffsetsQuery = `SELECT DISTINCT port_offset FROM tasks WHERE ` + openStatus

func nextPortOffset(ctx context.Context, q querier, reserved []int) (int, error) {
	rows, err := q.QueryContext(ctx, openPortOffsetsQuery)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	used := map[int]bool{}
	for _, off := range reserved {
		used[off] = true
	}
	for rows.Next() {
		var off int
		if err := rows.Scan(&off); err != nil {
			return 0, err
		}
		used[off] = true
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	off := 0
	for used[off] {
		off += 100
	}
	return off, nil
}

// ErrDuplicate is returned (wrapped) by AddTaskRepo when the task already
// has a repo with that name.
var ErrDuplicate = errors.New("already exists")

// ErrTaskClosed is returned (wrapped) by AddTaskRepo, UpgradeTaskRepo and
// RemoveTaskRepo when the task is no longer open (done or cancelled).
var ErrTaskClosed = errors.New("task is closed")

// AddTaskRepo appends repo r to task taskID (position = current max + 1)
// and bumps the task's updated_at, in one transaction. It returns
// ErrNotFound for an unknown task, ErrTaskClosed if the task is not open
// (backlog, active or review) and ErrDuplicate if the task already has a
// repo named r.Name; ErrNotFound and ErrTaskClosed take precedence over
// ErrDuplicate.
func (s *Store) AddTaskRepo(ctx context.Context, taskID int64, r model.TaskRepo) error {
	if r.Name == "" {
		return errors.New("store: task repo name is empty")
	}
	if !r.Mode.Valid() {
		return fmt.Errorf("store: invalid mode %q for repo %q", r.Mode, r.Name)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The task first, as in UpgradeTaskRepo and RemoveTaskRepo; a duplicate
	// below rolls the updated_at bump back.
	if err := touchOpenTask(ctx, tx, taskID); err != nil {
		return err
	}
	var one int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM task_repos WHERE task_id = ? AND name = ?`, taskID, r.Name).Scan(&one)
	if err == nil {
		return fmt.Errorf("store: repo %q of task %d: %w", r.Name, taskID, ErrDuplicate)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_repos
		(task_id, name, mode, base_branch, base_commit, base_local, position)
		VALUES (?, ?, ?, ?, ?, ?, (SELECT COALESCE(MAX(position), -1) + 1 FROM task_repos WHERE task_id = ?))`,
		taskID, r.Name, string(r.Mode), r.BaseBranch, r.BaseCommit, r.BaseLocal, taskID); err != nil {
		return fmt.Errorf("store: insert repo %q for task %d: %w", r.Name, taskID, err)
	}
	return tx.Commit()
}

// UpgradeTaskRepo turns ro repo r.Name of task taskID into rw with r's base
// branch and commit, keeping its position. Like AddTaskRepo it bumps the
// task's updated_at and requires an open task (ErrTaskClosed); a repo the
// task does not have as ro is ErrNotFound.
func (s *Store) UpgradeTaskRepo(ctx context.Context, taskID int64, r model.TaskRepo) error {
	if r.Mode != model.ModeRW {
		return fmt.Errorf("store: upgrade repo %q to mode %q: only rw", r.Name, r.Mode)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := touchOpenTask(ctx, tx, taskID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE task_repos SET mode = 'rw', base_branch = ?, base_commit = ?, base_local = ?
		WHERE task_id = ? AND name = ? AND mode = 'ro'`, r.BaseBranch, r.BaseCommit, r.BaseLocal, taskID, r.Name)
	if err != nil {
		return fmt.Errorf("store: upgrade repo %q for task %d: %w", r.Name, taskID, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("store: ro repo %q of task %d: %w", r.Name, taskID, ErrNotFound)
	}
	return tx.Commit()
}

// RemoveTaskRepo deletes repo name from task taskID; the other repos keep
// their positions. Like AddTaskRepo it bumps the task's updated_at and
// requires an open task (ErrTaskClosed); an unknown task, or a repo the
// task does not have, is ErrNotFound.
func (s *Store) RemoveTaskRepo(ctx context.Context, taskID int64, name string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := touchOpenTask(ctx, tx, taskID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM task_repos WHERE task_id = ? AND name = ?`, taskID, name)
	if err != nil {
		return fmt.Errorf("store: remove repo %q of task %d: %w", name, taskID, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("store: repo %q of task %d: %w", name, taskID, ErrNotFound)
	}
	return tx.Commit()
}

// touchOpenTask bumps task taskID's updated_at in tx, or returns
// ErrTaskClosed (done/cancelled) or ErrNotFound.
func touchOpenTask(ctx context.Context, tx *sql.Tx, taskID int64) error {
	res, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at = ?
		WHERE id = ? AND `+openStatus, toMS(now()), taskID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		var st string
		err := tx.QueryRowContext(ctx, `SELECT status FROM tasks WHERE id = ?`, taskID).Scan(&st)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("task %d: %w", taskID, ErrNotFound)
		case err != nil:
			return err
		}
		return fmt.Errorf("store: task %d is %s: %w", taskID, st, ErrTaskClosed)
	}
	return nil
}
