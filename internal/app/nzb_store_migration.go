package app

import (
	"context"
	"errors"
	"time"

	"github.com/rs/zerolog"

	"github.com/drakkar-media/drakkar/internal/database"
	"github.com/drakkar-media/drakkar/internal/nzb"
)

const (
	nzbStoreMigrationInterval = 2 * time.Minute
	nzbStoreMigrationBatch    = 40
	nzbStoreMigrationPause    = 150 * time.Millisecond
)

// runNZBStoreMigration converts legacy NZB documents to single-copy stores
// in small batches until none are left, pausing while the system is busy.
// Each document is converted and verified in its own transaction (see
// database.MigrateNZBDocumentToStore), so it is safe to stop and resume at
// any point; documents that fail are retried on the next start.
func runNZBStoreMigration(ctx context.Context, db *database.DB, logger zerolog.Logger, busy func() (bool, string)) {
	ticker := time.NewTicker(nzbStoreMigrationInterval)
	defer ticker.Stop()
	var afterID int64
	failed := map[int64]bool{}
	for {
		if skip, _ := busy(); !skip {
			done, err := migrateNZBStoreBatch(ctx, db, logger, &afterID, failed)
			if err != nil && ctx.Err() == nil {
				logger.Warn().Err(err).Msg("nzb store migration: batch failed")
			}
			if done {
				if st, err := db.NZBStoreMigrationStatus(ctx); err == nil {
					logger.Info().Int("converted", st.Converted).Int("remaining", st.Remaining).Int("failed", len(failed)).Msg("nzb store migration: finished")
				}
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// migrateNZBStoreBatch converts the next batch after *afterID. done is true
// once no candidates are left past the cursor.
func migrateNZBStoreBatch(ctx context.Context, db *database.DB, logger zerolog.Logger, afterID *int64, failed map[int64]bool) (done bool, err error) {
	ids, err := db.ListNZBStoreMigrationCandidates(ctx, *afterID, nzbStoreMigrationBatch)
	if err != nil {
		return false, err
	}
	if len(ids) == 0 {
		return true, nil
	}
	converted := 0
	for _, id := range ids {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		res, err := db.MigrateNZBDocumentToStore(ctx, id, nzb.StoreFromXML)
		switch {
		case errors.Is(err, database.ErrNZBStoreBusy):
			// Leave the cursor before it so the next pass retries it.
			return false, nil
		case err != nil:
			failed[id] = true
			logger.Warn().Err(err).Int64("nzbDocumentId", id).Msg("nzb store migration: document left on legacy storage")
		default:
			converted++
			if res.Synthesized > 0 || res.Reordered > 0 {
				logger.Info().Int64("nzbDocumentId", id).Int("synthesized", res.Synthesized).Int("reordered", res.Reordered).Msg("nzb store migration: converted with adjustments")
			}
		}
		*afterID = id
		time.Sleep(nzbStoreMigrationPause)
	}
	logger.Info().Int("converted", converted).Int64("cursor", *afterID).Msg("nzb store migration: batch done")
	return false, nil
}
