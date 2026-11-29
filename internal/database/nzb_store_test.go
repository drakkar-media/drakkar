package database

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/drakkar-media/drakkar/internal/nzbstore"
)

// Imports write the store and point each nzb_files row at its file in it;
// once the legacy message_ids columns are emptied (what the migration does)
// every reader must still return exactly the same IDs, including when an
// ignore pattern dropped files so row order != store order.
func TestNZBStoreReadPathMatchesLegacyColumns(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	key := "nzb-store-test:" + strconv.FormatInt(time.Now().UnixNano(), 10)
	big := int64(60 * 1024 * 1024)

	store := &nzbstore.Store{Head: []nzbstore.Meta{{Type: "name", Value: "x"}}}
	var files []ImportedNZBFile
	for i, name := range []string{"Show.S01E01.nfo", "Show.S01E01.mkv", "Show.S01E02.mkv"} {
		sf := nzbstore.File{Subject: `"` + name + `" yEnc`, Poster: "p", Date: 1700000000, Groups: []string{"a.b"}}
		f := ImportedNZBFile{StoreIndex: i, FileName: name, Subject: sf.Subject, Poster: "p", PostedUnix: 1700000000, FileSizeBytes: big}
		for j := 0; j < 4; j++ {
			id := name + "-seg" + strconv.Itoa(j) + "@x"
			sf.Segments = append(sf.Segments, nzbstore.Segment{Number: j + 1, Bytes: 790000, ID: id})
			f.Segments = append(f.Segments, ImportedNZBSegment{Number: j + 1, MessageID: id, EncodedSizeBytes: 790000, DecodedStartOffset: int64(j) * 766300, DecodedEndOffset: int64(j+1) * 766300})
		}
		store.Files = append(store.Files, sf)
		if i > 0 { // the .nfo is "filtered out" like an ignore pattern would
			files = append(files, f)
		}
	}
	snapshot, err := db.CreateImportedNZB(ctx, ImportedNZB{FileName: "x.nzb", Store: store, IdempotencyKey: key, Files: files})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.SQL.ExecContext(context.Background(), `delete from library_items where id = $1`, snapshot.LibraryItemID)
	})
	var docID int64
	if err := db.SQL.QueryRowContext(ctx, `
		select nd.id from nzb_documents nd
		join queue_items q on q.selected_release_id = nd.selected_release_id
		where q.id = $1`, snapshot.QueueItemID).Scan(&docID); err != nil {
		t.Fatal(err)
	}

	before, err := db.loadNZBAllSegmentIDs(ctx, docID, nil)
	if err != nil {
		t.Fatal(err)
	}
	pairsBefore, err := db.loadNZBFirstLastSegmentPairs(ctx, docID, nil)
	if err != nil {
		t.Fatal(err)
	}

	var indexes []int
	rows, err := db.SQL.QueryContext(ctx, `select store_file_index from nzb_files where nzb_document_id = $1 order by id`, docID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var idx int
		_ = rows.Scan(&idx)
		indexes = append(indexes, idx)
	}
	rows.Close()
	if !reflect.DeepEqual(indexes, []int{1, 2}) {
		t.Fatalf("store_file_index = %v, want [1 2]", indexes)
	}

	// Simulate the migration: legacy copies gone, store is the only source.
	if _, err := db.SQL.ExecContext(ctx, `update nzb_files set message_ids = '{}', message_ids_packed = null where nzb_document_id = $1`, docID); err != nil {
		t.Fatal(err)
	}
	after, err := db.loadNZBAllSegmentIDs(ctx, docID, nil)
	if err != nil {
		t.Fatal(err)
	}
	pairsAfter, err := db.loadNZBFirstLastSegmentPairs(ctx, docID, nil)
	if err != nil {
		t.Fatal(err)
	}
	var legacy int
	var xmlNull bool
	if err := db.SQL.QueryRowContext(ctx, `
		select coalesce(sum(coalesce(array_length(nf.message_ids, 1), 0)), 0), bool_and(nd.xml is null)
		from nzb_files nf join nzb_documents nd on nd.id = nf.nzb_document_id where nd.id = $1`, docID).Scan(&legacy, &xmlNull); err != nil {
		t.Fatal(err)
	}
	if legacy != 0 || !xmlNull {
		t.Fatalf("store-backed import must not keep legacy copies: %d legacy ids, xml null %v", legacy, xmlNull)
	}
	if len(before) != 8 || !reflect.DeepEqual(before, after) || !reflect.DeepEqual(pairsBefore, pairsAfter) {
		t.Fatalf("store read path differs from legacy:\nbefore %v %v\nafter  %v %v", before, pairsBefore, after, pairsAfter)
	}
	if before[0] != "Show.S01E01.mkv-seg0@x" {
		t.Fatalf("wrong file mapped: %v", before[:1])
	}
}

// A season pack's episodes share one document; a check scoped to one
// episode's virtual file must only cover that episode's articles.
func TestVirtualFileScopeLimitsChecksToOwnFile(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	key := "vf-scope-test:" + strconv.FormatInt(time.Now().UnixNano(), 10)
	var files []ImportedNZBFile
	for i, name := range []string{"Show.S01E01.mkv", "Show.S01E02.mkv"} {
		f := ImportedNZBFile{StoreIndex: i, FileName: name, Subject: `"` + name + `" yEnc`, FileSizeBytes: 60 << 20}
		for j := 0; j < 3; j++ {
			f.Segments = append(f.Segments, ImportedNZBSegment{Number: j + 1, MessageID: name + strconv.Itoa(j) + "@x"})
		}
		files = append(files, f)
	}
	snapshot, err := db.CreateImportedNZB(ctx, ImportedNZB{FileName: "pack.nzb", XML: []byte("<nzb/>"), IdempotencyKey: key, Files: files})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.SQL.ExecContext(context.Background(), `delete from library_items where id = $1`, snapshot.LibraryItemID)
	})
	var docID, vfID int64
	if err := db.SQL.QueryRowContext(ctx, `
		select nd.id, vf.id from nzb_documents nd
		join queue_items q on q.selected_release_id = nd.selected_release_id
		join virtual_files vf on vf.selected_release_id = nd.selected_release_id and vf.file_name = 'Show.S01E02.mkv'
		where q.id = $1`, snapshot.QueueItemID).Scan(&docID, &vfID); err != nil {
		t.Fatal(err)
	}
	scope, err := db.virtualFileScope(ctx, vfID)
	if err != nil || scope == nil {
		t.Fatalf("scope = %v, %v", scope, err)
	}
	ids, err := db.loadNZBAllSegmentIDs(ctx, docID, scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 3 || ids[0] != "Show.S01E02.mkv0@x" {
		t.Fatalf("scoped ids = %v, want only episode 2's", ids)
	}
	all, _ := db.loadNZBAllSegmentIDs(ctx, docID, nil)
	if len(all) != 6 {
		t.Fatalf("unscoped ids = %d, want 6", len(all))
	}
}

func TestStoredNZBForLibraryItemRebuildsXMLFromStore(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	key := "nzb-download-test:" + strconv.FormatInt(time.Now().UnixNano(), 10)
	store := &nzbstore.Store{Head: []nzbstore.Meta{{Type: "password", Value: "pw"}}, Files: []nzbstore.File{{Subject: "s", Groups: []string{"g"}, Segments: []nzbstore.Segment{{Number: 1, Bytes: 10, ID: "a@x"}}}}}
	snapshot, err := db.CreateImportedNZB(ctx, ImportedNZB{FileName: "movie.nzb", Store: store, IdempotencyKey: key, Files: []ImportedNZBFile{{FileName: "movie.mkv", Subject: "s", FileSizeBytes: 60 << 20, Segments: []ImportedNZBSegment{{Number: 1, MessageID: "a@x"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.SQL.ExecContext(context.Background(), `delete from library_items where id = $1`, snapshot.LibraryItemID)
	})
	name, xml, err := db.StoredNZBForLibraryItem(ctx, snapshot.LibraryItemID)
	if err != nil {
		t.Fatal(err)
	}
	if name != "movie.nzb" || !strings.Contains(string(xml), "a@x") || !strings.Contains(string(xml), `<meta type="password">pw</meta>`) {
		t.Fatalf("name %q xml %s", name, xml)
	}
}
