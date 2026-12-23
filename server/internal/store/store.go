// Package store is the SQLite persistence layer.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"

	"github.com/sidharthpunathil/acnologia/server/internal/redact"
)

var ErrNotFound = errors.New("not found")

// Store is the database. Writes go through DB, one connection, so SQLite
// never answers SQLITE_BUSY between them. Reads that need no transaction go
// through a separate pool of read-only connections (rd), so a slow
// dashboard query no longer holds up the requests behind it. In WAL mode a
// read sees every write committed before it starts, whichever connection
// made it, so a revoke, pause or disable is seen by the very next read.
type Store struct {
	// DB is the writer: every write, every transaction and the reads that
	// must see the writer's own state.
	DB *sql.DB
	// rd is the read pool, opened with query_only.
	rd *sql.DB
	// w and r keep prepared statements for constant SQL on each pool.
	w, r *stmtCache
	// gw group commits the per request writes (see writer.go).
	gw *groupWriter
	// red redacts secrets from text the store writes (see redact.go).
	red atomic.Pointer[redact.Redactor]
	// scopes caches share key scopes by app (see keyscope.go).
	scopes scopeCache
	// watch follows what the writer changes, and caches holds the hot reads
	// it keeps valid (see watch.go and authcache.go).
	watch  *changeWatch
	caches readCaches
	// schemaVersion is the database's PRAGMA user_version once open.
	schemaVersion int
	// lock is the data dir lock (lock.go), held until Close.
	lock *os.File
}

const schema = `
CREATE TABLE IF NOT EXISTS users(
  id INTEGER PRIMARY KEY,
  email TEXT NOT NULL UNIQUE COLLATE NOCASE,
  name TEXT NOT NULL DEFAULT '',
  password_hash TEXT NOT NULL,
  role TEXT NOT NULL,
  disabled INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  last_login_at INTEGER
);
CREATE TABLE IF NOT EXISTS sessions(
  token_hash TEXT PRIMARY KEY,
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS services(
  id INTEGER PRIMARY KEY,
  slug TEXT NOT NULL UNIQUE,
  name TEXT NOT NULL,
  provider TEXT NOT NULL,
  category TEXT NOT NULL DEFAULT '',
  description TEXT NOT NULL DEFAULT '',
  base_url TEXT NOT NULL,
  auth_type TEXT NOT NULL,
  auth_name TEXT NOT NULL,
  strategy TEXT NOT NULL,
  cooldown_sec INTEGER NOT NULL,
  max_attempts INTEGER NOT NULL,
  icon TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  max_concurrency INTEGER NOT NULL DEFAULT 0,
  queue_timeout_sec INTEGER NOT NULL DEFAULT 0,
  logo BLOB,
  logo_mime TEXT NOT NULL DEFAULT '',
  logo_rev INTEGER NOT NULL DEFAULT 0,
  target_trusted INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS keys(
  id INTEGER PRIMARY KEY,
  service_id INTEGER NOT NULL REFERENCES services(id) ON DELETE CASCADE,
  label TEXT NOT NULL,
  secret_enc BLOB NOT NULL,
  secret_fp TEXT NOT NULL,
  hint TEXT NOT NULL,
  tier TEXT NOT NULL DEFAULT 'primary',
  hidden INTEGER NOT NULL DEFAULT 0,
  restricted INTEGER NOT NULL DEFAULT 0,
  status TEXT NOT NULL DEFAULT 'active',
  weight INTEGER NOT NULL DEFAULT 1,
  priority INTEGER NOT NULL DEFAULT 100,
  cooldown_until INTEGER,
  consecutive_fails INTEGER NOT NULL DEFAULT 0,
  quota_limit INTEGER,
  quota_remaining INTEGER,
  quota_reset_at INTEGER,
  usage_total INTEGER NOT NULL DEFAULT 0,
  usage_today INTEGER NOT NULL DEFAULT 0,
  last_used_at INTEGER,
  last_error TEXT NOT NULL DEFAULT '',
  last_checked_at INTEGER,
  notes TEXT NOT NULL DEFAULT '',
  created_by INTEGER,
  created_at INTEGER NOT NULL,
  max_concurrency INTEGER,
  last_ok_at INTEGER,
  account_name TEXT NOT NULL DEFAULT '',
  account_email TEXT NOT NULL DEFAULT '',
  account_phone TEXT NOT NULL DEFAULT '',
  account_ref TEXT NOT NULL DEFAULT '',
  UNIQUE(service_id, secret_fp)
);
CREATE INDEX IF NOT EXISTS keys_service ON keys(service_id);
CREATE TABLE IF NOT EXISTS apps(
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  token_hash TEXT NOT NULL UNIQUE,
  token_prefix TEXT NOT NULL,
  allowed_services TEXT NOT NULL DEFAULT '[]',
  mode TEXT NOT NULL DEFAULT 'both',
  active INTEGER NOT NULL DEFAULT 1,
  created_at INTEGER NOT NULL,
  last_used_at INTEGER,
  lease_hidden INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS key_apps(
  key_id INTEGER NOT NULL REFERENCES keys(id) ON DELETE CASCADE,
  app_id INTEGER NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
  PRIMARY KEY(key_id, app_id)
);
CREATE TABLE IF NOT EXISTS leases(
  id TEXT PRIMARY KEY,
  key_id INTEGER NOT NULL REFERENCES keys(id) ON DELETE CASCADE,
  app_id INTEGER NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
  service_id INTEGER NOT NULL REFERENCES services(id) ON DELETE CASCADE,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  outcome TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS events(
  id INTEGER PRIMARY KEY,
  ts INTEGER NOT NULL,
  kind TEXT NOT NULL,
  service_id INTEGER,
  key_id INTEGER,
  app_id INTEGER,
  status_code INTEGER NOT NULL DEFAULT 0,
  latency_ms INTEGER NOT NULL DEFAULT 0,
  detail TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS events_ts ON events(ts);
CREATE INDEX IF NOT EXISTS events_service ON events(service_id, ts);
CREATE TABLE IF NOT EXISTS audit(
  id INTEGER PRIMARY KEY,
  ts INTEGER NOT NULL,
  user_id INTEGER,
  user_email TEXT NOT NULL DEFAULT '',
  action TEXT NOT NULL,
  target TEXT NOT NULL DEFAULT '',
  detail TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS providers(
  slug TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  category TEXT NOT NULL DEFAULT '',
  description TEXT NOT NULL DEFAULT '',
  website TEXT NOT NULL DEFAULT '',
  docs_url TEXT NOT NULL DEFAULT '',
  color TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'active',
  builtin INTEGER NOT NULL DEFAULT 0,
  source TEXT NOT NULL DEFAULT 'manual',
  version INTEGER NOT NULL DEFAULT 1,
  spec TEXT NOT NULL,
  logo BLOB,
  logo_mime TEXT NOT NULL DEFAULT '',
  logo_rev INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS provider_versions(
  slug TEXT NOT NULL REFERENCES providers(slug) ON DELETE CASCADE ON UPDATE CASCADE,
  version INTEGER NOT NULL,
  snapshot TEXT NOT NULL,
  source TEXT NOT NULL DEFAULT '',
  note TEXT NOT NULL DEFAULT '',
  created_by TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  PRIMARY KEY(slug, version)
);
CREATE TABLE IF NOT EXISTS agent_runs(
  id INTEGER PRIMARY KEY,
  kind TEXT NOT NULL,
  status TEXT NOT NULL,
  title TEXT NOT NULL DEFAULT '',
  provider_slug TEXT NOT NULL DEFAULT '',
  input TEXT NOT NULL,
  test_key_enc BLOB,
  draft TEXT NOT NULL DEFAULT '',
  report TEXT NOT NULL DEFAULT '',
  live TEXT NOT NULL DEFAULT '',
  summary TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '',
  service_id INTEGER,
  usage TEXT NOT NULL DEFAULT '{}',
  created_by INTEGER,
  created_by_email TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  finished_at INTEGER
);
CREATE TABLE IF NOT EXISTS chat_threads(
  id INTEGER PRIMARY KEY,
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  title TEXT NOT NULL DEFAULT '',
  data BLOB NOT NULL,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS chat_threads_user ON chat_threads(user_id, updated_at);
CREATE TABLE IF NOT EXISTS agent_steps(
  run_id INTEGER NOT NULL REFERENCES agent_runs(id) ON DELETE CASCADE,
  seq INTEGER NOT NULL,
  ts INTEGER NOT NULL,
  type TEXT NOT NULL,
  title TEXT NOT NULL,
  detail TEXT NOT NULL DEFAULT '',
  PRIMARY KEY(run_id, seq)
);
`

// DBFile is the database file name inside the data dir. Data dirs created
// before the rename from Cogito hold cogito.db instead; DBFileIn picks it.
const (
	DBFile       = "acnologia.db"
	legacyDBFile = "cogito.db"
)

// DBFileIn returns the database file name to open in dataDir: acnologia.db,
// or the old cogito.db when only that one exists. The old file is opened in
// place, never renamed or moved.
func DBFileIn(dataDir string) string {
	if _, err := os.Stat(filepath.Join(dataDir, DBFile)); err == nil {
		return DBFile
	}
	if _, err := os.Stat(filepath.Join(dataDir, legacyDBFile)); err == nil {
		return legacyDBFile
	}
	return DBFile
}

// readPoolSize is how many read connections the store keeps: one per CPU
// the process may use, and at least 4, so concurrent requests do not queue
// for a connection while cores sit idle. Each holds up to its own 16 MB
// page cache (commonPragmas). Writes stay on exactly one connection.
var readPoolSize = max(4, runtime.GOMAXPROCS(0))

// Options are the choices the server makes when it opens the store. The
// zero value is what tests and tools want: no copy before an upgrade.
type Options struct {
	// MigrationBackup copies an existing database next to itself before a
	// numbered migration upgrades it (see backupBeforeUpgrade).
	MigrationBackup bool
}

// Open opens the store in dataDir with the zero Options.
func Open(dataDir string) (*Store, error) {
	return OpenWith(dataDir, Options{})
}

// OpenWith opens the store in dataDir and brings its schema up to
// LatestSchemaVersion.
func OpenWith(dataDir string, opts Options) (*Store, error) {
	return open(dataDir, opts, migrations)
}

// open takes the numbered migrations as an argument, so tests can run their
// own without changing the package list.
func open(dataDir string, opts Options, steps []migration) (_ *Store, err error) {
	// One process per data dir, taken before anything is read or written.
	lock, err := lockDataDir(dataDir)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			lock.Close()
		}
	}()
	file := DBFileIn(dataDir)
	path := filepath.Join(dataDir, file)
	slog.Info("opening database", "path", path)
	// The writer reports every row it changes, so the read caches never
	// serve a changed row (watch.go).
	watch := &changeWatch{}
	conn, err := sqlite.NewConnector(writerDSN(path))
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(watchConnector{base: conn, w: watch})
	// One writer keeps SQLite simple and avoids SQLITE_BUSY under load.
	db.SetMaxOpenConns(1)
	version, err := migrateAtomically(db, path, opts, steps)
	if err != nil {
		db.Close()
		var tooNew *SchemaTooNewError
		if errors.As(err, &tooNew) {
			return nil, err
		}
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if err := failStaleJobs(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("fail interrupted jobs: %w", err)
	}
	// The database holds encrypted keys and password hashes: owner only.
	chmodDB(dataDir, file)
	optimize(context.Background(), db)
	rd, err := sql.Open("sqlite", readerDSN(path))
	if err != nil {
		db.Close()
		return nil, err
	}
	rd.SetMaxOpenConns(readPoolSize)
	rd.SetMaxIdleConns(readPoolSize)
	if err := rd.Ping(); err != nil {
		rd.Close()
		db.Close()
		return nil, fmt.Errorf("open read pool: %w", err)
	}
	chmodDB(dataDir, file)
	w := newStmtCache(db)
	return &Store{DB: db, rd: rd, w: w, r: newStmtCache(rd), gw: newGroupWriter(db, w), watch: watch, schemaVersion: version, lock: lock}, nil
}

// chmodDB keeps the database and its WAL and shared memory files owner only.
func chmodDB(dataDir, file string) {
	for _, f := range []string{file, file + "-wal", file + "-shm"} {
		_ = os.Chmod(filepath.Join(dataDir, f), 0o600)
	}
}

// baselineVersion is the schema version the idempotent baseline (the schema
// constant plus migrate) brings a database to. Databases made before
// versioning have PRAGMA user_version 0: they get the baseline, then this.
const baselineVersion = 1

// migrations are the numbered schema changes after the baseline, oldest
// first. Entry i takes the database to version baselineVersion+i+1. Each one
// runs exactly once, in the same transaction as the rest of the upgrade,
// and the version goes up with it. To change the schema, append one entry,
// such as
//
//	{"oauth device codes", migrateOAuthDeviceCodes},
//
// with the function next to the code that uses the table. Never edit,
// reorder or remove an entry that has shipped, and never add to migrate or
// the schema constant: they are the frozen baseline. A step runs on the
// writer inside the open transaction, so it uses db directly and never
// begins another one. It does not need to be idempotent.
var migrations = []migration{
	{"oauth client tenant", migrateOAuthClientTenant},                    // version 2
	{"oauth grant usage", migrateOAuthGrantUsage},                        // version 3
	{"elevenlabs one key at a time", migrateElevenLabsSequential},        // version 4
	{"hidden key late events", migrateHiddenKeyTombstones},               // version 5
	{"idempotency by app", migrateIdempotencyByApp},                      // version 6
	{"key quota dead ends", migrateKeyQuotaDeadEnds},                     // version 7
	{"lease wire secret", migrateLeaseWireSecret},                        // version 8
	{"peer paused keys", migratePeerPausedKeys},                          // version 9
	{"repair steps an older numbering skipped", migrateRepairRenumbered}, // version 10
	{"event ids never reused", migrateEventIDsNeverReused},               // version 11
	{"covering event indexes", migrateCoveringEventIndexes},              // version 12
}

// migrateRepairRenumbered runs again the steps an older list of migrations
// numbered differently, so a database it stamped skipped them. A build from
// main had "oauth grant usage" as version 2: its databases never got the
// oauth client tenant column. A build of the idempotency branch had
// "idempotency by app" as version 5: its databases never got the hidden key
// tombstones. Both repairs are skipped where the change is already there,
// so a later step that changed those triggers is not undone.
func migrateRepairRenumbered(db *sql.DB) error {
	if err := migrateOAuthClientTenant(db); err != nil {
		return err
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='hidden_key_tombstones'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	return migrateHiddenKeyTombstones(db)
}

// migrateElevenLabsSequential moves ElevenLabs services still on the old
// round_robin default to the sequential strategy, and the seeded provider's
// default with them. ElevenLabs suspends free accounts it sees used together
// from one address; a strategy someone chose on purpose is left alone.
func migrateElevenLabsSequential(db *sql.DB) error {
	if _, err := db.Exec(`UPDATE services SET strategy='sequential' WHERE provider='elevenlabs' AND strategy='round_robin'`); err != nil {
		return err
	}
	_, err := db.Exec(`UPDATE providers SET spec=json_set(spec, '$.defaults.strategy', 'sequential')
		WHERE slug='elevenlabs' AND json_valid(spec) AND json_extract(spec, '$.defaults.strategy')='round_robin'`)
	return err
}

// LatestSchemaVersion is the schema version this binary brings a database
// to, and the newest one it opens.
func LatestSchemaVersion() int { return baselineVersion + len(migrations) }

// SchemaVersion is the database's schema version, read when it was opened.
func (s *Store) SchemaVersion() int { return s.schemaVersion }

// migrateAtomically brings the database to the newest schema version in one
// transaction and returns that version. Several baseline steps add a column
// or table and then fill it, and run the fill only when the column or table
// is new; if a step's DDL could commit without its fill (a crash, a full
// disk), the next start would skip the fill for good. SQLite DDL is
// transactional, so a failure or a kill anywhere leaves the database as it
// was and the next start redoes it all. The writer has one connection, so
// every db call in migrate and in the numbered steps runs inside this
// transaction.
//
// The baseline runs while the database is at baselineVersion or below. It is
// idempotent, so a database at the baseline gets it again on every start
// until a numbered step has run. Then each numbered step the database has
// not had runs once. A database newer than this binary is refused with a
// SchemaTooNewError before anything is written.
func migrateAtomically(db *sql.DB, path string, opts Options, steps []migration) (int, error) {
	latest := baselineVersion + len(steps)
	from, err := userVersion(db)
	if err != nil {
		return 0, err
	}
	if from > latest {
		return 0, &SchemaTooNewError{Path: path, Found: from, Known: latest}
	}
	// VACUUM INTO cannot run inside a transaction, so the copy comes first.
	// The writer is the only connection, so nothing writes between the copy
	// and the upgrade.
	if opts.MigrationBackup && max(from, baselineVersion) < latest {
		empty, err := isEmpty(db)
		if err != nil {
			return 0, err
		}
		if !empty {
			if err := backupBeforeUpgrade(db, path, from, latest); err != nil {
				return 0, fmt.Errorf("copy the database before upgrading it from schema version %d to %d: %w (free some disk space, or set ACNOLOGIA_MIGRATION_BACKUP=false to upgrade without a copy)", from, latest, err)
			}
		}
	}
	if _, err := db.Exec(`BEGIN IMMEDIATE`); err != nil {
		return 0, err
	}
	version, err := upgrade(db, path, latest, steps)
	if err != nil {
		_, _ = db.Exec(`ROLLBACK`)
		return 0, err
	}
	if _, err := db.Exec(`COMMIT`); err != nil {
		return 0, err
	}
	if from != 0 && version != from {
		slog.Info("database schema upgraded", "from", from, "to", version)
	}
	return version, nil
}

// upgrade runs the baseline and the numbered steps the database needs. It
// runs inside migrateAtomically's transaction.
func upgrade(db *sql.DB, path string, latest int, steps []migration) (int, error) {
	v, err := userVersion(db)
	if err != nil {
		return 0, err
	}
	if v > latest {
		return 0, &SchemaTooNewError{Path: path, Found: v, Known: latest}
	}
	if v <= baselineVersion {
		if _, err := db.Exec(schema); err != nil {
			return 0, err
		}
		if err := migrate(db); err != nil {
			return 0, err
		}
		if v < baselineVersion {
			if err := setUserVersion(db, baselineVersion); err != nil {
				return 0, err
			}
			v = baselineVersion
		}
	}
	for i := v - baselineVersion; i < len(steps); i++ {
		next := baselineVersion + i + 1
		if err := steps[i].run(db); err != nil {
			return 0, fmt.Errorf("schema version %d (%s): %w", next, steps[i].name, err)
		}
		if err := setUserVersion(db, next); err != nil {
			return 0, err
		}
		v = next
	}
	return v, nil
}

// migrate adds columns introduced after the first release to existing
// databases. With the schema constant it is the baseline, schema version 1.
// It stays idempotent and frozen: new changes go in migrations.
func migrate(db *sql.DB) error {
	added, err := addColumn(db, "services", "max_concurrency", "INTEGER NOT NULL DEFAULT 0")
	if err != nil {
		return err
	}
	if _, err := addColumn(db, "services", "queue_timeout_sec", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if added {
		// ElevenLabs caps concurrent requests per account (2 on the free plan).
		if _, err := db.Exec(`UPDATE services SET max_concurrency=2, queue_timeout_sec=30 WHERE provider='elevenlabs'`); err != nil {
			return err
		}
	}
	if _, err = addColumn(db, "keys", "max_concurrency", "INTEGER"); err != nil {
		return err
	}
	if _, err = addColumn(db, "services", "logo", "BLOB"); err != nil {
		return err
	}
	if _, err = addColumn(db, "services", "logo_mime", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if _, err = addColumn(db, "services", "logo_rev", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if _, err = addColumn(db, "keys", "last_ok_at", "INTEGER"); err != nil {
		return err
	}
	// Services that existed before target trust was tracked were configured by
	// whoever ran the instance; keep them usable for hidden keys.
	added, err = addColumn(db, "services", "target_trusted", "INTEGER NOT NULL DEFAULT 0")
	if err != nil {
		return err
	}
	if added {
		if _, err := db.Exec(`UPDATE services SET target_trusted=1`); err != nil {
			return err
		}
	}
	// Apps are not trusted with hidden keys until a superadmin says so.
	if _, err = addColumn(db, "apps", "lease_hidden", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	for _, col := range []string{"account_name", "account_email", "account_phone", "account_ref"} {
		if _, err = addColumn(db, "keys", col, "TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	if err := migrateV2(db); err != nil {
		return err
	}
	if err := migrateAIUsage(db); err != nil {
		return err
	}
	if err := migrateAppTokens(db); err != nil {
		return err
	}
	if err := migrateSharing(db); err != nil {
		return err
	}
	if err := migratePeerProviders(db); err != nil {
		return err
	}
	if err := migrateRefresh(db); err != nil {
		return err
	}
	if err := migrateRuns(db); err != nil {
		return err
	}
	if err := migrateTokenUsage(db); err != nil {
		return err
	}
	if err := migrateHiddenKeyEvents(db); err != nil {
		return err
	}
	if err := migrateOAuth(db); err != nil {
		return err
	}
	if err := migrateEndpointStats(db); err != nil {
		return err
	}
	if err := migrateObservability(db); err != nil {
		return err
	}
	if err := migrateAccessControls(db); err != nil {
		return err
	}
	if err := migrateIdempotency(db); err != nil {
		return err
	}
	if err := migrateAffinity(db); err != nil {
		return err
	}
	if err := migrateOAuthCredentials(db); err != nil {
		return err
	}
	if err := migrateTrash(db); err != nil {
		return err
	}
	if err := migrateAdminIdem(db); err != nil {
		return err
	}
	return migrateIndexes(db)
}

// lateIndexes were added after the first release. events_key serves a key's
// insights, the hidden key trigger and CreateKeys' MAX(key_id); events_app
// serves a share's per service counts; leases_created serves the prune.
// leases_key and leases_app serve the foreign key lookups a key, service or
// app delete makes (without them each deleted key scans every lease while
// holding the writer) and CreateKeys' MAX(key_id) over leases.
var lateIndexes = []struct{ name, table, cols string }{
	{"events_key", "events", "key_id, ts"},
	{"events_app", "events", "app_id, ts"},
	{"leases_created", "leases", "created_at"},
	{"leases_key", "leases", "key_id"},
	{"leases_app", "leases", "app_id"},
}

// migrateIndexes creates the late indexes and analyzes each table that got
// one. The planner needs the statistics: without them it picks events_key or
// events_app for range scans they make slower.
func migrateIndexes(db *sql.DB) error {
	analyze := map[string]bool{}
	for _, ix := range lateIndexes {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, ix.name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		if _, err := db.Exec(`CREATE INDEX ` + ix.name + ` ON ` + ix.table + `(` + ix.cols + `)`); err != nil {
			return err
		}
		analyze[ix.table] = true
	}
	// A full ANALYZE, not bounded by analysis_limit: it runs once, before
	// the server takes requests, and full statistics plan the long range
	// sums better than sampled ones.
	for table := range analyze {
		if _, err := db.Exec(`PRAGMA analysis_limit=0; ANALYZE ` + table + `; PRAGMA analysis_limit=` + analysisLimit); err != nil {
			return err
		}
	}
	return nil
}

// optimize refreshes planner statistics for tables that never had them or
// whose size changed a lot, within the writer's analysis_limit. Open runs it
// and so does the housekeeping prune.
func optimize(ctx context.Context, db *sql.DB) {
	if _, err := db.ExecContext(ctx, `PRAGMA optimize=0x10002`); err != nil {
		slog.Warn("sqlite optimize failed", "err", err)
	}
}

// migrateHiddenKeyEvents deletes a hidden key's events with the key, however
// the key goes: DeleteKey, a service delete (the keys go by cascade), a
// peer link revoke or disconnect. Events have no foreign key, and once the
// key row is gone nothing marks them hidden, so non-superadmins would see
// them in event lists, counts and spend.
func migrateHiddenKeyEvents(db *sql.DB) error {
	_, err := db.Exec(`CREATE TRIGGER IF NOT EXISTS hidden_key_events_gone AFTER DELETE ON keys
		WHEN OLD.hidden=1 BEGIN DELETE FROM events WHERE key_id=OLD.id; END`)
	return err
}

// migrateHiddenKeyTombstones keeps out the events of a hidden key that are
// written after it is deleted. The proxy records a request's event once the
// upstream answers, with the key it picked before; if the key went in
// between (a handover wipe, a share revoke, a delete), hidden_key_events_gone
// has already run, the key row that marks the event hidden is gone, and
// admins and members would see the request. A deleted hidden key leaves a
// tombstone, and an event for a tombstoned key is not stored. Key ids are
// never reused, but a key that takes one clears its tombstone all the same.
func migrateHiddenKeyTombstones(db *sql.DB) error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS hidden_key_tombstones(key_id INTEGER PRIMARY KEY);
		DROP TRIGGER IF EXISTS hidden_key_events_gone;
		DROP TRIGGER IF EXISTS hidden_key_tombstone_reuse;
		DROP TRIGGER IF EXISTS hidden_key_late_event;
		CREATE TRIGGER hidden_key_events_gone AFTER DELETE ON keys WHEN OLD.hidden=1 BEGIN
			INSERT OR IGNORE INTO hidden_key_tombstones(key_id) VALUES(OLD.id);
			DELETE FROM events WHERE key_id=OLD.id;
		END;
		CREATE TRIGGER hidden_key_tombstone_reuse AFTER INSERT ON keys BEGIN
			DELETE FROM hidden_key_tombstones WHERE key_id=NEW.id;
		END;
		CREATE TRIGGER hidden_key_late_event BEFORE INSERT ON events
		WHEN NEW.key_id IS NOT NULL AND EXISTS (SELECT 1 FROM hidden_key_tombstones WHERE key_id=NEW.key_id) BEGIN
			SELECT RAISE(IGNORE);
		END;`)
	return err
}

func addColumn(db *sql.DB, table, col, def string) (bool, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if name == col {
			return false, nil
		}
	}
	rows.Close()
	_, err = db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + col + ` ` + def)
	return err == nil, err
}

// Close waits for queued writes to commit, then closes both pools.
func (s *Store) Close() error {
	s.gw.close()
	s.r.close()
	s.w.close()
	rerr := s.rd.Close()
	err := s.DB.Close()
	// The lock goes last, once nothing of this store touches the files.
	if s.lock != nil {
		_ = s.lock.Close()
	}
	if err != nil {
		return err
	}
	return rerr
}

func (s *Store) GetMeta(ctx context.Context, k string) string {
	var v string
	_ = s.w.QueryRowContext(ctx, `SELECT v FROM meta WHERE k=?`, k).Scan(&v)
	return v
}

func (s *Store) SetMeta(ctx context.Context, k, v string) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
	return err
}

// time helpers

func now() int64 { return time.Now().Unix() }

func toTime(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := time.Unix(v.Int64, 0).UTC()
	return &t
}

func toInt(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	x := v.Int64
	return &x
}

func fromTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.Unix()
}

func fromInt(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
