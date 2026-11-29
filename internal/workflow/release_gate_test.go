package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/drakkar-media/drakkar/internal/database"
	"github.com/drakkar-media/drakkar/internal/hydra"
	"github.com/drakkar-media/drakkar/internal/ranking"
)

func TestNotYetReleased(t *testing.T) {
	now := time.Date(2026, 11, 3, 18, 0, 0, 0, time.UTC)
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	cases := []struct {
		name  string
		input database.LibrarySearchInput
		want  bool
	}{
		{"unaired episode", database.LibrarySearchInput{MediaType: "episode", ShowTitle: "S", ReleaseDate: day(2027, 1, 7)}, true},
		{"aired episode", database.LibrarySearchInput{MediaType: "episode", ShowTitle: "S", ReleaseDate: day(2026, 10, 1)}, false},
		{"aired today, still in grace", database.LibrarySearchInput{MediaType: "episode", ShowTitle: "S", ReleaseDate: day(2026, 11, 3)}, true},
		{"unknown date", database.LibrarySearchInput{MediaType: "episode", ShowTitle: "S"}, false},
		{"future monitoring opts in", database.LibrarySearchInput{MediaType: "episode", ShowTitle: "S", ReleaseDate: day(2027, 1, 7), MonitoringMode: "future"}, false},
		{"unreleased movie", database.LibrarySearchInput{MediaType: "movie", ReleaseDate: day(2027, 3, 1), MonitoringMode: "future"}, true},
	}
	for _, tc := range cases {
		if got := notYetReleased(tc.input, 12, now); got != tc.want {
			t.Errorf("%s: notYetReleased = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSearchRequirementsRejectReleasesPostedLongBeforeAirDate(t *testing.T) {
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	// Season-pack search (episode 0) for a revival whose season starts 2027-01-07.
	input := database.LibrarySearchInput{
		MediaType: "episode", ShowTitle: "Revival Show", ShowYear: 2027, SeasonNumber: 1,
		SeasonFirstAirDate: day(2027, 1, 7),
	}
	req := searchRequirements(input)
	old := ranking.Candidate{Title: "Revival.Show.S01.1080p.WEB-DL.H.264-GRP", UploadedAt: day(2026, 8, 18)}
	if res := ranking.Score(old, req); !res.Rejected || res.RejectReason != "posted_before_release" {
		t.Fatalf("pack posted months before the season aired: rejected=%v reason=%q", res.Rejected, res.RejectReason)
	}
	early := ranking.Candidate{Title: "Revival.Show.S01.1080p.WEB-DL.H.264-GRP", UploadedAt: day(2026, 12, 1)}
	if res := ranking.Score(early, req); res.RejectReason == "posted_before_release" {
		t.Fatalf("an early (regional) release within the margin must not be rejected as posted_before_release")
	}
	// Movie: a webrip months ahead of TMDB's date (regional release) is fine,
	// one years ahead is not.
	movie := database.LibrarySearchInput{MediaType: "movie", Title: "Some Film", MovieYear: 2026, ReleaseDate: day(2026, 7, 9)}
	mreq := searchRequirements(movie)
	if res := ranking.Score(ranking.Candidate{Title: "Some.Film.2026.1080p.WEBRip.x264-GRP", UploadedAt: day(2026, 4, 10)}, mreq); res.RejectReason == "posted_before_release" {
		t.Fatalf("movie webrip 90 days early must be accepted")
	}
	if res := ranking.Score(ranking.Candidate{Title: "Some.Film.2026.1080p.WEBRip.x264-GRP", UploadedAt: day(2024, 4, 10)}, mreq); res.RejectReason != "posted_before_release" {
		t.Fatalf("movie upload two years before release must be rejected, got %q", res.RejectReason)
	}
}

func TestSearchLibrarySkipsUnreleasedEpisodeUnlessForced(t *testing.T) {
	newRepo := func() *repoStub {
		return &repoStub{searchInput: database.LibrarySearchInput{
			LibraryItemID: 42, MediaType: "episode", Title: "Revival S01E01",
			ShowTitle: "Revival", ShowYear: 2027, SeasonNumber: 1, EpisodeNumber: 1,
			ReleaseDate: time.Now().AddDate(0, 2, 0),
		}}
	}
	results := []hydra.SearchResult{{Title: "Revival.S01E01.1080p.WEB-DL", Link: "http://example/x", Indexer: "hydra", SizeBytes: 1200, PublishedAt: time.Now()}}

	repo := newRepo()
	service := NewService(repo, seerrStub{}, hydraStub{results: results})
	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if result.SelectedReleaseID != nil || len(repo.searchApplied) != 0 {
		t.Fatalf("automatic search of an unaired episode must not search or select: %+v / %d candidates", result, len(repo.searchApplied))
	}

	repo = newRepo()
	service = NewService(repo, seerrStub{}, hydraStub{results: results})
	if _, err := service.SearchLibrary(WithForceSearch(context.Background()), 42); err != nil {
		t.Fatal(err)
	}
	if len(repo.searchApplied) == 0 {
		t.Fatalf("a user-forced search must still query the indexers")
	}
}
