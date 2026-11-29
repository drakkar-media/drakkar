package database

import (
	"context"
	"strconv"
	"testing"
	"time"
)

func TestPruneExpiredBlocklistItemsKeepsActiveAndRecent(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	p := "prune-test-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	rows := map[string]any{
		p + "-permanent": nil,
		p + "-active":    time.Now().Add(time.Hour),
		p + "-recent":    time.Now().Add(-time.Hour),
		p + "-old":       time.Now().Add(-60 * 24 * time.Hour),
	}
	for key, exp := range rows {
		if _, err := db.SQL.ExecContext(ctx, `insert into blocklist_items (key, reason, expires_at) values ($1, 'test', $2)`, key, exp); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = db.SQL.ExecContext(context.Background(), `delete from blocklist_items where key like $1`, p+"%")
	})
	if _, err := db.PruneExpiredBlocklistItems(ctx, 30*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	var left []string
	r, err := db.SQL.QueryContext(ctx, `select key from blocklist_items where key like $1 order by key`, p+"%")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for r.Next() {
		var k string
		_ = r.Scan(&k)
		left = append(left, k)
	}
	if len(left) != 3 {
		t.Fatalf("expected only the long-expired row pruned, left %v", left)
	}
	for _, k := range left {
		if k == p+"-old" {
			t.Fatal("long-expired row survived")
		}
	}
}
