// Package storage implements the embedded SQLite time-series store.
package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	_ "modernc.org/sqlite"
)

// Retention controls how long raw and downsampled data is kept.
type Retention struct {
	Raw      time.Duration
	Rollup5m time.Duration
	Rollup1h time.Duration
}

// Store owns the SQLite database and the immutable series lookup cache.
type Store struct {
	db        *sql.DB
	retention Retention
	now       func() time.Time
	queries   queryStatements
	alerts    alertStatements
	writes    ingestWriteStatements

	// writeMu serializes ingest and retention maintenance so both compute
	// their retention cutoffs and mutate raw/rollup data with one consistent
	// view of the clock.
	writeMu sync.Mutex
	// addrLatest caches the newest address_changes row per series. Ingest
	// happens while writeMu is held, and retention only removes rows older
	// than the newest one, so the cache stays authoritative for the lifetime
	// of the store and turns the common unchanged-address ingest into a map
	// lookup instead of a database read.
	addrLatest map[int64]addressChange

	mu    sync.RWMutex
	cache map[string]seriesRef

	// latestMu guards latest, the newest stored observation per series id.
	// Ingest advances it after commit and maintenance rebuilds it from the
	// database after retention, so status reads no longer run a correlated
	// MAX(scheduled_at) lookup for every series.
	latestMu sync.RWMutex
	latest   map[int64]seriesLatest

	// readRev is a publication counter for data the read-only web views
	// display (series, rounds, rollups, alert state, outbox). It advances
	// after each committing mutation so bounded view caches can key on it and
	// never serve a previous snapshot after a write.
	readRev atomic.Uint64
	// closed stops ReadRevision from vouching for cached reads once Close
	// starts tearing the database down, so views fall back to the store and
	// surface its error instead of serving stale cached data.
	closed atomic.Bool
}

// ReadRevision returns the current read-visible data revision and whether the
// store is still open. Caches that snapshot store reads key on it; a closed
// store reports ok=false so callers bypass their cache and observe the error.
func (s *Store) ReadRevision() (uint64, bool) {
	if s.closed.Load() {
		return 0, false
	}
	return s.readRev.Load(), true
}

func (s *Store) bumpReadRevision() { s.readRev.Add(1) }

type seriesRef struct {
	id      int64
	agentID string
	// meta is the complete series row as last loaded or registered. Keeping it
	// in the existing series cache lets metadata reads avoid a SQL round trip
	// and row scan on every graph request and alert evaluation batch. It is a
	// pointer so hot ingestion paths that only carry seriesRef stay small.
	meta *model.SeriesMeta
}

const schema = `
CREATE TABLE IF NOT EXISTS meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
) STRICT;

CREATE TABLE IF NOT EXISTS series (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	series_key TEXT NOT NULL UNIQUE,
	target_id TEXT NOT NULL,
	target_title TEXT NOT NULL,
	group_name TEXT NOT NULL,
	probe_name TEXT NOT NULL,
	agent_id TEXT NOT NULL DEFAULT '',
	host TEXT NOT NULL,
	probe_type TEXT NOT NULL,
	port INTEGER NOT NULL DEFAULT 0,
	mode TEXT NOT NULL DEFAULT '',
	family TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	retired_at INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE INDEX IF NOT EXISTS series_active_idx ON series(retired_at, target_id, probe_name);

CREATE TABLE IF NOT EXISTS rounds (
	series_id INTEGER NOT NULL REFERENCES series(id) ON DELETE CASCADE,
	scheduled_at INTEGER NOT NULL,
	received_at INTEGER NOT NULL,
	sent INTEGER NOT NULL CHECK(sent > 0),
	recv INTEGER NOT NULL CHECK(recv >= 0 AND recv <= sent),
	rtt_min_us REAL NOT NULL DEFAULT 0,
	rtt_median_us REAL NOT NULL DEFAULT 0,
	rtt_avg_us REAL NOT NULL DEFAULT 0,
	rtt_max_us REAL NOT NULL DEFAULT 0,
	rtt_stddev_us REAL NOT NULL DEFAULT 0,
	error TEXT NOT NULL DEFAULT '',
	duration_ms INTEGER NOT NULL DEFAULT 0,
	resolved TEXT NOT NULL DEFAULT '',
	pings_us BLOB,
	PRIMARY KEY(series_id, scheduled_at)
) STRICT;

CREATE INDEX IF NOT EXISTS rounds_scheduled_idx ON rounds(scheduled_at);

CREATE TABLE IF NOT EXISTS rollup_5m (
	series_id INTEGER NOT NULL REFERENCES series(id) ON DELETE CASCADE,
	bucket INTEGER NOT NULL,
	sent_sum INTEGER NOT NULL,
	recv_sum INTEGER NOT NULL,
	min_us REAL,
	max_us REAL,
	weighted_avg_sum_us REAL NOT NULL,
	median_sum_us REAL NOT NULL,
	stddev_sum_us REAL NOT NULL DEFAULT 0,
	stddev_known INTEGER NOT NULL DEFAULT 1,
	rank_sum_us BLOB,
	rank_n BLOB,
	rank_known INTEGER NOT NULL DEFAULT 0,
	valid_rounds INTEGER NOT NULL,
	PRIMARY KEY(series_id, bucket)
) STRICT;

CREATE INDEX IF NOT EXISTS rollup_5m_bucket_idx ON rollup_5m(bucket);

CREATE TABLE IF NOT EXISTS rollup_1h (
	series_id INTEGER NOT NULL REFERENCES series(id) ON DELETE CASCADE,
	bucket INTEGER NOT NULL,
	sent_sum INTEGER NOT NULL,
	recv_sum INTEGER NOT NULL,
	min_us REAL,
	max_us REAL,
	weighted_avg_sum_us REAL NOT NULL,
	median_sum_us REAL NOT NULL,
	stddev_sum_us REAL NOT NULL DEFAULT 0,
	stddev_known INTEGER NOT NULL DEFAULT 1,
	rank_sum_us BLOB,
	rank_n BLOB,
	rank_known INTEGER NOT NULL DEFAULT 0,
	valid_rounds INTEGER NOT NULL,
	PRIMARY KEY(series_id, bucket)
) STRICT;

CREATE INDEX IF NOT EXISTS rollup_1h_bucket_idx ON rollup_1h(bucket);

-- Address changes drive the uptime background of the detail graph. One row per
-- observed transition of a series' canonical resolved address set (changed_at
-- is the scheduled time of the round that first observed it). The first
-- observation is the baseline row.
CREATE TABLE IF NOT EXISTS address_changes (
	series_id INTEGER NOT NULL REFERENCES series(id) ON DELETE CASCADE,
	changed_at INTEGER NOT NULL,
	addr TEXT NOT NULL,
	PRIMARY KEY(series_id, changed_at)
) STRICT;

CREATE TABLE IF NOT EXISTS alert_state (
	rule_name TEXT NOT NULL,
	series_key TEXT NOT NULL,
	state TEXT NOT NULL,
	fail_count INTEGER NOT NULL DEFAULT 0,
	ok_count INTEGER NOT NULL DEFAULT 0,
	since INTEGER NOT NULL,
	last_notified INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL,
	value_json TEXT NOT NULL DEFAULT '{}',
	PRIMARY KEY(rule_name, series_key)
);

-- Target pages read alert state by series key only, which the
-- (rule_name, series_key) primary key cannot serve as a search key.
CREATE INDEX IF NOT EXISTS alert_state_series_idx ON alert_state(series_key);

CREATE TABLE IF NOT EXISTS outbox (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	dedupe_key TEXT NOT NULL UNIQUE,
	notifier TEXT NOT NULL,
	event TEXT NOT NULL,
	payload TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	next_attempt_at INTEGER NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	delivered_at INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS outbox_pending_idx ON outbox(delivered_at, next_attempt_at);

CREATE TABLE IF NOT EXISTS alert_watermark (
	rule_name TEXT NOT NULL,
	series_key TEXT NOT NULL,
	last_scheduled_at INTEGER NOT NULL,
	PRIMARY KEY(rule_name, series_key)
) STRICT;

CREATE TABLE IF NOT EXISTS alert_pending (
	series_id INTEGER NOT NULL REFERENCES series(id) ON DELETE CASCADE,
	scheduled_at INTEGER NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 0,
	next_attempt_at INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	generation INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(series_id, scheduled_at)
) STRICT;

CREATE INDEX IF NOT EXISTS alert_pending_due_idx ON alert_pending(next_attempt_at, scheduled_at);

-- Supports bounded orphan cleanup and range-scoped deletion by scheduled_at.
CREATE INDEX IF NOT EXISTS alert_pending_scheduled_idx ON alert_pending(scheduled_at, series_id);

CREATE TABLE IF NOT EXISTS agent_credentials (
	agent_id TEXT PRIMARY KEY,
	public_key BLOB NOT NULL,
	host TEXT NOT NULL DEFAULT '',
	session_id TEXT NOT NULL DEFAULT '',
	session_expires_at INTEGER NOT NULL DEFAULT 0,
	enrolled_at INTEGER NOT NULL,
	revoked_at INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE TABLE IF NOT EXISTS agent_join_tokens (
	token_hash BLOB PRIMARY KEY,
	agent_id TEXT NOT NULL,
	expires_at INTEGER NOT NULL,
	used_at INTEGER NOT NULL DEFAULT 0
) STRICT;
`

// Open creates the database, applies the schema, and loads the series cache.
func Open(path string, retention Retention) (*Store, error) {
	if retention.Raw <= 0 || retention.Rollup5m < retention.Raw || retention.Rollup1h < retention.Rollup5m {
		return nil, errors.New("storage: invalid retention order")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("storage: create data directory: %w", err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("storage: resolve path: %w", err)
	}
	u := url.URL{Scheme: "file", Path: abs}
	// _txlock=immediate acquires the write lock when a transaction starts, so
	// read-modify-write invariants (alert watermarks, ingest cutoffs) cannot
	// race with another writer between their read and write statements. The
	// larger per-connection page cache keeps hot index pages resident across
	// repeated status and graph reads.
	dsn := u.String() + "?_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-8192)&_pragma=temp_store(MEMORY)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("storage: open: %w", err)
	}
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(8)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("storage: ping: %w", err)
	}
	if _, err := db.ExecContext(ctx, schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("storage: migrate: %w", err)
	}
	if err := ensureAlertPendingGeneration(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	if err := ensureRollupStddev(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	if err := ensureGraphParityColumns(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	if err := ensureAddressChangesSeriesKey(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	if err := optimizeSchema(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	s := &Store{
		db:        db,
		retention: retention,
		now:       time.Now,
		cache:     make(map[string]seriesRef),
		latest:    make(map[int64]seriesLatest),
	}
	// Startup compensation for an earlier interrupted retention pass that left
	// alert queue rows whose raw rounds no longer exist. The cleanup runs in
	// bounded transactions and gets its own time budget so a large backlog
	// cannot consume the whole startup context or hold one long write lock.
	// Any remainder is handled by the Maintain fallback.
	cleanupCtx, cleanupCancel := context.WithTimeout(ctx, startupAlertCleanupBudget)
	cleanupErr := s.cleanupOrphanAlertPending(cleanupCtx)
	cleanupBudgetExhausted := cleanupCtx.Err() != nil && ctx.Err() == nil
	cleanupCancel()
	if cleanupErr != nil {
		if cleanupBudgetExhausted {
			// Best effort: stale queue rows do not block pending evaluation
			// because PendingAlertRounds joins rounds, and Maintain retries.
		} else {
			db.Close()
			return nil, cleanupErr
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES('schema_version','5') ON CONFLICT(key) DO UPDATE SET value='5'`); err != nil {
		db.Close()
		return nil, fmt.Errorf("storage: record schema version: %w", err)
	}
	// Best effort: keep the main database file private.
	_ = os.Chmod(abs, 0o600)

	if err := s.loadCache(ctx); err != nil {
		db.Close()
		return nil, err
	}
	queries, err := prepareQueryStatements(ctx, db)
	if err != nil {
		db.Close()
		return nil, err
	}
	alerts, err := prepareAlertStatements(ctx, db)
	if err != nil {
		queries.close()
		db.Close()
		return nil, err
	}
	writes, err := prepareIngestWriteStatements(ctx, db)
	if err != nil {
		alerts.close()
		queries.close()
		db.Close()
		return nil, err
	}
	s.queries = queries
	s.alerts = alerts
	s.writes = writes
	if err := s.refreshLatestCache(ctx); err != nil {
		writes.close()
		alerts.close()
		queries.close()
		db.Close()
		return nil, err
	}
	return s, nil
}

// optimizeSchema refreshes SQLite planner statistics after the schema and its
// indexes have been ensured. The 0x10002 flags follow SQLite's recommendation
// for long-lived connections: consider every table (not only tables this
// connection already queried) and run the needed ANALYZE subcommands. SQLite
// bounds each subcommand since 3.46, so this stays cheap on large databases;
// it also gives a newly created index statistics without a separate ANALYZE.
func optimizeSchema(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `PRAGMA optimize=0x10002`); err != nil {
		return fmt.Errorf("storage: optimize schema: %w", err)
	}
	return nil
}

// optimizePlanner asks SQLite's ANALYZE advisor whether statistics should be
// refreshed for the queries seen on this connection and the data that changed
// since the last analysis. It is best effort and usually a no-op.
func optimizePlanner(ctx context.Context, db *sql.DB) {
	_, _ = db.ExecContext(ctx, `PRAGMA optimize`)
}

func (s *Store) loadCache(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, series_key, target_id, probe_name, agent_id, host, probe_type,
			port, mode, family, target_title, group_name, created_at, retired_at
		FROM series`)
	if err != nil {
		return fmt.Errorf("storage: load series: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		meta, err := scanSeries(rows.Scan)
		if err != nil {
			return fmt.Errorf("storage: scan series: %w", err)
		}
		s.cache[meta.Key] = seriesRef{id: meta.ID, agentID: meta.AgentID, meta: &meta}
	}
	return rows.Err()
}

// ensureAlertPendingGeneration upgrades databases created before the queue
// generation column existed. New databases already get the column from schema.
func ensureAlertPendingGeneration(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(alert_pending)`)
	if err != nil {
		return fmt.Errorf("storage: inspect alert_pending schema: %w", err)
	}
	found := false
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("storage: scan alert_pending schema: %w", err)
		}
		if name == "generation" {
			found = true
		}
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("storage: close alert_pending schema: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("storage: iterate alert_pending schema: %w", err)
	}
	if found {
		return nil
	}
	if _, err := db.ExecContext(ctx, `ALTER TABLE alert_pending ADD COLUMN generation INTEGER NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("storage: add alert_pending generation: %w", err)
	}
	return nil
}

// ensureRollupStddev upgrades databases created before rollup tables carried
// the stddev aggregate. New databases already get both columns from schema.
// A database that already has stddev_sum_us (v3) gets stddev_known defaulting
// to 1 because its aggregate is valid; an older database (v2 and earlier) gets
// both columns with stddev_known defaulting to 0 so its buckets report an
// unknown stddev instead of a fabricated zero. An existing stddev_known column
// is never rewritten. New rollup writes set stddev_known=1 explicitly, while
// an incremental merge leaves an existing row's flag unchanged.
func ensureRollupStddev(ctx context.Context, db *sql.DB) error {
	for _, table := range []string{"rollup_5m", "rollup_1h"} {
		hasSum, err := tableHasColumn(ctx, db, table, "stddev_sum_us")
		if err != nil {
			return err
		}
		if !hasSum {
			if _, err := db.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN stddev_sum_us REAL NOT NULL DEFAULT 0`); err != nil {
				return fmt.Errorf("storage: add %s stddev_sum_us: %w", table, err)
			}
		}
		hasKnown, err := tableHasColumn(ctx, db, table, "stddev_known")
		if err != nil {
			return err
		}
		if hasKnown {
			continue
		}
		knownDefault := 0
		if hasSum {
			knownDefault = 1
		}
		ddl := fmt.Sprintf(`ALTER TABLE %s ADD COLUMN stddev_known INTEGER NOT NULL DEFAULT %d`, table, knownDefault)
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("storage: add %s stddev_known: %w", table, err)
		}
	}
	return nil
}

// ensureGraphParityColumns upgrades databases created before per-sample RTTs
// and rank aggregates existed (v4 and earlier). New databases already get the
// columns from schema. Existing rows keep unknown smoke data: rounds.pings_us
// is NULL and rollup rank_known defaults to 0. No existing flag is rewritten.
func ensureGraphParityColumns(ctx context.Context, db *sql.DB) error {
	columns := []struct {
		table, column, ddl string
	}{
		{"rounds", "pings_us", `ALTER TABLE rounds ADD COLUMN pings_us BLOB`},
		{"rollup_5m", "rank_sum_us", `ALTER TABLE rollup_5m ADD COLUMN rank_sum_us BLOB`},
		{"rollup_5m", "rank_n", `ALTER TABLE rollup_5m ADD COLUMN rank_n BLOB`},
		{"rollup_5m", "rank_known", `ALTER TABLE rollup_5m ADD COLUMN rank_known INTEGER NOT NULL DEFAULT 0`},
		{"rollup_1h", "rank_sum_us", `ALTER TABLE rollup_1h ADD COLUMN rank_sum_us BLOB`},
		{"rollup_1h", "rank_n", `ALTER TABLE rollup_1h ADD COLUMN rank_n BLOB`},
		{"rollup_1h", "rank_known", `ALTER TABLE rollup_1h ADD COLUMN rank_known INTEGER NOT NULL DEFAULT 0`},
	}
	for _, c := range columns {
		ok, err := tableHasColumn(ctx, db, c.table, c.column)
		if err != nil {
			return err
		}
		if ok {
			continue
		}
		if _, err := db.ExecContext(ctx, c.ddl); err != nil {
			return fmt.Errorf("storage: add %s.%s: %w", c.table, c.column, err)
		}
	}
	return nil
}

func tableHasColumn(ctx context.Context, db *sql.DB, table, column string) (bool, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return false, fmt.Errorf("storage: inspect %s schema: %w", table, err)
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return false, fmt.Errorf("storage: scan %s schema: %w", table, err)
		}
		if name == column {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("storage: iterate %s schema: %w", table, err)
	}
	return found, nil
}

// ensureAddressChangesSeriesKey upgrades address_changes tables created
// before the table was keyed by series. Old rows belong to a target and have
// no per-series identity, so they are copied to every series of that target.
// The legacy target index is redundant (and does not exist in the current
// schema), so it is dropped as well.
func ensureAddressChangesSeriesKey(ctx context.Context, db *sql.DB) error {
	hasSeries, err := tableHasColumn(ctx, db, "address_changes", "series_id")
	if err != nil {
		return err
	}
	hasTarget, err := tableHasColumn(ctx, db, "address_changes", "target_id")
	if err != nil {
		return err
	}
	if hasTarget && !hasSeries {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("storage: begin address_changes migration: %w", err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS address_changes_new`); err != nil {
			return fmt.Errorf("storage: prepare address_changes migration: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			CREATE TABLE address_changes_new (
				series_id INTEGER NOT NULL REFERENCES series(id) ON DELETE CASCADE,
				changed_at INTEGER NOT NULL,
				addr TEXT NOT NULL,
				PRIMARY KEY(series_id, changed_at)
			) STRICT`); err != nil {
			return fmt.Errorf("storage: create address_changes_new: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO address_changes_new(series_id, changed_at, addr)
			SELECT s.id, ac.changed_at, ac.addr
			FROM address_changes ac JOIN series s ON s.target_id=ac.target_id`); err != nil {
			return fmt.Errorf("storage: copy address_changes: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DROP TABLE address_changes`); err != nil {
			return fmt.Errorf("storage: drop old address_changes: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `ALTER TABLE address_changes_new RENAME TO address_changes`); err != nil {
			return fmt.Errorf("storage: rename address_changes: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("storage: commit address_changes migration: %w", err)
		}
	}
	if _, err := db.ExecContext(ctx, `DROP INDEX IF EXISTS address_changes_target_idx`); err != nil {
		return fmt.Errorf("storage: drop legacy address_changes index: %w", err)
	}
	return nil
}

// SetClock replaces the clock. It exists for deterministic tests.
func (s *Store) SetClock(now func() time.Time) {
	s.now = now
}

// Close closes the database.
func (s *Store) Close() error {
	s.closed.Store(true)
	s.writes.close()
	s.queries.close()
	s.alerts.close()
	// SQLite recommends running PRAGMA optimize before a connection closes so
	// the advisor can act on the workload it observed.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	optimizePlanner(ctx, s.db)
	cancel()
	return s.db.Close()
}

// DB exposes the underlying handle to sibling packages that implement
// transactional alert delivery. Callers must not run schema changes.
func (s *Store) DB() *sql.DB { return s.db }
