package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"time"
)

// appColumns lists the columns appScan reads, in its order. The token count
// subquery is correlated with the outer apps row.
var appColumns = []string{"id", "name", "description", "token_prefix", "allowed_services", "mode", "active", "created_at", "last_used_at",
	"lease_hidden", "daily_requests", "monthly_requests", "daily_budget", "monthly_budget", "share_id"}

// appColsAs is the select list for appScan, with the apps table referred
// to as alias ("apps" when it has none). GetApp and AppByToken's join both
// build theirs here, so they cannot drift apart.
func appColsAs(alias string) string {
	cols := make([]string, len(appColumns))
	for i, c := range appColumns {
		cols[i] = alias + "." + c
	}
	return strings.Join(cols, ", ") + `,
(SELECT COUNT(*) FROM app_tokens tc WHERE tc.app_id=` + alias + `.id AND tc.revoked_at IS NULL AND (tc.expires_at IS NULL OR tc.expires_at>CAST(strftime('%s','now') AS INTEGER)))`
}

var appCols = appColsAs("apps")

// appScan holds the Scan destinations of one apps row (appCols) and turns
// them into an App. scanApp and AppByToken share it, so a column added here
// reaches every read.
type appScan struct {
	a                   App
	allowed             string
	active, leaseHidden int
	created             int64
	last, dr, mr        sql.NullInt64
	db, mb              sql.NullFloat64
	share               sql.NullString
}

func (s *appScan) dests() []any {
	a := &s.a
	return []any{&a.ID, &a.Name, &a.Description, &a.TokenPrefix, &s.allowed, &a.Mode, &s.active, &s.created, &s.last, &s.leaseHidden,
		&s.dr, &s.mr, &s.db, &s.mb, &s.share, &a.TokenCount}
}

func (s *appScan) finish() *App {
	a := &s.a
	a.AllowedServices = []string{}
	_ = json.Unmarshal([]byte(s.allowed), &a.AllowedServices)
	a.Active = s.active == 1
	a.LeaseHidden = s.leaseHidden == 1
	a.CreatedAt = time.Unix(s.created, 0).UTC()
	a.LastUsedAt = toTime(s.last)
	if s.share.Valid && s.share.String != "" {
		a.ShareID = &s.share.String
	}
	a.Limits.DailyRequests, a.Limits.MonthlyRequests = toInt(s.dr), toInt(s.mr)
	if s.db.Valid {
		a.Limits.DailyBudget = &s.db.Float64
	}
	if s.mb.Valid {
		a.Limits.MonthlyBudget = &s.mb.Float64
	}
	return a
}

func scanApp(row interface{ Scan(...any) error }) (*App, error) {
	var as appScan
	if err := row.Scan(as.dests()...); err != nil {
		return nil, notFound(err)
	}
	return as.finish(), nil
}

// notFound maps sql.ErrNoRows to ErrNotFound.
func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// CreateApp creates an app with its first token, named "Default".
func (s *Store) CreateApp(ctx context.Context, a *App, tokenHash string) (*App, error) {
	a, _, err := s.CreateAppWithToken(ctx, a, "Default", TokenPrefixHint(a.TokenPrefix), tokenHash, 0)
	return a, err
}

// CreateAppWithToken creates an app and its first token in one transaction.
// apps.token_hash predates app_tokens and is no longer read; it gets a
// placeholder that can never match a real token's hash.
func (s *Store) CreateAppWithToken(ctx context.Context, a *App, tokenName, prefix, tokenHash string, createdBy int64) (*App, *AppToken, error) {
	allowed, _ := json.Marshal(nonNil(a.AllowedServices))
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	t := now()
	id, err := nextID(ctx, tx, appsHighWater, "apps_seq")
	if err != nil {
		return nil, nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO apps(id,name,description,token_hash,token_prefix,allowed_services,mode,active,created_at,lease_hidden) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		id, a.Name, a.Description, "app_tokens:"+tokenHash, a.TokenPrefix, string(allowed), a.Mode, b2i(a.Active), t, b2i(a.LeaseHidden)); err != nil {
		return nil, nil, err
	}
	tokID, err := nextAppTokenID(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO app_tokens(id,app_id,name,prefix,hash,created_at,created_by) VALUES(?,?,?,?,?,?,?)`,
		tokID, id, tokenName, prefix, tokenHash, t, nz(createdBy)); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	created, err := s.GetApp(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	tok, err := s.GetAppToken(ctx, id, tokID)
	return created, tok, err
}

// AppPatch lists the app fields an edit changes; a nil field keeps the
// stored value.
type AppPatch struct {
	Name            *string
	Description     *string
	AllowedServices *[]string
	Mode            *string
	Active          *bool
	LeaseHidden     *bool
}

// PatchApp writes only the fields the patch sets. An edit never rewrites a
// column from a copy read earlier, so it cannot undo a change made in the
// meantime, such as a token rotation clearing lease_hidden.
func (s *Store) PatchApp(ctx context.Context, id int64, p AppPatch) error {
	sets, args := []string{}, []any{}
	add := func(col string, v any) {
		sets = append(sets, col+"=?")
		args = append(args, v)
	}
	if p.Name != nil {
		add("name", *p.Name)
	}
	if p.Description != nil {
		add("description", *p.Description)
	}
	if p.AllowedServices != nil {
		allowed, _ := json.Marshal(nonNil(*p.AllowedServices))
		add("allowed_services", string(allowed))
	}
	if p.Mode != nil {
		add("mode", *p.Mode)
	}
	if p.Active != nil {
		add("active", b2i(*p.Active))
	}
	if p.LeaseHidden != nil {
		add("lease_hidden", b2i(*p.LeaseHidden))
	}
	if len(sets) == 0 {
		return nil
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE apps SET `+strings.Join(sets, ", ")+` WHERE id=? AND deleted_at IS NULL`, append(args, id)...)
	return err
}

// RotateAppToken adds a new token to the app and revokes all its others,
// in one transaction. keepHidden false also revokes the app's access to
// hidden keys, since the new token holder may not be trusted.
func (s *Store) RotateAppToken(ctx context.Context, id int64, name, prefix, tokenHash string, createdBy int64, keepHidden bool) (*AppToken, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	q := `UPDATE apps SET token_prefix=? WHERE id=? AND deleted_at IS NULL`
	if !keepHidden {
		q = `UPDATE apps SET token_prefix=?, lease_hidden=0 WHERE id=? AND deleted_at IS NULL`
	}
	res, err := tx.ExecContext(ctx, q, prefix, id)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	t := now()
	if _, err := tx.ExecContext(ctx, `UPDATE app_tokens SET revoked_at=? WHERE app_id=? AND revoked_at IS NULL`, t, id); err != nil {
		return nil, err
	}
	tokID, err := nextAppTokenID(ctx, tx)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO app_tokens(id,app_id,name,prefix,hash,created_at,created_by) VALUES(?,?,?,?,?,?,?)`,
		tokID, id, name, TokenPrefixHint(prefix), tokenHash, t, nz(createdBy)); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetAppToken(ctx, id, tokID)
}

// ClearLeaseHidden stops the app from leasing hidden keys.
func (s *Store) ClearLeaseHidden(ctx context.Context, id int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE apps SET lease_hidden=0 WHERE id=?`, id)
	return err
}

func (s *Store) DeleteApp(ctx context.Context, id int64) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM apps WHERE id=?`, id)
	// Forget any share scopes cached for this app.
	s.invalidateScopes()
	return err
}

func (s *Store) GetApp(ctx context.Context, id int64) (*App, error) {
	return scanApp(s.r.QueryRowContext(ctx, `SELECT `+appCols+` FROM apps WHERE id=? AND deleted_at IS NULL`, id))
}

// ListApps lists the apps people manage on the Apps page. Apps backing a
// share are managed on the Sharing page and left out.
func (s *Store) ListApps(ctx context.Context) ([]*App, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT `+appCols+` FROM apps WHERE share_id IS NULL AND deleted_at IS NULL ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*App{}
	for rows.Next() {
		a, err := scanApp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Leases

// migrateLeaseWireSecret keeps the secret a lease handed out when it is not
// the stored one (an OAuth access token), encrypted, so a report quoting it
// can be scrubbed after a refresh replaced it.
func migrateLeaseWireSecret(db *sql.DB) error {
	_, err := addColumn(db, "leases", "wire_enc", "BLOB")
	return err
}

const insertLease = `INSERT INTO leases(id,key_id,app_id,service_id,created_at,expires_at,wire_enc) VALUES(?,?,?,?,?,?,?)`

func (s *Store) CreateLease(ctx context.Context, l *Lease) error {
	_, err := s.w.ExecContext(ctx, insertLease, l.ID, l.KeyID, l.AppID, l.ServiceID, l.CreatedAt.Unix(), l.ExpiresAt.Unix(), l.WireEnc)
	return err
}

// CreateLeaseRecorded stores a new lease together with what it is charged,
// in one group commit job: the lease row, its exclusive mark when exclusive
// (see MarkLeaseExclusive), the app's usage (cost, counted as
// RecordAppUsage counts a request) and ev. Nothing is stored unless all of
// it is, so a lease is never handed out uncounted or without its mark.
func (s *Store) CreateLeaseRecorded(ctx context.Context, l *Lease, exclusive bool, cost float64, ev NewEvent) error {
	if exclusive {
		if err := s.mcpSchema(ctx); err != nil {
			return err
		}
	}
	stmts := []wstmt{{insertLease, []any{l.ID, l.KeyID, l.AppID, l.ServiceID, l.CreatedAt.Unix(), l.ExpiresAt.Unix(), l.WireEnc}}}
	if exclusive {
		stmts = append(stmts, wstmt{markLeaseExclusive, []any{l.ID}})
	}
	stmts = append(stmts, usageStmts(ctx, l.AppID, cost, false)...)
	stmts = append(stmts, s.eventStmt(ctx, ev))
	return s.settledWrite(ctx, stmts)
}

func (s *Store) GetLease(ctx context.Context, id string) (*Lease, error) {
	var l Lease
	var c, e int64
	err := s.r.QueryRowContext(ctx, `SELECT id,key_id,app_id,service_id,created_at,expires_at,outcome,wire_enc FROM leases WHERE id=?`, id).
		Scan(&l.ID, &l.KeyID, &l.AppID, &l.ServiceID, &c, &e, &l.Outcome, &l.WireEnc)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	l.CreatedAt, l.ExpiresAt = time.Unix(c, 0).UTC(), time.Unix(e, 0).UTC()
	return &l, nil
}

// OpenLeases returns unexpired leases that have not been reported yet.
func (s *Store) OpenLeases(ctx context.Context) ([]*Lease, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT id,key_id,app_id,service_id,created_at,expires_at FROM leases WHERE outcome='' AND expires_at>?`, now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Lease{}
	for rows.Next() {
		var l Lease
		var c, e int64
		if err := rows.Scan(&l.ID, &l.KeyID, &l.AppID, &l.ServiceID, &c, &e); err != nil {
			return nil, err
		}
		l.CreatedAt, l.ExpiresAt = time.Unix(c, 0).UTC(), time.Unix(e, 0).UTC()
		out = append(out, &l)
	}
	return out, rows.Err()
}

// ErrLeaseReported means the lease already has an outcome.
var ErrLeaseReported = errors.New("lease already reported")

// ClaimLeaseOutcome sets the outcome only if none is set yet, so two
// concurrent reports cannot both apply.
func (s *Store) ClaimLeaseOutcome(_ context.Context, id, outcome string) error {
	// Group committed: concurrent reports share a commit, and the claim
	// still decides alone, since the jobs of a batch run one after another.
	err := s.gw.writeClaim(wstmt{`UPDATE leases SET outcome=? WHERE id=? AND outcome=''`, []any{outcome, id}})
	if errors.Is(err, errNothingClaimed) {
		return ErrLeaseReported
	}
	return err
}

// Housekeeping

// pruneBatch is how many rows one prune statement deletes. Each batch is its
// own short write, so requests waiting on the writer get it between batches
// instead of after one long delete.
const pruneBatch = 1000

// Prune deletes expired sessions, leases older than a week that ended (were
// reported, or expired over a week ago; an open lease, renewed for longer,
// still holds its key's slot) and events older
// than eventRetention (zero or less keeps events forever), expired
// idempotency records and key affinities, caller tag and token usage past
// the longest window anything reads, then refreshes planner statistics.
func (s *Store) Prune(ctx context.Context, eventRetention time.Duration) error {
	t := time.Now()
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at<?`, t.Unix()); err != nil {
		return err
	}
	if err := s.pruneBatched(ctx, `DELETE FROM leases WHERE rowid IN (SELECT rowid FROM leases WHERE created_at<?1 AND (outcome<>'' OR expires_at<?1) LIMIT ?2)`,
		t.Add(-7*24*time.Hour).Unix()); err != nil {
		return err
	}
	if eventRetention > 0 {
		if err := s.pruneBatched(ctx, `DELETE FROM events WHERE id IN (SELECT id FROM events WHERE ts<? LIMIT ?)`,
			t.Add(-eventRetention).Unix()); err != nil {
			return err
		}
	}
	// The trash janitor: items deleted more than TrashTTL ago go for good.
	if _, err := s.PurgeExpiredTrash(ctx); err != nil {
		return err
	}
	if err := s.pruneAdminIdem(ctx); err != nil {
		return err
	}
	if err := s.pruneExpiring(ctx, t); err != nil {
		return err
	}
	if err := s.pruneTagUsage(ctx, t); err != nil {
		return err
	}
	if err := s.pruneOAuthClients(ctx, t); err != nil {
		return err
	}
	optimize(ctx, s.DB)
	s.warnLargeWAL(ctx)
	return nil
}

// walWarnBytes is the WAL size worth a warning: journal_size_limit
// truncates the WAL back to this size after a checkpoint resets it.
const walWarnBytes = 64 << 20

// warnLargeWAL logs when the WAL has grown past journal_size_limit. It can
// only reset once no reader is still on an older snapshot, so reads that
// overlap without a gap (long dashboard queries) let it grow without bound.
func (s *Store) warnLargeWAL(ctx context.Context) {
	var file string
	if err := s.DB.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&file); err != nil || file == "" {
		return
	}
	if fi, err := os.Stat(file + "-wal"); err == nil && fi.Size() > walWarnBytes {
		slog.Warn("sqlite WAL is large; long overlapping reads may be holding back checkpoints", "bytes", fi.Size())
	}
}

// pruneBatched runs a DELETE of at most pruneBatch rows until one deletes
// fewer.
func (s *Store) pruneBatched(ctx context.Context, q string, before any) error {
	for {
		res, err := s.w.ExecContext(ctx, q, before, pruneBatch)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n < pruneBatch {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}
