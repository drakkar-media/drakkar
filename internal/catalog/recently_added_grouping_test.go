package catalog

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/drakkar-media/drakkar/internal/database"
)

// Several new episodes of one show must appear as a single card that
// carries the count, not as one card per episode.
func TestRecentlyAddedGroupsEpisodesPerShow(t *testing.T) {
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
	svc := NewService(&database.DB{SQL: sqlDB}, nil)

	title := "grouping-show-" + time.Now().Format("150405.000000")
	var showID int64
	if err := sqlDB.QueryRowContext(ctx, `insert into tv_shows (title) values ($1) returning id`, title).Scan(&showID); err != nil {
		t.Fatal(err)
	}
	defer sqlDB.ExecContext(ctx, `delete from tv_shows where id = $1`, showID)
	var newestLib int64
	for ep := 1; ep <= 3; ep++ {
		var epID, libID int64
		if err := sqlDB.QueryRowContext(ctx, `insert into episodes (tv_show_id, season_number, episode_number) values ($1, 1, $2) returning id`, showID, ep).Scan(&epID); err != nil {
			t.Fatal(err)
		}
		if err := sqlDB.QueryRowContext(ctx, `
			insert into library_items (media_type, title, episode_id, available, requested_at)
			values ('episode', $1, $2, true, now() + make_interval(secs => $3)) returning id`, title, epID, ep).Scan(&libID); err != nil {
			t.Fatal(err)
		}
		defer sqlDB.ExecContext(ctx, `delete from library_items where id = $1`, libID)
		newestLib = libID
	}

	cards, err := svc.recentlyAdded(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var found []MediaCard
	for _, c := range cards {
		if c.TVShowID == showID {
			found = append(found, c)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want 1 card for the show, got %d", len(found))
	}
	if found[0].ID != newestLib || found[0].EpisodeNumber != 3 || found[0].NewEpisodes != 3 {
		t.Fatalf("card should be the newest episode with count 3, got id=%d ep=%d new=%d", found[0].ID, found[0].EpisodeNumber, found[0].NewEpisodes)
	}
}

// An episode published long before the newest one is not counted as new.
func TestRecentlyAddedEpisodeCountIgnoresOldEpisodes(t *testing.T) {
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
	svc := NewService(&database.DB{SQL: sqlDB}, nil)

	title := "grouping-window-" + time.Now().Format("150405.000000")
	var showID int64
	if err := sqlDB.QueryRowContext(ctx, `insert into tv_shows (title) values ($1) returning id`, title).Scan(&showID); err != nil {
		t.Fatal(err)
	}
	defer sqlDB.ExecContext(ctx, `delete from tv_shows where id = $1`, showID)
	// Episode 1 a month ago, episodes 2 and 3 now.
	for ep, age := range map[int]string{1: "30 days", 2: "1 second", 3: "0 seconds"} {
		var epID, libID int64
		if err := sqlDB.QueryRowContext(ctx, `insert into episodes (tv_show_id, season_number, episode_number) values ($1, 1, $2) returning id`, showID, ep).Scan(&epID); err != nil {
			t.Fatal(err)
		}
		if err := sqlDB.QueryRowContext(ctx, `
			insert into library_items (media_type, title, episode_id, available, requested_at)
			values ('episode', $1, $2, true, now() - $3::interval) returning id`, title, epID, age).Scan(&libID); err != nil {
			t.Fatal(err)
		}
		defer sqlDB.ExecContext(ctx, `delete from library_items where id = $1`, libID)
	}
	cards, err := svc.recentlyAdded(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cards {
		if c.TVShowID == showID && c.NewEpisodes != 2 {
			t.Fatalf("want 2 new episodes (the month-old one excluded), got %d", c.NewEpisodes)
		}
	}
}
