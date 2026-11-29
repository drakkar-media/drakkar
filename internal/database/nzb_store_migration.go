package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/drakkar-media/drakkar/internal/nzbstore"
)

// NZBStoreMigrationStatus reports how far the one-time conversion of legacy
// NZB rows (xml + per-file message_ids) to single-copy stores has come.
type NZBStoreMigrationStatus struct {
	Total     int `json:"total"`
	Converted int `json:"converted"`
	Remaining int `json:"remaining"`
}

// NZBStoreMigrationStatus counts documents with and without a store.
func (db *DB) NZBStoreMigrationStatus(ctx context.Context) (NZBStoreMigrationStatus, error) {
	var s NZBStoreMigrationStatus
	err := db.SQL.QueryRowContext(ctx, `
		select count(*),
		       count(*) filter (where store is not null),
		       count(*) filter (where store is null and xml is not null)
		from nzb_documents`).Scan(&s.Total, &s.Converted, &s.Remaining)
	return s, err
}

// ListNZBStoreMigrationCandidates returns up to limit documents that still
// have legacy XML but no store, oldest first, skipping ids <= afterID.
func (db *DB) ListNZBStoreMigrationCandidates(ctx context.Context, afterID int64, limit int) ([]int64, error) {
	rows, err := db.SQL.QueryContext(ctx, `
		select id from nzb_documents
		where store is null and xml is not null and id > $1
		order by id
		limit $2`, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ErrNZBStoreBusy is returned when the document is locked by a concurrent
// import, calibration or delete; the caller retries it on a later pass.
var ErrNZBStoreBusy = errors.New("nzb document busy")

// StoreBuilder parses legacy NZB XML into a store (nzb.Parse +
// nzb.StoreFromDocument); injected because package nzb imports database.
type StoreBuilder func(xml []byte) (*nzbstore.Store, error)

// NZBStoreMigrationResult describes one converted document.
type NZBStoreMigrationResult struct {
	Files       int
	Synthesized int // rows whose file could not be matched in the XML
	Reordered   int // files whose segment order was taken from message_ids
}

type legacyFileRow struct {
	id         int64
	subject    string
	ids        []string
	storeIndex int
}

// MigrateNZBDocumentToStore converts one document in a single transaction:
// it builds the store from the legacy XML, maps every nzb_files row onto
// its file in the store, verifies (by reading the written store back from
// the database) that every row resolves to exactly its legacy message-IDs,
// and only then clears the legacy xml and message_ids copies. Any
// mismatch rolls the whole document back, leaving it untouched.
//
// The legacy message_ids order is authoritative: streaming offsets and
// calibration were computed from it. Where the XML lists the same IDs in a
// different order (duplicate segment numbers sorted unstably at import),
// the store file is rewritten in the message_ids order.
func (db *DB) MigrateNZBDocumentToStore(ctx context.Context, docID int64, build StoreBuilder) (NZBStoreMigrationResult, error) {
	var res NZBStoreMigrationResult
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback() }()

	var compressed []byte
	var hasStore bool
	err = tx.QueryRowContext(ctx, `
		select xml, store is not null from nzb_documents
		where id = $1
		for update skip locked`, docID).Scan(&compressed, &hasStore)
	if errors.Is(err, sql.ErrNoRows) {
		return res, ErrNZBStoreBusy // locked right now, or deleted
	}
	if err != nil {
		return res, err
	}
	if hasStore || compressed == nil {
		return res, nil // converted concurrently, nothing to do
	}
	raw, err := decompressNZBXML(compressed)
	if err != nil {
		return res, err
	}
	store, err := build(raw)
	if err != nil {
		return res, fmt.Errorf("parse legacy xml: %w", err)
	}

	rows, err := tx.QueryContext(ctx, `
		select id, subject, message_ids_packed, coalesce(message_ids::text, '{}')
		from nzb_files where nzb_document_id = $1 order by id`, docID)
	if err != nil {
		return res, err
	}
	var files []legacyFileRow
	for rows.Next() {
		var f legacyFileRow
		var packed []byte
		var rawIDs string
		if err := rows.Scan(&f.id, &f.subject, &packed, &rawIDs); err != nil {
			rows.Close()
			return res, err
		}
		if f.ids, err = unpackMessageIDs(packed, rawIDs); err != nil {
			rows.Close()
			return res, err
		}
		files = append(files, f)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return res, err
	}
	rows.Close()

	res.Files = len(files)
	mapLegacyRowsToStore(store, files, &res)

	blob, err := nzbstore.Encode(store)
	if err != nil {
		return res, err
	}
	if _, err := tx.ExecContext(ctx, `update nzb_documents set store = $2 where id = $1`, docID, blob); err != nil {
		return res, err
	}
	// Verify against what the database now holds, not the in-memory store.
	var written []byte
	if err := tx.QueryRowContext(ctx, `select store from nzb_documents where id = $1`, docID).Scan(&written); err != nil {
		return res, err
	}
	check, err := nzbstore.Decode(written)
	if err != nil {
		return res, fmt.Errorf("verify store: %w", err)
	}
	for _, f := range files {
		got := check.MessageIDs(f.storeIndex)
		if !slices.Equal(got, f.ids) {
			return res, fmt.Errorf("verify store: nzb_files %d resolves to %d ids, legacy has %d (or order differs)", f.id, len(got), len(f.ids))
		}
	}

	for _, f := range files {
		var first, last string
		if len(f.ids) > 0 {
			first, last = f.ids[0], f.ids[len(f.ids)-1]
		}
		if _, err := tx.ExecContext(ctx, `
			update nzb_files
			set store_file_index = $2,
			    first_message_id = $3,
			    last_message_id = $4,
			    message_id_count = $5,
			    message_ids = '{}',
			    message_ids_packed = null
			where id = $1`, f.id, f.storeIndex, first, last, len(f.ids)); err != nil {
			return res, err
		}
	}
	if _, err := tx.ExecContext(ctx, `update nzb_documents set xml = null where id = $1`, docID); err != nil {
		return res, err
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	db.storeLRUCache().add(docID, check)
	return res, nil
}

// mapLegacyRowsToStore assigns each legacy row a store file index, in row
// order: the next unused store file with the same subject and the same
// message-IDs. A same-subject file with the same IDs in a different order
// is reordered to the legacy order; a row with no match at all gets a
// synthesized file appended from its legacy IDs.
func mapLegacyRowsToStore(store *nzbstore.Store, files []legacyFileRow, res *NZBStoreMigrationResult) {
	used := make([]bool, len(store.Files))
	next := 0
	for i := range files {
		f := &files[i]
		idx := -1
		reorder := false
		for j := next; j < len(store.Files) && idx < 0; j++ {
			if used[j] || store.Files[j].Subject != f.subject {
				continue
			}
			ids := store.MessageIDs(j)
			if slices.Equal(ids, f.ids) {
				idx = j
			} else if sameMultiset(ids, f.ids) {
				idx, reorder = j, true
			}
		}
		if idx < 0 {
			for j := range store.Files { // out-of-order match anywhere
				if !used[j] && store.Files[j].Subject == f.subject && slices.Equal(store.MessageIDs(j), f.ids) {
					idx = j
					break
				}
			}
		}
		switch {
		case idx < 0:
			idx = len(store.Files)
			store.Files = append(store.Files, synthesizedFile(f))
			used = append(used, true)
			res.Synthesized++
		case reorder:
			reorderSegments(&store.Files[idx], f.ids)
			res.Reordered++
		}
		used[idx] = true
		f.storeIndex = idx
		if idx >= next && idx < len(used) {
			next = idx + 1
		}
	}
}

func sameMultiset(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}

// reorderSegments rewrites f's segments into the order of ids (same
// multiset), keeping each segment's number and size with its ID.
func reorderSegments(f *nzbstore.File, ids []string) {
	byID := make(map[string][]nzbstore.Segment, len(f.Segments))
	for _, seg := range f.Segments {
		byID[seg.ID] = append(byID[seg.ID], seg)
	}
	out := make([]nzbstore.Segment, 0, len(ids))
	for _, id := range ids {
		q := byID[id]
		out = append(out, q[0])
		byID[id] = q[1:]
	}
	f.Segments = out
}

func synthesizedFile(f *legacyFileRow) nzbstore.File {
	nf := nzbstore.File{Subject: f.subject}
	for i, id := range f.ids {
		nf.Segments = append(nf.Segments, nzbstore.Segment{Number: i + 1, ID: id})
	}
	return nf
}
