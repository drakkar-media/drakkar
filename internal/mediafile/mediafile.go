// Package mediafile is the single place that decides whether a file name is
// a playable video and whether it is a sample/proof clip. Import, archive
// inspection, health checks and publishing used to keep their own lists
// (and disagreed: .ts or .m4v were published by one path but never
// selected by another).
package mediafile

import (
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// videoExtensions are the containers Drakkar serves for playback.
var videoExtensions = map[string]bool{
	".mkv": true, ".mp4": true, ".avi": true, ".m4v": true, ".mov": true,
	".webm": true, ".ts": true, ".m2ts": true, ".mts": true, ".wmv": true,
	".mpg": true, ".mpeg": true,
}

// VideoExtensions lists the supported extensions (lower case, with dot).
func VideoExtensions() []string {
	out := make([]string, 0, len(videoExtensions))
	for ext := range videoExtensions {
		out = append(out, ext)
	}
	return out
}

// IsVideo reports whether name has a supported video extension.
func IsVideo(name string) bool {
	return videoExtensions[strings.ToLower(filepath.Ext(strings.TrimSpace(name)))]
}

// sampleToken matches "sample" or "proof" as a separate word anywhere in
// the base name ("Movie-sample-720p.mkv", "proof.mkv", "Show.S01E01.Sample.mkv").
var sampleToken = regexp.MustCompile(`(?i)(^|[^a-z0-9])(sample|proof)([^a-z0-9]|$)`)

// SampleMaxBytes: anything larger is a real feature even if its name
// contains the word (a title with "Sample" in it, a "proof" episode).
const SampleMaxBytes = 200 << 20

// IsSample reports whether name looks like a sample or proof clip. A size
// above SampleMaxBytes is never a sample; pass 0 when the size is unknown.
func IsSample(name string, sizeBytes int64) bool {
	if sizeBytes > SampleMaxBytes {
		return false
	}
	base := strings.TrimSuffix(filepath.Base(name), filepath.Ext(name))
	return sampleToken.MatchString(base)
}

// SampleSQLPattern is a Postgres regex (for lower(file_name) ~ ...) that
// matches sample/proof video files the same way IsSample does by name.
func SampleSQLPattern() string {
	exts := make([]string, 0, len(videoExtensions))
	for _, e := range VideoExtensions() {
		exts = append(exts, strings.TrimPrefix(e, "."))
	}
	sort.Strings(exts)
	return `(^|[^a-z0-9])(sample|proof)([^a-z0-9][^/]*)?\.(` + strings.Join(exts, "|") + `)$`
}
