package database

import (
	"context"
	"strconv"
	"testing"
	"time"
)

func TestIndexerStatsRecordAndList(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	name := "stats-test-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	t.Cleanup(func() {
		_, _ = db.SQL.ExecContext(context.Background(), `delete from indexer_daily_stats where indexer_name = $1`, name)
	})
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if err := recordIndexerGrab(ctx, tx, name); err != nil {
			t.Fatal(err)
		}
	}
	if err := recordIndexerFailure(ctx, tx, name); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	stats, err := db.ListIndexerStats(ctx, 30)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stats {
		if st.Indexer == name {
			if st.Grabs != 4 || st.Failures != 1 || st.SuccessRate != 0.75 {
				t.Fatalf("stat = %+v", st)
			}
			return
		}
	}
	t.Fatal("indexer missing from stats")
}
