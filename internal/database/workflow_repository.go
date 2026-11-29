package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/drakkar-media/drakkar/internal/ranking"
)

var (
	pgTextArrayEscaper      = strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	ambiguityWordSeparators = strings.NewReplacer(
		".", " ", "_", " ", "-", " ", ":", " ", ";", " ", ",", " ", "'", "",
	)
	releaseTitleSeparators = strings.NewReplacer(
		".", " ", "_", " ", "-", " ", "[", " ", "]", " ", "(", " ", ")", " ", "{", " ", "}", " ",
	)
)

// preDeleteVFRBySelectedRelease was a bulk pre-delete of virtual_file_ranges rows
// before cascading selected_release deletes. The virtual_file_ranges table was
// removed by migration 000041 (segment data is now inline in nzb_files), so this
// function is now a no-op kept for call-site compatibility.
func preDeleteVFRBySelectedRelease(_ context.Context, _ *sql.Tx, _ int64) error {
	return nil
}

// preDeleteVFRByLibraryItem was a bulk pre-delete of virtual_file_ranges rows.
// The virtual_file_ranges table was removed by migration 000041; no-op.
func preDeleteVFRByLibraryItem(_ context.Context, _ *sql.Tx, _ int64) error {
	return nil
}

// pgTextArray formats a Go string slice as a PostgreSQL text array literal.
func pgTextArray(vals []string) string {
	if len(vals) == 0 {
		return "{}"
	}
	parts := make([]string, len(vals))
	for i, v := range vals {
		// Escape double-quotes and backslashes inside array elements.
		escaped := pgTextArrayEscaper.Replace(v)
		parts[i] = `"` + escaped + `"`
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// ListMediaRequests returns every Seerr media request (movie or TV) joined
// with its most recent matching queue item and library item, if any, for
// display in the incoming-requests UI. Most recent request first.
func (db *DB) ListMediaRequests(ctx context.Context) ([]MediaRequestSummary, error) {
	rows, err := db.SQL.QueryContext(ctx, `
		select
			mr.id,
			coalesce(mr.external_id, ''),
			mr.request_type,
			coalesce(li.title, ''),
			coalesce(li.media_type, ''),
			li.id,
			qp.id,
			coalesce(qp.name, ''),
			coalesce(q.state, ''),
			mr.created_at
		from media_requests mr
		left join queue_items q on q.id = (
			select q2.id from queue_items q2
			where q2.idempotency_key in ('seerr-movie-' || coalesce(mr.external_id, ''), 'seerr-tv-' || coalesce(mr.external_id, ''))
			order by q2.id desc
			limit 1
		)
		left join library_items li on li.id = q.library_item_id
		left join quality_profiles qp on qp.id = li.quality_profile_id
		order by mr.created_at desc, mr.id desc`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []MediaRequestSummary
	for rows.Next() {
		var (
			item             MediaRequestSummary
			libraryItemID    sql.NullInt64
			qualityProfileID sql.NullInt64
			queueState       string
		)
		if err := rows.Scan(
			&item.ID,
			&item.ExternalID,
			&item.RequestType,
			&item.Title,
			&item.MediaType,
			&libraryItemID,
			&qualityProfileID,
			&item.QualityProfileName,
			&queueState,
			&item.CreatedAt,
		); err != nil {
			return nil, err
		}
		item.QueueState = QueueState(queueState)
		if libraryItemID.Valid {
			value := libraryItemID.Int64
			item.LibraryItemID = &value
		}
		if qualityProfileID.Valid {
			value := qualityProfileID.Int64
			item.QualityProfileID = &value
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// DetectMovieSearchConflict reports "metadata_conflict" when libraryItemID's
// movie shares its (title, release_year) with a different, better-identified
// movie (one that already has an IMDb ID while this one doesn't) cataloged
// under a different TMDB ID -- a likely duplicate/misidentified entry.
func (db *DB) DetectMovieSearchConflict(ctx context.Context, libraryItemID int64) (string, error) {
	var reason string
	err := db.SQL.QueryRowContext(ctx, `
		select coalesce((
			select 'metadata_conflict'
			from library_items li
			join movies m on m.id = li.movie_id
			join library_items li2 on li2.id <> li.id and li2.media_type = 'movie'
			join movies m2 on m2.id = li2.movie_id
			where li.id = $1
			  and li.media_type = 'movie'
			  and lower(trim(li2.title)) = lower(trim(li.title))
			  and coalesce(m2.release_year, 0) = coalesce(m.release_year, 0)
			  and coalesce(m2.tmdb_id, 0) <> coalesce(m.tmdb_id, 0)
			  and coalesce(m.imdb_id, '') = ''
			  and coalesce(m2.imdb_id, '') <> ''
			limit 1
		), '')`, libraryItemID,
	).Scan(&reason)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(reason), nil
}

// lockSeerrRequestUpsert serializes request and media identity reconciliation
// across processes. Sorting every key prevents deadlocks when requests share
// only one provider identity, such as TVDB/TMDB aliases for the same show.
func lockSeerrRequestUpsert(ctx context.Context, tx *sql.Tx, keys ...string) error {
	sort.Strings(keys)
	uniqueKeys := keys[:0]
	for _, key := range keys {
		if key == "" || (len(uniqueKeys) > 0 && key == uniqueKeys[len(uniqueKeys)-1]) {
			continue
		}
		uniqueKeys = append(uniqueKeys, key)
	}
	if len(uniqueKeys) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		select pg_advisory_xact_lock(hashtextextended(lock_key, 0))
		from unnest($1::text[]) as lock_keys(lock_key)
		order by lock_key`, pgTextArray(uniqueKeys))
	return err
}

// UpsertMovieRequest idempotently records an incoming Seerr movie request:
// finds or creates the movies/library_items rows for tmdbID and a
// media_requests row keyed by externalID, then (re)queues the item for
// search, reviving it if its queue item had previously failed. Returns the
// library_item ID and whether a new queue entry was created.
func (db *DB) UpsertMovieRequest(ctx context.Context, externalID string, tmdbID int64, title string, year int) (int64, bool, error) {
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()

	lockKeys := []string{"seerr-request:movie:" + externalID}
	if tmdbID > 0 {
		lockKeys = append(lockKeys, fmt.Sprintf("seerr-movie:tmdb:%d", tmdbID))
	}

	var requestID int64
	var requestExists bool
	locked := false
	for {
		err = tx.QueryRowContext(ctx, `select id from media_requests where external_id = $1 and request_type = 'movie'`, externalID).Scan(&requestID)
		requestExists = err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, false, err
		}
		if requestExists {
			var libraryItemID int64
			err = tx.QueryRowContext(ctx, `
				select li.id from library_items li
				join movies m on m.id = li.movie_id
				where m.tmdb_id = $1
				limit 1`, tmdbID).Scan(&libraryItemID)
			if err == nil {
				if err = tx.Commit(); err != nil {
					return 0, false, err
				}
				return libraryItemID, false, nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return 0, false, err
			}
			// The movie lookup by tmdb_id found nothing, but this request was
			// already tracked -- check whether it's still durably associated with
			// a library item via its own queue_items row before assuming the
			// library item is genuinely gone. This distinguishes "library item
			// deleted, needs recreating" from "Seerr/TMDB now reports a different
			// tmdb_id for the same, still-fully-intact request" (confirmed live
			// 2026-08-09: a TMDB ID merge/redirect made Seerr report a different
			// tmdb_id for an already-fulfilled movie request; the naive "recreate"
			// fallback below tried inserting a second movie/library_item/
			// queue_item for it, colliding on idempotency_key -- which is keyed by
			// externalID and unaffected by tmdb_id drift -- permanently jamming
			// every future sync on that same conflict). If this request's own
			// queue_items row still exists, its library_item_id is definitionally
			// correct for this request regardless of what tmdb_id Seerr reports
			// today.
			var existingLibraryItemID int64
			err = tx.QueryRowContext(ctx, `
				select library_item_id from queue_items where idempotency_key = $1`,
				"seerr-movie-"+externalID).Scan(&existingLibraryItemID)
			if err == nil {
				if err = tx.Commit(); err != nil {
					return 0, false, err
				}
				return existingLibraryItemID, false, nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return 0, false, err
			}
			// The media_request row exists but its movie/library_item is
			// genuinely gone (e.g. the user deleted it from the library, and its
			// queue_items row was cascade-deleted along with it) — fall through
			// and recreate it below instead of silently no-op'ing on every future
			// sync for this externalID.
			err = nil
		}
		if locked {
			break
		}
		if err = lockSeerrRequestUpsert(ctx, tx, lockKeys...); err != nil {
			return 0, false, err
		}
		locked = true
	}
	blocked, err := mediaCleanupBlocksRequest(ctx, tx, "movie", externalID, tmdbID)
	if err != nil {
		return 0, false, err
	}
	if blocked {
		return 0, false, nil
	}

	var movieID int64
	movieCreated := false
	err = tx.QueryRowContext(ctx, `select id from movies where tmdb_id = $1`, tmdbID).Scan(&movieID)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, `
			insert into movies (tmdb_id, title, release_year)
			values ($1, $2, $3)
			returning id`, tmdbID, title, year).Scan(&movieID)
		movieCreated = err == nil
	}
	if err != nil {
		return 0, false, err
	}

	var libraryItemID int64
	err = tx.QueryRowContext(ctx, `select id from library_items where movie_id = $1 limit 1`, movieID).Scan(&libraryItemID)
	if errors.Is(err, sql.ErrNoRows) {
		profileID := db.resolveDefaultQualityProfileID(ctx, "movie")
		err = tx.QueryRowContext(ctx, `
			insert into library_items (media_type, movie_id, title, quality_profile_id)
			values ('movie', $1, $2, $3)
			returning id`, movieID, title, profileID).Scan(&libraryItemID)
	}
	if err != nil {
		return 0, false, err
	}

	if !requestExists {
		if err = tx.QueryRowContext(ctx, `
			insert into media_requests (external_id, request_type)
			values ($1, 'movie')
			on conflict (external_id, request_type) do update
			set external_id = excluded.external_id
			returning id`, externalID).Scan(&requestID); err != nil {
			return 0, false, err
		}
	}
	if _, err = tx.ExecContext(ctx, `
		insert into queue_items (library_item_id, state, idempotency_key)
		values ($1, $2, $3)
		on conflict (library_item_id) do update set
			state      = case when queue_items.state = 'failed' then 'requested' else queue_items.state end,
			updated_at = case when queue_items.state = 'failed' then now() else queue_items.updated_at end`,
		libraryItemID, QueueRequested, "seerr-movie-"+externalID,
	); err != nil {
		return 0, false, err
	}

	if err = tx.Commit(); err != nil {
		return 0, false, err
	}
	if movieCreated {
		db.invalidateCatalogAmbiguityIndex()
	}
	return libraryItemID, true, nil
}

// MovieEnrichment carries all enrichable movie fields from TMDB/Seerr.
type MovieEnrichment struct {
	TMDBID              int64
	Title               string
	OriginalTitle       string
	Year                int
	ReleaseDate         string // "YYYY-MM-DD"
	IMDbID              string
	Overview            string
	Tagline             string
	Status              string // "Released", "In Production", etc.
	ContentRating       string // "PG-13", "R", etc.
	OriginalLanguage    string
	RuntimeMinutes      int
	PosterURL           string
	BackdropURL         string
	TrailerURL          string
	Genres              []string
	AlternativeTitles   []string
	ProductionCompanies []string
	Popularity          float64
	VoteAverage         float64
	VoteCount           int
	Budget              int64
	Revenue             int64
	CastJSON            []byte // JSON: [{name,character,profile_url}]
	RawTMDB             []byte // full /movie/:id TMDB JSON response
}

// EnrichMovieMetadata is a narrow-field convenience wrapper around
// EnrichMovieFull for callers that only have the basic TMDB fields on hand.
func (db *DB) EnrichMovieMetadata(ctx context.Context, libraryItemID, tmdbID int64, title string, year int, imdbID string) error {
	return db.EnrichMovieFull(ctx, libraryItemID, MovieEnrichment{
		TMDBID: tmdbID, Title: title, Year: year, IMDbID: imdbID,
	})
}

// EnrichMovieFull applies a MovieEnrichment payload to the movie backing
// libraryItemID, overwriting each column only when the incoming value is
// non-zero/non-empty so a partial payload never clobbers known data with
// blanks, and syncs library_items.title when a new title is provided.
func (db *DB) EnrichMovieFull(ctx context.Context, libraryItemID int64, e MovieEnrichment) error {
	var releaseDate *string
	if e.ReleaseDate != "" {
		releaseDate = &e.ReleaseDate
	}
	var castJSON, rawTMDB interface{}
	if len(e.CastJSON) > 0 {
		castJSON = e.CastJSON
	}
	if len(e.RawTMDB) > 0 {
		rawTMDB = e.RawTMDB
	}
	result, err := db.SQL.ExecContext(ctx, `
		update movies m
		set tmdb_id              = case when $2::bigint > 0 then $2::bigint else m.tmdb_id end,
		    title                = case when $3 <> ''  then $3  else m.title                end,
		    original_title       = case when $4 <> ''  then $4  else m.original_title       end,
		    release_year         = case when $5 > 0    then $5  else m.release_year         end,
		    imdb_id              = case when $6 <> ''  then $6  else m.imdb_id              end,
		    overview             = case when $7 <> ''  then $7  else m.overview             end,
		    original_language    = case when $8 <> ''  then $8  else m.original_language    end,
		    runtime_minutes      = case when $9 > 0    then $9  else m.runtime_minutes      end,
		    poster_url           = case when $10 <> '' then $10 else m.poster_url           end,
		    backdrop_url         = case when $11 <> '' then $11 else m.backdrop_url         end,
		    popularity           = case when $12 > 0   then $12 else m.popularity           end,
		    vote_average         = case when $13 > 0   then $13 else m.vote_average         end,
		    genres               = case when array_length($14::text[], 1) > 0 then $14::text[] else m.genres end,
		    alternative_titles   = case when array_length($15::text[], 1) > 0 then $15::text[] else m.alternative_titles end,
		    tagline              = case when $16 <> '' then $16 else m.tagline              end,
		    status               = case when $17 <> '' then $17 else m.status               end,
		    content_rating       = case when $18 <> '' then $18 else m.content_rating       end,
		    trailer_url          = case when $19 <> '' then $19 else m.trailer_url          end,
		    vote_count           = case when $20::bigint > 0 then $20::bigint else m.vote_count  end,
		    budget               = case when $21::bigint > 0 then $21::bigint else m.budget      end,
		    revenue              = case when $22::bigint > 0 then $22::bigint else m.revenue     end,
		    production_companies = case when array_length($23::text[], 1) > 0 then $23::text[] else m.production_companies end,
		    release_date         = case when $24::date is not null then $24::date else m.release_date end,
		    cast_json            = case when $25::jsonb is not null then $25::jsonb else m.cast_json end,
		    raw_tmdb             = case when $26::jsonb is not null then $26::jsonb else m.raw_tmdb end
		from library_items li
		where li.id = $1
		  and li.movie_id = m.id`,
		libraryItemID,
		e.TMDBID, e.Title, e.OriginalTitle, e.Year, e.IMDbID,
		e.Overview, e.OriginalLanguage, e.RuntimeMinutes,
		e.PosterURL, e.BackdropURL, e.Popularity, e.VoteAverage,
		pgTextArray(e.Genres), pgTextArray(e.AlternativeTitles),
		e.Tagline, e.Status, e.ContentRating, e.TrailerURL,
		e.VoteCount, e.Budget, e.Revenue, pgTextArray(e.ProductionCompanies),
		releaseDate, castJSON, rawTMDB,
	)
	if err != nil {
		return err
	}
	if rows, rowsErr := result.RowsAffected(); rowsErr != nil {
		return rowsErr
	} else if rows == 0 {
		return sql.ErrNoRows
	}
	if strings.TrimSpace(e.Title) != "" || len(e.AlternativeTitles) > 0 {
		db.invalidateCatalogAmbiguityIndex()
	}
	if strings.TrimSpace(e.Title) != "" {
		if _, err = db.SQL.ExecContext(ctx, `update library_items set title = $2 where id = $1`, libraryItemID, e.Title); err != nil {
			return err
		}
	}
	return nil
}

// UpsertEpisodeRequest idempotently records an incoming Seerr TV episode
// request: resolves or creates the tv_shows row (by tvdb_id, falling back to
// tmdb_id if tvdb_id already belongs to a different show), the episodes row,
// and the library_items row, then a media_requests row keyed by externalID,
// and (re)queues the item for search. Mirrors UpsertMovieRequest.
func (db *DB) UpsertEpisodeRequest(ctx context.Context, externalID string, tvdbID, tmdbID int64, show string, year, season, episode int, episodeTitle string) (int64, bool, error) {
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()

	lockKeys := []string{"seerr-request:tv:" + externalID}
	if tvdbID > 0 {
		lockKeys = append(lockKeys, fmt.Sprintf("seerr-show:tvdb:%d", tvdbID))
	}
	if tmdbID > 0 {
		lockKeys = append(lockKeys, fmt.Sprintf("seerr-show:tmdb:%d", tmdbID))
	}

	var requestID int64
	var requestExists bool
	locked := false
	for {
		err = tx.QueryRowContext(ctx, `select id from media_requests where external_id = $1 and request_type = 'tv'`, externalID).Scan(&requestID)
		requestExists = err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, false, err
		}
		if requestExists {
			var libraryItemID int64
			err = tx.QueryRowContext(ctx, `
				select li.id from library_items li
				join episodes e on e.id = li.episode_id
				join tv_shows ts on ts.id = e.tv_show_id
				where ts.tvdb_id = $1 and e.season_number = $2 and e.episode_number = $3
				limit 1`, tvdbID, season, episode).Scan(&libraryItemID)
			if errors.Is(err, sql.ErrNoRows) && tmdbID > 0 {
				// TMDB-only show: tvdb_id is NULL, fall back to tmdb_id lookup.
				err = tx.QueryRowContext(ctx, `
					select li.id from library_items li
					join episodes e on e.id = li.episode_id
					join tv_shows ts on ts.id = e.tv_show_id
					where ts.tmdb_id = $1 and e.season_number = $2 and e.episode_number = $3
					limit 1`, tmdbID, season, episode).Scan(&libraryItemID)
			}
			if err == nil {
				if err = tx.Commit(); err != nil {
					return 0, false, err
				}
				return libraryItemID, false, nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return 0, false, err
			}
			// See the matching comment in UpsertMovieRequest: check this
			// request's own queue_items row before assuming the episode/
			// library_item is genuinely gone, so a tvdb_id/tmdb_id drift on an
			// already-fulfilled request doesn't try to insert a duplicate
			// library_item/queue_item that collides on idempotency_key (which is
			// keyed by externalID, not by tvdb_id/tmdb_id).
			var existingLibraryItemID int64
			err = tx.QueryRowContext(ctx, `
				select library_item_id from queue_items where idempotency_key = $1`,
				"seerr-tv-"+externalID).Scan(&existingLibraryItemID)
			if err == nil {
				if err = tx.Commit(); err != nil {
					return 0, false, err
				}
				return existingLibraryItemID, false, nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return 0, false, err
			}
			// The media_request row exists but its episode/library_item is
			// genuinely gone (e.g. the user deleted it from the library, and its
			// queue_items row was cascade-deleted along with it) — fall through
			// and recreate it below instead of silently no-op'ing on every future
			// sync for this externalID.
			err = nil
		}
		if locked {
			break
		}
		if err = lockSeerrRequestUpsert(ctx, tx, lockKeys...); err != nil {
			return 0, false, err
		}
		locked = true
	}
	blocked, err := mediaCleanupBlocksRequest(ctx, tx, "tv", externalID, tmdbID)
	if err != nil {
		return 0, false, err
	}
	if blocked {
		return 0, false, nil
	}

	var showID int64
	var existingTmdbID int64
	showCreated := false
	err = tx.QueryRowContext(ctx, `select id, coalesce(tmdb_id, 0) from tv_shows where tvdb_id = $1`, tvdbID).Scan(&showID, &existingTmdbID)
	if err == nil && tmdbID > 0 && existingTmdbID > 0 && existingTmdbID != tmdbID {
		// tvdb_id found but belongs to a different show (tmdb_id mismatch) — look up by tmdb_id instead
		err = tx.QueryRowContext(ctx, `select id from tv_shows where tmdb_id = $1`, tmdbID).Scan(&showID)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRowContext(ctx, `
				insert into tv_shows (tmdb_id, title, release_year)
				values ($1, $2, $3)
				returning id`, tmdbID, show, year).Scan(&showID)
			showCreated = err == nil
		}
	} else if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, `
			insert into tv_shows (tvdb_id, tmdb_id, title, release_year)
			values ($1, $2, $3, $4)
			returning id`, tvdbID, tmdbID, show, year).Scan(&showID)
		showCreated = err == nil
	}
	if err != nil {
		return 0, false, err
	}
	if ok, err := seasonWithinKnownShowBounds(ctx, tx, showID, season); err != nil {
		return 0, false, err
	} else if !ok {
		return 0, false, nil
	}

	var episodeID int64
	err = tx.QueryRowContext(ctx, `
		select id from episodes
		where tv_show_id = $1 and season_number = $2 and episode_number = $3`,
		showID, season, episode).Scan(&episodeID)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, `
			insert into episodes (tv_show_id, season_number, episode_number, tvdb_id, tmdb_id, title)
			values ($1, $2, $3, $4, $5, $6)
			returning id`, showID, season, episode, tvdbID, tmdbID, episodeTitle).Scan(&episodeID)
	}
	if err != nil {
		return 0, false, err
	}

	var libraryItemID int64
	title := show
	if season > 0 && episode > 0 {
		title = fmt.Sprintf("%s S%02dE%02d", show, season, episode)
	}
	err = tx.QueryRowContext(ctx, `select id from library_items where episode_id = $1 limit 1`, episodeID).Scan(&libraryItemID)
	if errors.Is(err, sql.ErrNoRows) {
		profileID := db.resolveDefaultQualityProfileID(ctx, "episode")
		err = tx.QueryRowContext(ctx, `
			insert into library_items (media_type, episode_id, title, quality_profile_id)
			values ('episode', $1, $2, $3)
			returning id`, episodeID, title, profileID).Scan(&libraryItemID)
	}
	if err != nil {
		return 0, false, err
	}

	if !requestExists {
		if err = tx.QueryRowContext(ctx, `
			insert into media_requests (external_id, request_type)
			values ($1, 'tv')
			on conflict (external_id, request_type) do update
			set external_id = excluded.external_id
			returning id`, externalID).Scan(&requestID); err != nil {
			return 0, false, err
		}
	}
	if _, err = tx.ExecContext(ctx, `
		insert into queue_items (library_item_id, state, idempotency_key)
		values ($1, $2, $3)
		on conflict (library_item_id) do update set
			state      = case when queue_items.state = 'failed' then 'requested' else queue_items.state end,
			updated_at = case when queue_items.state = 'failed' then now() else queue_items.updated_at end`,
		libraryItemID, QueueRequested, "seerr-tv-"+externalID,
	); err != nil {
		return 0, false, err
	}

	if err = tx.Commit(); err != nil {
		return 0, false, err
	}
	if showCreated {
		db.invalidateCatalogAmbiguityIndex()
	}
	return libraryItemID, true, nil
}

// mediaCleanupBlocksRequest prevents stale Seerr snapshots from recreating
// media while deletion cleanup is pending. Completed jobs only block request
// IDs deleted with that job, allowing a later intentional request for the same
// TMDB item to use its new Seerr ID normally.
func mediaCleanupBlocksRequest(ctx context.Context, tx *sql.Tx, mediaType, externalID string, tmdbID int64) (bool, error) {
	var blocked bool
	err := tx.QueryRowContext(ctx, `
		select exists (
			select 1
			from media_cleanup_jobs
			where media_type = $1
			  and (
			      $2 = any(external_request_ids)
			      or (completed_at is null and $3::bigint > 0 and tmdb_id = $3::bigint)
			  )
		)`, mediaType, externalID, tmdbID).Scan(&blocked)
	return blocked, err
}

// TVShowEnrichment carries all enrichable TV show fields from TMDB/TVDB/Seerr.
type TVShowEnrichment struct {
	TMDBID              int64
	ShowTitle           string
	OriginalName        string
	Year                int
	FirstAirDate        string // "YYYY-MM-DD"
	LastAirDate         string // "YYYY-MM-DD"
	IMDbID              string
	Overview            string
	Tagline             string
	Status              string // "Returning Series", "Ended", etc.
	ContentRating       string // "TV-MA", "TV-14", etc.
	OriginalLanguage    string
	Network             string
	EpisodeRunTime      int
	NumberOfSeasons     int
	NumberOfEpisodes    int
	InProduction        bool
	PosterURL           string
	BackdropURL         string
	TrailerURL          string
	Genres              []string
	AlternativeTitles   []string
	ProductionCompanies []string
	Popularity          float64
	VoteAverage         float64
	VoteCount           int
	CastJSON            []byte // JSON: [{name,character,profile_url}]
	RawTMDB             []byte
}

// EnrichEpisodeMetadata is a narrow-field convenience wrapper around
// EnrichTVFull for callers that only have the basic TMDB fields on hand.
func (db *DB) EnrichEpisodeMetadata(ctx context.Context, libraryItemID, tmdbID int64, show string, year int, imdbID, episodeTitle string) error {
	return db.EnrichTVFull(ctx, libraryItemID, episodeTitle, TVShowEnrichment{
		TMDBID: tmdbID, ShowTitle: show, Year: year, IMDbID: imdbID,
	})
}

// EnrichTVFull applies a TVShowEnrichment payload to the show backing
// libraryItemID (and the episode title, if provided), overwriting each
// column only when non-zero/non-empty, and recomputes library_items.title
// from the show title and season/episode numbers.
func (db *DB) EnrichTVFull(ctx context.Context, libraryItemID int64, episodeTitle string, e TVShowEnrichment) error {
	var firstAirDate, lastAirDate *string
	if e.FirstAirDate != "" {
		firstAirDate = &e.FirstAirDate
	}
	if e.LastAirDate != "" {
		lastAirDate = &e.LastAirDate
	}
	var castJSON, rawTMDB interface{}
	if len(e.CastJSON) > 0 {
		castJSON = e.CastJSON
	}
	if len(e.RawTMDB) > 0 {
		rawTMDB = e.RawTMDB
	}
	result, err := db.SQL.ExecContext(ctx, `
		update tv_shows tv
		set tmdb_id              = case when $2::bigint > 0 then $2::bigint else tv.tmdb_id end,
		    title                = case when $3 <> ''  then $3  else tv.title                end,
		    original_name        = case when $4 <> ''  then $4  else tv.original_name        end,
		    release_year         = case when $5 > 0    then $5  else tv.release_year         end,
		    imdb_id              = case when $6 <> ''  then $6  else tv.imdb_id              end,
		    overview             = case when $7 <> ''  then $7  else tv.overview             end,
		    original_language    = case when $8 <> ''  then $8  else tv.original_language    end,
		    network              = case when $9 <> ''  then $9  else tv.network              end,
		    status               = case when $10 <> '' then $10 else tv.status               end,
		    episode_run_time     = case when $11 > 0   then $11 else tv.episode_run_time     end,
		    number_of_seasons    = case when $12 > 0   then $12 else tv.number_of_seasons    end,
		    number_of_episodes   = case when $13 > 0   then $13 else tv.number_of_episodes   end,
		    poster_url           = case when $14 <> '' then $14 else tv.poster_url           end,
		    backdrop_url         = case when $15 <> '' then $15 else tv.backdrop_url         end,
		    popularity           = case when $16 > 0   then $16 else tv.popularity           end,
		    genres               = case when array_length($17::text[], 1) > 0 then $17::text[] else tv.genres end,
		    alternative_titles   = case when array_length($18::text[], 1) > 0 then $18::text[] else tv.alternative_titles end,
		    tagline              = case when $19 <> '' then $19 else tv.tagline              end,
		    content_rating       = case when $20 <> '' then $20 else tv.content_rating       end,
		    trailer_url          = case when $21 <> '' then $21 else tv.trailer_url          end,
		    vote_average         = case when $22 > 0   then $22 else tv.vote_average         end,
		    vote_count           = case when $23::bigint > 0 then $23::bigint else tv.vote_count end,
		    in_production        = $24,
		    production_companies = case when array_length($25::text[], 1) > 0 then $25::text[] else tv.production_companies end,
		    first_air_date       = case when $26::date is not null then $26::date else tv.first_air_date end,
		    last_air_date        = case when $27::date is not null then $27::date else tv.last_air_date  end,
		    cast_json            = case when $28::jsonb is not null then $28::jsonb else tv.cast_json end,
		    raw_tmdb             = case when $29::jsonb is not null then $29::jsonb else tv.raw_tmdb end
		from library_items li
		join episodes ep on ep.id = li.episode_id
		where li.id = $1
		  and ep.tv_show_id = tv.id`,
		libraryItemID,
		e.TMDBID, e.ShowTitle, e.OriginalName, e.Year, e.IMDbID,
		e.Overview, e.OriginalLanguage, e.Network, e.Status,
		e.EpisodeRunTime, e.NumberOfSeasons, e.NumberOfEpisodes,
		e.PosterURL, e.BackdropURL, e.Popularity,
		pgTextArray(e.Genres), pgTextArray(e.AlternativeTitles),
		e.Tagline, e.ContentRating, e.TrailerURL,
		e.VoteAverage, e.VoteCount, e.InProduction,
		pgTextArray(e.ProductionCompanies),
		firstAirDate, lastAirDate, castJSON, rawTMDB,
	)
	if err != nil {
		return err
	}
	if rows, rowsErr := result.RowsAffected(); rowsErr != nil {
		return rowsErr
	} else if rows == 0 {
		return sql.ErrNoRows
	}
	if strings.TrimSpace(e.ShowTitle) != "" || len(e.AlternativeTitles) > 0 {
		db.invalidateCatalogAmbiguityIndex()
	}
	if strings.TrimSpace(episodeTitle) != "" {
		if _, err = db.SQL.ExecContext(ctx, `
			update episodes
			set title = $2
			where id = (select episode_id from library_items where id = $1)`, libraryItemID, episodeTitle,
		); err != nil {
			return err
		}
	}
	if strings.TrimSpace(e.ShowTitle) == "" {
		return nil
	}
	// Show metadata is fetched once per show. Keep every episode's denormalized
	// library title synchronized instead of requiring one enrichment write per
	// newly created episode.
	if _, err = db.SQL.ExecContext(ctx, `
		update library_items li
		set title = case
		    when ep.season_number > 0 and ep.episode_number > 0 then
		        $2 || ' S' || lpad(ep.season_number::text, 2, '0') || 'E' || lpad(ep.episode_number::text, 2, '0')
		    else $2
		end
		from episodes ep
		where li.episode_id = ep.id
		  and ep.tv_show_id = (
		      select representative.tv_show_id
		      from library_items representative_item
		      join episodes representative on representative.id = representative_item.episode_id
		      where representative_item.id = $1
		  )`, libraryItemID, e.ShowTitle,
	); err != nil {
		return err
	}
	return nil
}

// GetLibrarySearchInput assembles the movie/TV metadata a search pass needs
// for libraryItemID from whichever of movies/episodes/tv_shows applies, and
// filters the alternate titles through filterAmbiguousAlternateTitles.
func (db *DB) GetLibrarySearchInput(ctx context.Context, libraryItemID int64) (LibrarySearchInput, error) {
	var (
		item                            LibrarySearchInput
		releaseDate, seasonFirstAirDate sql.NullTime
	)
	err := db.SQL.QueryRowContext(ctx, `
		select
			li.id,
			li.media_type,
			li.available,
			coalesce(li.title, ''),
			coalesce(m.imdb_id, ''),
			coalesce(m.id, 0),
			coalesce(m.release_year, 0),
			coalesce(m.tmdb_id, 0),
			coalesce(tv.title, ''),
			coalesce(e.title, ''),
			coalesce(tv.imdb_id, ''),
			coalesce(tv.tvdb_id, 0),
			coalesce(tv.tmdb_id, 0),
			coalesce(tv.release_year, 0),
			coalesce(e.season_number, 0),
			coalesce(e.episode_number, 0),
			coalesce(tv.id, 0),
			coalesce(m.alternative_titles, '{}') || coalesce(tv.alternative_titles, '{}'),
			coalesce(m.runtime_minutes, 0),
			coalesce(extract(year from e.air_date)::int, 0),
			coalesce(e.air_date, m.release_date),
			(select min(e2.air_date) from episodes e2
			  where e2.tv_show_id = e.tv_show_id and e2.season_number = e.season_number),
			coalesce(tv.monitoring_mode, '')
		from library_items li
		left join movies m on m.id = li.movie_id
		left join episodes e on e.id = li.episode_id
		left join tv_shows tv on tv.id = e.tv_show_id
		where li.id = $1`, libraryItemID,
	).Scan(
		&item.LibraryItemID,
		&item.MediaType,
		&item.Available,
		&item.Title,
		&item.IMDbID,
		&item.MovieID,
		&item.MovieYear,
		&item.MovieTMDBID,
		&item.ShowTitle,
		&item.EpisodeTitle,
		&item.ShowIMDbID,
		&item.ShowTVDBID,
		&item.ShowTMDBID,
		&item.ShowYear,
		&item.SeasonNumber,
		&item.EpisodeNumber,
		&item.TVShowID,
		pgTextArrayScan(&item.AlternateTitles),
		&item.RuntimeMinutes,
		&item.EpisodeYear,
		&releaseDate,
		&seasonFirstAirDate,
		&item.MonitoringMode,
	)
	if err != nil {
		return item, err
	}
	if releaseDate.Valid {
		item.ReleaseDate = releaseDate.Time
	}
	if seasonFirstAirDate.Valid {
		item.SeasonFirstAirDate = seasonFirstAirDate.Time
	}
	item.AlternateTitles, err = db.filterAmbiguousAlternateTitles(ctx, item.AlternateTitles, item.TVShowID, item.MovieID)
	return item, err
}

// firstNormalizedWord returns the lowercased first word of a title, splitting
// on the same separator characters ranking.normalizeText treats as word
// boundaries (space, colon, hyphen, etc). Used only to detect ambiguous
// single-word alternate titles below -- it doesn't need to be a byte-for-byte
// match of ranking's tokenizer, just consistent enough to catch "Daredevil"
// as the first word of "Daredevil: Born Again".
func firstNormalizedWord(s string) string {
	fields := strings.Fields(strings.ToLower(ambiguityWordSeparators.Replace(s)))
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

type catalogEntityKind uint8

const (
	catalogEntityTVShow catalogEntityKind = iota + 1
	catalogEntityMovie
)

type catalogEntity struct {
	kind catalogEntityKind
	id   int64
}

// catalogAmbiguityIndex stores how many distinct catalog entities use each
// normalized first word. entityFirstWords lets a search subtract its own
// movie/show before deciding whether an alias collides with another entity.
// All maps and slices are immutable after publication through DB's atomic
// cache pointer.
type catalogAmbiguityIndex struct {
	firstWordEntityCounts map[string]int
	entityFirstWords      map[catalogEntity][]string
}

func (index *catalogAmbiguityIndex) ambiguous(firstWord string, excluded catalogEntity) bool {
	count := index.firstWordEntityCounts[firstWord]
	for _, ownWord := range index.entityFirstWords[excluded] {
		if ownWord == firstWord {
			count--
			break
		}
	}
	return count > 0
}

// getCatalogAmbiguityIndex returns the immutable cached title index, building
// it once when a search first needs one-word alias disambiguation. The build
// mutex also coordinates invalidation so a metadata write cannot be followed
// by publication of a stale in-flight rebuild.
func (db *DB) getCatalogAmbiguityIndex(ctx context.Context) (*catalogAmbiguityIndex, error) {
	if index := db.catalogAmbiguity.Load(); index != nil {
		return index, nil
	}

	db.catalogAmbiguityMu.Lock()
	defer db.catalogAmbiguityMu.Unlock()
	if index := db.catalogAmbiguity.Load(); index != nil {
		return index, nil
	}

	rows, err := db.SQL.QueryContext(ctx, `
		select entity_kind, entity_id, title
		from (
			select 1::smallint as entity_kind, tv.id as entity_id, tv.title
			from tv_shows tv
			union all
			select 1::smallint, tv.id, alternate.title
			from tv_shows tv
			cross join lateral unnest(coalesce(tv.alternative_titles, '{}'::text[])) as alternate(title)
			union all
			select 2::smallint, movie.id, movie.title
			from movies movie
			union all
			select 2::smallint, movie.id, alternate.title
			from movies movie
			cross join lateral unnest(coalesce(movie.alternative_titles, '{}'::text[])) as alternate(title)
		) catalog_titles
		where btrim(title) <> ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	index := &catalogAmbiguityIndex{
		firstWordEntityCounts: make(map[string]int),
		entityFirstWords:      make(map[catalogEntity][]string),
	}
	type entityWord struct {
		entity catalogEntity
		word   string
	}
	seen := make(map[entityWord]struct{})
	for rows.Next() {
		var (
			kindValue int
			entityID  int64
			title     string
		)
		if err := rows.Scan(&kindValue, &entityID, &title); err != nil {
			return nil, err
		}
		word := firstNormalizedWord(title)
		if word == "" {
			continue
		}
		entity := catalogEntity{kind: catalogEntityKind(kindValue), id: entityID}
		pair := entityWord{entity: entity, word: word}
		if _, exists := seen[pair]; exists {
			continue
		}
		seen[pair] = struct{}{}
		index.firstWordEntityCounts[word]++
		index.entityFirstWords[entity] = append(index.entityFirstWords[entity], word)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	db.catalogAmbiguity.Store(index)
	return index, nil
}

// invalidateCatalogAmbiguityIndex clears the cached title index after a
// committed movie/show insert or metadata update. Taking the build mutex
// ensures an older concurrent rebuild cannot publish after this invalidation.
func (db *DB) invalidateCatalogAmbiguityIndex() {
	db.catalogAmbiguityMu.Lock()
	db.catalogAmbiguity.Store(nil)
	db.catalogAmbiguityMu.Unlock()
}

// filterAmbiguousAlternateTitles drops single-word alternate titles that
// prefix-match some OTHER catalogued show/movie's title (e.g. TMDB lists a
// bare "Daredevil" alternate title for "Marvel's Daredevil" (2015), but
// "Daredevil: Born Again" (2025) is a separately catalogued show whose title
// also starts with the word "Daredevil"). Single-word titles are matched by
// titlesWordMatch's prefix-tolerant comparison against the FULL candidate
// release title, so a bare alias like "Daredevil" trivially matches any
// release whose title starts with that word regardless of what show it
// actually belongs to -- unlike a multi-word alias ("Marvel's Daredevil"),
// which still requires the rest of the words to line up too. Multi-word
// alternate titles are left untouched; this only removes the single-word
// ambiguous ones. The immutable catalog index is shared across searches and
// invalidated by movie/show writes, avoiding repeated full-catalog queries
// while keeping title text out of SQL LIKE/regex expressions.
func (db *DB) filterAmbiguousAlternateTitles(ctx context.Context, titles []string, excludeTVShowID, excludeMovieID int64) ([]string, error) {
	hasSingleWord := false
	for _, title := range titles {
		if len(strings.Fields(title)) == 1 {
			hasSingleWord = true
			break
		}
	}
	if !hasSingleWord {
		return titles, nil
	}

	index, err := db.getCatalogAmbiguityIndex(ctx)
	if err != nil {
		return nil, err
	}
	excluded := catalogEntity{kind: catalogEntityMovie, id: excludeMovieID}
	if excludeTVShowID > 0 {
		excluded = catalogEntity{kind: catalogEntityTVShow, id: excludeTVShowID}
	}

	out := make([]string, 0, len(titles))
	for _, title := range titles {
		if len(strings.Fields(title)) != 1 {
			out = append(out, title)
			continue
		}
		if index.ambiguous(firstNormalizedWord(title), excluded) {
			continue
		}
		out = append(out, title)
	}
	return out, nil
}

// GetQueueRetryTarget loads the queue_items/library_items state needed to
// decide how to retry a specific queue item.
func (db *DB) GetQueueRetryTarget(ctx context.Context, queueItemID int64) (QueueRetryTarget, error) {
	var item QueueRetryTarget
	var selectedRelease sql.NullInt64
	err := db.SQL.QueryRowContext(ctx, `
		select
			q.id,
			q.library_item_id,
			q.selected_release_id,
			li.media_type,
			q.idempotency_key,
			q.state
		from queue_items q
		join library_items li on li.id = q.library_item_id
		where q.id = $1`, queueItemID,
	).Scan(&item.QueueItemID, &item.LibraryItemID, &selectedRelease, &item.MediaType, &item.IdempotencyKey, &item.State)
	if err != nil {
		return QueueRetryTarget{}, err
	}
	if selectedRelease.Valid {
		value := selectedRelease.Int64
		item.SelectedReleaseID = &value
	}
	return item, nil
}

// ListPendingLibrarySearchTargets returns the library items that are due for
// a Hydra2 search pass right now: unavailable items whose last search is past
// its cooldown, items with a release already selected but stuck in
// 'requested' (resume candidates for immediate dispatch), and items stranded
// in 'selected' with no download started yet. releaseGraceHours delays movies
// and episodes whose release/air date is still in the future (plus a grace
// window, since a title can post hours after the nominal calendar date).
//
// The retry cooldown escalates with consecutive_failure_searches so an item
// that has exhausted every known candidate many times over backs off hard
// instead of being re-searched every pass at the same cadence as a
// still-plausible pending item, protecting the shared Hydra2 rate limit.
func (db *DB) ListPendingLibrarySearchTargets(ctx context.Context, releaseGraceHours int) ([]PendingLibrarySearchTarget, error) {
	rows, err := db.SQL.QueryContext(ctx, `
		select item.library_item_id, item.media_type, coalesce(item.tv_show_id, 0), coalesce(item.season_number, 0), item.selected, coalesce(item.selected_release_id, 0), coalesce(item.external_url, ''), item.state, item.updated_at, item.dispatch_attempt_count, item.dispatch_backoff_until
		from (
			select distinct on (q.library_item_id)
				q.library_item_id,
				li.media_type,
				tv.id as tv_show_id,
				ep.season_number,
				(q.selected_release_id is not null and q.state in ($1, $3)) as selected,
				q.selected_release_id,
				rc.external_url,
				q.state,
				q.updated_at,
				q.dispatch_attempt_count,
				q.dispatch_backoff_until,
				q.created_at,
				q.id
			from queue_items q
			join library_items li on li.id = q.library_item_id
			left join episodes ep on ep.id = li.episode_id
			left join tv_shows tv on tv.id = ep.tv_show_id
			left join selected_releases sr on sr.id = q.selected_release_id
			left join release_candidates rc on rc.id = sr.release_candidate_id
			where li.media_type in ('movie', 'episode', 'tv')
			  and not q.on_hold
			  and (
			    -- Normal pending items: no release selected yet. Scoped by
			    -- selected_release_id is null, not li.available -- a healthy
			    -- available item always has a selected_release_id (set by
			    -- MarkReleaseAvailable / FulfillEpisodeLibraryItem / season-pack
			    -- fulfillment), so available=true with no selected_release_id
			    -- is itself always an anomaly (e.g. a queue item bounced back
			    -- to requested by ClearQueueSelectedRelease after the item was
			    -- already marked available some other way) that a fresh search
			    -- can only fix, never break. Requiring available=false here
			    -- used to permanently exclude these ~37 orphaned rows from ever
			    -- being searched again, on top of the ~340 resume/stranded rows
			    -- fixed by scoping available=false out of the other two
			    -- branches below. Confirmed live 2026-08-10.
			    -- last_searched_at cooldown (1 h) mirrors Sonarr/Radarr LastSearchTime:
			    -- once searched, skip until the cooldown expires to avoid hammering Hydra2.
			    -- The cooldown escalates with consecutive_failure_searches (reset to 0 on
			    -- any successful selection) instead of staying flat at 1h forever — an item
			    -- that has exhausted every known candidate many times running is very likely
			    -- never going to resolve on its own, so back off hard rather than retrying at
			    -- the same cadence as a normal, still-plausible item that simply hasn't been
			    -- searched yet. This must key off the counter regardless of current state
			    -- ($1 requested or $2 failed): ClearQueueSelectedRelease bounces a failed item
			    -- with no selection back to 'requested' so it isn't stuck looping forever in
			    -- RetryFailedQueue/ManageFailedQueue, but the counter survives that bounce —
			    -- gating the escalation on state = failed let RetryFailedQueue's periodic pass
			    -- flip it back to requested just before the backoff mattered, defeating the
			    -- escalation entirely and hammering Hydra hourly forever for items that had
			    -- already failed dozens of times (confirmed live 2026-08-07: PAW Patrol, The
			    -- Odyssey, Minions & Monsters, a full NCIS: LA back-catalog, Silo, The Ark).
			    (q.selected_release_id is null and q.state in ($1, $2)
			     and (q.state != $2 or q.updated_at < now() - interval '2 hours')
			     and (
			         q.last_searched_at is null
			         or q.last_searched_at < now() - (
			             case
			                 when q.consecutive_failure_searches >= 10 then interval '7 days'
			                 when q.consecutive_failure_searches >= 6  then interval '1 day'
			                 when q.consecutive_failure_searches >= 3  then interval '6 hours'
			                 else interval '1 hour'
			             end
			         )
			     ))
			    -- Resume items: release already selected, but queue item is still
			    -- in requested. These should be dispatched immediately so the
			    -- worker can continue fetch/import without waiting for retry pass.
			    -- Completed rows can also be requested+selected after legacy
			    -- repairs; keep those out or the passive dispatcher backs off
			    -- already-available items forever.
			    or (q.state = $1 and q.selected_release_id is not null and li.available = false)
			    -- Stranded selected items: release chosen but download not yet started.
			    -- Submitted directly to the downloadDispatcher (bypassing BullMQ) so
			    -- a stalled BullMQ lock cannot block their progress.
			    or q.state = $3
			  )
			  -- Skip movies that haven't been released yet -- plus a grace period
			  -- ($4 hours) past the END of release_date, not its start: TMDB/TVDB
			  -- only ever give a date, never a time, and a release posts at a
			  -- specific moment that day, not at 00:00 -- often the evening,
			  -- and often in a source timezone well ahead of this server's own
			  -- (e.g. a US evening premiere converted to Europe/Amsterdam lands
			  -- in the early hours of the NEXT calendar day here). Anchoring the
			  -- grace window to release_date's own midnight (the previous
			  -- behavior) could therefore mark an item searchable many hours
			  -- BEFORE it had actually released anywhere -- confirmed live
			  -- 2026-08-24: an HBO Max episode's search window opened 15 hours
			  -- before its real 21:00 ET air time once converted to this
			  -- server's Europe/Amsterdam clock. Treating the whole calendar
			  -- date as the release window and only starting the grace period
			  -- once it's fully elapsed removes that systematic early-search
			  -- gap without needing per-title broadcast-time data this project
			  -- has no source for.
			  and not exists (
			      select 1 from movies m
			      where m.id = li.movie_id
			        and m.release_date is not null
			        and (m.release_date + 1)::timestamp + make_interval(hours => $4::int) > now()
			  )
			  -- Skip TV episodes that haven't aired yet (air_date + grace period
			  -- still in the future, measured from the end of air_date's calendar
			  -- day -- see the matching movie comment above for why). NULL
			  -- air_date = unknown, search anyway (mirrors Sonarr behaviour).
			  -- monitoring_mode='future' explicitly opts into pre-air searching.
			  and (
			      li.media_type != 'episode'
			      or ep.id is null
			      or ep.air_date is null
			      or (ep.air_date + 1)::timestamp + make_interval(hours => $4::int) <= now()
			      or coalesce(tv.monitoring_mode, 'all') = 'future'
			  )
			  -- TV monitoring mode filter (applies only to episode items).
			  -- 'all'     → no extra filter (default)
			  -- 'future'  → only episodes airing in the future
			  -- 'missing' → only not-yet-available episodes (already covered by li.available=false)
			  -- 'recent'  → aired within 30 days
			  -- 'pilot'   → only S01E01
			  -- 'none'    → skip all episodes for this show
			  and (
			    li.media_type != 'episode'
			    or tv.id is null
			    or coalesce(tv.monitoring_mode, 'all') = 'all'
			    or (coalesce(tv.monitoring_mode, 'all') = 'missing')
			    or (coalesce(tv.monitoring_mode, 'all') = 'future'  and ep.air_date >= current_date)
			    or (coalesce(tv.monitoring_mode, 'all') = 'recent'  and ep.air_date >= current_date - interval '30 days')
			    or (coalesce(tv.monitoring_mode, 'all') = 'pilot'   and ep.season_number = 1 and ep.episode_number = 1)
			  )
			  and not (
			    li.media_type = 'episode'
			    and tv.id is not null
			    and coalesce(tv.monitoring_mode, 'all') = 'none'
			  )
			order by q.library_item_id,
			         (q.state = $3) desc,
			         q.updated_at asc,
			         q.created_at asc,
			         q.id asc
		) item
		order by item.selected desc, item.updated_at asc, item.created_at asc, item.id asc`, QueueRequested, QueueFailed, QueueSelected, releaseGraceHours)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []PendingLibrarySearchTarget
	for rows.Next() {
		var item PendingLibrarySearchTarget
		var backoffUntil sql.NullTime
		if err := rows.Scan(&item.LibraryItemID, &item.MediaType, &item.TVShowID, &item.SeasonNumber, &item.Selected, &item.SelectedReleaseID, &item.ExternalURL, &item.State, &item.UpdatedAt, &item.DispatchAttemptCount, &backoffUntil); err != nil {
			return nil, err
		}
		if backoffUntil.Valid {
			item.DispatchBackoffUntil = &backoffUntil.Time
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// RecordDispatchAttempt persists the passive-resume dispatch sweep's
// escalating per-item backoff state, replacing an in-memory-only map that
// was reset to zero by every process restart -- confirmed live 2026-08-11: a
// small cluster of library items with hundreds of rejected release
// candidates kept getting re-dispatched every 1-2 minutes indefinitely,
// flooding the indexer's download history, because repeated same-day
// redeploys kept resetting the in-memory counter before it could climb to
// its longer backoff tiers. Called only after DispatchAutomaticPending has
// actually submitted a job for libraryItemID -- newCount/backoffUntil are
// computed by the caller (see workflow.dispatchBackoff) so this is a plain
// write, no read-modify-write race here (the caller already read the prior
// count from the same ListPendingLibrarySearchTargets pass that decided to
// dispatch).
func (db *DB) RecordDispatchAttempt(ctx context.Context, libraryItemID int64, newCount int, backoffUntil time.Time) error {
	_, err := db.SQL.ExecContext(ctx, `
		update queue_items
		set dispatch_attempt_count = $2, dispatch_backoff_until = $3
		where library_item_id = $1`, libraryItemID, newCount, backoffUntil)
	return err
}

// ClearDispatchBackoff removes the passive-resume throttle for a library item.
//
// User-triggered retry/reset actions use this to make "Retry now" literal
// without weakening the automatic backoff that protects indexers from repeated
// failing downloads.
func (db *DB) ClearDispatchBackoff(ctx context.Context, libraryItemID int64) error {
	_, err := db.SQL.ExecContext(ctx, `
		update queue_items
		set dispatch_attempt_count = 0, dispatch_backoff_until = null
		where library_item_id = $1`, libraryItemID)
	return err
}

// CountActiveSearchBacklog returns the number of unavailable library items
// currently in an active search/download pipeline state (from initial
// request through publishing). Used to size backlog metrics/alerts, not to
// select items for processing.
func (db *DB) CountActiveSearchBacklog(ctx context.Context) (int, error) {
	var count int
	err := db.SQL.QueryRowContext(ctx, `
		select count(distinct q.library_item_id)
		from queue_items q
		join library_items li on li.id = q.library_item_id
		where li.available = false
		  and li.media_type in ('movie', 'episode', 'tv')
		  and q.state in ($1, $2, $3, $4, $5, $6, $7, $8)`,
		QueueRequested,
		QueueSelected,
		QueueFetchingNZB,
		QueuePreflight,
		QueueSearching,
		QueueRanking,
		QueueIndexing,
		QueuePublishing,
	).Scan(&count)
	return count, err
}

// CountSelectedQueueBacklog returns the number of unavailable library items
// currently sitting in the 'selected' state -- a release has been chosen but
// its download has not yet been dispatched.
func (db *DB) CountSelectedQueueBacklog(ctx context.Context) (int, error) {
	var count int
	err := db.SQL.QueryRowContext(ctx, `
		select count(distinct q.library_item_id)
		from queue_items q
		join library_items li on li.id = q.library_item_id
		where li.available = false
		  and li.media_type in ('movie', 'episode', 'tv')
		  and q.state = $1`,
		QueueSelected,
	).Scan(&count)
	return count, err
}

// ListFailedQueueRetryTargets returns failed items eligible for retry.
// limit caps the result set (0 = unlimited). The scheduled retry pass uses a
// small limit so each run completes within the timer interval; user-triggered
// bulk actions pass 0 to process all items.
func (db *DB) ListFailedQueueRetryTargets(ctx context.Context, limit int, releaseGraceHours int) ([]FailedQueueRetryTarget, error) {
	query := `
		select
			q.id,
			q.library_item_id,
			case
				-- 'requested' items with a selected release are stuck: interrupted
				-- before the fetch started. Treat as interrupted_by_restart so
				-- RetryQueueItem re-dispatches fetchAndImportSelectedRelease.
				when q.state = $2 and q.selected_release_id is not null
					then 'interrupted_by_restart'
				else coalesce(q.failure_reason, '')
			end as failure_reason,
			q.selected_release_id is not null as has_selected_release,
			coalesce(rc.failure_count, 0) as candidate_failure_count
		from queue_items q
		join library_items li on li.id = q.library_item_id
		left join episodes ep on ep.id = li.episode_id
		left join tv_shows tv on tv.id = ep.tv_show_id
		left join selected_releases sr on sr.id = q.selected_release_id
		left join release_candidates rc on rc.id = sr.release_candidate_id
		where li.available = false
		  and not q.on_hold
		  and (
		    -- Failed items needing a fresh Hydra search (ActionSearchAgain /
		    -- ActionBlocklistAndSearch) are throttled by a last_searched_at
		    -- cooldown, same as the backlog scheduler — without this, a small
		    -- set of permanently-unresolvable items (retention expired,
		    -- quality profile too strict, etc.) gets re-searched every
		    -- 10-minute housekeeping pass forever, burning the shared Hydra
		    -- rate limit that genuinely-pending items are waiting on. The
		    -- cooldown escalates with consecutive_failure_searches (reset to
		    -- 0 on any successful selection) rather than staying flat at 1h
		    -- forever: an item that has struck out on every known candidate
		    -- many times running is very likely never going to resolve on
		    -- its own, so it's backed off hard instead of being retried at
		    -- the same cadence as a normal, still-plausible pending item.
		    -- Restart/stale-worker interruptions are cheap (no Hydra call)
		    -- and stay immediate.
		    --
		    -- Also gated on dispatch_backoff_until (below): consecutive_failure_searches
		    -- is reset to 0 by ReplaceSearchCandidates every time a search selects
		    -- ANY candidate at all -- which it almost always does for an item with
		    -- a large candidate pool (one production case had 2,759), even though
		    -- that selection goes on to fail moments later via a completely
		    -- separate code path (fetchAndBuildImportedNZB/promoteNextAfterFailureDepth)
		    -- that this counter is never told about. For such an item,
		    -- consecutive_failure_searches is permanently stuck at 0, so this
		    -- cooldown can never escalate past its base 1-hour tier no matter how
		    -- many times the item has already failed -- confirmed live 2026-08-12:
		    -- dozens of TV episodes across several shows, each already pushed by the
		    -- *other*, correctly-escalating dispatch_attempt_count/dispatch_backoff_until
		    -- mechanism (internal/workflow/service.go's dispatchBackoff) out to a
		    -- 6-to-24-hour pause, were still getting re-searched here roughly
		    -- hourly regardless -- the two backoffs were completely uncoordinated,
		    -- and the broken one won in practice. Skipping while dispatch_backoff_until
		    -- is still in the future makes this cooldown defer to whichever of the
		    -- two is currently more conservative, instead of the working one being
		    -- silently undermined by the broken one.
		    (q.state = $1 and (
		        q.failure_reason in ('interrupted_by_restart', 'stale_worker')
		        or (
		            (q.dispatch_backoff_until is null or q.dispatch_backoff_until <= now())
		            and (
		                q.last_searched_at is null
		                or q.last_searched_at < now() - (
		                    case
		                        when q.consecutive_failure_searches >= 10 then interval '7 days'
		                        when q.consecutive_failure_searches >= 6  then interval '1 day'
		                        when q.consecutive_failure_searches >= 3  then interval '6 hours'
		                        else interval '1 hour'
		                    end
		                )
		            )
		        )
		    ))
		    or (q.state = $2 and q.selected_release_id is not null and q.updated_at < now() - interval '2 minutes')
		  )
		  -- Skip movies that haven't been released yet (+ grace period, measured
		  -- from the end of release_date's calendar day); mirrors
		  -- ListPendingLibrarySearchTargets -- see its comment for why the
		  -- anchor is (release_date + 1) rather than release_date itself.
		  -- Confirmed a real gap live (2026-07-26): this query had no movie
		  -- release_date check at all, so a failed movie item whose release
		  -- date later slipped into the future (a real-world delay) would
		  -- still be retried with no protection, unlike the main pending-search
		  -- path.
		  and not exists (
		      select 1 from movies m
		      where m.id = li.movie_id
		        and m.release_date is not null
		        and (m.release_date + 1)::timestamp + make_interval(hours => $3::int) > now()
		  )
		  -- Skip TV episodes that haven't aired yet; mirrors ListPendingLibrarySearchTargets.
		  and (
		      li.media_type != 'episode'
		      or ep.id is null
		      or ep.air_date is null
		      or (ep.air_date + 1)::timestamp + make_interval(hours => $3::int) <= now()
		      or coalesce(tv.monitoring_mode, 'all') = 'future'
		  )
		order by
			-- Prioritise restart/stale interruptions first: they are cheap (no Hydra
			-- call) and must not be pushed past the per-pass limit by older failures.
			case when q.failure_reason in ('interrupted_by_restart', 'stale_worker')
			          or (q.state = $2 and q.selected_release_id is not null)
			     then 0 else 1 end asc,
			q.updated_at asc, q.id asc`
	args := []any{QueueFailed, QueueRequested, releaseGraceHours}
	if limit > 0 {
		query += ` LIMIT $4`
		args = append(args, limit)
	}
	rows, err := db.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []FailedQueueRetryTarget
	for rows.Next() {
		var item FailedQueueRetryTarget
		if err := rows.Scan(&item.QueueItemID, &item.LibraryItemID, &item.FailureReason,
			&item.HasSelectedRelease, &item.CandidateFailureCount); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// ListSelectedQueueRetryTargets returns queue items that already have a
// selected release and just need a download slot: 'selected' items (ready to
// go), 'failed' items with a selection still attached, and 'requested' items
// with a selection that have been stuck longer than 2 minutes (BullMQ should
// already be handling these; this only fast-lanes ones it appears to have
// dropped). limit caps the result set (0 = unlimited).
func (db *DB) ListSelectedQueueRetryTargets(ctx context.Context, limit int) ([]SelectedQueueRetryTarget, error) {
	query := `
		select
			q.id,
			q.library_item_id,
			q.state
		from queue_items q
		join library_items li on li.id = q.library_item_id
		where li.available = false
		  and q.selected_release_id is not null
		  and (
		    q.state = $1
		    or q.state = $2
		    or (q.state = $3 and q.updated_at < now() - interval '2 minutes')
		  )
		order by
			-- selected items first: they have a release chosen and just need a download slot.
			-- failed second: need a retry but are ready to go.
			-- requested last: BullMQ is already handling these; we only fast-lane them here.
			case q.state
				when $3 then 0
				when $1 then 1
				else 2
			end,
			q.updated_at asc,
			q.id asc`
	args := []any{QueueFailed, QueueRequested, QueueSelected}
	if limit > 0 {
		query += ` LIMIT $4`
		args = append(args, limit)
	}
	rows, err := db.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SelectedQueueRetryTarget
	for rows.Next() {
		var item SelectedQueueRetryTarget
		if err := rows.Scan(&item.QueueItemID, &item.LibraryItemID, &item.State); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// upgradeSearchBatchLimit caps how many items a single SearchUpgrades pass
// processes. Confirmed live (2026-07-21): with no cap, a single run walked
// every eligible item (thousands, once the cutoff_resolution fix on
// ListUpgradableLibraryItems stopped excluding already-upgraded ones from the
// count but the underlying library still had that many upgrade candidates)
// through NZBHydra2 sequentially, one search every ~2s (the client's global
// throttle) -- a single content_maintenance pass could run continuously for
// hours, hammering the indexer non-stop and starving other search traffic of
// the shared throttle/concurrency budget. ListUpgradableLibraryItems orders
// by last_searched_at (oldest/never-searched first) so a capped run still
// makes rotating progress across the whole set instead of reprocessing the
// same items every cycle.
const upgradeSearchBatchLimit = 200

// ListUpgradableLibraryItems returns library_item IDs that are available but
// whose quality profile has allow_upgrade=true and whose latest queue item is
// still in state 'available' (i.e. not already being re-downloaded).
//
// Excludes items whose currently-selected release has already reached the
// profile's cutoff_resolution -- confirmed a real gap live (2026-07-20):
// this query never checked cutoff_resolution at all, so every available
// item under an allow_upgrade profile was swept into every upgrade search
// pass forever, even ones already sitting at (or above) the configured
// cutoff, which per the profile's own documented semantics ("once the
// grabbed release meets this resolution or better, the item is considered
// at cutoff and won't be upgraded further") should never be searched again.
// Results are capped at upgradeSearchBatchLimit; see that constant for why.
func (db *DB) ListUpgradableLibraryItems(ctx context.Context) ([]int64, error) {
	rows, err := db.SQL.QueryContext(ctx, `
		select li.id, qp.cutoff_resolution, coalesce(rc.resolution, '')
		from library_items li
		join quality_profiles qp on qp.id = coalesce(
			li.quality_profile_id,
			(select id from quality_profiles where is_default = true order by id limit 1)
		)
		join lateral (
			select state, selected_release_id, last_searched_at, on_hold from queue_items
			where library_item_id = li.id
			order by created_at desc
			limit 1
		) q on true
		left join selected_releases sr on sr.id = q.selected_release_id
		left join release_candidates rc on rc.id = sr.release_candidate_id
		where li.available = true
		  and qp.allow_upgrade = true
		  and not q.on_hold
		  and q.state = $1
		order by q.last_searched_at asc nulls first
		limit $2`, QueueAvailable, upgradeSearchBatchLimit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var (
			id                int64
			cutoffResolution  string
			currentResolution string
		)
		if err := rows.Scan(&id, &cutoffResolution, &currentResolution); err != nil {
			return nil, err
		}
		if cutoffResolution != "" && ranking.ResolutionRank(currentResolution) >= ranking.ResolutionRank(cutoffResolution) {
			continue
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// LookupCandidateHistory returns, keyed by external_url, the highest recorded
// failure_count and most recent non-empty failure reason across every
// release_candidates row this library item has ever had for that URL. This
// lets a fresh search result be scored/penalized against a release's known
// prior failure history even though the earlier release_candidates row(s)
// may since have been deleted by a subsequent search pass.
func (db *DB) LookupCandidateHistory(ctx context.Context, libraryItemID int64) (map[string]CandidateHistory, error) {
	rows, err := db.SQL.QueryContext(ctx, `
		select
			coalesce(external_url, ''),
			max(failure_count),
			coalesce(max(nullif(last_failure_reason, '')), '')
		from release_candidates
		where library_item_id = $1
		  and coalesce(external_url, '') <> ''
		group by external_url`, libraryItemID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	history := map[string]CandidateHistory{}
	for rows.Next() {
		var item CandidateHistory
		if err := rows.Scan(&item.ExternalURL, &item.FailureCount, &item.LastFailureReason); err != nil {
			return nil, err
		}
		history[strings.TrimSpace(item.ExternalURL)] = item
	}
	return history, rows.Err()
}

// InsertManualReleaseCandidate adds a single unselected release candidate
// from a user-driven free-text manual search, without touching any existing
// automatically-discovered candidates for this library item. Selecting it
// afterwards (SelectReleaseCandidate) runs the same fetch/import/publish path
// as any other candidate, including season-pack episode fan-out.
func (db *DB) InsertManualReleaseCandidate(ctx context.Context, libraryItemID int64, title, externalURL, indexerName, resolution string, sizeBytes int64, score int) (int64, error) {
	var id int64
	err := db.SQL.QueryRowContext(ctx, `
		insert into release_candidates (
			library_item_id, title, score, custom_format_score, selected, external_url, indexer_name, size_bytes, resolution
		) values ($1, $2, $3, 0, false, $4, $5, $6, $7)
		returning id`,
		libraryItemID, title, score, externalURL, indexerName, sizeBytes, resolution,
	).Scan(&id)
	return id, err
}

// cutoffResolutionForLibraryItem resolves the item's active cutoff, falling
// back to the default profile when the library row has no explicit profile.
func cutoffResolutionForLibraryItem(ctx context.Context, q sqlRowQuerier, libraryItemID int64) (string, error) {
	var cutoff string
	err := q.QueryRowContext(ctx, `
		select coalesce(item_profile.cutoff_resolution, default_profile.cutoff_resolution, '')
		from library_items li
		left join quality_profiles item_profile on item_profile.id = li.quality_profile_id
		left join lateral (
			select cutoff_resolution
			from quality_profiles
			where is_default
			order by id asc
			limit 1
		) default_profile on true
		where li.id = $1`, libraryItemID,
	).Scan(&cutoff)
	return strings.TrimSpace(cutoff), err
}

// orderCandidatesByCutoff keeps score ordering within each band, but prevents
// below-cutoff fallbacks from winning before any cutoff-or-better candidate has
// had a chance to prove itself.
func orderCandidatesByCutoff(candidates []SearchCandidateRecord, cutoffResolution string) []SearchCandidateRecord {
	cutoffRank := ranking.ResolutionRank(cutoffResolution)
	if cutoffRank == 0 || len(candidates) < 2 {
		return candidates
	}
	ordered := append([]SearchCandidateRecord(nil), candidates...)
	sort.SliceStable(ordered, func(i, j int) bool {
		leftAtCutoff := ranking.ResolutionRank(ordered[i].Resolution) >= cutoffRank
		rightAtCutoff := ranking.ResolutionRank(ordered[j].Resolution) >= cutoffRank
		if leftAtCutoff != rightAtCutoff {
			return leftAtCutoff
		}
		return false
	})
	return ordered
}

// cutoffPriorityOrderSQL mirrors orderCandidatesByCutoff for promotion paths
// that choose from already-persisted release_candidates rows.
func cutoffPriorityOrderSQL(candidateAlias string) string {
	candidateRank := resolutionRankSQL(candidateAlias + ".resolution")
	cutoffRank := resolutionRankSQL(`coalesce(item_profile.cutoff_resolution, default_profile.cutoff_resolution, '')`)
	return fmt.Sprintf(`(
			select case
				when %s > 0 and %s > 0 and %s < %s then 1
				else 0
			end
			from library_items li
			left join quality_profiles item_profile on item_profile.id = li.quality_profile_id
			left join lateral (
				select cutoff_resolution
				from quality_profiles
				where is_default
				order by id asc
				limit 1
			) default_profile on true
			where li.id = %s.library_item_id
		)`, cutoffRank, candidateRank, candidateRank, cutoffRank, candidateAlias)
}

func resolutionRankSQL(expr string) string {
	return fmt.Sprintf(`case lower(trim(coalesce(%s, '')))
		when '2160p' then 4
		when '1080p' then 3
		when '720p' then 2
		when '480p' then 1
		else 0
	end`, expr)
}

// ReplaceSearchCandidates records a fresh batch of search candidates for a
// library item and selects the best non-rejected one, if any. upgradeSearch
// must be true only for a re-search of an item that may already have a
// working, published release (SearchUpgrades and its season-pack path) —
// it changes what happens when nothing is selected: instead of unconditionally
// tearing down any existing selected_releases row (which cascades to
// virtual_files/symlink_publications, destroying the currently-playable
// file) before even knowing whether a replacement will be found, an existing
// selection is left completely untouched unless a new candidate is actually
// selected to replace it. Confirmed live (2026-07-19): every upgrade search,
// including ones that found nothing better, was deleting the working
// release's DB rows synchronously up front, well before -- and regardless of
// whether -- a new NZB was ever successfully fetched and imported, breaking
// playback of perfectly good content on every upgrade pass that didn't
// happen to find something strictly better.
func (db *DB) ReplaceSearchCandidates(ctx context.Context, libraryItemID int64, candidates []SearchCandidateRecord, upgradeSearch bool) (*int64, error) {
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	if err = lockLibraryItemQueueRow(ctx, tx, libraryItemID); err != nil {
		return nil, err
	}

	// For an upgrade search, capture any existing selection before mutating
	// anything, so it can be left alone if nothing better is found below.
	var (
		existingSelectedReleaseID  int64
		existingReleaseCandidateID int64
		existingQueueState         QueueState
		existingScore              int
		hasExisting                bool
	)
	if upgradeSearch {
		// Join through queue_items rather than a bare "where library_item_id
		// = $1" -- selected_releases has no unique constraint on
		// library_item_id (confirmed live: 138 library items currently carry
		// stale duplicate rows from before that race was fixed elsewhere),
		// so an unordered, unfiltered query here could nondeterministically
		// capture the WRONG row as "the existing selection to preserve" for
		// any of those items, corrupting queue_items.selected_release_id to
		// point at a stale/orphaned release instead of the one actually
		// being served. queue_items.selected_release_id is the single source
		// of truth for which row is genuinely active (matches
		// GetLatestSelectedReleaseSummaryByLibraryItem's own join pattern).
		err = tx.QueryRowContext(ctx, `
			select sr.id, sr.release_candidate_id, q.state, rc.score
			from selected_releases sr
			join queue_items q on q.library_item_id = sr.library_item_id
			join release_candidates rc on rc.id = sr.release_candidate_id
			where sr.library_item_id = $1 and q.selected_release_id = sr.id`,
			libraryItemID,
		).Scan(&existingSelectedReleaseID, &existingReleaseCandidateID, &existingQueueState, &existingScore)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		hasExisting = err == nil
		err = nil
	}
	// A defensive, race-free re-check: the caller (applyUpgradeMinimums)
	// already rejects candidates that don't beat its own snapshot of the
	// current release's score, but that snapshot is read well before this
	// transaction/lock -- taken before any Hydra network I/O, which can take
	// seconds. In that window a concurrent manual SelectReleaseCandidate (or
	// a failure-triggered promotion) can install a different, better release
	// that the caller's snapshot never saw. requireBeatExisting re-validates
	// against the row actually locked here, at commit time, independent of
	// whatever the caller believed earlier.
	requireBeatExisting := upgradeSearch && hasExisting
	stageUpgradeSelection := upgradeSearch && hasExisting

	if _, err = tx.ExecContext(ctx, `
		update queue_items
		set state = $2, failure_reason = '', updated_at = now()
		where library_item_id = $1`, libraryItemID, QueueSearching); err != nil {
		return nil, err
	}
	if err = preDeleteVFRByLibraryItem(ctx, tx, libraryItemID); err != nil {
		return nil, err
	}
	if hasExisting {
		// Keep the currently-selected release_candidates row alive (it's
		// still referenced by the existing selected_releases row via an ON
		// DELETE CASCADE FK) -- only clear out this item's OTHER, stale
		// candidates from a previous search attempt.
		if _, err = tx.ExecContext(ctx, `
			delete from release_candidates where library_item_id = $1 and id != $2`,
			libraryItemID, existingReleaseCandidateID); err != nil {
			return nil, err
		}
	} else {
		if _, err = tx.ExecContext(ctx, `delete from selected_releases where library_item_id = $1`, libraryItemID); err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, `delete from release_candidates where library_item_id = $1`, libraryItemID); err != nil {
			return nil, err
		}
	}

	scopeKey, err := resolveMediaScopeKey(ctx, tx, libraryItemID)
	if err != nil {
		return nil, err
	}
	blocked, err := loadCandidateBlocklist(ctx, tx, scopeKey, candidates)
	if err != nil {
		return nil, err
	}
	cutoffResolution, err := cutoffResolutionForLibraryItem(ctx, tx, libraryItemID)
	if err != nil {
		return nil, err
	}
	candidates = orderCandidatesByCutoff(candidates, cutoffResolution)

	// Resolve every candidate's blocked/rejected/shouldSelect status in one
	// pure Go pass first -- shouldSelect only depends on iteration order via
	// selectedAssigned (a local bookkeeping flag, not the database), so none
	// of this needs a round trip. Only the insert itself does.
	n := len(candidates)
	shouldSelects := make([]bool, n)
	selectedAssigned := false
	for i := range candidates {
		if reason, ok := blockedReleaseReason(scopeKey, blocked, candidates[i]); ok {
			candidates[i].Rejected = true
			if candidates[i].RejectReason == "" {
				candidates[i].RejectReason = reason
			}
		}
		shouldSelect := !selectedAssigned && !candidates[i].Rejected && (!requireBeatExisting || candidates[i].Score > existingScore)
		shouldSelects[i] = shouldSelect
		if shouldSelect {
			selectedAssigned = true
		}
	}

	// Batch every release_candidates row into a single round trip instead of
	// one INSERT...RETURNING per candidate -- confirmed live (2026-08-20): a
	// large candidate pool (one production case had 2,759) issued thousands
	// of sequential round trips here, all while holding this item's
	// lockLibraryItemQueueRow, blocking every other writer touching the same
	// row (RetryFailedQueue, health checks, manual reject/skip/restore) for
	// the whole duration. Built as a dynamic multi-row VALUES insert rather
	// than unnest: explanations/compatibility_warnings are themselves arrays
	// per row, and unnest flattens a text[][] parameter across every element
	// instead of yielding one text[] per row, unlike the 1D-array-only
	// pattern insertArchiveVolumes/insertArchiveEntries use in
	// queue_repository.go. release_candidates has no ordinal column to
	// RETURNING (and INSERT...RETURNING can only reference the target
	// table's own columns, not other columns from the source VALUES list),
	// so rows are mapped back by scan position instead: a single, plain
	// multi-row VALUES INSERT with no ON CONFLICT/trigger reordering
	// returns rows in the exact order they were listed, confirmed against
	// the real database (id sequence assigned 1:1 with input order).
	const colsPerRow = 15
	valueTuples := make([]string, n)
	args := make([]any, 0, 1+n*colsPerRow)
	args = append(args, libraryItemID)
	for i, candidate := range candidates {
		var postedAt sql.NullTime
		if !candidate.PostedAt.IsZero() {
			postedAt = sql.NullTime{Time: candidate.PostedAt, Valid: true}
		}
		explanations := candidate.Explanations
		if explanations == nil {
			explanations = []string{}
		}
		compatWarnings := candidate.CompatibilityWarnings
		if compatWarnings == nil {
			compatWarnings = []string{}
		}

		base := len(args)
		placeholders := make([]string, colsPerRow)
		for j := 0; j < colsPerRow; j++ {
			placeholders[j] = fmt.Sprintf("$%d", base+j+1)
		}
		valueTuples[i] = "($1," + strings.Join(placeholders, ",") + ")"
		args = append(args,
			candidate.Title, int32(candidate.Score), int32(candidate.CustomFormatScore),
			shouldSelects[i], candidate.Rejected, candidate.RejectReason,
			int32(candidate.FailureCount), candidate.LastFailureReason, candidate.ExternalURL,
			candidate.IndexerName, candidate.SizeBytes, postedAt,
			candidate.Resolution, explanations, compatWarnings,
		)
	}

	releaseCandidateIDByOrdinal := make(map[int]int64, n)
	if n > 0 {
		query := `
			insert into release_candidates (
				library_item_id, title, score, custom_format_score, selected, rejected, reject_reason,
				failure_count, last_failure_reason, external_url, indexer_name, size_bytes, posted_at, resolution, explanations, compatibility_warnings
			)
			values ` + strings.Join(valueTuples, ",") + `
			returning id`
		rows, insErr := tx.QueryContext(ctx, query, args...)
		if insErr != nil {
			err = insErr
			return nil, err
		}
		func() {
			defer rows.Close()
			ord := 0
			for rows.Next() {
				var id int64
				if scanErr := rows.Scan(&id); scanErr != nil {
					err = scanErr
					return
				}
				releaseCandidateIDByOrdinal[ord] = id
				ord++
			}
			if rows.Err() != nil {
				err = rows.Err()
			}
		}()
		if err != nil {
			return nil, err
		}
	}

	var selectedReleaseID *int64
	for i, candidate := range candidates {
		if !shouldSelects[i] {
			continue
		}
		releaseCandidateID := releaseCandidateIDByOrdinal[i]
		if hasExisting {
			// Upgrade candidates are staged beside the current working
			// release. The active queue pointer is switched only after
			// fetch/import/preflight and symlink publication succeed.
			if _, err = tx.ExecContext(ctx, `
					update release_candidates
					set selected = false
					where id = $1`, existingReleaseCandidateID); err != nil {
				return nil, err
			}
			hasExisting = false
		}
		var value int64
		if err = tx.QueryRowContext(ctx, `
			insert into selected_releases (library_item_id, release_candidate_id)
			values ($1, $2)
			returning id`, libraryItemID, releaseCandidateID).Scan(&value); err != nil {
			return nil, err
		}
		selectedReleaseID = &value
		if _, err = tx.ExecContext(ctx, `
			insert into grab_history (library_item_id, release_candidate_id, title, indexer_name, score, resolution)
			values ($1, $2, $3, $4, $5, $6)`,
			libraryItemID, releaseCandidateID,
			candidate.Title, candidate.IndexerName, candidate.Score, candidate.Resolution,
		); err != nil {
			return nil, err
		}
		break
	}

	if selectedReleaseID != nil {
		if stageUpgradeSelection {
			if _, err = tx.ExecContext(ctx, `
				update queue_items
				set state = $2, failure_reason = '', selected_release_id = $3,
					updated_at = now(), consecutive_failure_searches = 0
				where library_item_id = $1`, libraryItemID, existingQueueState, existingSelectedReleaseID); err != nil {
				return nil, err
			}
		} else {
			if _, err = tx.ExecContext(ctx, `
				update queue_items
				set state = $2, selected_release_id = $3, updated_at = now(), consecutive_failure_searches = 0
				where library_item_id = $1`, libraryItemID, QueueSelected, *selectedReleaseID); err != nil {
				return nil, err
			}
			if _, err = tx.ExecContext(ctx, `
				update library_items
				set available = false
				where id = $1`, libraryItemID); err != nil {
				return nil, err
			}
		}
	} else if hasExisting {
		// Upgrade search found nothing genuinely better -- the existing
		// release is untouched, so restore queue_items to its prior working
		// state instead of marking it Failed; there is nothing wrong with
		// this item.
		if _, err = tx.ExecContext(ctx, `
			update queue_items
			set state = $2, failure_reason = '', selected_release_id = $3, updated_at = now()
			where library_item_id = $1`, libraryItemID, QueueAvailable, existingSelectedReleaseID); err != nil {
			return nil, err
		}
	} else {
		failureReason := summarizeSearchFailureReason(candidates)
		if _, err = tx.ExecContext(ctx, `
			update queue_items
			set state = $2, failure_reason = $3, selected_release_id = null, updated_at = now(),
				consecutive_failure_searches = consecutive_failure_searches + 1
			where library_item_id = $1`, libraryItemID, QueueFailed, failureReason); err != nil {
			return nil, err
		}
	}

	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return selectedReleaseID, nil
}

// PromoteExistingCandidate selects the best still-usable candidate already
// stored for a library item (left over from a prior search whose result was
// later reset — e.g. a failed download or a health-check rollback — without a
// follow-up search ever replacing it) and promotes it to selected, exactly as
// ReplaceSearchCandidates would have done had this candidate been part of a
// fresh batch. Returns nil if no such candidate exists.
//
// This exists because ReplaceSearchCandidates only runs when a fresh Hydra
// search actually produces a result; if every query for an item gets skipped
// (recent-duplicate dedup, indexer hiccup, etc.) a perfectly good, unselected
// candidate from an earlier search can sit untouched indefinitely — the item
// never re-selects it and never gets a chance to replace it either.
func (db *DB) PromoteExistingCandidate(ctx context.Context, libraryItemID int64) (*int64, error) {
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	if err = lockLibraryItemQueueRow(ctx, tx, libraryItemID); err != nil {
		return nil, err
	}

	scopeKey, err := resolveMediaScopeKey(ctx, tx, libraryItemID)
	if err != nil {
		return nil, err
	}

	// Blocklist-aware scan, same standard as FailSelectedReleaseAndPromoteNext
	// (see scanNextViableCandidate) -- this was the one "promote next
	// candidate" function that filtered only on rejected=false, so an
	// already-blocklisted sibling candidate (same content, different
	// indexer/URL) could be promoted and re-fetched here.
	releaseCandidateIDOpt, blockedEntries, err := scanNextViableCandidate(ctx, tx, scopeKey, fmt.Sprintf(`
		select rc.id, rc.title, coalesce(rc.external_url, ''), coalesce(rc.indexer_name, ''), coalesce(rc.size_bytes, 0), coalesce(rc.posted_at, to_timestamp(0))
		from release_candidates rc
		where rc.library_item_id = $1
		  and rc.rejected = false
		  and rc.selected = false
		  and not exists (select 1 from selected_releases sr where sr.release_candidate_id = rc.id)
		order by %s,
		         rc.score desc,
		         rc.id asc`, cutoffPriorityOrderSQL("rc")), libraryItemID)
	if err != nil {
		return nil, err
	}
	if err = markBlockedCandidatesRejected(ctx, tx, blockedEntries); err != nil {
		return nil, err
	}
	if !releaseCandidateIDOpt.Valid {
		return nil, tx.Commit()
	}
	releaseCandidateID := releaseCandidateIDOpt.Int64

	var (
		title       string
		indexerName string
		score       int
		resolution  string
	)
	if err = tx.QueryRowContext(ctx, `
		select title, indexer_name, score, resolution
		from release_candidates
		where id = $1`, releaseCandidateID,
	).Scan(&title, &indexerName, &score, &resolution); err != nil {
		return nil, err
	}

	// Every sibling selection function (ReplaceSearchCandidates,
	// SelectReleaseCandidate, promoteRetryCandidate, RejectReleaseCandidate,
	// FailSelectedReleaseAndPromoteNext) deletes any existing selected_releases
	// row for this library item before inserting the new one, since the table
	// has no unique constraint on library_item_id to enforce that invariant at
	// the schema level. This was the one path that skipped it, letting
	// orphaned rows from a prior selection accumulate indefinitely.
	if err = preDeleteVFRByLibraryItem(ctx, tx, libraryItemID); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `delete from selected_releases where library_item_id = $1`, libraryItemID); err != nil {
		return nil, err
	}

	var selectedReleaseID int64
	if err = tx.QueryRowContext(ctx, `
		insert into selected_releases (library_item_id, release_candidate_id)
		values ($1, $2)
		returning id`, libraryItemID, releaseCandidateID,
	).Scan(&selectedReleaseID); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `
		update release_candidates set selected = true where id = $1`, releaseCandidateID,
	); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `
		insert into grab_history (library_item_id, release_candidate_id, title, indexer_name, score, resolution)
		values ($1, $2, $3, $4, $5, $6)`,
		libraryItemID, releaseCandidateID, title, indexerName, score, resolution,
	); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `
		update queue_items
		set state = $2, selected_release_id = $3, failure_reason = '', updated_at = now()
		where library_item_id = $1`, libraryItemID, QueueSelected, selectedReleaseID,
	); err != nil {
		return nil, err
	}

	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &selectedReleaseID, nil
}

// GetGrabHistory returns the most recent 50 grab_history entries for a
// library item (every release that was ever selected for it), newest first.
func (db *DB) GetGrabHistory(ctx context.Context, libraryItemID int64) ([]GrabHistoryEntry, error) {
	rows, err := db.SQL.QueryContext(ctx, `
		SELECT id, library_item_id, release_candidate_id, title, indexer_name, score, resolution, grabbed_at
		FROM grab_history
		WHERE library_item_id = $1
		ORDER BY grabbed_at DESC
		LIMIT 50`, libraryItemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GrabHistoryEntry
	for rows.Next() {
		var e GrabHistoryEntry
		var rcID sql.NullInt64
		if err := rows.Scan(&e.ID, &e.LibraryItemID, &rcID, &e.Title, &e.IndexerName, &e.Score, &e.Resolution, &e.GrabbedAt); err != nil {
			return nil, err
		}
		if rcID.Valid {
			v := rcID.Int64
			e.ReleaseCandidateID = &v
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// MarkLibrarySearchFailed marks a library item's queue entry as failed with
// reason (defaulting to "search_error" when blank) and clears any
// selected_releases row for it so the item re-enters the normal search cycle
// on the next pass instead of getting stuck retrying the same failed
// release.
//
// Takes lockLibraryItemQueueRow first: this used to run as two bare,
// unlocked statements outside any transaction, letting a concurrent locked
// writer (e.g. FailSelectedReleaseAndPromoteNext installing a fresh
// selection) commit a real selected_releases row in the gap between them.
func (db *DB) MarkLibrarySearchFailed(ctx context.Context, libraryItemID int64, reason string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "search_error"
	}

	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	// Lock like every other function that deletes/inserts selected_releases
	// rows for this library item -- this used to run as two bare,
	// unlocked ExecContext calls with no transaction at all, so a
	// concurrent locked writer (e.g. FailSelectedReleaseAndPromoteNext
	// installing a fresh selection after an unrelated fetch failure) could
	// commit a real selected_releases row in the gap between these two
	// statements, or between this whole operation and a caller reading the
	// result, corrupting queue_items/selected_releases consistency.
	if err = lockLibraryItemQueueRow(ctx, tx, libraryItemID); err != nil {
		return err
	}

	if _, err = tx.ExecContext(ctx, `
		update queue_items
		set state = $2, failure_reason = $3, selected_release_id = null, updated_at = now()
		where library_item_id = $1`, libraryItemID, QueueFailed, reason,
	); err != nil {
		return err
	}
	// Clean up any stale selected_releases rows so the item re-enters the normal
	// search cycle on the next pass rather than getting stuck re-attempting the
	// same failed release.
	if _, err = tx.ExecContext(ctx, `
		delete from selected_releases where library_item_id = $1`, libraryItemID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// summarizeSearchFailureReason derives a single failure_reason string for a
// search pass that selected nothing. Returns "" if any candidate was left
// unrejected (the caller should not be marking the item failed at all in that
// case), "no_releases" when the search produced nothing, a specific
// "all_candidates_<reason>" when every rejection shares the same reason, and
// the generic "all_candidates_archive_rejected"/"all_candidates_rejected"
// buckets when rejections are mixed, so the UI/alerts get a stable, coarse
// reason instead of an unbounded set of per-candidate strings.
func summarizeSearchFailureReason(candidates []SearchCandidateRecord) string {
	if len(candidates) == 0 {
		return "no_releases"
	}
	reasons := map[string]int{}
	for _, candidate := range candidates {
		if !candidate.Rejected {
			return ""
		}
		reason := strings.TrimSpace(strings.ToLower(candidate.RejectReason))
		if reason == "" {
			reason = "rejected"
		}
		reasons[reason]++
	}
	if len(reasons) == 0 {
		return "no_releases"
	}
	if len(reasons) == 1 {
		for reason := range reasons {
			if reason == "rejected" {
				return "all_candidates_rejected"
			}
			return "all_candidates_" + reason
		}
	}
	archiveOnly := true
	for reason := range reasons {
		if !strings.HasPrefix(reason, "archive_") {
			archiveOnly = false
			break
		}
	}
	if archiveOnly {
		return "all_candidates_archive_rejected"
	}
	return "all_candidates_rejected"
}

// GetSelectedReleaseSummary loads the full display/decision state for a
// selected_releases row: the underlying release_candidates fields, aggregate
// archive/virtual-file counts and statuses, and the stored NZB document
// reference, if any.
func (db *DB) GetSelectedReleaseSummary(ctx context.Context, selectedReleaseID int64) (ReleaseSummary, error) {
	var item ReleaseSummary
	var nzbDocument sql.NullInt64
	err := db.SQL.QueryRowContext(ctx, `
		select
			sr.id,
			rc.id,
			rc.library_item_id,
			rc.title,
			rc.external_url,
			rc.indexer_name,
			rc.size_bytes,
			coalesce(rc.posted_at, to_timestamp(0)),
			rc.score,
			coalesce(rc.custom_format_score, 0),
			rc.selected,
			rc.rejected,
			rc.reject_reason,
			rc.failure_count,
			rc.last_failure_reason,
			rc.explanations,
			rc.compatibility_warnings,
			coalesce((select count(*) from archives a where a.selected_release_id = sr.id), 0),
			coalesce((select count(*) from archive_volumes av join archives a on a.id = av.archive_id where a.selected_release_id = sr.id), 0),
			coalesce((select string_agg(distinct a.status, ',' order by a.status) from archives a where a.selected_release_id = sr.id), ''),
			coalesce((select string_agg(distinct a.reject_reason, ',' order by a.reject_reason) from archives a where a.selected_release_id = sr.id and a.reject_reason <> ''), ''),
				coalesce((select count(*) from virtual_files vf where vf.selected_release_id = sr.id), 0),
				rc.created_at,
				n.id,
				coalesce(n.file_name, ''),
				not exists (
					select 1 from queue_items q
					where q.library_item_id = sr.library_item_id
					  and q.selected_release_id = sr.id
				)
		from selected_releases sr
		join release_candidates rc on rc.id = sr.release_candidate_id
		left join nzb_documents n on n.selected_release_id = sr.id
		where sr.id = $1`, selectedReleaseID,
	).Scan(
		&item.SelectedReleaseID,
		&item.ReleaseCandidateID,
		&item.LibraryItemID,
		&item.Title,
		&item.ExternalURL,
		&item.IndexerName,
		&item.SizeBytes,
		&item.PostedAt,
		&item.Score,
		&item.CustomFormatScore,
		&item.Selected,
		&item.Rejected,
		&item.RejectReason,
		&item.FailureCount,
		&item.LastFailureReason,
		pgTextArrayScan(&item.Explanations),
		pgTextArrayScan(&item.CompatibilityWarnings),
		&item.ArchiveCount,
		&item.ArchiveVolumeCount,
		&item.ArchiveStatuses,
		&item.ArchiveRejects,
		&item.VirtualFileCount,
		&item.CreatedAt,
		&nzbDocument,
		&item.NZBFileName,
		&item.StagedUpgrade,
	)
	if err != nil {
		return ReleaseSummary{}, err
	}
	if nzbDocument.Valid {
		value := nzbDocument.Int64
		item.NZBDocumentID = &value
	}
	item.Explanations = releaseSummaryExplanations(item)
	return item, nil
}

// GetLatestSelectedReleaseSummaryByLibraryItem returns the release currently
// selected for a library item, or nil if none is currently active.
//
// This joins against queue_items.selected_release_id rather than just
// grabbing the newest selected_releases row for the item: selected_releases
// has no unique constraint on library_item_id, so stale/orphaned rows from a
// prior selection (e.g. a reset, a rejected candidate, or the season-pack
// fulfillment duplicate-row bug) can linger after queue_items has moved on.
// Trusting "any row exists" instead of "the row queue_items still points to"
// caused ProcessLibraryItem to skip a fresh search and resubmit an
// already-rejected release for a 'failed' item instead of searching again.
func (db *DB) GetLatestSelectedReleaseSummaryByLibraryItem(ctx context.Context, libraryItemID int64) (*ReleaseSummary, error) {
	var selectedReleaseID int64
	err := db.SQL.QueryRowContext(ctx, `
		select sr.id
		from selected_releases sr
		join queue_items q on q.library_item_id = sr.library_item_id
		where sr.library_item_id = $1 and q.selected_release_id = sr.id
		limit 1`, libraryItemID,
	).Scan(&selectedReleaseID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	item, err := db.GetSelectedReleaseSummary(ctx, selectedReleaseID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &item, nil
}

// GetStoredNZBDocument returns the most recently stored NZB document for a
// selected release, decompressing its XML payload before returning it.
// Defaults FileName to "selected.nzb" when the source document had no name.
//
// Errors:
//   - returns a descriptive error (not sql.ErrNoRows) when no document has
//     been stored yet, since callers surface this message directly.
func (db *DB) GetStoredNZBDocument(ctx context.Context, selectedReleaseID int64) (StoredNZBDocument, error) {
	var item StoredNZBDocument
	err := db.SQL.QueryRowContext(ctx, `
		select
			selected_release_id,
			coalesce(file_name, ''),
			coalesce(external_url, ''),
			xml,
			coalesce(archive_password, '')
		from nzb_documents
		where selected_release_id = $1
		order by id desc
		limit 1`, selectedReleaseID,
	).Scan(&item.SelectedReleaseID, &item.FileName, &item.ExternalURL, &item.XML, &item.ArchivePassword)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return StoredNZBDocument{}, fmt.Errorf("selected release %d has no stored nzb document", selectedReleaseID)
		}
		return StoredNZBDocument{}, err
	}
	if item.XML, err = decompressNZBXML(item.XML); err != nil {
		return StoredNZBDocument{}, err
	}
	if strings.TrimSpace(item.FileName) == "" {
		item.FileName = "selected.nzb"
	}
	return item, nil
}

// activatedCandidateInfo carries the release metadata SelectReleaseCandidate
// needs for its blocklist-purge step. It is nil for automatic retry
// promotion (promoteRetryCandidate), which activates a candidate that was
// already known not to be rejected/blocklisted.
type activatedCandidateInfo struct {
	title       string
	externalURL string
	indexerName string
	sizeBytes   int64
	postedAt    time.Time
}

// lockLibraryItemQueueRow takes an exclusive row lock on this library item's
// queue_items row (unique on library_item_id since migration 000044) for the
// remainder of the caller's transaction. selected_releases has no unique
// constraint on library_item_id, so "at most one active selection per item"
// has only ever been a convention every selection function follows by
// deleting-then-inserting -- not something the schema enforces. Without a
// lock, two concurrent selection calls for the same item (e.g. a manual
// retry racing the scheduled queue_housekeeping retry pass) each see zero
// existing rows before either commits, so both insert, leaving two live
// selected_releases rows for the same candidate -- confirmed live across
// 3,741 library items. Call this first, before any read that decides which
// candidate to activate, in every function that deletes or inserts
// selected_releases rows for a library item.
func lockLibraryItemQueueRow(ctx context.Context, tx *sql.Tx, libraryItemID int64) error {
	var id int64
	err := tx.QueryRowContext(ctx, `select id from queue_items where library_item_id = $1 for update`, libraryItemID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

// activateReleaseCandidate runs the transaction steps shared by
// SelectReleaseCandidate (manual pick) and promoteRetryCandidate (automatic
// retry promotion): clear the item's current selection, activate the given
// candidate, insert its selected_releases row, and requeue the item. When
// info is non-nil (manual selection only) it also clears any prior
// rejection on the candidate and purges blocklist entries matching the
// release's signature, so a user-selected release is never immediately
// re-blocked by its own past rejection.
func activateReleaseCandidate(ctx context.Context, tx *sql.Tx, libraryItemID, releaseCandidateID int64, info *activatedCandidateInfo) (int64, error) {
	if err := lockLibraryItemQueueRow(ctx, tx, libraryItemID); err != nil {
		return 0, err
	}
	if err := preDeleteVFRByLibraryItem(ctx, tx, libraryItemID); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		delete from selected_releases
		where library_item_id = $1`, libraryItemID,
	); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		update release_candidates
		set selected = false
		where library_item_id = $1`, libraryItemID,
	); err != nil {
		return 0, err
	}
	activateQuery := `update release_candidates set selected = true where id = $1`
	if info != nil {
		activateQuery = `update release_candidates set selected = true, rejected = false, reject_reason = '' where id = $1`
	}
	if _, err := tx.ExecContext(ctx, activateQuery, releaseCandidateID); err != nil {
		return 0, err
	}
	if info != nil && strings.TrimSpace(info.externalURL) != "" {
		scopeKey, err := resolveMediaScopeKey(ctx, tx, libraryItemID)
		if err != nil {
			return 0, err
		}
		for _, key := range blocklistKeysForRelease(scopeKey, info.title, info.externalURL, info.indexerName, info.sizeBytes, info.postedAt) {
			if _, err := tx.ExecContext(ctx, `
				delete from blocklist_items
				where key = $1`, key,
			); err != nil {
				return 0, err
			}
		}
	}

	var selectedReleaseID int64
	if err := tx.QueryRowContext(ctx, `
		insert into selected_releases (library_item_id, release_candidate_id)
		values ($1, $2)
		returning id`, libraryItemID, releaseCandidateID,
	).Scan(&selectedReleaseID); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		update queue_items
		set state = $2, failure_reason = '', selected_release_id = $3, updated_at = now()
		where library_item_id = $1`, libraryItemID, QueueSelected, selectedReleaseID,
	); err != nil {
		return 0, err
	}
	return selectedReleaseID, nil
}

// SelectReleaseCandidate performs a manual/user-driven selection of a
// specific release_candidates row: it replaces the library item's current
// selection (if any), clears any prior rejection on the candidate, and
// purges blocklist entries matching the release's signature so a
// user-selected release is never immediately re-blocked by its own past
// rejection. See activateReleaseCandidate for the shared transaction steps
// and lockLibraryItemQueueRow for why this must serialize against other
// selection functions.
//
// Returns (nil, nil) if the candidate was already replaced by a newer
// search or a concurrent selection before this call could act on it -- this
// is treated as "already handled" rather than an error.
func (db *DB) SelectReleaseCandidate(ctx context.Context, releaseCandidateID int64) (*ReleaseSummary, error) {
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	var (
		libraryItemID int64
		info          activatedCandidateInfo
	)
	if err = tx.QueryRowContext(ctx, `
		select library_item_id, title, coalesce(external_url, ''), coalesce(indexer_name, ''), coalesce(size_bytes, 0), coalesce(posted_at, to_timestamp(0))
		from release_candidates
		where id = $1`, releaseCandidateID,
	).Scan(&libraryItemID, &info.title, &info.externalURL, &info.indexerName, &info.sizeBytes, &info.postedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			_ = tx.Rollback()
			err = nil
			return nil, nil // candidate replaced by a newer search — treated as "already handled"
		}
		return nil, err
	}

	selectedReleaseID, err := activateReleaseCandidate(ctx, tx, libraryItemID, releaseCandidateID, &info)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	item, err := db.GetSelectedReleaseSummary(ctx, selectedReleaseID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// A concurrent selection replaced this row between our lookup
			// above and this read — treat as "nothing to report" rather
			// than surfacing a raw not-found error.
			return nil, nil
		}
		return nil, err
	}
	return &item, nil
}

// PromoteBestRetryCandidate automatically promotes the best still-usable,
// non-blocklisted candidate for a library item (lowest failure_count, then
// highest score) to selected. Used by automatic retry paths, as opposed to
// SelectReleaseCandidate's manual, user-driven selection.
func (db *DB) PromoteBestRetryCandidate(ctx context.Context, libraryItemID int64) (*ReleaseSummary, error) {
	return db.promoteRetryCandidate(ctx, libraryItemID, 0, false)
}

// PromoteAlternativeRetryCandidate is PromoteBestRetryCandidate but excludes
// excludeReleaseCandidateID from consideration -- used when the caller
// already knows that specific candidate isn't viable (e.g. it just failed)
// and wants the next-best alternative instead.
func (db *DB) PromoteAlternativeRetryCandidate(ctx context.Context, libraryItemID int64, excludeReleaseCandidateID int64) (*ReleaseSummary, error) {
	return db.promoteRetryCandidate(ctx, libraryItemID, excludeReleaseCandidateID, true)
}

// promoteRetryCandidate implements PromoteBestRetryCandidate and
// PromoteAlternativeRetryCandidate: it picks the best eligible, non-selected,
// non-blocklisted candidate with a known URL for libraryItemID (optionally
// excluding excludeReleaseCandidateID) via scanNextViableCandidate, and
// activates it through activateReleaseCandidate. Returns (nil, nil) when no
// eligible candidate exists, or when a concurrent selection wins the race
// before the final read.
func (db *DB) promoteRetryCandidate(ctx context.Context, libraryItemID int64, excludeReleaseCandidateID int64, excludeCurrent bool) (*ReleaseSummary, error) {
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	// Lock before deciding, matching every sibling selection function
	// (PromoteExistingCandidate, RejectReleaseCandidate,
	// FailSelectedReleaseAndPromoteNext, ReplaceSearchCandidates). This was
	// previously the one outlier that ran its "pick best candidate" query
	// unlocked, so two racing callers (e.g. a manual retry racing the
	// scheduled queue_housekeeping retry pass) could both read the same
	// stale "best" candidate before either committed. activateReleaseCandidate
	// re-acquires this same row lock below (a harmless re-lock within the
	// same transaction), so this only changes the ordering, not the
	// locking itself.
	if err = lockLibraryItemQueueRow(ctx, tx, libraryItemID); err != nil {
		return nil, err
	}

	scopeKey, err := resolveMediaScopeKey(ctx, tx, libraryItemID)
	if err != nil {
		return nil, err
	}

	query := `
		select rc.id, rc.title, coalesce(rc.external_url, ''), coalesce(rc.indexer_name, ''), coalesce(rc.size_bytes, 0), coalesce(rc.posted_at, to_timestamp(0))
		from release_candidates rc
		where rc.library_item_id = $1
		  and rc.rejected = false
		  and coalesce(rc.external_url, '') <> ''
		  and rc.selected = false
		  and not exists (select 1 from selected_releases sr where sr.release_candidate_id = rc.id)
	`
	args := []any{libraryItemID}
	if excludeCurrent {
		query += ` and rc.id <> $2`
		args = append(args, excludeReleaseCandidateID)
	}
	query += fmt.Sprintf(`
		order by rc.failure_count asc,
		         %s,
		         rc.score desc,
		         rc.created_at asc,
		         rc.id asc`, cutoffPriorityOrderSQL("rc"))
	releaseCandidateIDOpt, blockedEntries, err := scanNextViableCandidate(ctx, tx, scopeKey, query, args...)
	if err != nil {
		return nil, err
	}
	if err = markBlockedCandidatesRejected(ctx, tx, blockedEntries); err != nil {
		return nil, err
	}
	if !releaseCandidateIDOpt.Valid {
		if err = tx.Commit(); err != nil {
			return nil, err
		}
		return nil, nil
	}
	releaseCandidateID := releaseCandidateIDOpt.Int64

	selectedReleaseID, err := activateReleaseCandidate(ctx, tx, libraryItemID, releaseCandidateID, nil)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}

	item, err := db.GetSelectedReleaseSummary(ctx, selectedReleaseID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// A concurrent selection replaced this row between our lookup
			// above and this read — treat as "nothing to report" rather
			// than surfacing a raw not-found error.
			return nil, nil
		}
		return nil, err
	}
	return &item, nil
}

// RejectReleaseCandidate marks a candidate rejected with reason, persists a
// blocklist entry for it when shouldPersistBlocklistReason(reason) allows,
// and -- only if this candidate was still the library item's active
// selection at the time the row lock was acquired -- promotes the next
// viable, non-blocklisted candidate in its place (or marks the queue item
// failed if none remains).
//
// The rejection and its blocklist entry are always applied regardless of
// whether this candidate is still selected. The promote-next step is
// skipped if a concurrent caller already superseded the selection between
// this function's initial read and its row lock, since re-deriving and
// promoting a "next" candidate from that stale premise risks inserting a
// second selected_releases row for a candidate a concurrent winner already
// picked.
func (db *DB) RejectReleaseCandidate(ctx context.Context, releaseCandidateID int64, reason string) (*ReleaseSummary, error) {
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	var (
		libraryItemID int64
		title         string
		externalURL   string
		indexerName   string
		sizeBytes     int64
		postedAt      time.Time
	)
	if err = tx.QueryRowContext(ctx, `
		select library_item_id, title, coalesce(external_url, ''), coalesce(indexer_name, ''), coalesce(size_bytes, 0), coalesce(posted_at, to_timestamp(0))
		from release_candidates
		where id = $1`, releaseCandidateID,
	).Scan(&libraryItemID, &title, &externalURL, &indexerName, &sizeBytes, &postedAt); err != nil {
		return nil, err
	}
	if err = lockLibraryItemQueueRow(ctx, tx, libraryItemID); err != nil {
		return nil, err
	}

	if _, err = tx.ExecContext(ctx, `
		update release_candidates
		set rejected = true, reject_reason = $2, selected = false
		where id = $1`, releaseCandidateID, reason,
	); err != nil {
		return nil, err
	}
	scopeKey, err := resolveMediaScopeKey(ctx, tx, libraryItemID)
	if err != nil {
		return nil, err
	}
	if shouldPersistBlocklistReason(reason) && strings.TrimSpace(externalURL) != "" {
		for _, key := range blocklistKeysForRelease(scopeKey, title, externalURL, indexerName, sizeBytes, postedAt) {
			if _, err = tx.ExecContext(ctx, `
				insert into blocklist_items (key, reason)
				values ($1, $2)
				on conflict (key)
				do update set reason = excluded.reason, expires_at = null`,
				key, reason,
			); err != nil {
				return nil, err
			}
		}
	}

	// The rejection above (and its blocklist entry) is always honored. The
	// delete-and-promote-next steps below assume this candidate was still
	// the library item's current selection -- between our pre-lock read
	// and acquiring the lock, a concurrent caller (e.g. a background fetch
	// failure racing this same manual reject on the same currently-selected
	// release) may have already superseded it with a different candidate.
	// Re-deriving and re-promoting a "next" candidate from that now-stale
	// premise would risk duplicate-inserting a selected_releases row for a
	// candidate the winner already picked (the same defect class fixed in
	// c4ead9f via a call-site pair that fix's lock ordering didn't cover).
	var wasCurrentSelection bool
	if err = tx.QueryRowContext(ctx, `
		select exists(
			select 1 from selected_releases
			where release_candidate_id = $1 and library_item_id = $2
		)`, releaseCandidateID, libraryItemID,
	).Scan(&wasCurrentSelection); err != nil {
		return nil, err
	}
	if !wasCurrentSelection {
		return nil, tx.Commit()
	}

	if _, err = tx.ExecContext(ctx, `
		delete from selected_releases
		where release_candidate_id = $1`, releaseCandidateID,
	); err != nil {
		return nil, err
	}

	nextCandidateID, blockedEntries, err := scanNextViableCandidate(ctx, tx, scopeKey, fmt.Sprintf(`
		select rc.id, rc.title, coalesce(rc.external_url, ''), coalesce(rc.indexer_name, ''), coalesce(rc.size_bytes, 0), coalesce(rc.posted_at, to_timestamp(0))
		from release_candidates rc
		where rc.library_item_id = $1
		  and rc.rejected = false
		  and rc.selected = false
		  and rc.id <> $2
		  and not exists (select 1 from selected_releases sr where sr.release_candidate_id = rc.id)
		order by rc.failure_count asc,
		         %s,
		         rc.score desc,
		         rc.posted_at desc nulls last,
		         rc.created_at asc,
		         rc.id asc`, cutoffPriorityOrderSQL("rc")), libraryItemID, releaseCandidateID)
	if err != nil {
		return nil, err
	}
	if err = markBlockedCandidatesRejected(ctx, tx, blockedEntries); err != nil {
		return nil, err
	}

	if !nextCandidateID.Valid {
		if _, err = tx.ExecContext(ctx, `
			update queue_items
			set state = $2, failure_reason = $3, selected_release_id = null, updated_at = now()
			where library_item_id = $1`, libraryItemID, QueueFailed, reason,
		); err != nil {
			return nil, err
		}
		if err = tx.Commit(); err != nil {
			return nil, err
		}
		return nil, nil
	}

	if _, err = tx.ExecContext(ctx, `
		update release_candidates
		set selected = true
		where id = $1`, nextCandidateID.Int64,
	); err != nil {
		return nil, err
	}

	var selectedReleaseID int64
	if err = tx.QueryRowContext(ctx, `
		insert into selected_releases (library_item_id, release_candidate_id)
		values ($1, $2)
		returning id`, libraryItemID, nextCandidateID.Int64,
	).Scan(&selectedReleaseID); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `
		update queue_items
		set state = $2, failure_reason = '', selected_release_id = $3, updated_at = now()
		where library_item_id = $1`, libraryItemID, QueueSelected, selectedReleaseID,
	); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	item, err := db.GetSelectedReleaseSummary(ctx, selectedReleaseID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// A concurrent selection replaced this row between our lookup
			// above and this read — treat as "nothing to report" rather
			// than surfacing a raw not-found error.
			return nil, nil
		}
		return nil, err
	}
	return &item, nil
}

// RestoreReleaseCandidate clears a candidate's rejected flag/reason and
// removes any blocklist entries matching its release signature, undoing a
// prior RejectReleaseCandidate/FailSelectedReleaseAndPromoteNext rejection.
// It does not re-select the candidate; the item's normal search/selection
// flow decides that afterwards.
func (db *DB) RestoreReleaseCandidate(ctx context.Context, releaseCandidateID int64) error {
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	var (
		libraryItemID int64
		title         string
		externalURL   string
		indexerName   string
		sizeBytes     int64
		postedAt      time.Time
	)
	if err = tx.QueryRowContext(ctx, `
		select library_item_id, title, coalesce(external_url, ''), coalesce(indexer_name, ''), coalesce(size_bytes, 0), coalesce(posted_at, to_timestamp(0))
		from release_candidates
		where id = $1`, releaseCandidateID,
	).Scan(&libraryItemID, &title, &externalURL, &indexerName, &sizeBytes, &postedAt); err != nil {
		return err
	}

	if _, err = tx.ExecContext(ctx, `
		update release_candidates
		set rejected = false, reject_reason = ''
		where id = $1`, releaseCandidateID,
	); err != nil {
		return err
	}
	if strings.TrimSpace(externalURL) != "" {
		var scopeKey string
		if scopeKey, err = resolveMediaScopeKey(ctx, tx, libraryItemID); err != nil {
			return err
		}
		for _, key := range blocklistKeysForRelease(scopeKey, title, externalURL, indexerName, sizeBytes, postedAt) {
			if _, err = tx.ExecContext(ctx, `
				delete from blocklist_items
				where key = $1`, key,
			); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// RestoreRejectedReleaseCandidates is the bulk form of RestoreReleaseCandidate:
// it clears rejected/reject_reason on every rejected candidate for a library
// item and removes their blocklist entries in one transaction, returning how
// many rows were restored. Like RestoreReleaseCandidate, it does not select
// any candidate.
func (db *DB) RestoreRejectedReleaseCandidates(ctx context.Context, libraryItemID int64) (RejectedReleaseRestoreResult, error) {
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return RejectedReleaseRestoreResult{}, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	var scopeKey string
	if scopeKey, err = resolveMediaScopeKey(ctx, tx, libraryItemID); err != nil {
		return RejectedReleaseRestoreResult{}, err
	}

	rows, err := tx.QueryContext(ctx, `
		select id, title, coalesce(external_url, ''), coalesce(indexer_name, ''), coalesce(size_bytes, 0), coalesce(posted_at, to_timestamp(0))
		from release_candidates
		where library_item_id = $1
		  and rejected = true`, libraryItemID,
	)
	if err != nil {
		return RejectedReleaseRestoreResult{}, err
	}
	defer rows.Close()

	var (
		restored int
		keys     []string
	)
	for rows.Next() {
		var (
			releaseCandidateID int64
			title              string
			externalURL        string
			indexerName        string
			sizeBytes          int64
			postedAt           time.Time
		)
		if err = rows.Scan(&releaseCandidateID, &title, &externalURL, &indexerName, &sizeBytes, &postedAt); err != nil {
			return RejectedReleaseRestoreResult{}, err
		}
		restored++
		if strings.TrimSpace(externalURL) != "" {
			keys = append(keys, blocklistKeysForRelease(scopeKey, title, externalURL, indexerName, sizeBytes, postedAt)...)
		}
	}
	if err = rows.Err(); err != nil {
		return RejectedReleaseRestoreResult{}, err
	}
	// Close rows before any ExecContext to release the pgConn lock.
	rows.Close()

	if restored == 0 {
		if err = tx.Commit(); err != nil {
			return RejectedReleaseRestoreResult{}, err
		}
		return RejectedReleaseRestoreResult{LibraryItemID: libraryItemID}, nil
	}

	if _, err = tx.ExecContext(ctx, `
		update release_candidates
		set rejected = false, reject_reason = ''
		where library_item_id = $1
		  and rejected = true`, libraryItemID,
	); err != nil {
		return RejectedReleaseRestoreResult{}, err
	}
	for _, key := range keys {
		if _, err = tx.ExecContext(ctx, `
			delete from blocklist_items
			where key = $1`, key,
		); err != nil {
			return RejectedReleaseRestoreResult{}, err
		}
	}

	if err = tx.Commit(); err != nil {
		return RejectedReleaseRestoreResult{}, err
	}
	return RejectedReleaseRestoreResult{LibraryItemID: libraryItemID, Restored: restored}, nil
}

// SkipReleaseCandidate is the user-facing "skip this release" action: it
// resolves the candidate's currently-selected_releases row and fails it via
// FailSelectedReleaseAndPromoteNext with reason "manual_skip", which promotes
// the next viable candidate in its place.
//
// Errors:
//   - the candidate is not currently selected (no matching selected_releases row).
func (db *DB) SkipReleaseCandidate(ctx context.Context, releaseCandidateID int64) (*ReleaseSummary, error) {
	var selectedReleaseID int64
	if err := db.SQL.QueryRowContext(ctx, `
		select sr.id
		from selected_releases sr
		where sr.release_candidate_id = $1`, releaseCandidateID,
	).Scan(&selectedReleaseID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("release candidate %d is not currently selected", releaseCandidateID)
		}
		return nil, err
	}
	return db.FailSelectedReleaseAndPromoteNext(ctx, selectedReleaseID, "manual_skip")
}

// FailSelectedReleaseAndPromoteNext is the central "this release didn't
// work" path used by both automatic failure handling (fetch/import/health
// check failures) and manual skip/reject actions that funnel through it. It
// records the failure against the candidate (incrementing failure_count,
// and durably rejecting it when isHardRejectReason(reason) is true),
// inserts a failed_releases row, deletes the selected_releases row, and
// promotes the next viable, non-blocklisted candidate via
// scanNextViableCandidate -- or marks the queue item failed if none remain.
// Blocklist entries are collected during the transaction but only flushed
// (flushBlocklistKeys) after commit, since that read/write is decoupled
// from the caller's context and must not hold row locks.
//
// Re-verifies under the row lock that selectedReleaseID is still the
// library item's current selection before acting: the initial lookup runs
// before the lock is acquired, so a concurrent caller (e.g. a manual
// reject/skip racing this background failure) may have already superseded
// it. If so, this is a no-op (returns nil, nil) rather than re-deriving and
// re-promoting a "next" candidate from a stale premise, which would risk
// duplicate-inserting a selected_releases row for a candidate the winner
// already picked.
//
// Returns (nil, nil) both when there is nothing left to promote and when a
// concurrent write already resolved this selection.
func (db *DB) FailSelectedReleaseAndPromoteNext(ctx context.Context, selectedReleaseID int64, reason string) (*ReleaseSummary, error) {
	// Cap at 90s: deleting nzb_documents and their cascaded nzb_files rows for
	// a large release can take significant time. 90s gives headroom without
	// hanging indefinitely on lock contention.
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("fail/begin (sr=%d): %w", selectedReleaseID, err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	var (
		libraryItemID      int64
		releaseCandidateID int64
		externalURL        string
	)
	if err = tx.QueryRowContext(ctx, `
		select sr.library_item_id, sr.release_candidate_id, coalesce(rc.external_url, '')
		from selected_releases sr
		join release_candidates rc on rc.id = sr.release_candidate_id
		where sr.id = $1`, selectedReleaseID,
	).Scan(&libraryItemID, &releaseCandidateID, &externalURL); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Concurrent worker already deleted this selected_release — nothing to fail.
			err = nil
			return nil, nil
		}
		return nil, fmt.Errorf("fail/select-sr (sr=%d): %w", selectedReleaseID, err)
	}
	if err = lockLibraryItemQueueRow(ctx, tx, libraryItemID); err != nil {
		return nil, fmt.Errorf("fail/lock-queue-item (li=%d): %w", libraryItemID, err)
	}

	// Re-verify this selected_releases row still exists and whether it is the
	// library item's current selection now that we hold the row lock. The pre-lock read
	// above (capturing releaseCandidateID/externalURL) ran before we had
	// exclusive access to this item's selection state, so a concurrent
	// caller racing on the same originally-selected release (e.g. a manual
	// reject/skip on the same release racing this background fetch
	// failure) may have already superseded it with a different candidate
	// while we waited on the lock. Proceeding on that stale premise would
	// re-derive and independently re-promote a "next" candidate the
	// winner may have already picked, reproducing the duplicate
	// selected_releases-row defect fixed in c4ead9f via a call-site pair
	// that fix's lock ordering alone doesn't cover.
	var stillExists, activeSelection bool
	if err = tx.QueryRowContext(ctx, `
		select
			exists(select 1 from selected_releases where id = $1 and library_item_id = $2),
			exists(select 1 from queue_items where library_item_id = $2 and selected_release_id = $1)`,
		selectedReleaseID, libraryItemID,
	).Scan(&stillExists, &activeSelection); err != nil {
		return nil, fmt.Errorf("fail/recheck-sr (sr=%d): %w", selectedReleaseID, err)
	}
	if !stillExists {
		// Concurrent transaction already superseded this selection while
		// we were waiting on the lock -- nothing left to fail.
		return nil, tx.Rollback()
	}

	scopeKey, err := resolveMediaScopeKey(ctx, tx, libraryItemID)
	if err != nil {
		return nil, fmt.Errorf("fail/resolve-scope (li=%d): %w", libraryItemID, err)
	}

	hardReject := isHardRejectReason(reason)
	if _, err = tx.ExecContext(ctx, `
		update release_candidates
		set selected = false,
			rejected = case when $3 then true else rejected end,
			reject_reason = case when $3 then $2 else reject_reason end,
			failure_count = failure_count + 1,
			last_failure_reason = $2
		where id = $1`, releaseCandidateID, reason, hardReject,
	); err != nil {
		return nil, fmt.Errorf("fail/update-rc (rc=%d): %w", releaseCandidateID, err)
	}
	if _, err = tx.ExecContext(ctx, `
		insert into failed_releases (release_candidate_id, reason)
		values ($1, $2)
		on conflict do nothing`, releaseCandidateID, reason,
	); err != nil {
		if IsFKViolation(err) {
			// Candidate was deleted by concurrent worker — nothing left to fail.
			err = nil
			_ = tx.Rollback()
			return nil, nil
		}
		return nil, fmt.Errorf("fail/insert-fr (rc=%d): %w", releaseCandidateID, err)
	}

	// Collect blocklist keys only for reasons that policy allows us to persist.
	// The main fail/promote path used to bypass shouldPersistBlocklistReason and
	// wrote transient failures (stale indexer result IDs, temporary XML fetch
	// errors, advisory preflight misses, etc.) into the shared blocklist. That
	// poisoned future searches so large candidate sets came back "all rejected"
	// even when nothing had actually proven the release family bad.
	// Hard rejects are permanent; persistent soft failures get a 7-day TTL so
	// the same NZB isn't retried immediately but can resurface later.
	// Inserts happen after commit to avoid row-lock contention.
	var pendingBlocklistKeys []string
	pendingBlocklistTTL := 0 // 0 = permanent
	if !hardReject {
		pendingBlocklistTTL = 7 // soft failure: 7-day TTL
	}
	if shouldPersistBlocklistReason(reason) && strings.TrimSpace(externalURL) != "" {
		var title, indexerName string
		var sizeBytes int64
		var postedAt time.Time
		if err = tx.QueryRowContext(ctx, `
			select title, coalesce(indexer_name, ''), coalesce(size_bytes, 0), coalesce(posted_at, to_timestamp(0))
			from release_candidates
			where id = $1`, releaseCandidateID,
		).Scan(&title, &indexerName, &sizeBytes, &postedAt); err != nil {
			return nil, fmt.Errorf("fail/select-rc-title (rc=%d): %w", releaseCandidateID, err)
		}
		pendingBlocklistKeys = blocklistKeysForRelease(scopeKey, title, externalURL, indexerName, sizeBytes, postedAt)
	}
	if err = preDeleteVFRBySelectedRelease(ctx, tx, selectedReleaseID); err != nil {
		return nil, fmt.Errorf("fail/pre-delete-vfr (sr=%d): %w", selectedReleaseID, err)
	}
	if _, err = tx.ExecContext(ctx, `
		delete from selected_releases
		where id = $1`, selectedReleaseID,
	); err != nil {
		return nil, fmt.Errorf("fail/delete-sr (sr=%d): %w", selectedReleaseID, err)
	}
	if !activeSelection {
		if err = tx.Commit(); err != nil {
			return nil, fmt.Errorf("fail/commit-staged (li=%d): %w", libraryItemID, err)
		}
		db.flushBlocklistKeys(pendingBlocklistKeys, reason, pendingBlocklistTTL)
		return nil, nil
	}

	if _, err = tx.ExecContext(ctx, `
		update library_items
		set available = false
		where id = $1`, libraryItemID,
	); err != nil {
		return nil, fmt.Errorf("fail/mark-unavailable (li=%d): %w", libraryItemID, err)
	}

	// Buffer candidate metadata, close its rows, then look up only the derived
	// blocklist keys. Closing rows before the lookup and later writes matters:
	// pgx holds the connection lock for an active result reader.
	nextCandidateID, blockedEntries, err := scanNextViableCandidate(ctx, tx, scopeKey, fmt.Sprintf(`
		select rc.id, rc.title, coalesce(rc.external_url, ''), coalesce(rc.indexer_name, ''), coalesce(rc.size_bytes, 0), coalesce(rc.posted_at, to_timestamp(0))
		from release_candidates rc
		where rc.library_item_id = $1
		  and rc.rejected = false
		  and rc.selected = false
		  and rc.id <> $2
		  and not exists (select 1 from selected_releases sr where sr.release_candidate_id = rc.id)
		order by rc.failure_count asc,
		         %s,
		         rc.score desc,
		         rc.posted_at desc nulls last,
		         rc.created_at asc,
		         rc.id asc`, cutoffPriorityOrderSQL("rc")), libraryItemID, releaseCandidateID)
	if err != nil {
		return nil, err
	}

	// Now safe to issue writes: mark blocked candidates as rejected.
	if err = markBlockedCandidatesRejected(ctx, tx, blockedEntries); err != nil {
		return nil, err
	}

	if !nextCandidateID.Valid {
		if _, err = tx.ExecContext(ctx, `
			update queue_items
			set state = $2, failure_reason = $3, selected_release_id = null, updated_at = now(),
				consecutive_failure_searches = consecutive_failure_searches + 1
			where library_item_id = $1`, libraryItemID, QueueFailed, reason,
		); err != nil {
			return nil, fmt.Errorf("fail/update-qi-failed (li=%d): %w", libraryItemID, err)
		}
		if err = tx.Commit(); err != nil {
			return nil, fmt.Errorf("fail/commit-no-next (li=%d): %w", libraryItemID, err)
		}
		db.flushBlocklistKeys(pendingBlocklistKeys, reason, pendingBlocklistTTL)
		return nil, nil
	}

	if _, err = tx.ExecContext(ctx, `
		update release_candidates
		set selected = true
		where id = $1`, nextCandidateID.Int64,
	); err != nil {
		return nil, fmt.Errorf("fail/update-rc-next (rc=%d): %w", nextCandidateID.Int64, err)
	}

	var nextSelectedReleaseID int64
	if err = tx.QueryRowContext(ctx, `
		insert into selected_releases (library_item_id, release_candidate_id)
		values ($1, $2)
		returning id`, libraryItemID, nextCandidateID.Int64,
	).Scan(&nextSelectedReleaseID); err != nil {
		return nil, fmt.Errorf("fail/insert-sr-next (li=%d): %w", libraryItemID, err)
	}
	if _, err = tx.ExecContext(ctx, `
		update queue_items
		set state = $2, failure_reason = '', selected_release_id = $3, updated_at = now()
		where library_item_id = $1`, libraryItemID, QueueSelected, nextSelectedReleaseID,
	); err != nil {
		return nil, fmt.Errorf("fail/update-qi-next (li=%d): %w", libraryItemID, err)
	}
	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("fail/commit-next (li=%d): %w", libraryItemID, err)
	}
	db.flushBlocklistKeys(pendingBlocklistKeys, reason, pendingBlocklistTTL)

	next, err := db.GetSelectedReleaseSummary(ctx, nextSelectedReleaseID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// A concurrent selection replaced this row between our insert
			// above and this read — treat as "nothing to report" rather
			// than surfacing a raw not-found error.
			return nil, nil
		}
		return nil, err
	}
	return &next, nil
}

// blockedCandidateEntry is a release_candidates row that scanNextViableCandidate
// found to match a live blocklist_items entry.
type blockedCandidateEntry struct {
	id     int64
	reason string
}

// scanNextViableCandidate runs query -- which must select, in this order,
// rc.id, title, external_url, indexer_name, size_bytes, posted_at, filtered
// and ordered however the caller needs -- and returns the first row that
// isn't blocklisted, plus any blocklisted rows encountered along the way so
// the caller can mark them rejected via markBlockedCandidatesRejected.
//
// This exists because rejecting or blocklisting one candidate never
// retroactively flips `rejected` on sibling release_candidates rows that
// share the same blocklist family/pattern key (e.g. the same content
// re-posted under a different indexer) -- see blocklistReleaseFamilyKey /
// blocklistReleasePatternKey. A plain `rejected = false` filter alone can
// therefore promote and re-fetch a release that's already permanently
// blocklisted under a sibling entry. FailSelectedReleaseAndPromoteNext was
// the only "promote next candidate" function that guarded against this;
// this helper brings RejectReleaseCandidate, promoteRetryCandidate, and
// PromoteExistingCandidate up to the same standard without forcing all four
// to share one SQL query -- their WHERE/ORDER BY clauses differ
// deliberately (e.g. promoteRetryCandidate requires a non-empty
// external_url; PromoteExistingCandidate orders by score alone) and should
// stay that way.
//
// Candidate metadata is buffered before querying blocklist_items so the
// release-candidate rows are closed and only this batch's derived keys are
// looked up through the unique key index.
func scanNextViableCandidate(ctx context.Context, tx *sql.Tx, scopeKey string, query string, args ...any) (sql.NullInt64, []blockedCandidateEntry, error) {
	var (
		next           sql.NullInt64
		blockedEntries []blockedCandidateEntry
		candidateIDs   []int64
		candidates     []SearchCandidateRecord
	)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return next, nil, err
	}
	for rows.Next() {
		var candidateID int64
		var candidate SearchCandidateRecord
		if err := rows.Scan(&candidateID, &candidate.Title, &candidate.ExternalURL, &candidate.IndexerName, &candidate.SizeBytes, &candidate.PostedAt); err != nil {
			rows.Close()
			return next, nil, err
		}
		candidateIDs = append(candidateIDs, candidateID)
		candidates = append(candidates, candidate)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		rows.Close()
		return next, nil, rowsErr
	}
	rows.Close()

	blocked, err := loadCandidateBlocklist(ctx, tx, scopeKey, candidates)
	if err != nil {
		return next, nil, err
	}
	for i, candidate := range candidates {
		if reason, isBlocked := blockedReleaseReason(scopeKey, blocked, candidate); isBlocked {
			blockedEntries = append(blockedEntries, blockedCandidateEntry{id: candidateIDs[i], reason: reason})
			continue
		}
		next = sql.NullInt64{Int64: candidateIDs[i], Valid: true}
		break
	}
	return next, blockedEntries, nil
}

// markBlockedCandidatesRejected persists the reject flag for candidates
// scanNextViableCandidate skipped over. Must run after that scan's rows
// have been closed (ExecContext on the same tx while a QueryContext's rows
// are still open holds the pgConn lock and returns driver.ErrBadConn).
//
// Batched into a single multi-row UPDATE...FROM(VALUES...) round trip
// instead of one UPDATE per entry -- this runs on FailSelectedReleaseAndPromoteNext,
// which fires on every download/search failure system-wide, and a large
// candidate pool means a large blocked-entry list every time.
func markBlockedCandidatesRejected(ctx context.Context, tx *sql.Tx, entries []blockedCandidateEntry) error {
	if len(entries) == 0 {
		return nil
	}
	valueTuples := make([]string, len(entries))
	args := make([]any, 0, len(entries)*2)
	for i, be := range entries {
		base := len(args)
		valueTuples[i] = fmt.Sprintf("($%d::bigint, $%d::text)", base+1, base+2)
		args = append(args, be.id, be.reason)
	}
	query := `
		update release_candidates rc
		set rejected = true,
		    reject_reason = v.reason,
		    selected = false
		from (values ` + strings.Join(valueTuples, ",") + `) as v(id, reason)
		where rc.id = v.id`
	_, err := tx.ExecContext(ctx, query, args...)
	return err
}

// IsFKViolation returns true when err is a PostgreSQL foreign-key constraint violation (SQLSTATE 23503).
func IsFKViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.SQLState() == "23503"
}

// IsUniqueViolation returns true when err is a PostgreSQL unique constraint violation (SQLSTATE 23505).
func IsUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.SQLState() == "23505"
}

// isCorruptPayloadReason reports whether reason describes a payload that
// decoded but is structurally unusable -- the same segments produce the
// same result on every retry. Shared by isHardRejectReason and
// shouldPersistBlocklistReason so the two decisions ("give up on this
// candidate" and "blocklist so a re-posted sibling doesn't hit the same
// bad content") can't silently drift apart on this reason class the way
// isConfirmedGoneArticleReason once did below.
func isCorruptPayloadReason(r string) bool {
	return strings.Contains(r, "invalid media payload") ||
		strings.Contains(r, "file header does not match") ||
		strings.Contains(r, "returned no readable bytes") ||
		strings.Contains(r, "all zero bytes")
}

// isConfirmedGoneArticleReason reports whether reason indicates the
// underlying NNTP article is confirmed permanently gone (past retention or
// removed) rather than a transient throttle -- per RFC 3977 and
// Newshosting's own support docs, regardless of which code path surfaced it:
// a live fetch (article missing / status 430), a health-check re-probe
// (article not found / status 423), or the article-health-check policy's
// own classification (missing_articles / nntp_article_unavailable -- see
// internal/policy). See isThrottleLikeErr in internal/nntp/circuit_breaker.go
// for why the throttle assumption didn't hold up; this used to carve out
// "status 430" as transient here too, contradicting that conclusion.
//
// Shared by isHardRejectReason and shouldPersistBlocklistReason -- before
// this was extracted, shouldPersistBlocklistReason's copy of this check
// omitted missing_articles/nntp_article_unavailable, so a candidate
// confirmed gone via the article-health-check path was durably rejected on
// its own row but never written to blocklist_items, leaving a re-posted
// sibling (same dead content, different indexer) free to be selected and
// hit the identical failure again.
func isConfirmedGoneArticleReason(r string) bool {
	return strings.Contains(r, "missing_articles") ||
		strings.Contains(r, "nntp_article_unavailable") ||
		strings.Contains(r, "article missing") ||
		strings.Contains(r, "article not found") ||
		strings.Contains(r, "status 430") ||
		strings.Contains(r, "status 423") ||
		strings.Contains(r, "crc mismatch")
}

// isPermanentFetchStatusReason reports whether reason is an NZB fetch HTTP
// error other than 403 (quota exhausted) or 429 (rate limit) -- both of
// which are transient account/indexer conditions, not a property of this
// specific release, so they're excluded from the "permanent" bucket both
// callers below use.
func isPermanentFetchStatusReason(r string) bool {
	return strings.Contains(r, "nzb fetch status") &&
		!strings.Contains(r, "status 403") &&
		!strings.Contains(r, "status 429")
}

// isHardRejectReason reports whether reason describes a failure that proves
// this specific candidate can never succeed on retry (a structural/permanent
// property of the posted content, or the synthetic "too_many_failures" giveup
// signal from candidateFailurePenaltyProfile), as opposed to a transient
// network/account condition worth retrying. FailSelectedReleaseAndPromoteNext
// uses this to decide whether to set release_candidates.rejected=true
// immediately rather than just incrementing failure_count.
//
// Deliberately not identical to shouldPersistBlocklistReason:
// "too_many_failures" gives up on this one candidate without saying anything
// about whether the underlying content is bad, so it must never blocklist a
// re-posted sibling under a different indexer/URL.
func isHardRejectReason(reason string) bool {
	r := strings.TrimSpace(strings.ToLower(reason))
	if isPermanentArchiveRejectReason(r) {
		return true
	}
	// "too_many_failures" is the synthetic reason promoteNextAfterFailureDepth
	// passes here once a candidate's own failure_count already hit the giveup
	// threshold (workflow/service.go: `next.FailureCount >= 5`) -- the whole
	// point of tracking that count is to eventually give up on the candidate,
	// but since this string never matched any of the checks below, hardReject
	// stayed false forever and the candidate was simply re-incremented and
	// left eligible for selection again. That produced an unbounded retry
	// storm cycling through the same handful of candidates thousands of times
	// (one live case: 6,700+ recorded failures for a single movie, still
	// actively looping multiple times per second and re-fetching NZBs from
	// the indexer each pass -- see the NZB Finder duplicate-download abuse
	// warning this was traced from). Deliberately NOT shared with
	// shouldPersistBlocklistReason: giving up on one candidate after too many
	// of its own failures says nothing about whether the underlying content
	// is bad, so it must not blocklist a re-posted sibling.
	if strings.Contains(r, "too_many_failures") {
		return true
	}
	if isCorruptPayloadReason(r) {
		return true
	}
	if isConfirmedGoneArticleReason(r) {
		return true
	}
	return isPermanentFetchStatusReason(r)
}

// shouldPersistBlocklistReason reports whether a failure reason should be
// written to blocklist_items so a re-posted sibling release (same content,
// different indexer/URL) is also prevented from being selected. Manual
// rejections ("manual_"-prefixed) and permanent archive/content/article
// failures qualify; transient conditions (indexer hiccups, rate limits) do
// not, since blocklisting those would poison future searches against
// releases nothing has actually proven bad.
func shouldPersistBlocklistReason(reason string) bool {
	r := strings.TrimSpace(strings.ToLower(reason))
	// "manual_"-prefixed reasons (a user explicitly rejecting a release via
	// the UI) are deliberately NOT in isHardRejectReason's set: a manual
	// reject only needs to durably reject *this* candidate via its own
	// blocklist_items entry (written by the caller, e.g. RejectReleaseCandidate),
	// not force release_candidates.rejected=true through this generic path.
	if isPermanentArchiveRejectReason(r) || strings.HasPrefix(r, "manual_") {
		return true
	}
	if isCorruptPayloadReason(r) {
		return true
	}
	if isConfirmedGoneArticleReason(r) {
		return true
	}
	return isPermanentFetchStatusReason(r)
}

// isPermanentArchiveRejectReason reports whether reason describes a
// structural, permanent property of the posted archive/content (encrypted,
// unsupported compression, invalid headers, no video/publishable file)
// rather than a transient fetch/process failure -- the same segments will
// produce the same result on every retry, so these are treated as hard
// rejects by both isHardRejectReason and shouldPersistBlocklistReason.
func isPermanentArchiveRejectReason(reason string) bool {
	switch strings.TrimSpace(strings.ToLower(reason)) {
	case "archive_encrypted", "archive_solid_unsupported", "archive_compression_unsupported",
		// These three describe a permanent, structural property of the
		// actual posted content (invalid/corrupt archive headers, no video
		// file inside the archive, no publishable file at all) -- the same
		// segments produce the same result on every retry, unlike a
		// transient network/process failure. Added 2026-07-17: previously
		// treated as "soft"/retryable in workflow/service.go's
		// candidateFailurePenaltyProfile, which let a candidate survive up
		// to 3 real fetch attempts before being durably rejected -- that
		// leniency was the confirmed direct cause of a second NZB Finder
		// account-termination warning (91 duplicate downloads, 23
		// releases). See maxCandidateFailuresBeforeGiveUp in
		// internal/workflow/service.go for the matching 1-strike gate.
		"archive_headers_invalid", "archive_video_not_found", "no_publishable_files":
		return true
	default:
		return false
	}
}

// blocklistKeyForExternalURL builds the exact-URL blocklist key variant --
// the tightest of the blocklist key levels (see blocklistKeysForRelease),
// matching only a byte-identical re-fetch of the same URL rather than a
// re-posted sibling under a different URL.
func blocklistKeyForExternalURL(rawURL string) string {
	return "external_url:" + strings.TrimSpace(rawURL)
}

// sizeDateBuckets computes the (sizeBucket, dateBucket) pair shared by every
// release-signature blocklist key variant (signature/family/pattern), so a
// same-size, same-day release matches consistently across all of them even
// though each variant normalizes the title text differently.
func sizeDateBuckets(sizeBytes int64, postedAt time.Time) (sizeBucket, dateBucket string) {
	sizeBucket = "0"
	if sizeBytes > 0 {
		sizeBucket = fmt.Sprintf("%d", sizeBytes/(1024*1024))
	}
	dateBucket = "none"
	if !postedAt.IsZero() {
		dateBucket = postedAt.UTC().Format("2006-01-02")
	}
	return sizeBucket, dateBucket
}

// blocklistReleaseSignatureKey builds the most specific release-matching
// blocklist key: normalized title + indexer + size bucket + date bucket.
// Distinguishes releases from different indexers with otherwise identical
// titles/sizes/dates. See blocklistReleaseFamilyKey and
// blocklistReleasePatternKey for progressively looser variants; all three
// are checked so a candidate can be blocked by whichever level of match its
// prior rejection recorded.
func blocklistReleaseSignatureKey(title, indexerName string, sizeBytes int64, postedAt time.Time) string {
	normalizedTitle := NormalizeReleaseTitle(title)
	if normalizedTitle == "" {
		return ""
	}
	sizeBucket, dateBucket := sizeDateBuckets(sizeBytes, postedAt)
	indexerBucket := NormalizeReleaseTitle(indexerName)
	return "release_signature:" + strings.Join([]string{
		normalizedTitle,
		indexerBucket,
		sizeBucket,
		dateBucket,
	}, "|")
}

// blocklistReleaseFamilyKey builds a looser release-matching blocklist key
// than blocklistReleaseSignatureKey: normalized title + size bucket + date
// bucket, deliberately omitting the indexer, so the same content re-posted
// to a different indexer still matches.
func blocklistReleaseFamilyKey(title string, sizeBytes int64, postedAt time.Time) string {
	normalizedTitle := NormalizeReleaseTitle(title)
	if normalizedTitle == "" {
		return ""
	}
	sizeBucket, dateBucket := sizeDateBuckets(sizeBytes, postedAt)
	return "release_family:" + strings.Join([]string{
		normalizedTitle,
		sizeBucket,
		dateBucket,
	}, "|")
}

// blocklistReleasePatternKey builds the loosest release-matching blocklist
// key: title reduced to normalizeReleasePattern's canonical
// season/episode + resolution + source tokens (dropping scene-group/edition
// noise) plus size and date buckets. Catches the same release re-posted
// under a slightly reworded title (e.g. a different scene group tag) that
// blocklistReleaseFamilyKey's plain normalized-title match would miss.
func blocklistReleasePatternKey(title string, sizeBytes int64, postedAt time.Time) string {
	pattern := normalizeReleasePattern(title)
	if pattern == "" {
		return ""
	}
	sizeBucket, dateBucket := sizeDateBuckets(sizeBytes, postedAt)
	return "release_pattern:" + strings.Join([]string{
		pattern,
		sizeBucket,
		dateBucket,
	}, "|")
}

// resolveMediaScopeKey identifies the show/movie a library item belongs to
// (e.g. "movie:123" or "show:45"), so blocklist entries can be scoped per
// media the way Sonarr/Radarr scope theirs by SeriesId/MovieId (confirmed via
// their reference source: BlocklistRepository always filters by SeriesId/
// MovieId first, so the same physical release blocklisted for one show never
// blocks a different show from trying it). Drakkar's blocklist used to be
// keyed purely on release content (title/URL/indexer/size/date) with no media
// scope at all -- confirmed live: a title-match bug (since fixed) let the
// base "NCIS" show wrongly select and fail on a "NCIS: New Orleans" release,
// which would have permanently blocklisted that release GLOBALLY, blocking
// the legitimate "NCIS: New Orleans" library item from ever using its own
// correct release again. Falls back to "item:<id>" if neither movie nor show
// resolves (defensive; should not happen in practice).
func resolveMediaScopeKey(ctx context.Context, q sqlRowQuerier, libraryItemID int64) (string, error) {
	var movieID, showID sql.NullInt64
	err := q.QueryRowContext(ctx, `
		select li.movie_id, e.tv_show_id
		from library_items li
		left join episodes e on e.id = li.episode_id
		where li.id = $1`, libraryItemID,
	).Scan(&movieID, &showID)
	if err != nil {
		return "", err
	}
	if movieID.Valid {
		return fmt.Sprintf("movie:%d", movieID.Int64), nil
	}
	if showID.Valid {
		return fmt.Sprintf("show:%d", showID.Int64), nil
	}
	return fmt.Sprintf("item:%d", libraryItemID), nil
}

// blocklistKeysForRelease returns every scoped blocklist key variant that
// could match this release, from most to least specific (exact URL, exact
// signature, loose pattern, loose family). A candidate is blocked if ANY of
// these keys has a live entry, so a single rejection recorded under one
// variant (e.g. by exact URL) still catches a re-posted sibling matched only
// by a looser variant later. See blocklistReleaseSignatureKey,
// blocklistReleasePatternKey, and blocklistReleaseFamilyKey for what each
// level actually matches.
func blocklistKeysForRelease(scopeKey, title, externalURL, indexerName string, sizeBytes int64, postedAt time.Time) []string {
	keys := make([]string, 0, 4)
	if strings.TrimSpace(externalURL) != "" {
		keys = append(keys, scopeKey+"|"+blocklistKeyForExternalURL(externalURL))
	}
	if signature := blocklistReleaseSignatureKey(title, indexerName, sizeBytes, postedAt); signature != "" {
		keys = append(keys, scopeKey+"|"+signature)
	}
	if pattern := blocklistReleasePatternKey(title, sizeBytes, postedAt); pattern != "" {
		keys = append(keys, scopeKey+"|"+pattern)
	}
	if family := blocklistReleaseFamilyKey(title, sizeBytes, postedAt); family != "" {
		keys = append(keys, scopeKey+"|"+family)
	}
	return keys
}

// globalBlocklistKeysForRelease produces the same "external_url:"/
// "release_signature:" key formats as blocklistKeysForRelease, but without
// a scopeKey prefix. This exists because the manual blocklist API
// (POST /api/blocklist/manual, internal/api/router.go's manualBlocklistKey)
// has no library-item/media context to scope by -- it's a deliberately
// global "block this URL/signature everywhere" admin tool -- so its
// "external_url" and "release_signature" entries are written unprefixed.
// Before this, blockedReleaseReason only ever checked scoped keys, so a
// manually-added entry could never match anything here: it was silently
// inert. blocklistReleaseFamilyKey/PatternKey have no manual-entry
// equivalent (the admin form doesn't expose those key types), so only the
// two formats the form actually produces need a global counterpart.
func globalBlocklistKeysForRelease(title, externalURL, indexerName string, sizeBytes int64, postedAt time.Time) []string {
	keys := make([]string, 0, 2)
	if strings.TrimSpace(externalURL) != "" {
		keys = append(keys, blocklistKeyForExternalURL(externalURL))
	}
	if signature := blocklistReleaseSignatureKey(title, indexerName, sizeBytes, postedAt); signature != "" {
		keys = append(keys, signature)
	}
	return keys
}

func candidateBlocklistKeys(scopeKey string, candidate SearchCandidateRecord) []string {
	keys := blocklistKeysForRelease(scopeKey, candidate.Title, candidate.ExternalURL, candidate.IndexerName, candidate.SizeBytes, candidate.PostedAt)
	return append(keys, globalBlocklistKeysForRelease(candidate.Title, candidate.ExternalURL, candidate.IndexerName, candidate.SizeBytes, candidate.PostedAt)...)
}

// candidateBatchBlocklistKeys derives the distinct scoped and global keys
// needed to decide one candidate batch, preserving first-seen order so lookup
// inputs and tests remain deterministic.
func candidateBatchBlocklistKeys(scopeKey string, candidates []SearchCandidateRecord) []string {
	keys := make([]string, 0, len(candidates)*6)
	seen := make(map[string]struct{}, len(candidates)*6)
	for _, candidate := range candidates {
		for _, key := range candidateBlocklistKeys(scopeKey, candidate) {
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			keys = append(keys, key)
		}
	}
	return keys
}

// blockedReleaseReason reports whether candidate matches any live blocklist
// entry, checking both scopeKey-prefixed keys (blocklistKeysForRelease) and
// unprefixed global keys (globalBlocklistKeysForRelease, written by the
// manual blocklist admin API) -- a candidate can be blocked by either.
func blockedReleaseReason(scopeKey string, blocked map[string]string, candidate SearchCandidateRecord) (string, bool) {
	for _, key := range candidateBlocklistKeys(scopeKey, candidate) {
		if reason, ok := blocked[key]; ok {
			return reason, true
		}
	}
	return "", false
}

// NormalizeReleaseTitle folds a release title down to lowercase words
// separated by single spaces, treating dots/underscores/hyphens/brackets as
// word separators, so two scene-release titles that differ only in
// punctuation/casing convention (e.g. "Show.Name.S01E01" vs "Show Name
// S01E01") normalize to the same string. Used as the basis for every
// blocklist key variant and for candidate-merge title comparisons.
func NormalizeReleaseTitle(value string) string {
	return strings.Join(strings.Fields(strings.ToLower(releaseTitleSeparators.Replace(strings.TrimSpace(value)))), " ")
}

// normalizeReleasePattern reduces a normalized release title to its
// season/episode token (if any) plus a single canonical resolution token and
// a single canonical source token, dropping everything else (scene group,
// edition tags, audio codec, etc). This is deliberately the loosest release
// match used by the blocklist: it lets a re-posted release under a
// differently-worded title (different group tag, reordered words) still be
// recognized as "the same release" by blocklistReleasePatternKey. Word order
// in the output follows the input; season/episode tokens stop the fallthrough
// "keep any other word" branch (!sawEpisode) so trailing metadata after the
// episode marker doesn't leak into the pattern.
func normalizeReleasePattern(value string) string {
	tokens := strings.Fields(NormalizeReleaseTitle(value))
	if len(tokens) == 0 {
		return ""
	}

	var out []string
	var sawEpisode bool
	var sawResolution bool
	var sawSource bool
	for _, token := range tokens {
		switch {
		case isSeasonEpisodeToken(token):
			out = append(out, token)
			sawEpisode = true
		case isResolutionToken(token):
			if !sawResolution {
				out = append(out, token)
				sawResolution = true
			}
		case isSourceToken(token):
			if !sawSource {
				out = append(out, canonicalSourceToken(token))
				sawSource = true
			}
		case !sawEpisode:
			out = append(out, token)
		}
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, " ")
}

// isSeasonEpisodeToken reports whether token looks like a season/episode
// marker in either "sNNeNN" (S01E01) or "NxNN" (1x01) form.
func isSeasonEpisodeToken(token string) bool {
	if len(token) >= 6 && token[0] == 's' {
		hasE := false
		for i := 1; i < len(token); i++ {
			if token[i] == 'e' {
				hasE = i > 1 && i < len(token)-1
				break
			}
		}
		if hasE {
			return true
		}
	}
	if strings.Count(token, "x") == 1 {
		parts := strings.Split(token, "x")
		return len(parts) == 2 && parts[0] != "" && parts[1] != ""
	}
	return false
}

func isResolutionToken(token string) bool {
	switch token {
	case "2160p", "1080p", "720p", "576p", "480p":
		return true
	default:
		return false
	}
}

func isSourceToken(token string) bool {
	switch token {
	case "bluray", "remux", "web", "webdl", "webrip", "hdtv", "bdrip", "dvdrip":
		return true
	default:
		return false
	}
}

func canonicalSourceToken(token string) string {
	switch token {
	case "web", "webdl", "webrip":
		return "web"
	case "bluray", "bdrip":
		return "bluray"
	default:
		return token
	}
}

// sqlQuerier is satisfied by both *sql.DB and *sql.Tx.
type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// sqlRowQuerier is satisfied by both *sql.DB and *sql.Tx; used by helpers
// like resolveMediaScopeKey that only ever need a single-row lookup.
type sqlRowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// loadCandidateBlocklist returns only live blocklist rows whose unique keys
// can match candidates. The lateral lookup keeps each probe anchored to the
// blocklist_items.key index instead of scanning or cloning the full table.
func loadCandidateBlocklist(ctx context.Context, q sqlQuerier, scopeKey string, candidates []SearchCandidateRecord) (map[string]string, error) {
	keys := candidateBatchBlocklistKeys(scopeKey, candidates)
	if len(keys) == 0 {
		return map[string]string{}, nil
	}
	rows, err := q.QueryContext(ctx, `
		select matched.key, matched.reason
		from unnest($1::text[]) as requested(key)
		cross join lateral (
			select b.key, b.reason
			from blocklist_items b
			where b.key = requested.key
			  and (b.expires_at is null or b.expires_at > now())
			limit 1
		) matched`, pgTextArray(keys))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]string)
	for rows.Next() {
		var key, reason string
		if err := rows.Scan(&key, &reason); err != nil {
			return nil, err
		}
		out[key] = reason
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// flushBlocklistKeys inserts collected blocklist keys outside any
// transaction (the caller has already committed by the time this runs) and
// deliberately decoupled from the caller's ctx — this is a best-effort
// write ("a missing entry just means the release might surface again next
// cycle"), so it must not abort just because an HTTP request context ended
// or a client disconnected mid-request. It previously used
// context.Background() with no deadline at all, though, so a hung DB
// connection here could block forever with nothing to time it out; this now
// bounds it instead of removing the decoupling.
// ttlDays=0 means permanent (NULL expires_at); ttlDays>0 expires after that many days.
// Errors are swallowed: the item is already failed; a missing entry just means
// the release might surface again next cycle.
func (db *DB) flushBlocklistKeys(keys []string, reason string, ttlDays int) {
	if len(keys) == 0 {
		return
	}
	// reason may carry a withMessageIDSuffix annotation (from a "confirmed
	// gone article" check in calibrate.go) recording exactly which NNTP
	// article failed. Split it out before storing: the human-readable
	// reason column stays clean, and the article can be independently
	// re-verified later instead of a wrong verdict being unrecoverable.
	cleanReason, messageID := splitMessageIDSuffix(reason)
	flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// One multi-row insert instead of one round trip per key.
	_, _ = db.SQL.ExecContext(flushCtx, `
		insert into blocklist_items (key, reason, expires_at, message_id)
		select k, $2, case when $3 > 0 then now() + ($3 * interval '1 day') else null end, $4
		from unnest($1::text[]) as k
		on conflict (key)
		do update set reason = excluded.reason, expires_at = excluded.expires_at, message_id = excluded.message_id`,
		pgTextArray(keys), cleanReason, ttlDays, sql.NullString{String: messageID, Valid: messageID != ""})
}

// BlocklistQueueSelectedRelease persists blocklist_items entries for a queue
// item's failed search/download outcome. When the item has a currently
// selected release, only that release's signature keys are blocked. When
// there is no selection (e.g. a search that ended with every candidate
// rejected), every rejected candidate with a known URL is blocklisted
// instead, so none of them are reconsidered on the next search pass.
// ttlDays follows flushBlocklistKeys's convention: 0 is permanent, >0 expires
// after that many days.
func (db *DB) BlocklistQueueSelectedRelease(ctx context.Context, queueItemID int64, reason string, ttlDays int) error {
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	var (
		queueLibraryItemID int64
		selectedReleaseID  sql.NullInt64
		title              string
		externalURL        string
		indexerName        string
		sizeBytes          int64
		postedAt           time.Time
	)
	if err = tx.QueryRowContext(ctx, `
		select q.library_item_id, q.selected_release_id, coalesce(rc.title, ''), coalesce(rc.external_url, ''), coalesce(rc.indexer_name, ''), coalesce(rc.size_bytes, 0), coalesce(rc.posted_at, to_timestamp(0))
		from queue_items q
		left join selected_releases sr on sr.id = q.selected_release_id
		left join release_candidates rc on rc.id = sr.release_candidate_id
		where q.id = $1`, queueItemID,
	).Scan(&queueLibraryItemID, &selectedReleaseID, &title, &externalURL, &indexerName, &sizeBytes, &postedAt); err != nil {
		return err
	}
	scopeKey, err := resolveMediaScopeKey(ctx, tx, queueLibraryItemID)
	if err != nil {
		return err
	}

	if selectedReleaseID.Valid && strings.TrimSpace(externalURL) != "" {
		// Blocklist the specifically-selected release.
		for _, key := range blocklistKeysForRelease(scopeKey, title, externalURL, indexerName, sizeBytes, postedAt) {
			if _, err = tx.ExecContext(ctx, `
				insert into blocklist_items (key, reason, expires_at)
				values ($1, $2, case when $3 > 0 then now() + ($3 * interval '1 day') else null end)
				on conflict (key)
				do update set reason = excluded.reason, expires_at = excluded.expires_at`, key, reason, ttlDays,
			); err != nil {
				return err
			}
		}
	} else {
		// No selected release (e.g. all_candidates_wrong_title): blocklist all
		// rejected candidates for this library item that have a known URL so
		// they are not reconsidered in future search rounds.
		candRows, qErr := tx.QueryContext(ctx, `
			select coalesce(title,''), coalesce(external_url,''), coalesce(indexer_name,''), coalesce(size_bytes,0), coalesce(posted_at, to_timestamp(0))
			from release_candidates
			where library_item_id = $1
			  and coalesce(external_url,'') <> ''`, queueLibraryItemID)
		if qErr != nil {
			err = qErr
			return err
		}
		// Collect keys during iteration; close rows before any ExecContext to
		// release the pgConn lock (connLockError.SafeToRetry=true → driver.ErrBadConn).
		var pendingKeys []string
		for candRows.Next() {
			var ct, cu, ci string
			var cs int64
			var cp time.Time
			if scanErr := candRows.Scan(&ct, &cu, &ci, &cs, &cp); scanErr != nil {
				candRows.Close()
				err = scanErr
				return err
			}
			pendingKeys = append(pendingKeys, blocklistKeysForRelease(scopeKey, ct, cu, ci, cs, cp)...)
		}
		if rowsErr := candRows.Err(); rowsErr != nil {
			candRows.Close()
			err = rowsErr
			return err
		}
		candRows.Close()
		for _, key := range pendingKeys {
			if _, err = tx.ExecContext(ctx, `
				insert into blocklist_items (key, reason, expires_at)
				values ($1, $2, case when $3 > 0 then now() + ($3 * interval '1 day') else null end)
				on conflict (key)
				do update set reason = excluded.reason, expires_at = excluded.expires_at`, key, reason, ttlDays,
			); err != nil {
				return err
			}
		}
	}

	return tx.Commit()
}

// ClearQueueSelectedRelease removes a queue item's selected release (if any),
// deleting its selected_releases row (cascading to NZB/archive data), and
// either leaves the queue state as-is (a selection existed, so the item can
// be re-dispatched by the normal retry loop) or resets the item to
// 'requested' (no selection existed, so a failed item stops looping forever
// in AutoManageFailedQueue and re-enters the normal search cycle). Takes
// lockLibraryItemQueueRow and re-reads the selection under that lock, since a
// concurrent selector/promoter may change it between the initial lookup and
// the lock being acquired.
func (db *DB) ClearQueueSelectedRelease(ctx context.Context, queueItemID int64) error {
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	var libraryItemID int64
	if err = tx.QueryRowContext(ctx, `
		select library_item_id
		from queue_items
		where id = $1`, queueItemID,
	).Scan(&libraryItemID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
			return nil
		}
		return err
	}

	if err = lockLibraryItemQueueRow(ctx, tx, libraryItemID); err != nil {
		return err
	}

	// Re-read now that we hold the row lock -- a concurrent selector/promoter
	// (SelectReleaseCandidate, FailSelectedReleaseAndPromoteNext, etc., all of
	// which take this same lock first) may have changed the selection while
	// we were resolving libraryItemID above.
	var selectedReleaseID sql.NullInt64
	if err = tx.QueryRowContext(ctx, `
		select selected_release_id
		from queue_items
		where id = $1`, queueItemID,
	).Scan(&selectedReleaseID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
			return nil
		}
		return err
	}

	if selectedReleaseID.Valid {
		if err = preDeleteVFRBySelectedRelease(ctx, tx, selectedReleaseID.Int64); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `delete from selected_releases where id = $1`, selectedReleaseID.Int64); err != nil {
			return err
		}
		// Had a selected release: clear it and leave state as-is so the item
		// can be re-dispatched by the normal retry loop.
		if _, err = tx.ExecContext(ctx, `
			update queue_items
			set selected_release_id = null, dispatch_attempt_count = 0,
				dispatch_backoff_until = null, updated_at = now()
			where id = $1`, queueItemID,
		); err != nil {
			return err
		}
	} else {
		// No selected release: reset to requested so the item leaves the
		// failed state and re-enters the normal search cycle instead of
		// looping forever in AutoManageFailedQueue.
		if _, err = tx.ExecContext(ctx, `
			update queue_items
			set state = $2, failure_reason = '', selected_release_id = null,
				dispatch_attempt_count = 0, dispatch_backoff_until = null, updated_at = now()
			where id = $1`, queueItemID, QueueRequested,
		); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// PauseQueueItem puts a queue item on hold: any selected release is cleared
// (mirroring ClearQueueSelectedRelease's cleanup of its virtual files), the
// item is reset to 'requested', and on_hold is set so every automatic scan
// (ListPendingLibrarySearchTargets, ListFailedQueueRetryTargets,
// ListUpgradableLibraryItems) leaves it alone until ResumeQueueItem clears
// the flag. Returns the selected_release_id that was cleared (0 if none) so
// the caller can cancel any in-flight fetch for it.
func (db *DB) PauseQueueItem(ctx context.Context, queueItemID int64) (int64, error) {
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	var libraryItemID int64
	if err = tx.QueryRowContext(ctx, `
		select library_item_id
		from queue_items
		where id = $1`, queueItemID,
	).Scan(&libraryItemID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
			return 0, nil
		}
		return 0, err
	}

	if err = lockLibraryItemQueueRow(ctx, tx, libraryItemID); err != nil {
		return 0, err
	}

	var selectedReleaseID sql.NullInt64
	if err = tx.QueryRowContext(ctx, `
		select selected_release_id
		from queue_items
		where id = $1`, queueItemID,
	).Scan(&selectedReleaseID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
			return 0, nil
		}
		return 0, err
	}

	if selectedReleaseID.Valid {
		if err = preDeleteVFRBySelectedRelease(ctx, tx, selectedReleaseID.Int64); err != nil {
			return 0, err
		}
		if _, err = tx.ExecContext(ctx, `delete from selected_releases where id = $1`, selectedReleaseID.Int64); err != nil {
			return 0, err
		}
	}

	if _, err = tx.ExecContext(ctx, `
		update queue_items
		set state = $2, failure_reason = '', selected_release_id = null, on_hold = true, updated_at = now()
		where id = $1`, queueItemID, QueueRequested,
	); err != nil {
		return 0, err
	}

	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return selectedReleaseID.Int64, nil
}

// ResumeQueueItem clears a queue item's on_hold flag so the normal automatic
// scans pick it up again.
func (db *DB) ResumeQueueItem(ctx context.Context, queueItemID int64) error {
	_, err := db.SQL.ExecContext(ctx, `
		update queue_items set on_hold = false, updated_at = now() where id = $1`, queueItemID)
	return err
}

// RequeueSelectedRelease resets a queue item that already has a selected
// release back to 'requested' so the dispatcher picks it up again (e.g.
// after a stale-worker/restart interruption); it is a no-op if the item has
// no selected_release_id.
func (db *DB) RequeueSelectedRelease(ctx context.Context, queueItemID int64) error {
	_, err := db.SQL.ExecContext(ctx, `
		update queue_items
		set state = $2, failure_reason = '', dispatch_attempt_count = 0,
			dispatch_backoff_until = null, updated_at = now()
		where id = $1
		  and selected_release_id is not null`,
		queueItemID, QueueRequested,
	)
	return err
}

// ResetLibraryItemState wipes the selected_release (and its cascading NZB data)
// for the library item's queue entry, resets the queue state back to 'requested',
// and marks the library item as unavailable so it re-enters the normal search cycle.
// It does NOT touch symlink_publications or the filesystem — the caller is responsible
// for removing symlinks before calling this.
//
// Also clears last_searched_at, consecutive_failure_searches,
// dispatch_attempt_count, and dispatch_backoff_until on the existing row.
// Confirmed live 2026-08-20: without this, an item that had escalated any of
// these cooldowns (e.g. consecutive_failure_searches >= 10, gating a 7-day
// search cooldown per ListPendingLibrarySearchTargets/
// ListFailedQueueRetryTargets) stayed throttled for up to 7 days after a
// user-triggered reset that's documented -- and expected -- to make the item
// re-enter the search cycle immediately, "as if newly added". A brand-new
// queue_items row (the no-existing-row branch below) already starts at these
// same fresh defaults, so only the existing-row UPDATE path needs this.
func (db *DB) ResetLibraryItemState(ctx context.Context, libraryItemID int64) error {
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	if err = lockLibraryItemQueueRow(ctx, tx, libraryItemID); err != nil {
		return err
	}

	var (
		queueItemID       int64
		selectedReleaseID sql.NullInt64
	)
	if err = tx.QueryRowContext(ctx, `
		SELECT id, selected_release_id
		FROM queue_items
		WHERE library_item_id = $1
		ORDER BY id DESC
		LIMIT 1`, libraryItemID,
	).Scan(&queueItemID, &selectedReleaseID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// No queue_items row at all -- a season-pack-fulfilled episode
			// never gets one of its own (see FulfillEpisodeLibraryItem).
			// Confirmed live 2026-08-11: silently no-op'ing here (the
			// original behavior) left library_items.available stuck at
			// true forever with nothing to reset it, since there was no
			// queue_items row for the UPDATE below to ever touch -- the
			// Health page's "Reset Orphaned Available" action correctly
			// selected the item as unrecoverable on every pass but could
			// never actually fix it. Insert a fresh 'requested' row so the
			// item genuinely re-enters the normal search cycle, exactly
			// like the row every other library item already has.
			err = nil
			if _, err = tx.ExecContext(ctx, `
				INSERT INTO queue_items (library_item_id, state, idempotency_key)
				VALUES ($1, $2, $3)
				ON CONFLICT (library_item_id) DO NOTHING`,
				libraryItemID, QueueRequested, fmt.Sprintf("manual-reset-%d", libraryItemID),
			); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `
				UPDATE library_items SET available = false WHERE id = $1`, libraryItemID,
			); err != nil {
				return err
			}
			return tx.Commit()
		}
		return err
	}

	if selectedReleaseID.Valid {
		if err = preDeleteVFRBySelectedRelease(ctx, tx, selectedReleaseID.Int64); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM selected_releases WHERE id = $1`, selectedReleaseID.Int64); err != nil {
			return err
		}
	}

	// Clear the selected flag on all release candidates so the item re-enters
	// the search cycle cleanly. Without this, release_candidates.selected=true
	// lingers after the selected_releases row is deleted, leaving the item in an
	// orphaned state where it appears to have a selection but none exists.
	if _, err = tx.ExecContext(ctx, `
		UPDATE release_candidates SET selected = false WHERE library_item_id = $1`, libraryItemID,
	); err != nil {
		return err
	}

	if _, err = tx.ExecContext(ctx, `
		UPDATE queue_items
		SET state = $2, failure_reason = '', selected_release_id = NULL, updated_at = now(),
		    last_searched_at = NULL, consecutive_failure_searches = 0,
		    dispatch_attempt_count = 0, dispatch_backoff_until = NULL
		WHERE id = $1`, queueItemID, QueueRequested,
	); err != nil {
		return err
	}

	if _, err = tx.ExecContext(ctx, `
		UPDATE library_items SET available = false WHERE id = $1`, libraryItemID,
	); err != nil {
		return err
	}

	return tx.Commit()
}

// MetadataRefreshStatus records whether the latest provider refresh applied,
// failed, or was skipped because no provider was available.
type MetadataRefreshStatus string

const (
	// MetadataRefreshSucceeded means provider data was fetched and persisted,
	// including valid responses whose optional fields were empty.
	MetadataRefreshSucceeded MetadataRefreshStatus = "success"
	// MetadataRefreshFailed means a configured provider or persistence step failed.
	MetadataRefreshFailed MetadataRefreshStatus = "failed"
	// MetadataRefreshSkipped means no configured provider could serve the entity.
	MetadataRefreshSkipped MetadataRefreshStatus = "skipped"
)

// MetadataBackfillTarget is one library item needing metadata re-enrichment.
type MetadataBackfillTarget struct {
	LibraryItemID int64
	MediaType     string
	TMDBID        int64
	TVDBID        int64
	EpisodeTitle  string
}

// RecordMetadataRefreshOutcome persists the latest metadata attempt against
// the movie or show backing libraryItemID. Successful outcomes clear prior
// failure detail; failed/skipped outcomes remain eligible for a later retry.
func (db *DB) RecordMetadataRefreshOutcome(ctx context.Context, libraryItemID int64, mediaType string, status MetadataRefreshStatus, detail string) error {
	switch status {
	case MetadataRefreshSucceeded, MetadataRefreshFailed, MetadataRefreshSkipped:
	default:
		return fmt.Errorf("unsupported metadata refresh status %q", status)
	}

	var (
		result sql.Result
		err    error
	)
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "movie":
		result, err = db.SQL.ExecContext(ctx, `
			update movies m
			set metadata_refresh_attempted_at = now(),
			    metadata_refresh_status = $2,
			    metadata_refresh_error = nullif($3, '')
			from library_items li
			where li.id = $1 and li.movie_id = m.id`, libraryItemID, string(status), strings.TrimSpace(detail))
	case "episode", "tv":
		result, err = db.SQL.ExecContext(ctx, `
			update tv_shows tv
			set metadata_refresh_attempted_at = now(),
			    metadata_refresh_status = $2,
			    metadata_refresh_error = nullif($3, '')
			from library_items li
			join episodes ep on ep.id = li.episode_id
			where li.id = $1 and ep.tv_show_id = tv.id`, libraryItemID, string(status), strings.TrimSpace(detail))
	default:
		return fmt.Errorf("unsupported metadata media type %q", mediaType)
	}
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ListShowsWithMissingEpisodeAirDates returns one representative
// library_item_id per TV show that has at least one episode with a NULL
// air_date -- the same query used to confirm and remediate the 2026-08-12
// Reacher incident (a show's episodes can be added to the library before
// TMDB has assigned them a date; nothing previously re-checked once TMDB
// did). Feeding each returned ID through catalog.Service.LibraryDetail
// re-runs buildTVSeasons, which persists any now-known TMDB air date back
// to the local column as a side effect -- see UpdateEpisodeAirDate.
func (db *DB) ListShowsWithMissingEpisodeAirDates(ctx context.Context) ([]int64, error) {
	rows, err := db.SQL.QueryContext(ctx, `
		select min(li.id)
		from episodes e
		join library_items li on li.episode_id = e.id
		where e.air_date is null
		group by e.tv_show_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ListMetadataBackfillTargets returns movie/show rows missing optional metadata
// that have never completed a provider refresh. A successful refresh is final
// even when upstream legitimately returns an empty tagline or date; failed and
// skipped attempts remain eligible for the next maintenance pass.
func (db *DB) ListMetadataBackfillTargets(ctx context.Context) ([]MetadataBackfillTarget, error) {
	rows, err := db.SQL.QueryContext(ctx, `
		select target.library_item_id, target.media_type, target.tmdb_id, target.tvdb_id, target.episode_title
		from (
			select min(li.id) as library_item_id,
			       'movie'::text as media_type,
			       coalesce(m.tmdb_id, 0) as tmdb_id,
			       0::bigint as tvdb_id,
			       ''::text as episode_title
			from movies m
			join library_items li on li.movie_id = m.id
			where m.tmdb_id > 0
			  and (m.tagline is null or m.release_date is null)
			  and m.metadata_refresh_status is distinct from 'success'
			group by m.id, m.tmdb_id

			union all

			select min(li.id),
			       'episode'::text,
			       coalesce(tv.tmdb_id, 0),
			       coalesce(tv.tvdb_id, 0),
			       coalesce(min(ep.title), '')
			from tv_shows tv
			join episodes ep on ep.tv_show_id = tv.id
			join library_items li on li.episode_id = ep.id
			where tv.tmdb_id > 0
			  and (tv.tagline is null or tv.first_air_date is null)
			  and tv.metadata_refresh_status is distinct from 'success'
			group by tv.id, tv.tmdb_id, tv.tvdb_id
		) target
		order by target.media_type, target.tmdb_id, target.tvdb_id, target.library_item_id
		limit 500`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MetadataBackfillTarget
	for rows.Next() {
		var t MetadataBackfillTarget
		if err := rows.Scan(&t.LibraryItemID, &t.MediaType, &t.TMDBID, &t.TVDBID, &t.EpisodeTitle); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ShowWithMissingEpisodes describes a TV show that has episodes not yet in the library.
type ShowWithMissingEpisodes struct {
	TVShowID  int64
	TMDBID    int64
	ShowTitle string
}

// MissingEpisodeBatchInput describes one TMDB-reported episode to upsert via
// EnsureEpisodeLibraryItemsBatch.
type MissingEpisodeBatchInput struct {
	SeasonNumber  int    `json:"season_number"`
	EpisodeNumber int    `json:"episode_number"`
	Title         string `json:"title"`
	AirDate       string `json:"air_date"`
}

// ListShowsWithMissingEpisodes returns TV shows that either have fewer episode
// records than TMDB reports, or have episodes with NULL air_date (so we can
// backfill air dates from TMDB on the next FillMissingEpisodes pass).
func (db *DB) ListShowsWithMissingEpisodes(ctx context.Context) ([]ShowWithMissingEpisodes, error) {
	rows, err := db.SQL.QueryContext(ctx, `
		select distinct
			tv.id,
			coalesce(tv.tmdb_id, 0),
			tv.title
		from tv_shows tv
		where tv.tmdb_id > 0
		  and tv.number_of_episodes > 0
		  and (
		      tv.number_of_episodes > (
		          select count(*)
		          from episodes e
		          where e.tv_show_id = tv.id
		            and e.season_number > 0
		            and e.episode_number > 0
		      )
		      or exists (
		          select 1 from episodes e
		          where e.tv_show_id = tv.id
		            and e.season_number > 0
		            and e.episode_number > 0
		            and e.air_date is null
		      )
		  )
		order by tv.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShowWithMissingEpisodes
	for rows.Next() {
		var s ShowWithMissingEpisodes
		if err := rows.Scan(&s.TVShowID, &s.TMDBID, &s.ShowTitle); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetShowWithMissingEpisodes returns the single-show form of
// ListShowsWithMissingEpisodes, or nil if tvShowID has no TMDB ID or does not
// exist.
func (db *DB) GetShowWithMissingEpisodes(ctx context.Context, tvShowID int64) (*ShowWithMissingEpisodes, error) {
	var s ShowWithMissingEpisodes
	err := db.SQL.QueryRowContext(ctx, `
		select tv.id, coalesce(tv.tmdb_id, 0), tv.title
		from tv_shows tv
		where tv.id = $1
		  and tv.tmdb_id > 0`, tvShowID,
	).Scan(&s.TVShowID, &s.TMDBID, &s.ShowTitle)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &s, nil
}

// ListPendingTVShowLibraryItemIDs returns library_item IDs for tvShowID's
// unavailable episodes still in an active queue state (requested, failed, or
// selected), ordered oldest-searched first, for a caller (e.g. a
// newly-discovered season) that wants to prioritize dispatching search work
// for this show.
func (db *DB) ListPendingTVShowLibraryItemIDs(ctx context.Context, tvShowID int64) ([]int64, error) {
	rows, err := db.SQL.QueryContext(ctx, `
		select li.id
		from library_items li
		join episodes ep on ep.id = li.episode_id
		join queue_items q on q.library_item_id = li.id
		where ep.tv_show_id = $1
		  and li.available = false
		  and q.state in ($2, $3, $4)
		group by li.id
		order by min(q.last_searched_at) asc nulls first, li.id asc`,
		tvShowID,
		QueueRequested,
		QueueFailed,
		QueueSelected,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// UpdateEpisodeAirDate persists a freshly-fetched air date for an already-
// tracked episode. Only ever called with a non-empty airDate that TMDB just
// reported (see catalog.Service.buildTVSeasons) -- never clears a stored
// date back to unknown. This is what keeps episodes.air_date from staying
// permanently empty for an episode created before its air date was known
// (e.g. an unreleased season added to the library ahead of time): the
// Details page fetches TMDB live on every view and happily falls back to
// that live value for display, but nothing was ever writing it back to the
// DB column that release-calendar (and anything else querying air_date in
// bulk, without a per-row TMDB round trip) actually reads. Confirmed live
// (2026-08-12): Reacher S04's episodes had aired-date-confirmed air dates
// on TMDB but a genuinely empty episodes.air_date locally, silently
// excluding them from the release calendar.
func (db *DB) UpdateEpisodeAirDate(ctx context.Context, episodeID int64, airDate string) error {
	if episodeID <= 0 || strings.TrimSpace(airDate) == "" {
		return nil
	}
	_, err := db.SQL.ExecContext(ctx, `
		update episodes set air_date = $2::date
		where id = $1 and air_date is null`, episodeID, airDate)
	return err
}

// EnsureEpisodeLibraryItemsBatch upserts episode rows for a season, inserts any
// missing library_items in bulk, queues them for search, and returns newly
// created library_item IDs for immediate work-queue dispatch.
func (db *DB) EnsureEpisodeLibraryItemsBatch(ctx context.Context, tvShowID int64, showTitle string, episodes []MissingEpisodeBatchInput) ([]int64, error) {
	if len(episodes) == 0 {
		return nil, nil
	}
	payload, err := json.Marshal(episodes)
	if err != nil {
		return nil, err
	}
	rows, err := db.SQL.QueryContext(ctx, `
		WITH input AS (
			SELECT
				x.season_number,
				x.episode_number,
				coalesce(x.title, '') AS title,
				CASE
					WHEN length(coalesce(x.air_date, '')) >= 10 THEN substring(x.air_date from 1 for 10)::date
					ELSE NULL
				END AS air_date
			FROM jsonb_to_recordset($3::jsonb) AS x(
				season_number integer,
				episode_number integer,
				title text,
				air_date text
			)
			CROSS JOIN (
				SELECT coalesce(number_of_seasons, 0) AS number_of_seasons
				FROM tv_shows
				WHERE id = $1
			) tv
			WHERE x.episode_number > 0
			  AND x.season_number > 0
			  AND (tv.number_of_seasons = 0 OR x.season_number <= tv.number_of_seasons + 1)
		),
		upserted_episodes AS (
			INSERT INTO episodes (tv_show_id, season_number, episode_number, title, air_date)
			SELECT $1, i.season_number, i.episode_number, i.title, i.air_date
			FROM input i
			ON CONFLICT (tv_show_id, season_number, episode_number) DO UPDATE
			  SET title    = CASE WHEN excluded.title != '' THEN excluded.title ELSE episodes.title END,
			      air_date = CASE WHEN excluded.air_date IS NOT NULL THEN excluded.air_date ELSE episodes.air_date END
			RETURNING id, season_number, episode_number
		),
		inserted_library AS (
			INSERT INTO library_items (media_type, episode_id, title, quality_profile_id)
			SELECT
				'episode',
				er.id,
				format('%s S%02sE%02s', $2::text, er.season_number, er.episode_number),
				$4::bigint
			FROM upserted_episodes er
			ON CONFLICT (episode_id) WHERE episode_id IS NOT NULL DO NOTHING
			RETURNING id, episode_id
		),
		queued AS (
			INSERT INTO queue_items (library_item_id, state, idempotency_key)
			SELECT
				il.id,
				'requested',
				format('tmdb-ep-%s-%s-%s', $1::bigint, e.season_number, e.episode_number)
			FROM inserted_library il
			JOIN upserted_episodes e ON e.id = il.episode_id
			ON CONFLICT (library_item_id) DO UPDATE SET
				state      = CASE WHEN queue_items.state = 'failed' THEN 'requested' ELSE queue_items.state END,
				updated_at = CASE WHEN queue_items.state = 'failed' THEN now() ELSE queue_items.updated_at END
			RETURNING library_item_id
		)
		SELECT library_item_id
		FROM queued
		ORDER BY library_item_id ASC`, tvShowID, showTitle, payload, db.resolveDefaultQualityProfileID(ctx, "episode"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var createdIDs []int64
	for rows.Next() {
		var libraryItemID int64
		if err := rows.Scan(&libraryItemID); err != nil {
			return nil, err
		}
		createdIDs = append(createdIDs, libraryItemID)
	}
	return createdIDs, rows.Err()
}

// EnsureEpisodeLibraryItem creates an episode record and a library_item for the
// given TV show + season + episode if they don't already exist, then queues the
// item for search. Returns (true, nil) when a new item was created.
func (db *DB) EnsureEpisodeLibraryItem(ctx context.Context, tvShowID int64, showTitle string, seasonNum, episodeNum int, episodeTitle, airDate string) (bool, error) {
	createdIDs, err := db.EnsureEpisodeLibraryItemsBatch(ctx, tvShowID, showTitle, []MissingEpisodeBatchInput{{
		SeasonNumber:  seasonNum,
		EpisodeNumber: episodeNum,
		Title:         episodeTitle,
		AirDate:       airDate,
	}})
	if err != nil {
		return false, err
	}
	return len(createdIDs) > 0, nil
}

// SetTVShowMonitoringMode updates the monitoring_mode column on a tv_show.
// Valid values: 'all', 'future', 'missing', 'recent', 'pilot', 'none'.
func (db *DB) SetTVShowMonitoringMode(ctx context.Context, tvShowID int64, mode string) error {
	_, err := db.SQL.ExecContext(ctx,
		`UPDATE tv_shows SET monitoring_mode = $1 WHERE id = $2`, mode, tvShowID)
	return err
}

// ListMovieTmdbIDs returns the TMDB ID for every tracked movie (tmdb_id > 0).
func (db *DB) ListMovieTmdbIDs(ctx context.Context) ([]int64, error) {
	rows, err := db.SQL.QueryContext(ctx, `select tmdb_id from movies where tmdb_id > 0`)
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

// TVShowSeerrInfo holds the data needed to push a TV show to Seerr.
type TVShowSeerrInfo struct {
	TMDBID  int64
	Seasons []int
}

// ListTVShowTmdbIDsWithSeasons returns each tracked TV show's TMDB ID and the
// distinct season numbers (>0) present in the episodes table.
func (db *DB) ListTVShowTmdbIDsWithSeasons(ctx context.Context) ([]TVShowSeerrInfo, error) {
	rows, err := db.SQL.QueryContext(ctx, `
		select distinct ts.tmdb_id, ep.season_number
		from tv_shows ts
		join episodes ep on ep.tv_show_id = ts.id
		where ts.tmdb_id > 0
		  and ep.season_number > 0
		order by ts.tmdb_id, ep.season_number`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seasonsByShow := make(map[int64][]int)
	var order []int64
	for rows.Next() {
		var tmdbID int64
		var season int
		if err := rows.Scan(&tmdbID, &season); err != nil {
			return nil, err
		}
		if _, seen := seasonsByShow[tmdbID]; !seen {
			order = append(order, tmdbID)
		}
		seasonsByShow[tmdbID] = append(seasonsByShow[tmdbID], season)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]TVShowSeerrInfo, 0, len(order))
	for _, tmdbID := range order {
		out = append(out, TVShowSeerrInfo{TMDBID: tmdbID, Seasons: seasonsByShow[tmdbID]})
	}
	return out, nil
}

// TouchQueueItemSearched records that a Hydra2 search was just attempted for
// this library item. Equivalent to Sonarr/Radarr's LastSearchTime per episode/movie:
// prevents the backlog scheduler from re-queuing the same item within the cooldown.
func (db *DB) TouchQueueItemSearched(ctx context.Context, libraryItemID int64) error {
	_, err := db.SQL.ExecContext(ctx, `
		UPDATE queue_items SET last_searched_at = now()
		WHERE library_item_id = $1 AND state != 'available'`,
		libraryItemID)
	return err
}

// ClaimURLDispatchPersisted atomically claims rawURL for dispatch: if no
// record exists, or the existing record is already older than cooldown,
// this upserts a fresh dispatched_at and reports true (the caller may
// proceed with the fetch). If a live (within-cooldown) record already
// exists, this is a no-op and reports false (someone else already claimed
// this URL -- the caller must skip). Deliberately a single
// INSERT ... ON CONFLICT ... WHERE ... RETURNING statement rather than a
// separate SELECT-then-UPSERT (which is what this replaced): two concurrent
// callers racing on the identical URL, from the same process or different
// ones, can no longer both read "not recently dispatched" before either
// commits a mark -- Postgres serializes the two INSERTs against the same
// conflict target, so only one caller's statement can see the fresh row.
// Also survives process restarts, unlike workflow.Service's in-memory
// recentURLHits map: a release fetch interrupted mid-flight by a redeploy
// (SIGTERM mid-Fetch, before StoreRawNZBDocument commits) would otherwise be
// re-dispatched against a freshly-empty in-memory map with zero cooldown
// protection once the process restarts and the pending-dispatch resume path
// picks the item back up.
//
// Found 2026-07-18: the two functions this replaced (RecentlyDispatchedURLPersisted
// doing a plain SELECT, MarkURLDispatchedPersisted doing a separate,
// unconditional UPSERT) were a real, confirmed TOCTOU race -- two goroutines
// (e.g. two of the up to 8 concurrent download workers processing a
// season-pack's per-episode selected_releases rows, which legitimately
// share one external_url) could both see "not recently dispatched" from the
// SELECT before either committed the UPSERT, both proceed to a real NZB
// fetch. This single atomic statement closes that gap.
func (db *DB) ClaimURLDispatchPersisted(ctx context.Context, rawURL string, cooldown time.Duration) (bool, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return true, nil
	}
	var claimedURL string
	err := db.SQL.QueryRowContext(ctx, `
		insert into recent_url_fetches (external_url, dispatched_at)
		values ($1, now())
		on conflict (external_url) do update
			set dispatched_at = excluded.dispatched_at
		where recent_url_fetches.dispatched_at < now() - make_interval(secs => $2)
		returning external_url`, rawURL, cooldown.Seconds(),
	).Scan(&claimedURL)
	if errors.Is(err, sql.ErrNoRows) {
		// ON CONFLICT's WHERE clause was false: an existing row is still
		// within the cooldown window, so no row was inserted/updated and
		// nothing came back from RETURNING -- someone else already holds a
		// live claim on this URL.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// PruneRecentURLFetches deletes dispatch records older than maxAge, keeping
// the table bounded. Intended to be called periodically from a maintenance
// task alongside the other housekeeping sweeps.
func (db *DB) PruneRecentURLFetches(ctx context.Context, maxAge time.Duration) (int64, error) {
	res, err := db.SQL.ExecContext(ctx, `
		delete from recent_url_fetches where dispatched_at < now() - make_interval(secs => $1)`,
		maxAge.Seconds(),
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
