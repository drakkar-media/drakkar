package database

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// BlocklistFilter holds the search, filter, sort, and pagination parameters
// for ListBlocklistItemsPaged.
type BlocklistFilter struct {
	Q        string // case-insensitive substring match against key or reason
	Reason   string
	Page     int
	PageSize int
	Sort     string // createdAt | expiresAt | reason | key
	Dir      string // asc | desc
}

// ListBlocklistItemsPaged returns a filtered, sorted, paginated page of
// active blocklist_items, enriching each item with the release/library-item
// metadata it was originally blocked from, when that can still be resolved.
func (db *DB) ListBlocklistItemsPaged(ctx context.Context, f BlocklistFilter) (BlocklistPage, error) {
	page := f.Page
	if page < 1 {
		page = 1
	}
	pageSize := f.PageSize
	if pageSize < 1 || pageSize > 200 {
		pageSize = 50
	}

	sort := "id"
	switch f.Sort {
	case "reason":
		sort = "reason"
	case "key":
		sort = "key"
	case "expiresAt":
		sort = "expires_at"
	case "createdAt":
		sort = "created_at"
	}
	dir := "DESC"
	if strings.ToLower(f.Dir) == "asc" {
		dir = "ASC"
	}

	var args []any
	var where []string
	where = append(where, "(expires_at is null or expires_at > now())")
	if f.Q != "" {
		args = append(args, "%"+strings.ToLower(f.Q)+"%")
		where = append(where, fmt.Sprintf("(lower(key) like $%d or lower(reason) like $%d)", len(args), len(args)))
	}
	if f.Reason != "" {
		r := strings.TrimSpace(f.Reason)
		// Normalized preflight/strict-health categories: reason stored in DB contains
		// a unique segment ID that was stripped for display. Use LIKE to match both
		// old entries (with segment ID) and new entries (without).
		if (strings.HasPrefix(r, "preflight: ") || strings.HasPrefix(r, "strict health: ")) &&
			!strings.Contains(r, " segment ") {
			prefix := r[:strings.Index(r, ": ")+2] // "preflight: " or "strict health: "
			suffix := r[len(prefix):]
			args = append(args, prefix+"%", "%"+suffix+"%")
			where = append(where, fmt.Sprintf("(reason LIKE $%d AND reason LIKE $%d)", len(args)-1, len(args)))
		} else {
			args = append(args, r)
			where = append(where, fmt.Sprintf("reason = $%d", len(args)))
		}
	}

	whereClause := "WHERE " + strings.Join(where, " AND ")

	var total int
	countQuery := fmt.Sprintf(`select count(*) from blocklist_items %s`, whereClause)
	if err := db.SQL.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return BlocklistPage{}, err
	}

	offset := (page - 1) * pageSize
	countArgs := len(args)
	args = append(args, pageSize, offset)

	query := fmt.Sprintf(`
		select id, key, reason, created_at, expires_at
		from blocklist_items %s
		order by %s %s
		limit $%d offset $%d`,
		whereClause, sort, dir, countArgs+1, countArgs+2)

	rows, err := db.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return BlocklistPage{}, err
	}
	defer rows.Close()

	var items []BlocklistItemSummary
	for rows.Next() {
		var (
			item      BlocklistItemSummary
			expiresAt sql.NullTime
		)
		if err := rows.Scan(&item.ID, &item.Key, &item.Reason, &item.CreatedAt, &expiresAt); err != nil {
			return BlocklistPage{}, err
		}
		if expiresAt.Valid {
			value := expiresAt.Time
			item.ExpiresAt = &value
		}
		item.KeyType = blocklistKeyType(item.Key)
		if err := db.enrichBlocklistItem(ctx, &item); err != nil {
			return BlocklistPage{}, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return BlocklistPage{}, err
	}
	if items == nil {
		items = []BlocklistItemSummary{}
	}
	totalPages := (total + pageSize - 1) / pageSize
	if totalPages < 1 {
		totalPages = 1
	}
	return BlocklistPage{Items: items, Page: page, PageSize: pageSize, Total: total, TotalPages: totalPages}, nil
}

func blocklistKeyType(key string) string {
	switch {
	case strings.HasPrefix(key, "external_url:"):
		return "external_url"
	case strings.HasPrefix(key, "release_signature:"):
		return "release_signature"
	default:
		return "unknown"
	}
}

// enrichBlocklistItem populates item's release/library-item metadata in
// place by resolving its key back to the release_candidates row it
// originally blocked, dispatching on key type. No-op if the key is empty,
// unrecognized, or no matching row is found.
func (db *DB) enrichBlocklistItem(ctx context.Context, item *BlocklistItemSummary) error {
	if item == nil || strings.TrimSpace(item.Key) == "" {
		return nil
	}
	switch blocklistKeyType(item.Key) {
	case "external_url":
		return db.enrichBlocklistExternalURL(ctx, item, strings.TrimSpace(strings.TrimPrefix(item.Key, "external_url:")))
	case "release_signature":
		titleKey, indexerKey, sizeBucket, dateBucket := parseReleaseSignatureKey(item.Key)
		if titleKey == "" {
			return nil
		}
		return db.enrichBlocklistSignature(ctx, item, titleKey, indexerKey, sizeBucket, dateBucket)
	default:
		return nil
	}
}

// enrichBlocklistExternalURL resolves release metadata for a blocklist entry
// keyed by an exact external_url match, preferring a row that still has an
// associated selected_release over a bare release_candidate.
func (db *DB) enrichBlocklistExternalURL(ctx context.Context, item *BlocklistItemSummary, externalURL string) error {
	if externalURL == "" {
		return nil
	}
	var (
		selectedReleaseID sql.NullInt64
		libraryItemID     sql.NullInt64
		releaseTitle      string
		indexerName       string
		sizeBytes         int64
		postedAt          sql.NullTime
	)
	err := db.SQL.QueryRowContext(ctx, `
		select
			sr.id,
			coalesce(sr.library_item_id, rc.library_item_id),
			coalesce(rc.title, ''),
			coalesce(rc.indexer_name, ''),
			coalesce(rc.size_bytes, 0),
			rc.posted_at
		from release_candidates rc
		left join selected_releases sr on sr.release_candidate_id = rc.id
		where rc.external_url = $1
		order by sr.id desc nulls last, rc.id desc
		limit 1`, externalURL,
	).Scan(&selectedReleaseID, &libraryItemID, &releaseTitle, &indexerName, &sizeBytes, &postedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil
		}
		return err
	}
	assignBlocklistMetadata(item, selectedReleaseID, libraryItemID, releaseTitle, indexerName, sizeBytes, postedAt)
	return nil
}

// enrichBlocklistSignatureScanLimit bounds how many release_candidates rows
// enrichBlocklistSignature will fetch and re-normalize in Go. A manual-entry
// blocklist item (indexerKey/sizeBucket/dateBucket all blank) makes every
// clause in the query below vacuously true, turning what looks like a
// filtered lookup into an unbounded scan of the entire table -- issued once
// per blocklist row needing enrichment on every page render. Ordered newest
// first, so this is a best-effort "most likely match" cap, consistent with
// this function's existing no-op-if-nothing-matches contract, not a
// guarantee of finding an older match beyond the cap.
const enrichBlocklistSignatureScanLimit = 500

// enrichBlocklistSignature resolves release metadata for a blocklist entry
// keyed by a release_signature (normalized title + indexer + bucketed
// size/date), which can't be matched by an exact SQL predicate -- it scans
// indexer/size/date matches and re-normalizes each title in Go to find one.
func (db *DB) enrichBlocklistSignature(ctx context.Context, item *BlocklistItemSummary, titleKey, indexerKey string, sizeBucket int64, dateBucket *time.Time) error {
	rows, err := db.SQL.QueryContext(ctx, `
		select
			sr.id,
			coalesce(sr.library_item_id, rc.library_item_id),
			coalesce(rc.title, ''),
			coalesce(rc.indexer_name, ''),
			coalesce(rc.size_bytes, 0),
			rc.posted_at
		from release_candidates rc
		left join selected_releases sr on sr.release_candidate_id = rc.id
		where ($1 = '' or lower(trim(rc.indexer_name)) = $1)
		  and ($2 < 0 or coalesce(rc.size_bytes, 0) / (1024 * 1024) = $2)
		  and ($3::date is null or (rc.posted_at at time zone 'UTC')::date = ($3 at time zone 'UTC')::date)
		order by sr.id desc nulls last, rc.id desc
		limit $4`, indexerKey, sizeBucket, dateBucket, enrichBlocklistSignatureScanLimit)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			selectedReleaseID sql.NullInt64
			libraryItemID     sql.NullInt64
			releaseTitle      string
			indexerName       string
			sizeBytes         int64
			postedAt          sql.NullTime
		)
		if err := rows.Scan(&selectedReleaseID, &libraryItemID, &releaseTitle, &indexerName, &sizeBytes, &postedAt); err != nil {
			return err
		}
		if NormalizeReleaseTitle(releaseTitle) != titleKey {
			continue
		}
		assignBlocklistMetadata(item, selectedReleaseID, libraryItemID, releaseTitle, indexerName, sizeBytes, postedAt)
		return nil
	}
	return rows.Err()
}

func assignBlocklistMetadata(item *BlocklistItemSummary, selectedReleaseID, libraryItemID sql.NullInt64, releaseTitle, indexerName string, sizeBytes int64, postedAt sql.NullTime) {
	if selectedReleaseID.Valid {
		value := selectedReleaseID.Int64
		item.SelectedReleaseID = &value
	}
	if libraryItemID.Valid {
		value := libraryItemID.Int64
		item.LibraryItemID = &value
	}
	item.ReleaseTitle = releaseTitle
	item.IndexerName = indexerName
	item.SizeBytes = sizeBytes
	if postedAt.Valid {
		value := postedAt.Time
		item.PostedAt = &value
	}
}

// parseReleaseSignatureKey splits a "release_signature:title|indexer|size|date"
// key into its components. An empty/"0" size or empty/"none" date means that
// part carries no bucket constraint.
func parseReleaseSignatureKey(key string) (titleKey, indexerKey string, sizeBucket int64, dateBucket *time.Time) {
	raw := strings.TrimSpace(strings.TrimPrefix(key, "release_signature:"))
	parts := strings.Split(raw, "|")
	if len(parts) != 4 {
		return "", "", -1, nil
	}
	titleKey = strings.TrimSpace(parts[0])
	indexerKey = strings.TrimSpace(parts[1])
	sizeBucket = -1
	if strings.TrimSpace(parts[2]) != "" && parts[2] != "0" {
		if v, err := strconv.ParseInt(parts[2], 10, 64); err == nil {
			sizeBucket = v
		}
	}
	if strings.TrimSpace(parts[3]) != "" && parts[3] != "none" {
		if v, err := time.Parse("2006-01-02", parts[3]); err == nil {
			dateBucket = &v
		}
	}
	return titleKey, indexerKey, sizeBucket, dateBucket
}

// BlocklistStats returns aggregate counts (total/expired/active) plus a
// per-reason breakdown of active entries, normalizing away the unique
// per-segment ID embedded in preflight/strict-health reasons so repeated
// failures of the same kind group together.
func (db *DB) BlocklistStats(ctx context.Context) (BlocklistStats, error) {
	var s BlocklistStats
	if err := db.SQL.QueryRowContext(ctx, `
		select
			count(*) as total,
			count(*) filter (where expires_at is not null and expires_at <= now()) as expired,
			count(*) filter (where expires_at is null or expires_at > now()) as active
		from blocklist_items`).Scan(&s.Total, &s.Expired, &s.Active); err != nil {
		return s, err
	}
	rows, err := db.SQL.QueryContext(ctx, `
		select norm_reason, sum(cnt)::int as cnt
		from (
			select
				-- Strip any embedded NNTP message-id (word@word, wherever it
				-- appears, not just trailing) after the segment-position
				-- normalization below. Message-ids are unique per article, so
				-- leaving them in the grouping key turned what should be a
				-- handful of meaningful buckets (e.g. "fetch decoded article
				-- <id>: yenc crc mismatch") into one near-unique bucket per
				-- affected article -- 1000+ singleton reasons observed live,
				-- burying the real signal in the Settings > Blocklist page's
				-- reason breakdown.
				regexp_replace(
					case
						when reason ~ '^preflight: (first|last) segment \S+ unavailable: '
						then regexp_replace(reason,
							'^preflight: (first|last) segment \S+ unavailable: ',
							'preflight: ')
						when reason ~ '^strict health: (first|last) segment \S+ unavailable: '
						then regexp_replace(reason,
							'^strict health: (first|last) segment \S+ unavailable: ',
							'strict health: ')
						else reason
					end,
					'[^\s@:]+@[^\s@:]+', '<msgid>', 'g'
				) as norm_reason,
				count(*) as cnt
			from blocklist_items
			where expires_at is null or expires_at > now()
			group by reason
		) sub
		group by norm_reason
		order by cnt desc`)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	s.ByReason = make(map[string]int)
	for rows.Next() {
		var reason string
		var cnt int
		if err := rows.Scan(&reason, &cnt); err != nil {
			continue
		}
		s.ByReason[reason] = cnt
	}
	return s, rows.Err()
}

// ListBlocklistItems is kept for backwards compatibility with existing callers.
func (db *DB) ListBlocklistItems(ctx context.Context) ([]BlocklistItemSummary, error) {
	page, err := db.ListBlocklistItemsPaged(ctx, BlocklistFilter{PageSize: 1000})
	if err != nil {
		return nil, err
	}
	return page.Items, nil
}

// DeleteBlocklistItem deletes the blocklist item with the given ID,
// returning sql.ErrNoRows if no row matched.
func (db *DB) DeleteBlocklistItem(ctx context.Context, id int64) error {
	result, err := db.SQL.ExecContext(ctx, `delete from blocklist_items where id = $1`, id)
	if err != nil {
		return err
	}
	if rows, err := result.RowsAffected(); err == nil && rows == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// CreateBlocklistItem inserts a new blocklist entry, defaulting an empty
// reason to "manual", and returns it enriched with resolved release
// metadata.
func (db *DB) CreateBlocklistItem(ctx context.Context, item BlocklistMutation) (BlocklistItemSummary, error) {
	reason := strings.TrimSpace(item.Reason)
	if reason == "" {
		reason = "manual"
	}
	var created BlocklistItemSummary
	var expiresAt sql.NullTime
	err := db.SQL.QueryRowContext(ctx, `
		insert into blocklist_items (key, reason, expires_at, created_at)
		values ($1, $2, $3, now())
		returning id, key, reason, created_at, expires_at`,
		strings.TrimSpace(item.Key), reason, item.ExpiresAt,
	).Scan(&created.ID, &created.Key, &created.Reason, &created.CreatedAt, &expiresAt)
	if err != nil {
		return BlocklistItemSummary{}, err
	}
	if expiresAt.Valid {
		value := expiresAt.Time
		created.ExpiresAt = &value
	}
	created.KeyType = blocklistKeyType(created.Key)
	if err := db.enrichBlocklistItem(ctx, &created); err != nil {
		return BlocklistItemSummary{}, err
	}
	return created, nil
}

// UpdateBlocklistItem updates the key, reason, and expiry of an existing
// blocklist entry, defaulting an empty reason to "manual", and returns it
// enriched with resolved release metadata.
func (db *DB) UpdateBlocklistItem(ctx context.Context, id int64, item BlocklistMutation) (BlocklistItemSummary, error) {
	reason := strings.TrimSpace(item.Reason)
	if reason == "" {
		reason = "manual"
	}
	var updated BlocklistItemSummary
	var expiresAt sql.NullTime
	err := db.SQL.QueryRowContext(ctx, `
		update blocklist_items
		set key = $2,
		    reason = $3,
		    expires_at = $4
		where id = $1
		returning id, key, reason, created_at, expires_at`,
		id, strings.TrimSpace(item.Key), reason, item.ExpiresAt,
	).Scan(&updated.ID, &updated.Key, &updated.Reason, &updated.CreatedAt, &expiresAt)
	if err != nil {
		return BlocklistItemSummary{}, err
	}
	if expiresAt.Valid {
		value := expiresAt.Time
		updated.ExpiresAt = &value
	}
	updated.KeyType = blocklistKeyType(updated.Key)
	if err := db.enrichBlocklistItem(ctx, &updated); err != nil {
		return BlocklistItemSummary{}, err
	}
	return updated, nil
}

// DeleteAllBlocklistItems deletes every currently-active (non-expired)
// blocklist item and returns the number removed.
func (db *DB) DeleteAllBlocklistItems(ctx context.Context) (int, error) {
	result, err := db.SQL.ExecContext(ctx, `
		delete from blocklist_items
		where expires_at is null or expires_at > now()`)
	if err != nil {
		return 0, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(rows), nil
}

// DeleteBlocklistItemsByReason deletes every currently-active blocklist item
// with an exact reason match and returns the number removed.
func (db *DB) DeleteBlocklistItemsByReason(ctx context.Context, reason string) (int, error) {
	result, err := db.SQL.ExecContext(ctx, `
		delete from blocklist_items
		where reason = $1 and (expires_at is null or expires_at > now())`, reason)
	if err != nil {
		return 0, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(rows), nil
}

// PruneExpiredBlocklistItems deletes blocklist rows that expired more than
// grace ago. Every lookup already ignores expired rows; they were never
// deleted (DeleteAllBlocklistItems only removes active ones), so the table
// only ever grew. The grace keeps recently expired rows visible in the
// blocklist stats.
func (db *DB) PruneExpiredBlocklistItems(ctx context.Context, grace time.Duration) (int64, error) {
	res, err := db.SQL.ExecContext(ctx, `
		delete from blocklist_items
		where expires_at is not null and expires_at < now() - make_interval(secs => $1)`, grace.Seconds())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
