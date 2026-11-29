package nzb

import (
	"bytes"

	"github.com/drakkar-media/drakkar/internal/database"
	"github.com/drakkar-media/drakkar/internal/nzbstore"
)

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

// ImportStoredDocument re-imports a stored NZB document (retry, repair):
// from its store when it has one, otherwise from its XML. The stored
// archive password fills in when the document itself carries none (a
// password taken from the NZB's name is not inside the document).
func ImportStoredDocument(doc database.StoredNZBDocument, idempotencyKey string) (database.ImportedNZB, error) {
	var imported database.ImportedNZB
	if doc.Store != nil {
		imported = BuildImportedNZBFromStore(doc.FileName, doc.Store, idempotencyKey, doc.ExternalURL)
	} else {
		var err error
		if imported, err = BuildImportedNZB(doc.FileName, doc.XML, idempotencyKey, doc.ExternalURL); err != nil {
			return database.ImportedNZB{}, err
		}
	}
	if imported.ArchivePassword == "" {
		imported.ArchivePassword = doc.ArchivePassword
	}
	return imported, nil
}

// StoreFromXML parses NZB XML into a store (database.StoreBuilder).
func StoreFromXML(raw []byte) (*nzbstore.Store, error) {
	doc, err := Parse(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	return StoreFromDocument(doc), nil
}
