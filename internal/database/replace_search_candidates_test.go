package database

import (
	"context"
	"database/sql"
	"os"
	"strconv"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// setupWorkingLibraryItem inserts a library item that already has a fully
// working selection: release_candidates -> selected_releases -> virtual_files
// -> symlink_publications, mirroring a real published, playable item. Returns
// the library item id and the ids of the rows an upgrade search must not
// destroy unless it actually replaces them.
func setupWorkingLibraryItem(t *testing.T, ctx context.Context, sqlDB *sql.DB, title string) (libID, selectedReleaseID, releaseCandidateID, virtualFileID int64) {
	t.Helper()
	if err := sqlDB.QueryRowContext(ctx, `
		insert into library_items (media_type, title, available)
		values ('movie', $1, true)
		returning id`, title).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.ExecContext(ctx, `
		insert into queue_items (library_item_id, state, idempotency_key)
		values ($1, 'available', $2)`, libID, title,
	); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.QueryRowContext(ctx, `
		insert into release_candidates (library_item_id, title, score, selected)
		values ($1, 'Existing Working Release', 500, true)
		returning id`, libID).Scan(&releaseCandidateID); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.QueryRowContext(ctx, `
		insert into selected_releases (library_item_id, release_candidate_id)
		values ($1, $2)
		returning id`, libID, releaseCandidateID).Scan(&selectedReleaseID); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.ExecContext(ctx, `
		update queue_items set selected_release_id = $2 where library_item_id = $1`,
		libID, selectedReleaseID,
	); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.QueryRowContext(ctx, `
		insert into virtual_files (selected_release_id, path, file_name, size_bytes, reader_kind)
		values ($1, $2, 'movie.mkv', 1000, 'direct_nzb')
		returning id`, selectedReleaseID, "releases/"+title+"/movie.mkv").Scan(&virtualFileID); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.ExecContext(ctx, `
		insert into symlink_publications (library_item_id, virtual_file_id, library_path, target_path)
		values ($1, $2, $3, 'target')`,
		libID, virtualFileID, "/media/"+title+".mkv",
	); err != nil {
		t.Fatal(err)
	}
	return libID, selectedReleaseID, releaseCandidateID, virtualFileID
}

func setupMissingLibraryItemWithCutoff(t *testing.T, ctx context.Context, sqlDB *sql.DB, title, cutoff string) (libID, profileID int64) {
	t.Helper()
	// Unique per run: an interrupted earlier run leaves rows behind, and the
	// fixed names then collided with unique constraints on every later run.
	uniq := strconv.FormatInt(time.Now().UnixNano(), 10)
	if err := sqlDB.QueryRowContext(ctx, `
		insert into quality_profiles (name, resolutions, cutoff_resolution)
		values ($1, array['2160p','1080p','720p'], $2)
		returning id`, title+" profile "+uniq, cutoff,
	).Scan(&profileID); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.QueryRowContext(ctx, `
		insert into library_items (media_type, title, available, quality_profile_id)
		values ('movie', $1, false, $2)
		returning id`, title, profileID,
	).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.ExecContext(ctx, `
		insert into queue_items (library_item_id, state, idempotency_key)
		values ($1, 'requested', $2)`, libID, title+" "+uniq,
	); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = sqlDB.ExecContext(context.Background(), `delete from library_items where id = $1`, libID)
		_, _ = sqlDB.ExecContext(context.Background(), `delete from quality_profiles where id = $1`, profileID)
	})
	return libID, profileID
}

func selectedCandidateResolution(t *testing.T, ctx context.Context, sqlDB *sql.DB, selectedReleaseID int64) string {
	t.Helper()
	var resolution string
	if err := sqlDB.QueryRowContext(ctx, `
		select rc.resolution
		from selected_releases sr
		join release_candidates rc on rc.id = sr.release_candidate_id
		where sr.id = $1`, selectedReleaseID,
	).Scan(&resolution); err != nil {
		t.Fatal(err)
	}
	return resolution
}

func TestReplaceSearchCandidatesPrefersCutoffQualityOverHigherScoredFallback(t *testing.T) {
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

	libID, _ := setupMissingLibraryItemWithCutoff(t, ctx, sqlDB, "cutoff-prefers-1080", "1080p")
	selectedReleaseID, err := db.ReplaceSearchCandidates(ctx, libID, []SearchCandidateRecord{
		{Title: "Below Cutoff But Slightly Higher Score", Score: 1045, Resolution: "720p", ExternalURL: "http://example/720.nzb"},
		{Title: "At Cutoff Lower Score", Score: 1039, Resolution: "1080p", ExternalURL: "http://example/1080.nzb"},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if selectedReleaseID == nil {
		t.Fatal("expected a selected release")
	}
	if got := selectedCandidateResolution(t, ctx, sqlDB, *selectedReleaseID); got != "1080p" {
		t.Fatalf("expected cutoff-quality 1080p candidate to beat higher-scored 720p fallback, got %q", got)
	}
}

func TestFailSelectedReleasePromotesCutoffQualityBeforeBelowCutoffFallback(t *testing.T) {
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

	libID, _ := setupMissingLibraryItemWithCutoff(t, ctx, sqlDB, "cutoff-promote-1080", "1080p")
	selectedReleaseID, err := db.ReplaceSearchCandidates(ctx, libID, []SearchCandidateRecord{
		{Title: "Initial Broken Candidate", Score: 1100, Resolution: "2160p", ExternalURL: "http://example/broken.nzb"},
		{Title: "Below Cutoff Higher Score", Score: 1045, Resolution: "720p", ExternalURL: "http://example/next-720.nzb"},
		{Title: "At Cutoff Lower Score", Score: 1039, Resolution: "1080p", ExternalURL: "http://example/next-1080.nzb"},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if selectedReleaseID == nil {
		t.Fatal("expected initial selected release")
	}
	next, err := db.FailSelectedReleaseAndPromoteNext(ctx, *selectedReleaseID, "archive_headers_invalid")
	if err != nil {
		t.Fatal(err)
	}
	if next == nil {
		t.Fatal("expected next candidate")
	}
	if got := selectedCandidateResolution(t, ctx, sqlDB, next.SelectedReleaseID); got != "1080p" {
		t.Fatalf("expected failure promotion to prefer 1080p before 720p, got %q (%s)", got, next.Title)
	}
}

func TestPromoteExistingCandidatePrefersCutoffQualityBeforeBelowCutoffFallback(t *testing.T) {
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

	libID, _ := setupMissingLibraryItemWithCutoff(t, ctx, sqlDB, "cutoff-promote-existing-1080", "1080p")
	if _, err := sqlDB.ExecContext(ctx, `
		insert into release_candidates (library_item_id, title, score, resolution, external_url)
		values
		    ($1, 'Below Cutoff Higher Score', 1045, '720p', 'http://example/existing-720.nzb'),
		    ($1, 'At Cutoff Lower Score', 1039, '1080p', 'http://example/existing-1080.nzb')`, libID,
	); err != nil {
		t.Fatal(err)
	}
	selectedReleaseID, err := db.PromoteExistingCandidate(ctx, libID)
	if err != nil {
		t.Fatal(err)
	}
	if selectedReleaseID == nil {
		t.Fatal("expected existing candidate promotion")
	}
	if got := selectedCandidateResolution(t, ctx, sqlDB, *selectedReleaseID); got != "1080p" {
		t.Fatalf("expected existing promotion to prefer 1080p before 720p, got %q", got)
	}
}

// TestReplaceSearchCandidatesUpgradeSearchPreservesWorkingReleaseWhenNothingBetter
// guards the 2026-07-19 production fix: an upgrade search that finds nothing
// genuinely better than the current release must leave the existing
// selected_releases/virtual_files/symlink_publications rows -- the actual
// playable content -- completely untouched, rather than deleting them
// up front (which previously happened unconditionally, before a
// replacement was ever confirmed, breaking playback of perfectly good
// content on every upgrade pass that didn't find something strictly better).
func TestReplaceSearchCandidatesUpgradeSearchPreservesWorkingReleaseWhenNothingBetter(t *testing.T) {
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

	libID, wantSelectedReleaseID, wantReleaseCandidateID, wantVirtualFileID := setupWorkingLibraryItem(t, ctx, sqlDB, "upgrade-nothing-better")
	defer sqlDB.ExecContext(ctx, `delete from library_items where id = $1`, libID)

	// Simulate the caller (applyUpgradeMinimums) having already rejected every
	// fresh candidate as not a genuine improvement.
	candidates := []SearchCandidateRecord{
		{Title: "Lateral Release", Score: 500, Rejected: true, RejectReason: "not_an_upgrade"},
		{Title: "Worse Release", Score: 300, Rejected: true, RejectReason: "not_an_upgrade"},
	}
	selectedReleaseID, err := db.ReplaceSearchCandidates(ctx, libID, candidates, true)
	if err != nil {
		t.Fatal(err)
	}
	if selectedReleaseID != nil {
		t.Fatalf("expected no new selection when nothing qualifies as an upgrade, got %d", *selectedReleaseID)
	}

	var survivingSelectedReleaseID, survivingReleaseCandidateID int64
	if err := sqlDB.QueryRowContext(ctx, `select id, release_candidate_id from selected_releases where library_item_id = $1`, libID).
		Scan(&survivingSelectedReleaseID, &survivingReleaseCandidateID); err != nil {
		t.Fatalf("expected the existing selected_releases row to survive untouched: %v", err)
	}
	if survivingSelectedReleaseID != wantSelectedReleaseID || survivingReleaseCandidateID != wantReleaseCandidateID {
		t.Fatalf("expected selected_releases row %d (candidate %d) to survive unchanged, got %d (candidate %d)",
			wantSelectedReleaseID, wantReleaseCandidateID, survivingSelectedReleaseID, survivingReleaseCandidateID)
	}

	var survivingVirtualFileID int64
	if err := sqlDB.QueryRowContext(ctx, `select id from virtual_files where selected_release_id = $1`, wantSelectedReleaseID).
		Scan(&survivingVirtualFileID); err != nil {
		t.Fatalf("expected the existing virtual_files row (the actual playable content) to survive: %v", err)
	}
	if survivingVirtualFileID != wantVirtualFileID {
		t.Fatalf("expected virtual_files row %d to survive, got %d", wantVirtualFileID, survivingVirtualFileID)
	}

	var symlinkCount int
	if err := sqlDB.QueryRowContext(ctx, `select count(*) from symlink_publications where virtual_file_id = $1`, wantVirtualFileID).Scan(&symlinkCount); err != nil {
		t.Fatal(err)
	}
	if symlinkCount != 1 {
		t.Fatalf("expected the published symlink to survive untouched, found %d rows", symlinkCount)
	}

	var state string
	var qSelectedReleaseID sql.NullInt64
	if err := sqlDB.QueryRowContext(ctx, `select state, selected_release_id from queue_items where library_item_id = $1`, libID).
		Scan(&state, &qSelectedReleaseID); err != nil {
		t.Fatal(err)
	}
	if state != string(QueueAvailable) {
		t.Fatalf("expected queue_items to be restored to 'available' (not marked failed), got %q", state)
	}
	if !qSelectedReleaseID.Valid || qSelectedReleaseID.Int64 != wantSelectedReleaseID {
		t.Fatalf("expected queue_items.selected_release_id to still point at %d, got %+v", wantSelectedReleaseID, qSelectedReleaseID)
	}
}

// TestReplaceSearchCandidatesUpgradeSearchStagesBetterCandidate keeps the
// current published release active while a better upgrade candidate is fetched
// and verified. The queue pointer must switch only after publication succeeds.
func TestReplaceSearchCandidatesUpgradeSearchStagesBetterCandidate(t *testing.T) {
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

	libID, oldSelectedReleaseID, oldReleaseCandidateID, oldVirtualFileID := setupWorkingLibraryItem(t, ctx, sqlDB, "upgrade-found-better")
	defer sqlDB.ExecContext(ctx, `delete from library_items where id = $1`, libID)

	candidates := []SearchCandidateRecord{
		{Title: "Genuinely Better Release", Score: 900, Rejected: false},
	}
	selectedReleaseID, err := db.ReplaceSearchCandidates(ctx, libID, candidates, true)
	if err != nil {
		t.Fatal(err)
	}
	if selectedReleaseID == nil {
		t.Fatal("expected a new selection when a genuinely better candidate is found")
	}
	if *selectedReleaseID == oldSelectedReleaseID {
		t.Fatalf("expected a NEW staged selected_releases id, got the old one (%d)", oldSelectedReleaseID)
	}

	var oldStillExists bool
	if err := sqlDB.QueryRowContext(ctx, `select exists(select 1 from selected_releases where id = $1)`, oldSelectedReleaseID).Scan(&oldStillExists); err != nil {
		t.Fatal(err)
	}
	if !oldStillExists {
		t.Fatalf("expected the old selected_releases row %d to remain active while upgrade is staged", oldSelectedReleaseID)
	}
	var oldCandidateStillExists bool
	if err := sqlDB.QueryRowContext(ctx, `select exists(select 1 from release_candidates where id = $1)`, oldReleaseCandidateID).Scan(&oldCandidateStillExists); err != nil {
		t.Fatal(err)
	}
	if !oldCandidateStillExists {
		t.Fatalf("expected the old release_candidates row %d to remain until staged publish succeeds", oldReleaseCandidateID)
	}
	var oldVFStillExists bool
	if err := sqlDB.QueryRowContext(ctx, `select exists(select 1 from virtual_files where id = $1)`, oldVirtualFileID).Scan(&oldVFStillExists); err != nil {
		t.Fatal(err)
	}
	if !oldVFStillExists {
		t.Fatalf("expected the old virtual_files row %d to remain publishable while upgrade is staged", oldVirtualFileID)
	}

	var state string
	var available bool
	var qSelectedReleaseID int64
	if err := sqlDB.QueryRowContext(ctx, `
		select q.state, li.available, q.selected_release_id
		from queue_items q
		join library_items li on li.id = q.library_item_id
		where q.library_item_id = $1`, libID).Scan(&state, &available, &qSelectedReleaseID); err != nil {
		t.Fatal(err)
	}
	if state != string(QueueAvailable) {
		t.Fatalf("expected queue_items state to remain 'available' while upgrade is staged, got %q", state)
	}
	if !available {
		t.Fatal("expected library item to remain available while upgrade is staged")
	}
	if qSelectedReleaseID != oldSelectedReleaseID {
		t.Fatalf("expected queue_items.selected_release_id to remain on old release %d until publish succeeds, got %d", oldSelectedReleaseID, qSelectedReleaseID)
	}

	staged, err := db.GetSelectedReleaseSummary(ctx, *selectedReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	if !staged.StagedUpgrade {
		t.Fatal("expected the replacement selected release to be marked as a staged upgrade")
	}
}

// TestReplaceSearchCandidatesNonUpgradeSearchStillReplacesUnconditionally is a
// regression guard: a normal (non-upgrade) search -- e.g. the initial search
// for a newly-added item, or a backlog/failed-item retry -- must keep its
// existing unconditional delete-then-replace behavior. There is no "working
// content" to protect there, and this path must not accidentally start
// preserving stale candidates.
func TestReplaceSearchCandidatesNonUpgradeSearchStillReplacesUnconditionally(t *testing.T) {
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

	libID, _, _, _ := setupWorkingLibraryItem(t, ctx, sqlDB, "non-upgrade-replace")
	defer sqlDB.ExecContext(ctx, `delete from library_items where id = $1`, libID)

	// Even a WORSE-scored candidate must win here, because upgradeSearch=false
	// means "not an upgrade" gating never applied in the first place.
	candidates := []SearchCandidateRecord{
		{Title: "Fresh Candidate", Score: 1, Rejected: false},
	}
	selectedReleaseID, err := db.ReplaceSearchCandidates(ctx, libID, candidates, false)
	if err != nil {
		t.Fatal(err)
	}
	if selectedReleaseID == nil {
		t.Fatal("expected a selection for a non-upgrade search with a non-rejected candidate")
	}

	var count int
	if err := sqlDB.QueryRowContext(ctx, `select count(*) from selected_releases where library_item_id = $1`, libID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 selected_releases row, got %d", count)
	}
}

// TestReplaceSearchCandidatesBatchInsertPreservesPerRowArraysAndOrder guards
// the batched multi-row INSERT introduced to replace one round trip per
// candidate: explanations and compatibility_warnings are themselves arrays,
// one per release_candidates row, and a naive unnest($n::text[][]) parameter
// flattens every row's array together instead of keeping them separate. This
// asserts every candidate's own distinct arrays land on its own row, not
// merged or shifted onto a neighbor.
func TestReplaceSearchCandidatesBatchInsertPreservesPerRowArraysAndOrder(t *testing.T) {
	dsn := os.Getenv("DRAKKAR_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("DRAKKAR_TEST_DATABASE_URL not set")
	}
	sqlDB, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	// t.Cleanup, not defer, so this closes AFTER setupMissingLibraryItemWithCutoff's
	// own t.Cleanup-registered deletes run (cleanups fire in LIFO order, after the
	// test function's own defers) -- a bare defer here closes sqlDB first, silently
	// no-oping that cleanup's deletes and leaking rows into the next test run.
	t.Cleanup(func() { sqlDB.Close() })
	ctx := context.Background()
	db := &DB{SQL: sqlDB}

	libID, _ := setupMissingLibraryItemWithCutoff(t, ctx, sqlDB, "batch-insert-arrays", "1080p")

	candidates := []SearchCandidateRecord{
		{Title: "Candidate A", Score: 10, Resolution: "1080p", Rejected: true, RejectReason: "too small",
			Explanations: []string{"a-explain-1", "a-explain-2"}, CompatibilityWarnings: []string{"a-warn"}},
		{Title: "Candidate B", Score: 20, Resolution: "1080p",
			Explanations: []string{"b-explain"}, CompatibilityWarnings: nil},
		{Title: "Candidate C", Score: 1050, Resolution: "1080p",
			Explanations: nil, CompatibilityWarnings: []string{"c-warn-1", "c-warn-2", "c-warn-3"}},
	}
	selectedReleaseID, err := db.ReplaceSearchCandidates(ctx, libID, candidates, false)
	if err != nil {
		t.Fatal(err)
	}
	if selectedReleaseID == nil {
		t.Fatal("expected a selected release")
	}

	rows, err := sqlDB.QueryContext(ctx, `
		select title, explanations, compatibility_warnings
		from release_candidates
		where library_item_id = $1
		order by title`, libID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	got := map[string][2][]string{}
	for rows.Next() {
		var title string
		var explanations, compatWarnings []string
		if err := rows.Scan(&title, pgTextArrayScan(&explanations), pgTextArrayScan(&compatWarnings)); err != nil {
			t.Fatal(err)
		}
		got[title] = [2][]string{explanations, compatWarnings}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	wantExplanations := map[string][]string{
		"Candidate A": {"a-explain-1", "a-explain-2"},
		"Candidate B": {"b-explain"},
		"Candidate C": {},
	}
	wantCompatWarnings := map[string][]string{
		"Candidate A": {"a-warn"},
		"Candidate B": {},
		"Candidate C": {"c-warn-1", "c-warn-2", "c-warn-3"},
	}
	for title, want := range wantExplanations {
		gotRow, ok := got[title]
		if !ok {
			t.Fatalf("%s: no release_candidates row found", title)
		}
		if !stringSlicesEqual(gotRow[0], want) {
			t.Errorf("%s: explanations = %v, want %v", title, gotRow[0], want)
		}
		if !stringSlicesEqual(gotRow[1], wantCompatWarnings[title]) {
			t.Errorf("%s: compatibility_warnings = %v, want %v", title, gotRow[1], wantCompatWarnings[title])
		}
	}

	if got := selectedCandidateResolution(t, ctx, sqlDB, *selectedReleaseID); got != "1080p" {
		t.Fatalf("expected Candidate C (highest score, not rejected) to be selected, got resolution %q", got)
	}
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestReplaceSearchCandidatesUpgradeSearchIgnoresStaleDuplicateSelectedRelease
// guards a real production data-integrity gap found live (2026-07-19): 138
// library items currently carry a stale, orphaned second selected_releases
// row from before an earlier concurrent-selection race was fixed elsewhere
// (selected_releases has no unique constraint on library_item_id). The
// original version of the upgrade-search fix queried
// "select id, release_candidate_id from selected_releases where
// library_item_id = $1" with no ordering and no join to queue_items -- for
// any of those 138 items, Postgres could return either row nondeterministically,
// so an upgrade search that found nothing better could silently overwrite
// queue_items.selected_release_id to point at the WRONG (stale, orphaned)
// release instead of the one actually being served, breaking playback. The
// query must always resolve to whichever row queue_items.selected_release_id
// actually points to -- the single source of truth for which selection is
// genuinely active -- matching GetLatestSelectedReleaseSummaryByLibraryItem's
// own join pattern.
func TestReplaceSearchCandidatesUpgradeSearchIgnoresStaleDuplicateSelectedRelease(t *testing.T) {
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

	// Insert the STALE, orphaned selected_releases row FIRST -- matching the
	// actual production sequence (an old duplicate-selection race left an
	// earlier row behind, then a later, correct selection created the real
	// active one) -- so this test discriminates against a naive "no ORDER
	// BY, no join" query the same way Postgres's default (unordered, often
	// insertion-order-following) scan did live: without the queue_items join,
	// this stale row -- not the active one -- is what such a query returns.
	title := "upgrade-stale-duplicate"
	var libID int64
	if err := sqlDB.QueryRowContext(ctx, `
		insert into library_items (media_type, title, available)
		values ('movie', $1, true)
		returning id`, title).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	defer sqlDB.ExecContext(ctx, `delete from library_items where id = $1`, libID)
	if _, err := sqlDB.ExecContext(ctx, `
		insert into queue_items (library_item_id, state, idempotency_key)
		values ($1, 'available', $2)`, libID, title,
	); err != nil {
		t.Fatal(err)
	}

	var staleReleaseCandidateID, staleSelectedReleaseID int64
	if err := sqlDB.QueryRowContext(ctx, `
		insert into release_candidates (library_item_id, title, score, selected)
		values ($1, 'Stale Orphaned Release', 300, false)
		returning id`, libID).Scan(&staleReleaseCandidateID); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.QueryRowContext(ctx, `
		insert into selected_releases (library_item_id, release_candidate_id)
		values ($1, $2)
		returning id`, libID, staleReleaseCandidateID).Scan(&staleSelectedReleaseID); err != nil {
		t.Fatal(err)
	}

	// Now the ACTIVE release, created after the stale one, matching
	// production's actual row order.
	var activeReleaseCandidateID int64
	if err := sqlDB.QueryRowContext(ctx, `
		insert into release_candidates (library_item_id, title, score, selected)
		values ($1, 'Existing Working Release', 500, true)
		returning id`, libID).Scan(&activeReleaseCandidateID); err != nil {
		t.Fatal(err)
	}
	var activeSelectedReleaseID int64
	if err := sqlDB.QueryRowContext(ctx, `
		insert into selected_releases (library_item_id, release_candidate_id)
		values ($1, $2)
		returning id`, libID, activeReleaseCandidateID).Scan(&activeSelectedReleaseID); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.ExecContext(ctx, `
		update queue_items set selected_release_id = $2 where library_item_id = $1`,
		libID, activeSelectedReleaseID,
	); err != nil {
		t.Fatal(err)
	}
	var activeVirtualFileID int64
	if err := sqlDB.QueryRowContext(ctx, `
		insert into virtual_files (selected_release_id, path, file_name, size_bytes, reader_kind)
		values ($1, $2, 'movie.mkv', 1000, 'direct_nzb')
		returning id`, activeSelectedReleaseID, "releases/"+title+"/movie.mkv").Scan(&activeVirtualFileID); err != nil {
		t.Fatal(err)
	}

	// Upgrade search finds nothing better -- must preserve the ACTIVE
	// selection (the one queue_items points to), not the stale duplicate.
	candidates := []SearchCandidateRecord{
		{Title: "Not Actually Better", Score: 300, Rejected: true, RejectReason: "not_an_upgrade"},
	}
	selectedReleaseID, err := db.ReplaceSearchCandidates(ctx, libID, candidates, true)
	if err != nil {
		t.Fatal(err)
	}
	if selectedReleaseID != nil {
		t.Fatalf("expected no new selection, got %d", *selectedReleaseID)
	}

	var qState string
	var qSelectedReleaseID sql.NullInt64
	if err := sqlDB.QueryRowContext(ctx, `select state, selected_release_id from queue_items where library_item_id = $1`, libID).
		Scan(&qState, &qSelectedReleaseID); err != nil {
		t.Fatal(err)
	}
	if !qSelectedReleaseID.Valid || qSelectedReleaseID.Int64 != activeSelectedReleaseID {
		t.Fatalf("expected queue_items.selected_release_id to still be the ACTIVE row %d (the one it pointed to before the search), got %+v -- the stale duplicate (%d) must never be preferred",
			activeSelectedReleaseID, qSelectedReleaseID, staleSelectedReleaseID)
	}

	// The active release's own row, candidate, virtual_files, and symlink
	// must all survive untouched.
	var survivingReleaseCandidateID int64
	if err := sqlDB.QueryRowContext(ctx, `select release_candidate_id from selected_releases where id = $1`, activeSelectedReleaseID).
		Scan(&survivingReleaseCandidateID); err != nil {
		t.Fatalf("expected the active selected_releases row to survive: %v", err)
	}
	if survivingReleaseCandidateID != activeReleaseCandidateID {
		t.Fatalf("expected active release_candidate_id %d unchanged, got %d", activeReleaseCandidateID, survivingReleaseCandidateID)
	}
	var vfCount int
	if err := sqlDB.QueryRowContext(ctx, `select count(*) from virtual_files where id = $1`, activeVirtualFileID).Scan(&vfCount); err != nil {
		t.Fatal(err)
	}
	if vfCount != 1 {
		t.Fatalf("expected the active release's virtual_files row to survive, found %d", vfCount)
	}
}

// TestReplaceSearchCandidatesRejectsCandidateNotBeatingFreshExistingScore
// guards the race found in the 2026-07-19 audit: applyUpgradeMinimums (the
// Go-side "must be a genuine upgrade" gate) snapshots the current release's
// score once, well before any Hydra network I/O -- which can take seconds.
// In that window, a concurrent manual SelectReleaseCandidate (unguarded by
// searchInflight) can install a better release than the stale snapshot ever
// saw; a fresh Hydra candidate that only beat the STALE score could then
// silently downgrade the user's just-made pick. ReplaceSearchCandidates must
// independently re-check the candidate's score against the row it actually
// has locked at commit time, not just trust the caller's earlier gating.
func TestReplaceSearchCandidatesRejectsCandidateNotBeatingFreshExistingScore(t *testing.T) {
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

	libID, activeSelectedReleaseID, activeReleaseCandidateID, _ := setupWorkingLibraryItem(t, ctx, sqlDB, "upgrade-race-fresh-score")
	defer sqlDB.ExecContext(ctx, `delete from library_items where id = $1`, libID)

	// Simulate a concurrent manual pick installing a better release AFTER
	// the caller's applyUpgradeMinimums snapshot was taken (score 500) but
	// BEFORE this ReplaceSearchCandidates call commits.
	if _, err := sqlDB.ExecContext(ctx, `update release_candidates set score = 950 where id = $1`, activeReleaseCandidateID); err != nil {
		t.Fatal(err)
	}

	// This candidate (score 700) would have passed the caller's stale gate
	// (700 > the snapshot's 500) and arrives here NOT rejected -- exactly
	// what a real race would produce.
	candidates := []SearchCandidateRecord{
		{Title: "Passed Stale Gate But Not Actually Better", Score: 700, Rejected: false},
	}
	selectedReleaseID, err := db.ReplaceSearchCandidates(ctx, libID, candidates, true)
	if err != nil {
		t.Fatal(err)
	}
	if selectedReleaseID != nil {
		t.Fatalf("expected the candidate to be rejected by the fresh re-check (700 does not beat the actual current score 950), got selected release %d", *selectedReleaseID)
	}

	var qSelectedReleaseID sql.NullInt64
	if err := sqlDB.QueryRowContext(ctx, `select selected_release_id from queue_items where library_item_id = $1`, libID).Scan(&qSelectedReleaseID); err != nil {
		t.Fatal(err)
	}
	if !qSelectedReleaseID.Valid || qSelectedReleaseID.Int64 != activeSelectedReleaseID {
		t.Fatalf("expected the concurrently-installed better release %d to survive untouched, got %+v", activeSelectedReleaseID, qSelectedReleaseID)
	}
}

func TestFailSelectedReleaseKeepsCurrentReleaseWhenStagedUpgradeFails(t *testing.T) {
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

	libID, activeSelectedReleaseID, _, activeVirtualFileID := setupWorkingLibraryItem(t, ctx, sqlDB, "upgrade-staged-fails")
	defer sqlDB.ExecContext(ctx, `delete from library_items where id = $1`, libID)

	var stagedCandidateID int64
	if err := sqlDB.QueryRowContext(ctx, `
		insert into release_candidates (library_item_id, title, score, selected, external_url)
		values ($1, 'Broken 2160p Upgrade', 900, true, 'https://example.invalid/broken.nzb')
		returning id`, libID,
	).Scan(&stagedCandidateID); err != nil {
		t.Fatal(err)
	}
	var stagedSelectedReleaseID int64
	if err := sqlDB.QueryRowContext(ctx, `
		insert into selected_releases (library_item_id, release_candidate_id)
		values ($1, $2)
		returning id`, libID, stagedCandidateID,
	).Scan(&stagedSelectedReleaseID); err != nil {
		t.Fatal(err)
	}

	next, err := db.FailSelectedReleaseAndPromoteNext(ctx, stagedSelectedReleaseID, "early preflight: article missing")
	if err != nil {
		t.Fatal(err)
	}
	if next != nil {
		t.Fatalf("expected staged upgrade failure not to promote over the active release, got %+v", next)
	}

	var state string
	var qSelectedReleaseID int64
	if err := sqlDB.QueryRowContext(ctx, `
		select state, selected_release_id
		from queue_items
		where library_item_id = $1`, libID,
	).Scan(&state, &qSelectedReleaseID); err != nil {
		t.Fatal(err)
	}
	if state != string(QueueAvailable) || qSelectedReleaseID != activeSelectedReleaseID {
		t.Fatalf("expected active release %d to remain available, got state=%q selected=%d", activeSelectedReleaseID, state, qSelectedReleaseID)
	}

	var activeVFStillExists bool
	if err := sqlDB.QueryRowContext(ctx, `select exists(select 1 from virtual_files where id = $1)`, activeVirtualFileID).Scan(&activeVFStillExists); err != nil {
		t.Fatal(err)
	}
	if !activeVFStillExists {
		t.Fatalf("expected active virtual file %d to survive failed staged upgrade", activeVirtualFileID)
	}

	var stagedStillExists bool
	if err := sqlDB.QueryRowContext(ctx, `select exists(select 1 from selected_releases where id = $1)`, stagedSelectedReleaseID).Scan(&stagedStillExists); err != nil {
		t.Fatal(err)
	}
	if stagedStillExists {
		t.Fatalf("expected failed staged selected release %d to be removed", stagedSelectedReleaseID)
	}
}
