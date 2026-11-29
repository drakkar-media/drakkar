package database

import (
	"context"
	"strconv"
	"testing"
	"time"
)

func insertSabHistoryItem(t *testing.T, db *DB, title, state string, updated time.Time) int64 {
	t.Helper()
	ctx := context.Background()
	var libID int64
	if err := db.SQL.QueryRowContext(ctx, `
		insert into library_items (media_type, title) values ('movie', $1) returning id`, title).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.ExecContext(ctx, `
		insert into queue_items (library_item_id, state, idempotency_key, updated_at)
		values ($1, $2, $3, $4)`, libID, state, title, updated); err != nil {
		t.Fatal(err)
	}
	// The insert trigger stamps finished_at with now(); give fixtures the
	// intended completion time.
	if _, err := db.SQL.ExecContext(ctx, `update queue_items set finished_at = $2 where library_item_id = $1`, libID, updated); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.SQL.ExecContext(context.Background(), `delete from library_items where id = $1`, libID)
	})
	return libID
}

// History must answer an nzo_ids lookup regardless of paging, and keep
// failed rows on page 0 where Sonarr/Radarr look for them.
func TestListSabHistoryItemsIDsAndFailedFirst(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	prefix := "sab-hist-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	now := time.Now()
	old := insertSabHistoryItem(t, db, prefix+"-old", "available", now.Add(-48*time.Hour))
	failed := insertSabHistoryItem(t, db, prefix+"-failed", "failed", now.Add(-24*time.Hour))
	for i := 0; i < 3; i++ {
		insertSabHistoryItem(t, db, prefix+"-new"+strconv.Itoa(i), "available", now.Add(time.Duration(i)*time.Minute))
	}

	items, total, err := db.ListSabHistoryItems(ctx, "", 0, 1, []int64{old})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].LibraryItemID != old || total != 1 {
		t.Fatalf("id lookup must find the old row regardless of limit, got %+v total=%d", items, total)
	}

	page, _, err := db.ListSabHistoryItems(ctx, "", 0, 10000, nil)
	if err != nil {
		t.Fatal(err)
	}
	pos := map[int64]int{}
	for i, it := range page {
		pos[it.LibraryItemID] = i
	}
	failedPos, ok := pos[failed]
	if !ok {
		t.Fatal("failed row missing from history")
	}
	for i, it := range page {
		if it.State != "failed" && i < failedPos {
			t.Fatalf("non-failed row %d sorts before the failed row (pos %d < %d)", it.LibraryItemID, i, failedPos)
		}
	}
}
