package nzb

import "github.com/drakkar-media/drakkar/internal/nzbstore"

// StoreFromDocument converts a parsed (finalized) document into a store,
// keeping file order, segment order, head metadata and groups.
func StoreFromDocument(doc *Document) *nzbstore.Store {
	s := &nzbstore.Store{Files: make([]nzbstore.File, len(doc.Files))}
	for _, m := range doc.Head.Meta {
		s.Head = append(s.Head, nzbstore.Meta{Type: m.Type, Value: m.value()})
	}
	for i, f := range doc.Files {
		sf := nzbstore.File{
			Subject:  f.Subject,
			Poster:   f.Poster,
			Date:     f.Date,
			Groups:   append([]string(nil), f.Groups...),
			Segments: make([]nzbstore.Segment, len(f.Segments)),
		}
		for j, seg := range f.Segments {
			sf.Segments[j] = nzbstore.Segment{Number: seg.Number, Bytes: seg.Bytes, ID: seg.MessageID}
		}
		s.Files[i] = sf
	}
	return s
}

// DocumentFromStore rebuilds a finalized document from a store, as if the
// original XML had been parsed.
func DocumentFromStore(s *nzbstore.Store) *Document {
	doc := &Document{Files: make([]NZBFile, len(s.Files))}
	for _, m := range s.Head {
		doc.Head.Meta = append(doc.Head.Meta, NZBMeta{Type: m.Type, ValueChars: m.Value})
	}
	for i, f := range s.Files {
		nf := NZBFile{
			Subject:  f.Subject,
			Poster:   f.Poster,
			Date:     f.Date,
			Groups:   append([]string(nil), f.Groups...),
			Segments: make([]NZBSegment, len(f.Segments)),
		}
		for j, seg := range f.Segments {
			nf.Segments[j] = NZBSegment{Number: seg.Number, Bytes: seg.Bytes, MessageID: seg.ID}
		}
		doc.Files[i] = nf
	}
	finalizeDocument(doc)
	return doc
}
