package database

import (
	"context"
	"database/sql"
	"strconv"
	"testing"
	"time"
)

// finished_at must record when an item finished, not when maintenance last
// rewrote the row; History is ordered by it.
func TestQueueFinishedAtOnlyMovesOnStateChange(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	title := "finished-at-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	var libID, qID int64
	if err := db.SQL.QueryRowContext(ctx, `insert into library_items (media_type, title) values ('movie', $1) returning id`, title).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.SQL.ExecContext(context.Background(), `delete from library_items where id = $1`, libID)
	})
	if err := db.SQL.QueryRowContext(ctx, `insert into queue_items (library_item_id, state, idempotency_key) values ($1, 'searching', $2) returning id`, libID, title).Scan(&qID); err != nil {
		t.Fatal(err)
	}
	finished := func() sql.NullTime {
		var v sql.NullTime
		if err := db.SQL.QueryRowContext(ctx, `select finished_at from queue_items where id = $1`, qID).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if finished().Valid {
		t.Fatal("active item must not have finished_at")
	}
	if _, err := db.SQL.ExecContext(ctx, `update queue_items set state = 'available', updated_at = now() where id = $1`, qID); err != nil {
		t.Fatal(err)
	}
	first := finished()
	if !first.Valid {
		t.Fatal("finished_at not set on entering available")
	}
	// Maintenance-style rewrite: same state, new updated_at.
	if _, err := db.SQL.ExecContext(ctx, `update queue_items set state = 'available', updated_at = now() + interval '1 hour' where id = $1`, qID); err != nil {
		t.Fatal(err)
	}
	if got := finished(); !got.Valid || !got.Time.Equal(first.Time) {
		t.Fatalf("finished_at moved on a same-state rewrite: %v -> %v", first.Time, got.Time)
	}
	if _, err := db.SQL.ExecContext(ctx, `update queue_items set state = 'searching' where id = $1`, qID); err != nil {
		t.Fatal(err)
	}
	if finished().Valid {
		t.Fatal("finished_at must clear when the item becomes active again")
	}
}
