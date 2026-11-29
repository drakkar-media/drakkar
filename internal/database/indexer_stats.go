package database

import (
	"context"
	"database/sql"
	"strings"
)

func recordIndexerGrab(ctx context.Context, tx *sql.Tx, indexer string) error {
	return bumpIndexerStat(ctx, tx, indexer, 1, 0)
}

func recordIndexerFailure(ctx context.Context, tx *sql.Tx, indexer string) error {
	return bumpIndexerStat(ctx, tx, indexer, 0, 1)
}

func bumpIndexerStat(ctx context.Context, tx *sql.Tx, indexer string, grabs, failures int) error {
	indexer = strings.TrimSpace(indexer)
	if indexer == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		insert into indexer_daily_stats (indexer_name, day, grabs, failures)
		values ($1, current_date, $2, $3)
		on conflict (indexer_name, day) do update
		set grabs = indexer_daily_stats.grabs + excluded.grabs,
		    failures = indexer_daily_stats.failures + excluded.failures`, indexer, grabs, failures)
	return err
}

// IndexerStat aggregates one indexer's grabs and content failures.
type IndexerStat struct {
	Indexer     string  `json:"indexer"`
	Grabs       int     `json:"grabs"`
	Failures    int     `json:"failures"`
	SuccessRate float64 `json:"successRate"` // 0..1, 1 when there were no grabs
}

// ListIndexerStats returns per-indexer totals over the last days days,
// most grabs first.
func (db *DB) ListIndexerStats(ctx context.Context, days int) ([]IndexerStat, error) {
	if days <= 0 {
		days = 30
	}
	rows, err := db.SQL.QueryContext(ctx, `
		select indexer_name, sum(grabs)::int, sum(failures)::int
		from indexer_daily_stats
		where day > current_date - $1::int
		group by indexer_name
		order by 2 desc, 1`, days)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IndexerStat
	for rows.Next() {
		var st IndexerStat
		if err := rows.Scan(&st.Indexer, &st.Grabs, &st.Failures); err != nil {
			return nil, err
		}
		st.SuccessRate = 1
		if st.Grabs > 0 {
			st.SuccessRate = max(0, 1-float64(st.Failures)/float64(st.Grabs))
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// PruneIndexerStats drops daily rows older than keepDays.
func (db *DB) PruneIndexerStats(ctx context.Context, keepDays int) (int64, error) {
	res, err := db.SQL.ExecContext(ctx, `delete from indexer_daily_stats where day < current_date - $1::int`, keepDays)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
