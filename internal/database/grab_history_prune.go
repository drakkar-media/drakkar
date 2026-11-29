package database

import (
	"context"
	"time"
)

// grabHistoryKeepPerItem is how many of each library item's newest
// grab_history rows PruneGrabHistory always keeps regardless of age, so an
// item that was grabbed once long ago and never touched since still shows
// what was grabbed for it on its history panel.
const grabHistoryKeepPerItem = 5

// PruneGrabHistory deletes grab_history rows older than maxAge, except each
// library item's newest grabHistoryKeepPerItem rows. grab_history is a
// display-only audit log (read solely by GetGrabHistory for the per-item
// history panel, newest 50); no duplicate-download, fetch-dedup or
// blocklist check reads it, so trimming old rows can't change any grab
// decision.
func (db *DB) PruneGrabHistory(ctx context.Context, maxAge time.Duration) (int64, error) {
	res, err := db.SQL.ExecContext(ctx, `
		delete from grab_history g
		using (
			select id, grabbed_at,
			       row_number() over (partition by library_item_id order by grabbed_at desc, id desc) as rn
			from grab_history
		) r
		where g.id = r.id
		  and r.rn > $2
		  and r.grabbed_at < now() - make_interval(secs => $1)`,
		maxAge.Seconds(), grabHistoryKeepPerItem,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
