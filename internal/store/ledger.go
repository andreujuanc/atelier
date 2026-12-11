package store

import (
	"context"
	"errors"
	"time"
)

// The kinds of an image ledger row.
const (
	LedgerPulled = "pulled" // the task's gate saw it pulled
	LedgerUsed   = "used"   // a container the task created runs from it
)

// ImageUse is an image_ledger row: task TaskID pulled or used an image.
// ImageID is the full ID, "" when unresolved; Ref the reference the task
// named, normalised, "" for a container made from an ID.
type ImageUse struct {
	TaskID       int64
	ImageID, Ref string
	Kind         string // LedgerPulled | LedgerUsed
	Seeded       bool   // found by the seeding, not seen by the gate
	At           time.Time
}

// VolumeUse is a volume_ledger row: a container task TaskID created
// mounted volume Name. ContainerID is the first container recorded.
type VolumeUse struct {
	TaskID            int64
	Name, ContainerID string
	Seeded            bool
	At                time.Time
}

// ledgerUpsert is what a later event changes in a ledger row: at moves
// forward, and a live event clears seeded.
const ledgerUpsert = `DO UPDATE SET at = max(at, excluded.at), seeded = min(seeded, excluded.seeded)`

// RecordImage records u, one row per (task, image ID, ref, kind): an
// existing row only takes the later at, and loses seeded to a live event.
// At zero is now.
func (s *Store) RecordImage(ctx context.Context, u ImageUse) error {
	if u.ImageID == "" && u.Ref == "" {
		return errors.New("store: image ledger: no image ID or ref")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO image_ledger (task_id, image_id, ref, kind, seeded, at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (task_id, image_id, ref, kind) `+ledgerUpsert,
		u.TaskID, u.ImageID, u.Ref, u.Kind, u.Seeded, toMS(normTime(u.At)))
	return err
}

// RecordVolume records u, one row per (task, name), as RecordImage does;
// an existing row keeps its ContainerID. At zero is now.
func (s *Store) RecordVolume(ctx context.Context, u VolumeUse) error {
	if u.Name == "" {
		return errors.New("store: volume ledger: no name")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO volume_ledger (task_id, name, container_id, seeded, at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (task_id, name) `+ledgerUpsert,
		u.TaskID, u.Name, u.ContainerID, u.Seeded, toMS(normTime(u.At)))
	return err
}

// ImageLedger returns every image_ledger row, by task, then oldest first.
func (s *Store) ImageLedger(ctx context.Context) ([]ImageUse, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT task_id, image_id, ref, kind, seeded, at FROM image_ledger
		ORDER BY task_id, at, image_id, ref, kind`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ImageUse
	for rows.Next() {
		var u ImageUse
		var at int64
		if err := rows.Scan(&u.TaskID, &u.ImageID, &u.Ref, &u.Kind, &u.Seeded, &at); err != nil {
			return nil, err
		}
		u.At = msTime(at)
		out = append(out, u)
	}
	return out, rows.Err()
}

// VolumeLedger returns task taskID's volume_ledger rows (0: every task's),
// by task, then oldest first.
func (s *Store) VolumeLedger(ctx context.Context, taskID int64) ([]VolumeUse, error) {
	q := `SELECT task_id, name, container_id, seeded, at FROM volume_ledger`
	var args []any
	if taskID != 0 {
		q += ` WHERE task_id = ?`
		args = append(args, taskID)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY task_id, at, name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []VolumeUse
	for rows.Next() {
		var u VolumeUse
		var at int64
		if err := rows.Scan(&u.TaskID, &u.Name, &u.ContainerID, &u.Seeded, &at); err != nil {
			return nil, err
		}
		u.At = msTime(at)
		out = append(out, u)
	}
	return out, rows.Err()
}

// LedgerSeeded reports whether the one-off seeding of the ledgers has
// finished in this workspace (MarkLedgerSeeded).
func (s *Store) LedgerSeeded(ctx context.Context) (bool, error) {
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM ledger_seed)`).Scan(&ok)
	return ok, err
}

// MarkLedgerSeeded records that seeding has finished. Marking again keeps
// the first time.
func (s *Store) MarkLedgerSeeded(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO ledger_seed (id, done_at) VALUES (1, ?) ON CONFLICT (id) DO NOTHING`,
		toMS(now()))
	return err
}
