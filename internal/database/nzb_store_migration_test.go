package database

import (
	"container/list"
	"context"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/drakkar-media/drakkar/internal/nzbstore"
)

func TestMapLegacyRowsToStore(t *testing.T) {
	store := &nzbstore.Store{Files: []nzbstore.File{
		{Subject: "a", Segments: []nzbstore.Segment{{Number: 1, ID: "a1"}, {Number: 2, ID: "a2"}}},
		{Subject: "ignored.nfo", Segments: []nzbstore.Segment{{Number: 1, ID: "n1"}}},
		{Subject: "b", Segments: []nzbstore.Segment{{Number: 1, ID: "b1"}, {Number: 1, ID: "b2"}}},
	}}
	rows := []legacyFileRow{
		{subject: "a", ids: []string{"a1", "a2"}},
		{subject: "b", ids: []string{"b2", "b1"}}, // duplicate numbers sorted the other way at import
		{subject: "lost", ids: []string{"x1"}},
	}
	var res NZBStoreMigrationResult
	mapLegacyRowsToStore(store, rows, &res)
	if rows[0].storeIndex != 0 || rows[1].storeIndex != 2 || rows[2].storeIndex != 3 {
		t.Fatalf("indexes = %d %d %d", rows[0].storeIndex, rows[1].storeIndex, rows[2].storeIndex)
	}
	if res.Reordered != 1 || res.Synthesized != 1 {
		t.Fatalf("result = %+v", res)
	}
	for _, r := range rows {
		if got := store.MessageIDs(r.storeIndex); !reflect.DeepEqual(got, r.ids) {
			t.Fatalf("row %q resolves to %v, want %v", r.subject, got, r.ids)
		}
	}
}

// End to end: a legacy document (xml + message_ids, no store) is converted,
// readers return the same IDs, and the legacy copies are cleared.
func TestMigrateNZBDocumentToStore(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	key := "nzb-store-migrate:" + strconv.FormatInt(time.Now().UnixNano(), 10)
	files := []ImportedNZBFile{{
		StoreIndex: 0, FileName: "Movie.mkv", Subject: `"Movie.mkv" yEnc`, FileSizeBytes: 60 << 20,
		Segments: []ImportedNZBSegment{{Number: 1, MessageID: "m1@x"}, {Number: 2, MessageID: "m2@x"}},
	}}
	// Legacy import: XML only, no store.
	snapshot, err := db.CreateImportedNZB(ctx, ImportedNZB{FileName: "m.nzb", XML: []byte("<nzb/>"), IdempotencyKey: key, Files: files})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.SQL.ExecContext(context.Background(), `delete from library_items where id = $1`, snapshot.LibraryItemID)
	})
	var docID int64
	if err := db.SQL.QueryRowContext(ctx, `
		select nd.id from nzb_documents nd join queue_items q on q.selected_release_id = nd.selected_release_id
		where q.id = $1`, snapshot.QueueItemID).Scan(&docID); err != nil {
		t.Fatal(err)
	}
	before, _ := db.loadNZBAllSegmentIDs(ctx, docID, nil)

	build := func([]byte) (*nzbstore.Store, error) {
		return &nzbstore.Store{Files: []nzbstore.File{{Subject: `"Movie.mkv" yEnc`, Groups: []string{"g"}, Segments: []nzbstore.Segment{{Number: 1, Bytes: 9, ID: "m1@x"}, {Number: 2, Bytes: 9, ID: "m2@x"}}}}}, nil
	}
	res, err := db.MigrateNZBDocumentToStore(ctx, docID, build)
	if err != nil {
		t.Fatal(err)
	}
	if res.Files != 1 || res.Synthesized != 0 {
		t.Fatalf("result = %+v", res)
	}
	db.storeLRUCache().items = map[int64]*list.Element{} // force a reload from the database
	db.storeLRUCache().order.Init()
	after, err := db.loadNZBAllSegmentIDs(ctx, docID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) || len(after) != 2 {
		t.Fatalf("ids before %v after %v", before, after)
	}
	var legacyLen int
	var xmlNull bool
	if err := db.SQL.QueryRowContext(ctx, `
		select coalesce(array_length(nf.message_ids, 1), 0), nd.xml is null
		from nzb_files nf join nzb_documents nd on nd.id = nf.nzb_document_id where nd.id = $1`, docID).Scan(&legacyLen, &xmlNull); err != nil {
		t.Fatal(err)
	}
	if legacyLen != 0 || !xmlNull {
		t.Fatalf("legacy copies not cleared: message_ids len %d, xml null %v", legacyLen, xmlNull)
	}
	// Idempotent.
	if _, err := db.MigrateNZBDocumentToStore(ctx, docID, build); err != nil {
		t.Fatal(err)
	}
}
