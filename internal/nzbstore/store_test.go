package nzbstore

import (
	"github.com/klauspost/compress/zstd"
	"math/rand"
	"reflect"
	"strconv"
	"testing"
)

func randomStore(rng *rand.Rand) *Store {
	s := &Store{}
	for i := 0; i < rng.Intn(3); i++ {
		s.Head = append(s.Head, Meta{Type: []string{"password", "name", "category"}[rng.Intn(3)], Value: "v" + strconv.Itoa(rng.Intn(1000))})
	}
	groups := []string{"alt.binaries.a", "alt.binaries.b", "a.b.ünïcode"}
	for i := 0; i < rng.Intn(6); i++ {
		f := File{Subject: "subj \"" + strconv.Itoa(i) + "\" <&> é", Poster: "p@x", Date: rng.Int63n(2e9) - 1e9}
		for j := 0; j < rng.Intn(3); j++ {
			f.Groups = append(f.Groups, groups[rng.Intn(len(groups))])
		}
		n := rng.Intn(50)
		size := int64(rng.Intn(800000))
		for j := 0; j < n; j++ {
			num := j + 1
			if rng.Intn(10) == 0 { // gaps, duplicates, odd order
				num = rng.Intn(n+3) - 1
			}
			b := size
			if j == n-1 || rng.Intn(20) == 0 {
				b = int64(rng.Intn(800000))
			}
			f.Segments = append(f.Segments, Segment{Number: num, Bytes: b, ID: strconv.FormatInt(rng.Int63(), 36) + "@ngPost.com"})
		}
		s.Files = append(s.Files, f)
	}
	return s
}

func normalize(s *Store) *Store {
	// Decode returns empty (not nil) slices where Encode saw nil; compare
	// values, not nil-ness.
	out := &Store{}
	out.Head = append([]Meta{}, s.Head...)
	for _, f := range s.Files {
		nf := f
		nf.Groups = append([]string{}, f.Groups...)
		nf.Segments = append([]Segment{}, f.Segments...)
		out.Files = append(out.Files, nf)
	}
	if out.Files == nil {
		out.Files = []File{}
	}
	return out
}

func TestRoundTripProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 500; i++ {
		in := randomStore(rng)
		blob, err := Encode(in)
		if err != nil {
			t.Fatal(err)
		}
		out, err := Decode(blob)
		if err != nil {
			t.Fatalf("seed %d: decode: %v", i, err)
		}
		if !reflect.DeepEqual(normalize(in), normalize(out)) {
			t.Fatalf("seed %d: round trip mismatch\nin  %+v\nout %+v", i, in, out)
		}
	}
}

func TestDecodeRejectsCorruptInput(t *testing.T) {
	blob, _ := Encode(randomStore(rand.New(rand.NewSource(7))))
	for _, bad := range [][]byte{nil, []byte("DKNZ"), []byte("XXXX\x01abc"), append([]byte("DKNZ\x02"), blob[5:]...), blob[:len(blob)-3]} {
		if _, err := Decode(bad); err == nil {
			t.Fatalf("expected an error for %q", bad[:min(len(bad), 8)])
		}
	}
}

func FuzzDecode(f *testing.F) {
	blob, _ := Encode(randomStore(rand.New(rand.NewSource(3))))
	f.Add(blob)
	f.Add([]byte("DKNZ\x01"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = Decode(data) // must never panic
	})
}

// FuzzDecodePayload feeds arbitrary bytes through a valid zstd frame, so
// the fuzzer exercises the column parser itself instead of zstd's checks.
func FuzzDecodePayload(f *testing.F) {
	_, dec := codecs()
	enc, _ := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
	blob, _ := Encode(randomStore(rand.New(rand.NewSource(5))))
	payload, _ := dec.DecodeAll(blob[headerLen:], nil)
	f.Add(payload)
	f.Fuzz(func(t *testing.T, payload []byte) {
		data := append([]byte{'D', 'K', 'N', 'Z', version1}, enc.EncodeAll(payload, nil)...)
		s, err := Decode(data)
		if err == nil && s.SegmentCount() < 0 {
			t.Fatal("impossible")
		}
	})
}

func BenchmarkDecode(b *testing.B) {
	blob, _ := Encode(randomStore(rand.New(rand.NewSource(5))))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Decode(blob); err != nil {
			b.Fatal(err)
		}
	}
}
