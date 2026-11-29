package database

import (
	"context"
	"testing"

	"github.com/drakkar-media/drakkar/internal/stream"
)

// perVolumeFetcher serves decoded bytes for two volumes whose yEnc offsets
// each start at 0, and rejects any request not expressed in that per-volume
// space (mirroring the NNTP fetcher's position sanity check).
type perVolumeFetcher struct {
	t       *testing.T
	volumes map[string][]byte // messageID -> that segment's decoded bytes
	starts  map[string]int64  // messageID -> per-volume decoded start
}

func (f perVolumeFetcher) FetchRange(ctx context.Context, seg stream.SegmentRange) ([]byte, error) {
	b, _, err := f.FetchRangeInfo(ctx, seg)
	return b, err
}

func (f perVolumeFetcher) FetchRangeInfo(_ context.Context, seg stream.SegmentRange) ([]byte, stream.SegmentSpan, error) {
	data := f.volumes[seg.MessageID]
	start := f.starts[seg.MessageID]
	if seg.SegmentStart != start {
		f.t.Errorf("%s: SegmentStart=%d, want per-volume %d", seg.MessageID, seg.SegmentStart, start)
	}
	lo, hi := seg.RangeStart-start, seg.RangeEnd-start
	if lo < 0 || hi > int64(len(data)) || lo > hi {
		f.t.Fatalf("%s: range [%d,%d) outside segment [%d,%d)", seg.MessageID, seg.RangeStart, seg.RangeEnd, start, start+int64(len(data)))
	}
	return append([]byte(nil), data[lo:hi]...), stream.SegmentSpan{MessageID: seg.MessageID, Start: start, End: start + int64(len(data))}, nil
}

func TestBuildImportedArchiveReaderUsesPerVolumeOffsets(t *testing.T) {
	mk := func(c byte, n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = c + byte(i%7)
		}
		return b
	}
	v1a, v1b, v2a, v2b := mk('a', 10), mk('h', 6), mk('o', 10), mk('v', 4)
	fetcher := perVolumeFetcher{t: t,
		volumes: map[string][]byte{"1a": v1a, "1b": v1b, "2a": v2a, "2b": v2b},
		starts:  map[string]int64{"1a": 0, "1b": 10, "2a": 0, "2b": 10},
	}
	files := map[string]ImportedNZBFile{
		"x.7z.001": {FileSizeBytes: 16, Segments: []ImportedNZBSegment{
			{MessageID: "1a", DecodedStartOffset: 0, DecodedEndOffset: 10},
			{MessageID: "1b", DecodedStartOffset: 10, DecodedEndOffset: 16}}},
		"x.7z.002": {FileSizeBytes: 14, Segments: []ImportedNZBSegment{
			{MessageID: "2a", DecodedStartOffset: 0, DecodedEndOffset: 10},
			{MessageID: "2b", DecodedStartOffset: 10, DecodedEndOffset: 14}}},
	}
	volumes := []ImportedArchiveVolume{{Path: "x.7z.001", VolumeIndex: 0}, {Path: "x.7z.002", VolumeIndex: 1}}
	r, _, total, err := buildImportedArchiveReader(context.Background(), volumes, files, fetcher)
	if err != nil {
		t.Fatal(err)
	}
	if total != 30 {
		t.Fatalf("total=%d, want 30", total)
	}
	got := make([]byte, 30)
	if _, err := r.ReadAt(got, 0); err != nil {
		t.Fatal(err)
	}
	want := append(append(append(append([]byte{}, v1a...), v1b...), v2a...), v2b...)
	if string(got) != string(want) {
		t.Fatalf("concatenated read mismatch:\n got %q\nwant %q", got, want)
	}
}
