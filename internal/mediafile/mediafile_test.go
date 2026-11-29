package mediafile

import (
	"regexp"
	"strings"
	"testing"
)

func TestIsVideo(t *testing.T) {
	for _, n := range []string{"a.mkv", "A.MP4", "b.m2ts", "c.ts", "d.webm", "e.m4v"} {
		if !IsVideo(n) {
			t.Errorf("%s should be video", n)
		}
	}
	for _, n := range []string{"a.nfo", "a.srt", "a.rar", "a.sfv", "mkv"} {
		if IsVideo(n) {
			t.Errorf("%s should not be video", n)
		}
	}
}

func TestIsSample(t *testing.T) {
	small := int64(50 << 20)
	for _, n := range []string{"sample.mkv", "Movie-sample.mkv", "Movie.Sample.mkv", "movie-sample-720p.mkv", "proof.mkv", "Show.S01E01.proof.mp4"} {
		if !IsSample(n, small) {
			t.Errorf("%s should be a sample", n)
		}
	}
	for _, n := range []string{"Movie.mkv", "Samples.Of.Life.mkv", "Waterproof.2024.mkv"} {
		if IsSample(n, small) {
			t.Errorf("%s should not be a sample", n)
		}
	}
	if IsSample("Free.Sample.2024.1080p.mkv", 4<<30) {
		t.Error("a 4 GB file is never a sample")
	}
}

func TestSampleSQLPatternMatchesIsSampleNames(t *testing.T) {
	re := regexp.MustCompile(SampleSQLPattern())
	for _, n := range []string{"sample.mkv", "movie-sample.mp4", "movie.sample.m2ts", "proof.ts"} {
		if !re.MatchString(strings.ToLower(n)) {
			t.Errorf("SQL pattern misses %s", n)
		}
	}
	for _, n := range []string{"movie.mkv", "waterproof.mkv", "sample.nfo"} {
		if re.MatchString(n) {
			t.Errorf("SQL pattern wrongly matches %s", n)
		}
	}
}
