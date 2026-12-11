package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/model"
)

// TestImageLedger: one row per (task, image, ref, kind); a later event
// only moves at forward and a live one clears seeded.
func TestImageLedger(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	a := mkTask(t, s, "a", model.StatusActive, 0)
	b := mkTask(t, s, "b", model.StatusActive, 100)
	ms := func(n int64) time.Time { return time.UnixMilli(n).UTC() }

	for _, u := range []ImageUse{
		{TaskID: a.ID, ImageID: "sha256:pg", Ref: "postgres:16", Kind: LedgerUsed, Seeded: true, At: ms(2000)},
		{TaskID: a.ID, ImageID: "sha256:pg", Ref: "postgres:16", Kind: LedgerUsed, At: ms(1000)}, // live, older
		{TaskID: a.ID, ImageID: "sha256:pg", Ref: "postgres:16", Kind: LedgerUsed, Seeded: true, At: ms(3000)},
		{TaskID: a.ID, ImageID: "sha256:pg", Ref: "postgres:16", Kind: LedgerPulled, At: ms(500)},
		{TaskID: a.ID, ImageID: "sha256:pg", Kind: LedgerUsed, At: ms(600)}, // made from the ID
		{TaskID: a.ID, Ref: "redis:7", Kind: LedgerUsed, Seeded: true, At: ms(700)},
		{TaskID: b.ID, ImageID: "sha256:pg", Ref: "postgres:16", Kind: LedgerUsed, Seeded: true, At: ms(100)},
	} {
		if err := s.RecordImage(ctx, u); err != nil {
			t.Fatalf("RecordImage(%+v): %v", u, err)
		}
	}
	got, err := s.ImageLedger(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []ImageUse{
		{TaskID: a.ID, ImageID: "sha256:pg", Ref: "postgres:16", Kind: LedgerPulled, At: ms(500)},
		{TaskID: a.ID, ImageID: "sha256:pg", Kind: LedgerUsed, At: ms(600)},
		{TaskID: a.ID, Ref: "redis:7", Kind: LedgerUsed, Seeded: true, At: ms(700)},
		{TaskID: a.ID, ImageID: "sha256:pg", Ref: "postgres:16", Kind: LedgerUsed, At: ms(3000)},
		{TaskID: b.ID, ImageID: "sha256:pg", Ref: "postgres:16", Kind: LedgerUsed, Seeded: true, At: ms(100)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ImageLedger =\n%+v\nwant\n%+v", got, want)
	}

	before := time.Now().Add(-time.Second)
	if err := s.RecordImage(ctx, ImageUse{TaskID: b.ID, Ref: "alpine", Kind: LedgerPulled}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.ImageLedger(ctx)
	if last := got[len(got)-1]; last.Ref != "alpine" || last.At.Before(before) || last.At.Location() != time.UTC {
		t.Errorf("At zero: %+v, want now in UTC", last)
	}

	for _, u := range []ImageUse{
		{TaskID: a.ID, Kind: LedgerUsed},                     // neither ID nor ref
		{TaskID: a.ID, Ref: "x", Kind: "built"},              // kind
		{TaskID: 999, Ref: "x", Kind: LedgerUsed, At: ms(1)}, // no task
	} {
		if err := s.RecordImage(ctx, u); err == nil {
			t.Errorf("RecordImage(%+v): no error", u)
		}
	}
}

// TestVolumeLedger: one row per (task, name), as image rows; an existing row
// keeps its container; VolumeLedger filters by task.
func TestVolumeLedger(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	a := mkTask(t, s, "a", model.StatusActive, 0)
	b := mkTask(t, s, "b", model.StatusActive, 100)
	ms := func(n int64) time.Time { return time.UnixMilli(n).UTC() }

	for _, u := range []VolumeUse{
		{TaskID: a.ID, Name: "3c9e1f", ContainerID: "c1", Seeded: true, At: ms(2000)},
		{TaskID: a.ID, Name: "3c9e1f", ContainerID: "c2", At: ms(1000)},
		{TaskID: a.ID, Name: "pgdata", ContainerID: "c1", At: ms(1500)},
		{TaskID: b.ID, Name: "3c9e1f", ContainerID: "c9", Seeded: true, At: ms(100)},
	} {
		if err := s.RecordVolume(ctx, u); err != nil {
			t.Fatalf("RecordVolume(%+v): %v", u, err)
		}
	}
	all, err := s.VolumeLedger(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []VolumeUse{
		{TaskID: a.ID, Name: "pgdata", ContainerID: "c1", At: ms(1500)},
		{TaskID: a.ID, Name: "3c9e1f", ContainerID: "c1", At: ms(2000)},
		{TaskID: b.ID, Name: "3c9e1f", ContainerID: "c9", Seeded: true, At: ms(100)},
	}
	if !reflect.DeepEqual(all, want) {
		t.Fatalf("VolumeLedger(0) =\n%+v\nwant\n%+v", all, want)
	}
	if got, err := s.VolumeLedger(ctx, b.ID); err != nil || !reflect.DeepEqual(got, want[2:]) {
		t.Errorf("VolumeLedger(b) = %+v, %v; want %+v", got, err, want[2:])
	}
	if got, err := s.VolumeLedger(ctx, 999); err != nil || got != nil {
		t.Errorf("VolumeLedger(999) = %+v, %v", got, err)
	}
	if err := s.RecordVolume(ctx, VolumeUse{TaskID: a.ID}); err == nil {
		t.Error("RecordVolume without a name: no error")
	}
	if err := s.RecordVolume(ctx, VolumeUse{TaskID: 999, Name: "v"}); err == nil {
		t.Error("RecordVolume of no task: no error")
	}
}

// TestLedgerCascade: a task's ledger rows go with it, others' stay.
func TestLedgerCascade(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	a := mkTask(t, s, "a", model.StatusDone, 0)
	b := mkTask(t, s, "b", model.StatusActive, 100)
	for _, id := range []int64{a.ID, b.ID} {
		if err := s.RecordImage(ctx, ImageUse{TaskID: id, ImageID: "sha256:x", Ref: "x", Kind: LedgerPulled}); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordVolume(ctx, VolumeUse{TaskID: id, Name: "v", ContainerID: "c"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteTask(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	imgs, err := s.ImageLedger(ctx)
	if err != nil || len(imgs) != 1 || imgs[0].TaskID != b.ID {
		t.Errorf("images after delete: %+v, %v", imgs, err)
	}
	vols, err := s.VolumeLedger(ctx, 0)
	if err != nil || len(vols) != 1 || vols[0].TaskID != b.ID {
		t.Errorf("volumes after delete: %+v, %v", vols, err)
	}
}

func TestLedgerSeeded(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	if ok, err := s.LedgerSeeded(ctx); ok || err != nil {
		t.Fatalf("fresh: %v, %v", ok, err)
	}
	if err := s.MarkLedgerSeeded(ctx); err != nil {
		t.Fatal(err)
	}
	var first int64
	if err := s.db.QueryRow(`SELECT done_at FROM ledger_seed`).Scan(&first); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	if err := s.MarkLedgerSeeded(ctx); err != nil {
		t.Fatalf("again: %v", err)
	}
	var n int
	var at int64
	if err := s.db.QueryRow(`SELECT count(*), max(done_at) FROM ledger_seed`).Scan(&n, &at); err != nil || n != 1 || at != first {
		t.Errorf("after marking twice: %d rows, done_at %d (first %d), %v", n, at, first, err)
	}
	if ok, err := s.LedgerSeeded(ctx); !ok || err != nil {
		t.Errorf("marked: %v, %v", ok, err)
	}
}

// TestLedgerConcurrent: writers on separate connections to one key (gates
// of several tasks and the seeding) all succeed into one row with the
// latest at.
func TestLedgerConcurrent(t *testing.T) {
	s, path := openTest(t)
	ctx := context.Background()
	a := mkTask(t, s, "a", model.StatusActive, 0)
	const n = 20
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func(i int) {
			s2, err := Open(path)
			if err != nil {
				errs <- err
				return
			}
			defer s2.Close()
			at := time.UnixMilli(int64(1000 + i)).UTC()
			if err := s2.RecordImage(ctx, ImageUse{TaskID: a.ID, ImageID: "sha256:x", Ref: "x", Kind: LedgerUsed, Seeded: i%2 == 0, At: at}); err != nil {
				errs <- err
				return
			}
			errs <- s2.RecordVolume(ctx, VolumeUse{TaskID: a.ID, Name: fmt.Sprintf("v%d", i%3), At: at})
		}(i)
	}
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	imgs, err := s.ImageLedger(ctx)
	if err != nil || len(imgs) != 1 || imgs[0].At != time.UnixMilli(1000+n-1).UTC() || imgs[0].Seeded {
		t.Errorf("images: %+v, %v", imgs, err)
	}
	if vols, err := s.VolumeLedger(ctx, a.ID); err != nil || len(vols) != 3 {
		t.Errorf("volumes: %+v, %v", vols, err)
	}
}

// TestMigrationV18 adds the ledger to a database an older atl left: its
// tasks take rows, and seeding has not run.
func TestMigrationV18(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "atelier.db")
	makeAtVersion(t, path, 17)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO tasks (id, slug, title, status, branch, port_offset, created_at, updated_at)
		VALUES (1, 'one', 'One', 'done', 'atl/one', 0, 1000, 1000)`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if v := rawVersion(t, path); v != len(migrations) || v < 18 {
		t.Fatalf("user_version %d, migrations %d", v, len(migrations))
	}
	if ok, err := s.LedgerSeeded(ctx); ok || err != nil {
		t.Fatalf("LedgerSeeded = %v, %v", ok, err)
	}
	if err := s.RecordImage(ctx, ImageUse{TaskID: 1, ImageID: "sha256:x", Kind: LedgerUsed, Seeded: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordVolume(ctx, VolumeUse{TaskID: 1, Name: "v", Seeded: true}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ query, index string }{
		{`SELECT task_id FROM image_ledger WHERE image_id = ?`, "image_ledger_image"},
		{`SELECT task_id FROM volume_ledger WHERE name = ?`, "volume_ledger_name"},
	} {
		if plan := fmt.Sprint(queryPlan(t, s.db, c.query, "x")); !strings.Contains(plan, c.index) {
			t.Errorf("%s: plan %s does not use %s", c.query, plan, c.index)
		}
	}
}
