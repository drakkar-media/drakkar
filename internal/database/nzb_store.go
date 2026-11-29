package database

import (
	"container/list"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"sync"

	"github.com/drakkar-media/drakkar/internal/nzbstore"
)

// storeCacheMaxBytes bounds the decoded stores kept in memory. A store's
// IDs share one backing string, so its cost is about the total ID bytes
// plus a per-segment struct.
var storeCacheMaxBytes int64 = 96 << 20

type storeLRU struct {
	mu    sync.Mutex
	max   int64
	used  int64
	order *list.List
	items map[int64]*list.Element
}

type storeLRUItem struct {
	id    int64
	store *nzbstore.Store
	cost  int64
}

func newStoreLRU(max int64) *storeLRU {
	return &storeLRU{max: max, order: list.New(), items: make(map[int64]*list.Element)}
}

func storeCost(s *nzbstore.Store) int64 {
	cost := int64(256)
	for _, f := range s.Files {
		cost += 128 + int64(len(f.Subject)+len(f.Poster))
		for _, seg := range f.Segments {
			cost += 40 + int64(len(seg.ID))
		}
	}
	return cost
}

func (c *storeLRU) get(id int64) (*nzbstore.Store, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[id]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(el)
	return el.Value.(*storeLRUItem).store, true
}

func (c *storeLRU) add(id int64, s *nzbstore.Store) {
	cost := storeCost(s)
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[id]; ok {
		c.used -= el.Value.(*storeLRUItem).cost
		c.order.Remove(el)
		delete(c.items, id)
	}
	c.items[id] = c.order.PushFront(&storeLRUItem{id: id, store: s, cost: cost})
	c.used += cost
	for c.used > c.max && c.order.Len() > 1 {
		el := c.order.Back()
		it := el.Value.(*storeLRUItem)
		c.order.Remove(el)
		delete(c.items, it.id)
		c.used -= it.cost
	}
}

func (db *DB) storeLRUCache() *storeLRU {
	db.storeCacheOnce.Do(func() { db.storeCache = newStoreLRU(storeCacheMaxBytes) })
	return db.storeCache
}

// DocumentStore returns the decoded store of nzb_documents row docID, or
// nil (no error) when that row has no store yet (written before stores
// existed, or a raw-stashed document).
func (db *DB) DocumentStore(ctx context.Context, docID int64) (*nzbstore.Store, error) {
	cache := db.storeLRUCache()
	if s, ok := cache.get(docID); ok {
		return s, nil
	}
	v, err, _ := db.storeLoads.Do(strconv.FormatInt(docID, 10), func() (any, error) {
		var blob []byte
		err := db.SQL.QueryRowContext(ctx, `select store from nzb_documents where id = $1`, docID).Scan(&blob)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && blob == nil) {
			return (*nzbstore.Store)(nil), nil
		}
		if err != nil {
			return nil, err
		}
		s, err := nzbstore.Decode(blob)
		if err != nil {
			return nil, fmt.Errorf("nzb document %d: %w", docID, err)
		}
		cache.add(docID, s)
		return s, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*nzbstore.Store), nil
}

// messageIDResolver answers "which message-IDs belong to this nzb_files
// row" for one document: from the document's store when the row points
// into it, otherwise from the row's legacy message_ids columns. It is the
// single read path for message-IDs; load it before running a row query so
// no second query runs while rows are open.
type messageIDResolver struct {
	store *nzbstore.Store
}

func (db *DB) messageIDResolver(ctx context.Context, docID int64) (messageIDResolver, error) {
	s, err := db.DocumentStore(ctx, docID)
	return messageIDResolver{store: s}, err
}

func (r messageIDResolver) file(storeIndex sql.NullInt32, packed []byte, legacyRaw string) ([]string, error) {
	if r.store != nil && storeIndex.Valid && storeIndex.Int32 >= 0 && int(storeIndex.Int32) < len(r.store.Files) {
		return r.store.MessageIDs(int(storeIndex.Int32)), nil
	}
	return unpackMessageIDs(packed, legacyRaw)
}

// StoredNZBForLibraryItem returns the NZB document of the library item's
// current selected release, rendered as XML (rebuilt from the store when
// the row has one), plus its file name.
func (db *DB) StoredNZBForLibraryItem(ctx context.Context, libraryItemID int64) (fileName string, xml []byte, err error) {
	var selectedReleaseID int64
	err = db.SQL.QueryRowContext(ctx, `
		select coalesce(q.selected_release_id, 0) from queue_items q
		where q.library_item_id = $1
		order by q.id desc limit 1`, libraryItemID).Scan(&selectedReleaseID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && selectedReleaseID == 0) {
		return "", nil, sql.ErrNoRows
	}
	if err != nil {
		return "", nil, err
	}
	doc, err := db.GetStoredNZBDocument(ctx, selectedReleaseID)
	if err != nil {
		return "", nil, err
	}
	if doc.Store != nil {
		return doc.FileName, doc.Store.ToXML(), nil
	}
	if len(doc.XML) == 0 {
		return "", nil, sql.ErrNoRows
	}
	return doc.FileName, doc.XML, nil
}
