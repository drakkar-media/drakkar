package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/drakkar-media/drakkar/internal/database"
	"github.com/drakkar-media/drakkar/internal/hydra"
)

func TestDetectResolutionUHDTokens(t *testing.T) {
	cases := map[string]string{
		"movie.2024.uhd.bluray.hdr.x265-grp":  "2160p",
		"movie.2024.4k.hdr.web-dl.ddp5.1-grp": "2160p",
		"movie.2024.1080p.4k.remaster.x264":   "1080p",
		"show.s01e01.720p.web.h264":           "720p",
		"movie.2024.web-dl.x264-uhdgroupname": "",
		"movie.2024.web-dl.x264-k4king":       "",
	}
	for title, want := range cases {
		if got := detectResolution(title); got != want {
			t.Errorf("detectResolution(%q) = %q, want %q", title, got, want)
		}
	}
}

func TestDetectSourceIgnoresCamTokensInsideWords(t *testing.T) {
	cases := map[string]string{
		"ghosts.us.s05e01.1080p.web.h264-grp": "",
		"watch.dogs.2024.1080p.web.h264":      "",
		"movie.2024.ts.x264-grp":              "ts",
		"movie.2024.hdcam.x264":               "hdcam",
		"show.s01e01.1080p.web-dl.h264":       "web-dl",
	}
	for title, want := range cases {
		if got := detectSource(title); got != want {
			t.Errorf("detectSource(%q) = %q, want %q", title, got, want)
		}
	}
}

// Manual search must score against a real quality profile: a selected
// profile wins over the default, the default is used otherwise, and results
// the profile rejects are returned flagged instead of scored as normal.
func TestManualSearchScoresAgainstSelectedProfile(t *testing.T) {
	uhd := database.QualityProfile{ID: 7, Name: "4K", Resolutions: []string{"2160p"}, RejectCam: true}
	hd := database.QualityProfile{ID: 3, Name: "HD", Resolutions: []string{"2160p", "1080p", "720p"}, RejectCam: true}
	results := []hydra.SearchResult{
		{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/1080", Indexer: "hydra", SizeBytes: 4 << 30, PublishedAt: time.Now()},
		{Title: "Dune.2021.UHD.BluRay.HDR.x265-GRP", Link: "http://example/uhd", Indexer: "hydra", SizeBytes: 30 << 30, PublishedAt: time.Now()},
	}
	newSvc := func() *Service {
		return NewService(&repoStub{profiles: []database.QualityProfile{uhd, hd}, defaultProfile: hd}, seerrStub{}, hydraStub{
			seqByQuery: map[string][]hydraReply{"dune": {{results: results}, {results: results}}},
		})
	}

	byURL := func(res ManualSearchResult) map[string]ManualSearchItem {
		out := map[string]ManualSearchItem{}
		for _, it := range res.Items {
			out[it.ExternalURL] = it
		}
		return out
	}

	res, err := newSvc().ManualSearch(context.Background(), "dune", ManualSearchOptions{ProfileID: 7})
	if err != nil {
		t.Fatal(err)
	}
	if res.ProfileName != "4K" {
		t.Fatalf("profile = %q, want 4K", res.ProfileName)
	}
	items := byURL(res)
	if items["http://example/uhd"].Resolution != "2160p" || items["http://example/uhd"].Rejected {
		t.Fatalf("UHD result should parse as 2160p and be accepted: %+v", items["http://example/uhd"])
	}
	if !items["http://example/1080"].Rejected || items["http://example/1080"].RejectReason == "" {
		t.Fatalf("1080p result must be flagged rejected by a 2160p-only profile: %+v", items["http://example/1080"])
	}

	res, err = newSvc().ManualSearch(context.Background(), "dune", ManualSearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.ProfileName != "HD" {
		t.Fatalf("default profile = %q, want HD", res.ProfileName)
	}
	items = byURL(res)
	if items["http://example/1080"].Rejected || items["http://example/uhd"].Score <= items["http://example/1080"].Score {
		t.Fatalf("default HD profile should accept both and rank 2160p first: %+v", items)
	}
}

func TestIndexerReliabilityAdjustment(t *testing.T) {
	cases := []struct {
		st   database.IndexerStat
		want int
	}{
		{database.IndexerStat{Grabs: 5, SuccessRate: 0.1}, 0},   // too few grabs to judge
		{database.IndexerStat{Grabs: 50, SuccessRate: 0.95}, 0}, // reliable
		{database.IndexerStat{Grabs: 50, SuccessRate: 0.5}, -70},
		{database.IndexerStat{Grabs: 50, SuccessRate: 0.0}, -100},
	}
	for _, c := range cases {
		if got := indexerReliabilityAdjustment(c.st); got != c.want {
			t.Errorf("%+v: got %d want %d", c.st, got, c.want)
		}
	}
}
