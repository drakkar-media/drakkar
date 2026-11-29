// nzbstore-migrate converts legacy NZB rows (xml + per-file message_ids) to
// single-copy nzbstore documents in the database named by DATABASE_URL, the
// same conversion the server runs in the background, and reports the
// result. Useful to convert or verify a database copy before deploying.
//
//	DATABASE_URL=postgres://... go run ./cmd/nzbstore-migrate [-limit N]
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/drakkar-media/drakkar/internal/database"
	"github.com/drakkar-media/drakkar/internal/nzb"
)

func main() {
	limit := flag.Int("limit", 0, "stop after converting this many documents (0 = all)")
	flag.Parse()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		fmt.Fprintln(os.Stderr, "nzbstore-migrate: DATABASE_URL must be set")
		os.Exit(1)
	}
	sqlDB, err := sql.Open("pgx", dsn)
	if err != nil {
		fmt.Fprintln(os.Stderr, "open:", err)
		os.Exit(1)
	}
	defer sqlDB.Close()
	db := &database.DB{SQL: sqlDB}
	ctx := context.Background()

	start := time.Now()
	var afterID int64
	converted, failed, synthesized, reordered, busy := 0, 0, 0, 0, 0
	for *limit == 0 || converted < *limit {
		ids, err := db.ListNZBStoreMigrationCandidates(ctx, afterID, 200)
		if err != nil {
			fmt.Fprintln(os.Stderr, "list:", err)
			os.Exit(1)
		}
		if len(ids) == 0 {
			break
		}
		for _, id := range ids {
			afterID = id
			res, err := db.MigrateNZBDocumentToStore(ctx, id, nzb.StoreFromXML)
			switch {
			case errors.Is(err, database.ErrNZBStoreBusy):
				busy++
			case err != nil:
				failed++
				fmt.Fprintf(os.Stderr, "document %d: %v\n", id, err)
			default:
				converted++
				synthesized += res.Synthesized
				reordered += res.Reordered
			}
		}
		fmt.Printf("\rconverted %d failed %d (%.0fs)", converted, failed, time.Since(start).Seconds())
	}
	st, _ := db.NZBStoreMigrationStatus(ctx)
	fmt.Printf("\nconverted=%d failed=%d busy=%d synthesized_files=%d reordered_files=%d remaining=%d took=%s\n",
		converted, failed, busy, synthesized, reordered, st.Remaining, time.Since(start).Round(time.Second))
}
