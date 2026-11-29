package stream

import (
	"context"
	"sync"
	"testing"
)

type recordingPriorityFetcher struct {
	mu  sync.Mutex
	got []SegmentRange
}

func (f *recordingPriorityFetcher) FetchRange(ctx context.Context, seg SegmentRange) ([]byte, error) {
	return f.FetchRangePriority(ctx, seg, PriorityReadAhead)
}

func (f *recordingPriorityFetcher) FetchRangePriority(_ context.Context, seg SegmentRange, _ FetchPriority) ([]byte, error) {
	f.mu.Lock()
	f.got = append(f.got, seg)
	f.mu.Unlock()
	return make([]byte, seg.RangeEnd-seg.RangeStart), nil
}

// Two RAR volumes, each a 100-byte header followed by entry data in 1000-byte
// decoded segments. Span Start/End are cumulative across volumes (as
// buildStoredRarSpans produces); DecodedStart is per volume.
func multiVolumeStoredRarSpans() []SegmentSpan {
	return []SegmentSpan{
		// volume 1: segment 0 holds entry bytes [0,900) at decoded [100,1000)
		{SegmentID: 0, MessageID: "v1s0", Start: 0, End: 900, DecodedStart: 0, SegmentByteStart: 100},
		{SegmentID: 1, MessageID: "v1s1", Start: 900, End: 1900, DecodedStart: 1000, SegmentByteStart: 0},
		// volume 2 restarts decoded offsets at 0
		{SegmentID: 2, MessageID: "v2s0", Start: 1900, End: 2800, DecodedStart: 0, SegmentByteStart: 100},
		{SegmentID: 3, MessageID: "v2s1", Start: 2800, End: 3800, DecodedStart: 1000, SegmentByteStart: 0},
	}
}

func TestStoredRarReadAheadTranslatesToPerVolumeDecodedSpace(t *testing.T) {
	spans := multiVolumeStoredRarSpans()
	ranges, err := resolveRange(spans, 2000, 1500, 0)
	if err != nil {
		t.Fatal(err)
	}
	inner := &recordingPriorityFetcher{}
	f := storedRarReadAheadFetcher{inner: inner}
	for _, r := range ranges {
		if _, err := f.FetchRangePriority(context.Background(), r, PriorityReadAhead); err != nil {
			t.Fatal(err)
		}
	}
	want := []SegmentRange{
		// VF 2000 is 100 bytes into volume 2's first span -> decoded 100+100
		{MessageID: "v2s0", RangeStart: 200, RangeEnd: 1000, SegmentStart: 0, SegmentEnd: 1000},
		{MessageID: "v2s1", RangeStart: 1000, RangeEnd: 1700, SegmentStart: 1000, SegmentEnd: 2000},
	}
	if len(inner.got) != len(want) {
		t.Fatalf("got %d fetches, want %d: %+v", len(inner.got), len(want), inner.got)
	}
	for i, w := range want {
		g := inner.got[i]
		if g.MessageID != w.MessageID || g.RangeStart != w.RangeStart || g.RangeEnd != w.RangeEnd ||
			g.SegmentStart != w.SegmentStart || g.SegmentEnd != w.SegmentEnd {
			t.Errorf("fetch %d = %+v, want %+v", i, g, w)
		}
	}
}

// The read-ahead translation must agree byte-for-byte with what ReadAt
// requests for the same VF offset.
func TestStoredRarReadAheadMatchesReadAtMapping(t *testing.T) {
	spans := multiVolumeStoredRarSpans()
	for _, off := range []int64{0, 50, 899, 900, 1899, 1900, 2799, 2800, 3799} {
		ranges, err := resolveRange(spans, off, 1, 1)
		if err != nil {
			t.Fatal(err)
		}
		got := translateStoredRarReadAheadRange(ranges[0])
		span, err := findStoredRarSpan(spans, off)
		if err != nil {
			t.Fatal(err)
		}
		wantStart := span.DecodedStart + span.SegmentByteStart + (off - span.Start)
		wantSegEnd := span.DecodedStart + (span.End - span.Start) + span.SegmentByteStart
		if got.RangeStart != wantStart || got.RangeEnd != wantStart+1 || got.SegmentStart != span.DecodedStart || got.SegmentEnd != wantSegEnd {
			t.Errorf("offset %d: got %+v, want start=%d segStart=%d segEnd=%d", off, got, wantStart, span.DecodedStart, wantSegEnd)
		}
	}
}
