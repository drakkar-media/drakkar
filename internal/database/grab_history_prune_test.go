package database

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"
)

func TestPruneGrabHistoryKeepsRecentAndNewestPerItem(t *testing.T) {
	dsn := os.Getenv("DRAKKAR_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("DRAKKAR_TEST_DATABASE_URL not set")
	}
	sqlDB, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	ctx := context.Background()
	db := &DB{SQL: sqlDB}

	var libID int64
	if err := sqlDB.QueryRowContext(ctx, `
		insert into library_items (media_type, title, available)
		values ('movie', 'grab-history-prune-check', true)
		returning id`).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	defer sqlDB.ExecContext(ctx, `delete from library_items where id = $1`, libID)

	// 8 old rows (400..407 days ago) + 2 recent rows.
	for i := 0; i < 8; i++ {
		if _, err := sqlDB.ExecContext(ctx, `
			insert into grab_history (library_item_id, title, grabbed_at)
			values ($1, 'old', now() - make_interval(days => $2))`, libID, 400+i); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if _, err := sqlDB.ExecContext(ctx, `
			insert into grab_history (library_item_id, title, grabbed_at)
			values ($1, 'recent', now() - make_interval(days => $2))`, libID, i); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := db.PruneGrabHistory(ctx, 180*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	var recent, old int
	if err := sqlDB.QueryRowContext(ctx, `
		select count(*) filter (where title = 'recent'), count(*) filter (where title = 'old')
		from grab_history where library_item_id = $1`, libID).Scan(&recent, &old); err != nil {
		t.Fatal(err)
	}
	// newest 5 per item kept: 2 recent + 3 newest old.
	if recent != 2 || old != grabHistoryKeepPerItem-2 {
		t.Fatalf("expected 2 recent + %d old kept, got %d recent + %d old", grabHistoryKeepPerItem-2, recent, old)
	}
	var oldestKept int
	if err := sqlDB.QueryRowContext(ctx, `
		select max(extract(day from now() - grabbed_at))::int from grab_history where library_item_id = $1`, libID).Scan(&oldestKept); err != nil {
		t.Fatal(err)
	}
	if oldestKept != 402 {
		t.Fatalf("expected the newest old rows kept (oldest 402d), got %dd", oldestKept)
	}
}

// TestApplyMigrationsExemptsPoolStatementTimeout checks each migration runs
// with the raised SET LOCAL ceilings, and that they don't leak past it.
func TestApplyMigrationsExemptsPoolStatementTimeout(t *testing.T) {
	dsn := os.Getenv("DRAKKAR_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("DRAKKAR_TEST_DATABASE_URL not set")
	}
	sqlDB, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(1) // same conn after the migration commits
	ctx := context.Background()
	db := &DB{SQL: sqlDB}

	dir := t.TempDir()
	name := "999999_zz_test_statement_timeout_exempt.sql"
	body := `do $$ begin
		if current_setting('statement_timeout') <> '30min' then
			raise exception 'statement_timeout=%', current_setting('statement_timeout');
		end if;
	end $$;`
	if err := os.WriteFile(dir+"/"+name, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	defer sqlDB.ExecContext(ctx, `delete from schema_migrations where version = $1`, name)
	if err := db.ApplyMigrations(ctx, dir); err != nil {
		t.Fatal(err)
	}
	var after string
	if err := sqlDB.QueryRowContext(ctx, `select current_setting('statement_timeout')`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after == "30min" {
		t.Fatal("SET LOCAL statement_timeout leaked past the migration transaction")
	}
}
