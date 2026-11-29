// Package nzbstore holds a release's complete NZB (head metadata, files,
// groups and every segment's number, encoded size and message-ID) in one
// compact, zstd-compressed binary blob.
//
// It replaces keeping the same data twice: once as compressed NZB XML and
// once more as a per-file message-ID array. The blob is the source of truth;
// an NZB document can be rebuilt from it exactly (see ToXML), and importing
// from it yields the same files, segments and offsets as importing the
// original XML.
//
// Format (version 1): the 5-byte header "DKNZ" + version, then one zstd
// frame whose payload is column-oriented so similar values sit together and
// compress well:
//
//	head metas      uvarint n, then n × (type, value)
//	group table     uvarint n, then n × string
//	files           uvarint n, then per file: subject, poster, varint date,
//	                uvarint group count + group indexes, uvarint segment count
//	numbers         per file: 1 byte (1 = numbered 1..n, no column follows)
//	                or 0 followed by zigzag-varint deltas
//	bytes           run-length pairs (uvarint run, uvarint value) over all
//	                segments in order
//	id lengths      uvarint per segment
//	id bytes        all message-IDs concatenated
//
// Strings are uvarint length + bytes. Decode never panics on corrupt input.
package nzbstore

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// Meta is one <head><meta type="...">value</meta> entry.
type Meta struct {
	Type  string
	Value string
}

// Segment is one article of a posted file.
type Segment struct {
	Number int
	Bytes  int64 // encoded size as listed in the NZB
	ID     string
}

// File is one <file> entry, with its segments in stored order.
type File struct {
	Subject  string
	Poster   string
	Date     int64
	Groups   []string
	Segments []Segment
}

// Store is a whole NZB document.
type Store struct {
	Head  []Meta
	Files []File
}

// SegmentCount returns the total number of segments across all files.
func (s *Store) SegmentCount() int {
	n := 0
	for i := range s.Files {
		n += len(s.Files[i].Segments)
	}
	return n
}

// MessageIDs returns file i's message-IDs in stored order.
func (s *Store) MessageIDs(i int) []string {
	if i < 0 || i >= len(s.Files) {
		return nil
	}
	out := make([]string, len(s.Files[i].Segments))
	for j, seg := range s.Files[i].Segments {
		out[j] = seg.ID
	}
	return out
}

var magic = [4]byte{'D', 'K', 'N', 'Z'}

const (
	version1  = 1
	headerLen = 5
	// maxDecodedPayload bounds decompression of an untrusted blob.
	maxDecodedPayload = 1 << 30
)

// ErrCorrupt is returned for a blob that is not a valid store.
var ErrCorrupt = errors.New("nzbstore: corrupt store")

// IsStore reports whether data starts with the store header.
func IsStore(data []byte) bool {
	return len(data) >= headerLen && [4]byte(data[:4]) == magic
}

var (
	encOnce sync.Once
	encoder *zstd.Encoder
	decoder *zstd.Decoder
)

func codecs() (*zstd.Encoder, *zstd.Decoder) {
	encOnce.Do(func() {
		// Best compression: stores are written once at import (or
		// migration) and read many times; decode speed does not depend on
		// the level. Measured on real NZBs: about 13% smaller than default.
		encoder, _ = zstd.NewWriter(nil,
			zstd.WithEncoderLevel(zstd.SpeedBestCompression),
			zstd.WithEncoderConcurrency(1),
		)
		decoder, _ = zstd.NewReader(nil, zstd.WithDecoderMaxMemory(maxDecodedPayload))
	})
	return encoder, decoder
}

// Encode serializes s.
func Encode(s *Store) ([]byte, error) {
	if s == nil {
		return nil, errors.New("nzbstore: nil store")
	}
	var w writer
	w.uvarint(uint64(len(s.Head)))
	for _, m := range s.Head {
		w.str(m.Type)
		w.str(m.Value)
	}

	groupIndex := map[string]int{}
	var groups []string
	for _, f := range s.Files {
		for _, g := range f.Groups {
			if _, ok := groupIndex[g]; !ok {
				groupIndex[g] = len(groups)
				groups = append(groups, g)
			}
		}
	}
	w.uvarint(uint64(len(groups)))
	for _, g := range groups {
		w.str(g)
	}

	w.uvarint(uint64(len(s.Files)))
	for _, f := range s.Files {
		w.str(f.Subject)
		w.str(f.Poster)
		w.varint(f.Date)
		w.uvarint(uint64(len(f.Groups)))
		for _, g := range f.Groups {
			w.uvarint(uint64(groupIndex[g]))
		}
		w.uvarint(uint64(len(f.Segments)))
	}

	for _, f := range s.Files {
		if sequential(f.Segments) {
			w.byte(1)
			continue
		}
		w.byte(0)
		prev := 0
		for _, seg := range f.Segments {
			w.varint(int64(seg.Number - prev))
			prev = seg.Number
		}
	}

	var run uint64
	var runVal int64 = -1
	flush := func() {
		if run > 0 {
			w.uvarint(run)
			w.uvarint(uint64(runVal))
		}
	}
	for _, f := range s.Files {
		for _, seg := range f.Segments {
			if seg.Bytes < 0 {
				return nil, fmt.Errorf("nzbstore: negative segment size %d", seg.Bytes)
			}
			if seg.Bytes == runVal {
				run++
				continue
			}
			flush()
			run, runVal = 1, seg.Bytes
		}
	}
	flush()

	for _, f := range s.Files {
		for _, seg := range f.Segments {
			w.uvarint(uint64(len(seg.ID)))
		}
	}
	for _, f := range s.Files {
		for _, seg := range f.Segments {
			w.buf = append(w.buf, seg.ID...)
		}
	}

	enc, _ := codecs()
	out := make([]byte, headerLen, headerLen+len(w.buf)/3)
	copy(out, magic[:])
	out[4] = version1
	return enc.EncodeAll(w.buf, out), nil
}

func sequential(segs []Segment) bool {
	for i, seg := range segs {
		if seg.Number != i+1 {
			return false
		}
	}
	return true
}

// Decode parses a blob produced by Encode. All message-IDs share one
// backing string, so a decoded store costs one allocation for its IDs.
func Decode(data []byte) (*Store, error) {
	if !IsStore(data) {
		return nil, ErrCorrupt
	}
	if data[4] != version1 {
		return nil, fmt.Errorf("nzbstore: unsupported version %d", data[4])
	}
	_, dec := codecs()
	payload, err := dec.DecodeAll(data[headerLen:], nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	r := reader{buf: payload}
	s := &Store{}

	nHead := r.count()
	s.Head = make([]Meta, 0, nHead)
	for i := 0; i < nHead && r.err == nil; i++ {
		s.Head = append(s.Head, Meta{Type: r.str(), Value: r.str()})
	}

	nGroups := r.count()
	groups := make([]string, 0, nGroups)
	for i := 0; i < nGroups && r.err == nil; i++ {
		groups = append(groups, r.str())
	}

	nFiles := r.count()
	s.Files = make([]File, 0, nFiles)
	segCounts := make([]int, 0, nFiles)
	total := 0
	for i := 0; i < nFiles && r.err == nil; i++ {
		f := File{Subject: r.str(), Poster: r.str(), Date: r.varint()}
		ng := r.count()
		if ng > 0 {
			f.Groups = make([]string, 0, ng)
		}
		for j := 0; j < ng && r.err == nil; j++ {
			idx := int(r.uvarint())
			if idx >= len(groups) {
				r.fail()
				break
			}
			f.Groups = append(f.Groups, groups[idx])
		}
		n := r.count()
		total += n
		if total > len(payload) { // every segment needs at least one id-length byte
			r.fail()
		}
		segCounts = append(segCounts, n)
		s.Files = append(s.Files, f)
	}
	if r.err != nil {
		return nil, r.err
	}

	all := make([]Segment, total)
	off := 0
	for i := range s.Files {
		s.Files[i].Segments = all[off : off+segCounts[i] : off+segCounts[i]]
		off += segCounts[i]
	}

	for i := range s.Files {
		segs := s.Files[i].Segments
		switch r.byte() {
		case 1:
			for j := range segs {
				segs[j].Number = j + 1
			}
		case 0:
			prev := int64(0)
			for j := range segs {
				prev += r.varint()
				segs[j].Number = int(prev)
			}
		default:
			r.fail()
		}
		if r.err != nil {
			return nil, r.err
		}
	}

	for j := 0; j < total && r.err == nil; {
		run, val := r.uvarint(), r.uvarint()
		if run == 0 || run > uint64(total-j) {
			r.fail()
			break
		}
		for k := uint64(0); k < run; k++ {
			all[j].Bytes = int64(val)
			j++
		}
	}

	lengths := make([]int, total)
	sum := 0
	for j := 0; j < total && r.err == nil; j++ {
		lengths[j] = int(r.uvarint())
		sum += lengths[j]
	}
	if r.err != nil {
		return nil, r.err
	}
	if sum != len(r.buf)-r.pos || sum < 0 {
		return nil, ErrCorrupt
	}
	ids := string(r.buf[r.pos:])
	p := 0
	for j := range all {
		all[j].ID = ids[p : p+lengths[j]]
		p += lengths[j]
	}
	return s, nil
}

type writer struct{ buf []byte }

func (w *writer) byte(b byte)      { w.buf = append(w.buf, b) }
func (w *writer) uvarint(v uint64) { w.buf = binary.AppendUvarint(w.buf, v) }
func (w *writer) varint(v int64)   { w.buf = binary.AppendVarint(w.buf, v) }
func (w *writer) str(s string)     { w.uvarint(uint64(len(s))); w.buf = append(w.buf, s...) }

type reader struct {
	buf []byte
	pos int
	err error
}

func (r *reader) fail() {
	if r.err == nil {
		r.err = ErrCorrupt
	}
}

func (r *reader) byte() byte {
	if r.err != nil || r.pos >= len(r.buf) {
		r.fail()
		return 0
	}
	b := r.buf[r.pos]
	r.pos++
	return b
}

func (r *reader) uvarint() uint64 {
	if r.err != nil {
		return 0
	}
	v, n := binary.Uvarint(r.buf[r.pos:])
	if n <= 0 {
		r.fail()
		return 0
	}
	r.pos += n
	return v
}

func (r *reader) varint() int64 {
	if r.err != nil {
		return 0
	}
	v, n := binary.Varint(r.buf[r.pos:])
	if n <= 0 {
		r.fail()
		return 0
	}
	r.pos += n
	return v
}

// count reads a length that must fit in the remaining input.
func (r *reader) count() int {
	v := r.uvarint()
	if v > uint64(len(r.buf)-r.pos) {
		r.fail()
		return 0
	}
	return int(v)
}

func (r *reader) str() string {
	n := r.count()
	if r.err != nil {
		return ""
	}
	s := string(r.buf[r.pos : r.pos+n])
	r.pos += n
	return s
}
