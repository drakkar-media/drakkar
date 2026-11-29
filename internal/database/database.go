package database

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/drakkar-media/drakkar/internal/config"
	"github.com/drakkar-media/drakkar/internal/stream"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"golang.org/x/sync/singleflight"
)

// cachedVF holds the immutable data for a virtual file so that repeated
// OpenVirtualMediaFile calls (e.g. each rclone range request) don't re-query
// the DB for the same segment data.
type cachedVF struct {
	name       string
	readerKind string
	inlineData []byte
	size       int64                // virtual file size in bytes
	spans      []stream.SegmentSpan // canonical spans — callers receive a copy
	// rarEncryption is non-nil only for a "stored_rar" entry whose content
	// is AES-256-CBC encrypted (a password-protected RAR5 release) and
	// whose password was already verified at import time -- see
	// ImportedArchiveEntry.EncryptionVerified. OpenVirtualMediaFile wraps
	// the reader with stream.NewEncryptedRarReader when this is set.
	rarEncryption *rarFileEncryption
	// rarKey is the AES key derived from rarEncryption at cache-fill time
	// (valid only when rarEncryption != nil). The derivation is a deliberate
	// PBKDF2-style slow KDF, so running it once per cached entry instead of
	// on every OpenVirtualMediaFile (every rclone range request) saves real
	// CPU; it is dropped together with the entry on eviction/invalidation.
	rarKey [32]byte
}

// rarFileEncryption is everything OpenVirtualMediaFile needs to construct a
// decrypting reader for a "stored_rar" virtual file: the salt/lg2Count to
// re-derive the AES key from the release's own stored password
// (nzb_documents.archive_password), and the file's own IV.
type rarFileEncryption struct {
	salt     [16]byte
	iv       [16]byte
	lg2Count uint8
	password string
}

// DB wraps the application's Postgres connection pool (via pgx/stdlib)
// together with the shared runtime state -- the NNTP segment fetcher,
// read-ahead manager, and in-memory virtual-file cache -- used by every
// query method in this package.
type DB struct {
	SQL            *sql.DB
	SegmentFetcher stream.SegmentFetcher
	ReadAhead      *stream.ReadAheadManager

	// vfCache is a byte-bounded LRU of cachedVF entries (see vfLRU);
	// vfCacheOnce lazily creates it so a *DB built as &DB{SQL: ...} (as
	// several tests do) works without going through Open. vfLoads collapses
	// concurrent cache misses for the same virtual file into one DB load.
	vfCacheOnce sync.Once
	vfCache     *vfLRU
	vfLoads     singleflight.Group

	// storeCache holds decoded nzbstore documents keyed by nzb_documents.id
	// (immutable: a re-import creates a new document id), byte-bounded;
	// storeLoads collapses concurrent loads of the same document.
	storeCacheOnce sync.Once
	storeCache     *storeLRU
	storeLoads     singleflight.Group

	// catalogAmbiguity is an immutable first-word index used by release
	// searches. Reads are lock-free after the first build; catalogAmbiguityMu
	// serializes rebuilds and invalidation after movie/show metadata changes.
	catalogAmbiguity   atomic.Pointer[catalogAmbiguityIndex]
	catalogAmbiguityMu sync.Mutex

	// defaultMovieProfileName/defaultTvProfileName mirror the workflow
	// service's own copies (see Service.SetDefaultProfileNames) so every
	// library_items INSERT site here can stamp the correct quality_profile_id
	// at creation time, rather than leaving every new item to rely solely on
	// the name-based fallback applied later at search time. Set once at
	// startup before any request can reach these paths, like their workflow
	// counterparts -- not mutex-guarded, matching that existing convention.
	defaultMovieProfileName string
	defaultTvProfileName    string
}

// SetDefaultProfileNames configures which quality profile names new
// library_items rows are stamped with at creation, keyed by media type.
// Call once at startup from the app config.
func (db *DB) SetDefaultProfileNames(movie, tv string) {
	db.defaultMovieProfileName = movie
	db.defaultTvProfileName = tv
}

// resolveDefaultQualityProfileID looks up the configured default profile for
// a media type ("movie" vs "episode"/"tv"). Returns nil if none is
// configured or the name doesn't resolve to an existing profile -- callers
// must tolerate a nil quality_profile_id, since the workflow service's
// name-based fallback (defaultProfilePreferences) still applies at search
// time regardless of whether this succeeded.
func (db *DB) resolveDefaultQualityProfileID(ctx context.Context, mediaType string) *int64 {
	name := db.defaultMovieProfileName
	if (mediaType == "episode" || mediaType == "tv") && db.defaultTvProfileName != "" {
		name = db.defaultTvProfileName
	}
	if strings.TrimSpace(name) == "" {
		return nil
	}
	profile, err := db.GetQualityProfileByName(ctx, name)
	if err != nil {
		return nil
	}
	id := profile.ID
	return &id
}

// Open creates a pgxpool-backed *sql.DB and wraps it in a *DB. The pool is
// tuned with health-checked acquires, TCP keepalives, and server-side
// statement/lock timeouts (see inline comments below) so a dead peer or a
// stuck lock holder can never wedge every connection in the pool forever.
func Open(cfg config.DatabaseConfig) (*DB, error) {
	dsn := fmt.Sprintf("host=%s port=%d dbname=%s user=%s password=%s sslmode=disable", cfg.Host, cfg.Port, cfg.Name, cfg.Username, cfg.Password)
	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse postgres config: %w", err)
	}
	// idle_in_transaction_session_timeout: kill connections that are idle inside
	// a transaction for >60s to prevent pool self-deadlock if Rollback is missed.
	poolCfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "60000"
	// statement_timeout / lock_timeout: a hard ceiling so no single query or
	// row-lock wait can hold a connection (and, for lockLibraryItemQueueRow's
	// FOR UPDATE, block every other caller queued behind that same lock)
	// forever. Confirmed live (2026-07-22, second occurrence): the TCP
	// keepalive dialer added the previous incident (2026-07-21) didn't fully
	// prevent a recurrence -- a goroutine dump showed dozens of connections
	// piled up in (*sql.DB).conn, accumulating roughly one every 30 minutes
	// (matching taskPublishingMaintenance's interval) across the entire
	// process uptime, right alongside a Redis pool failure at the same
	// moment -- i.e. some other, still-unidentified stall (possibly a lock
	// wait behind an earlier stuck holder, possibly a connection wedged
	// mid-query in a way keepalive's idle-only probing can't catch) kept
	// consuming connections faster than they were ever returned. Rather than
	// keep chasing the exact trigger, these two settings guarantee recovery
	// regardless of cause: any query running longer than 60s, or any FOR
	// UPDATE wait longer than 20s, is forcibly cancelled server-side,
	// returning the connection to the pool instead of holding it (and
	// everything queued behind its lock) forever.
	poolCfg.ConnConfig.RuntimeParams["statement_timeout"] = "60000"
	poolCfg.ConnConfig.RuntimeParams["lock_timeout"] = "20000"
	// pgxpool health-checks each connection before returning it to callers,
	// avoiding "driver: bad connection" errors from silently dropped idle conns.
	// 25 max gives headroom for 12 BullMQ workers + download/monitor/HTTP load.
	//
	// Liveness check on acquire: ping any connection that sat idle in the
	// pool for more than 1s before handing it out (pgxpool's own ShouldPing
	// hook, stated explicitly here). This replaces an earlier PrepareConn hook
	// that pinged on *every* acquire: combined with SetMaxIdleConns(0) below
	// (every query is its own acquire) that cost an extra round trip per
	// query, and for idle connections it was a second ping on top of
	// pgxpool's built-in idle>1s one. A connection released <1s ago just
	// completed a successful round trip, so the stale-TCP case the ping
	// guards against (a peer silently dropped while the conn sat idle) is
	// still covered; a drop inside that window is no different from a drop
	// mid-query, which the keepalive dialer below bounds. PingTimeout keeps
	// a ping on a wedged socket from blocking an acquire indefinitely when
	// the caller's ctx has no deadline (the old hook had no bound at all).
	poolCfg.ShouldPing = func(_ context.Context, p pgxpool.ShouldPingParams) bool {
		return p.IdleDuration > time.Second
	}
	poolCfg.PingTimeout = 5 * time.Second
	poolCfg.MaxConns = 25
	poolCfg.MinConns = 2
	poolCfg.MaxConnIdleTime = 5 * time.Minute
	// A connection whose TCP peer vanishes mid-query (network blip, container
	// restart, conntrack drop) otherwise never surfaces an error -- with no
	// keepalive, the read() blocking on the response just waits on a dead
	// socket indefinitely; the OS has no way to know the peer is gone without
	// probing. Confirmed live (2026-07-21): a brief network hiccup severed
	// several pool connections; the in-flight queries on them blocked forever,
	// were never returned to the pool, and every one of the 8 download workers
	// eventually piled up in (*sql.DB).conn waiting for one of the 25 slots to
	// free -- wedging the whole download pipeline for 30+ minutes with nothing
	// ever timing out or logging an error, since nothing ever returned at all.
	// idle/interval/count=15s/5s/3 bounds detection of a truly dead peer to
	// ~30s instead of the OS default (Linux: 2h+).
	dialer := &net.Dialer{
		KeepAliveConfig: net.KeepAliveConfig{
			Enable:   true,
			Idle:     15 * time.Second,
			Interval: 5 * time.Second,
			Count:    3,
		},
	}
	poolCfg.ConnConfig.DialFunc = dialer.DialContext
	pool, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
	if err != nil {
		return nil, fmt.Errorf("open postgres pool: %w", err)
	}
	sqlDB := stdlib.OpenDBFromPool(pool)
	// Hand all pooling to pgxpool: set sql.DB idle cache to 0 so every
	// operation calls pool.Acquire(), which health-checks before returning.
	// sql.DB's own idle cache only calls ResetSession (checks an in-memory
	// flag) — it misses TCP-level drops and produces "driver: bad connection".
	// pgxpool.Acquire() does a real network check, so this eliminates the error.
	sqlDB.SetMaxOpenConns(int(poolCfg.MaxConns))
	sqlDB.SetMaxIdleConns(0)
	sqlDB.SetConnMaxLifetime(0)
	sqlDB.SetConnMaxIdleTime(0)
	return &DB{SQL: sqlDB}, nil
}

// Ping verifies that the underlying connection pool can reach the database,
// acquiring and health-checking a connection if necessary.
func (db *DB) Ping(ctx context.Context) error {
	return db.SQL.PingContext(ctx)
}

// Close closes the underlying connection pool. Safe to call on a nil *DB or
// before Open has assigned SQL.
func (db *DB) Close() error {
	if db == nil || db.SQL == nil {
		return nil
	}
	return db.SQL.Close()
}

// migrationLockID is the PostgreSQL advisory lock key used to serialise
// concurrent migration runs (e.g. two containers starting simultaneously).
const migrationLockID = 0x6472616b6b617200 // "drakkar\0"

// ApplyMigrations applies every *.sql file in dir that isn't yet recorded in
// schema_migrations, in filename order, each inside its own transaction. A
// Postgres advisory lock (migrationLockID) serializes concurrent callers --
// e.g. two Drakkar instances starting at once -- so only one ever applies a
// given migration; the rest re-check schema_migrations after acquiring the
// lock and skip it as a no-op.
func (db *DB) ApplyMigrations(ctx context.Context, dir string) error {
	return db.ApplyMigrationsFS(ctx, os.DirFS(dir))
}

// ApplyMigrationsFS is ApplyMigrations reading the *.sql files from fsys
// (the embedded migrations.FS in production).
func (db *DB) ApplyMigrationsFS(ctx context.Context, fsys fs.FS) error {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return fmt.Errorf("read migrations: %w", err)
	}
	if _, err := db.SQL.ExecContext(ctx, `create table if not exists schema_migrations (version text primary key, applied_at timestamptz not null default now())`); err != nil {
		return fmt.Errorf("ensure schema_migrations: %w", err)
	}
	var files []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		files = append(files, entry.Name())
	}
	sort.Strings(files)
	for _, name := range files {
		// Quick pre-check without locking — skip already-applied migrations cheaply.
		var exists bool
		if err := db.SQL.QueryRowContext(ctx, `select exists(select 1 from schema_migrations where version = $1)`, name).Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue
		}
		content, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		tx, err := db.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		// Exempt migrations from the pool-wide statement_timeout/lock_timeout
		// (60s/20s, see Open): a data migration or index build on a large
		// table can legitimately run longer, and the advisory lock below may
		// wait behind another instance applying a long migration. SET LOCAL
		// scopes this to this transaction only, so the pooled connection
		// reverts to the normal ceilings once it commits or rolls back.
		if _, err := tx.ExecContext(ctx, `set local statement_timeout = '30min'; set local lock_timeout = '10min'`); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("set migration timeouts: %w", err)
		}
		// Acquire a session-level advisory lock inside the transaction so that
		// only one concurrent Drakkar instance applies any given migration. The
		// lock is automatically released when the transaction commits or rolls back.
		if _, err := tx.ExecContext(ctx, `select pg_advisory_xact_lock($1)`, migrationLockID); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("acquire migration lock: %w", err)
		}
		// Re-check inside the lock in case another instance applied this migration
		// while we were waiting to acquire the lock.
		if err := tx.QueryRowContext(ctx, `select exists(select 1 from schema_migrations where version = $1)`, name).Scan(&exists); err != nil {
			_ = tx.Rollback()
			return err
		}
		if exists {
			_ = tx.Rollback()
			continue
		}
		if _, err := tx.ExecContext(ctx, string(content)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, `insert into schema_migrations(version) values ($1)`, name); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}
