package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const keyCols = `id, service_id, label, secret_enc, hint, tier, hidden, restricted, status, weight, priority, cooldown_until,
consecutive_fails, quota_limit, quota_remaining, quota_reset_at, usage_total, usage_today, last_used_at, last_error,
last_checked_at, notes, created_at, max_concurrency, last_ok_at, egress_id, account_name, account_email, account_phone, account_ref,
peer_link_id, peer_valid_until, peer_remote_key_id`

func scanKey(row interface{ Scan(...any) error }) (*Key, error) {
	var k Key
	var hidden, restricted int
	var cd, ql, qr, qra, lu, lc, mc, lok, eg, pl, pv, pr sql.NullInt64
	var created int64
	err := row.Scan(&k.ID, &k.ServiceID, &k.Label, &k.SecretEnc, &k.Hint, &k.Tier, &hidden, &restricted, &k.Status,
		&k.Weight, &k.Priority, &cd, &k.ConsecutiveFails, &ql, &qr, &qra, &k.UsageTotal, &k.UsageToday, &lu,
		&k.LastError, &lc, &k.Notes, &created, &mc, &lok, &eg, &k.AccountName, &k.AccountEmail, &k.AccountPhone, &k.AccountRef,
		&pl, &pv, &pr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	k.Hidden, k.Restricted = hidden == 1, restricted == 1
	k.CooldownUntil, k.QuotaLimit, k.QuotaRemaining, k.QuotaResetAt = toTime(cd), toInt(ql), toInt(qr), toTime(qra)
	k.LastUsedAt, k.LastCheckedAt = toTime(lu), toTime(lc)
	k.MaxConcurrency = toInt(mc)
	k.LastOKAt = toTime(lok)
	k.EgressID = toInt(eg)
	k.PeerLinkID, k.PeerValidUntil, k.PeerRemoteKeyID = toInt(pl), toTime(pv), toInt(pr)
	k.CreatedAt = time.Unix(created, 0).UTC()
	k.AppIDs = []int64{}
	k.computeEffective(time.Now())
	return &k, nil
}

// queryKeys reads keys with a where clause built by the caller, and their
// app lists. The SQL varies, so it is not kept prepared.
func (s *Store) queryKeys(ctx context.Context, where string, args ...any) ([]*Key, error) {
	rows, err := s.rd.QueryContext(ctx, `SELECT `+keyCols+` FROM `+liveKeys+` keys `+where, args...)
	if err != nil {
		return nil, err
	}
	out, err := scanKeys(rows)
	if err != nil {
		return nil, err
	}
	return out, s.attachApps(ctx, out)
}

// Key app lists for queryKeysPrep, selected by the same arguments as the keys.
const (
	keyAppsByID      = `SELECT key_id, app_id FROM key_apps WHERE key_id=?`
	keyAppsByService = `SELECT ka.key_id, ka.app_id FROM key_apps ka JOIN keys k ON k.id=ka.key_id WHERE k.service_id=? AND k.deleted_at IS NULL`
)

// queryKeysPrep is queryKeys for a constant where clause: both statements
// stay prepared. appsQ reads the app lists of (at least) the same keys with
// the same args.
func (s *Store) queryKeysPrep(ctx context.Context, where, appsQ string, args ...any) ([]*Key, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT `+keyCols+` FROM `+liveKeys+` keys `+where, args...)
	if err != nil {
		return nil, err
	}
	out, err := scanKeys(rows)
	if err != nil || len(out) == 0 {
		return out, err
	}
	rows, err = s.r.QueryContext(ctx, appsQ, args...)
	if err != nil {
		return nil, err
	}
	return out, addKeyApps(rows, out)
}

func scanKeys(rows *sql.Rows) ([]*Key, error) {
	defer rows.Close()
	out := []*Key{}
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *Store) attachApps(ctx context.Context, keys []*Key) error {
	if len(keys) == 0 {
		return nil
	}
	ids := make([]any, 0, len(keys))
	for _, k := range keys {
		ids = append(ids, k.ID)
	}
	rows, err := s.rd.QueryContext(ctx, `SELECT key_id, app_id FROM key_apps WHERE key_id IN (`+placeholders(len(ids))+`)`, ids...)
	if err != nil {
		return err
	}
	return addKeyApps(rows, keys)
}

// addKeyApps adds each (key_id, app_id) row to its key's AppIDs. Rows of
// keys not in keys are skipped: the two reads are separate, so a key can
// appear or go in between.
func addKeyApps(rows *sql.Rows, keys []*Key) error {
	defer rows.Close()
	byID := make(map[int64]*Key, len(keys))
	for _, k := range keys {
		byID[k.ID] = k
	}
	for rows.Next() {
		var kid, aid int64
		if err := rows.Scan(&kid, &aid); err != nil {
			return err
		}
		if k := byID[kid]; k != nil {
			k.AppIDs = append(k.AppIDs, aid)
		}
	}
	return rows.Err()
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func (s *Store) ListKeys(ctx context.Context, serviceID int64, includeHidden bool) ([]*Key, error) {
	where := `WHERE service_id=? ORDER BY tier DESC, priority, id`
	if !includeHidden {
		where = `WHERE service_id=? AND hidden=0 ORDER BY tier DESC, priority, id`
	}
	return s.queryKeysPrep(ctx, where, keyAppsByService, serviceID)
}

// keyColsNoSecret is keyCols with the encrypted secret left out (scanned
// as nil), for lists that never decrypt one.
var keyColsNoSecret = strings.Replace(keyCols, "secret_enc", "NULL", 1)

// ListKeysByService returns every live key by service id, each service's
// keys in ListKeys order, in two queries however many services there are.
// The keys carry no SecretEnc: this is for listing them.
func (s *Store) ListKeysByService(ctx context.Context, includeHidden bool) (map[int64][]*Key, error) {
	where := `ORDER BY service_id, tier DESC, priority, id`
	if !includeHidden {
		where = `WHERE hidden=0 ` + where
	}
	rows, err := s.r.QueryContext(ctx, `SELECT `+keyColsNoSecret+` FROM `+liveKeys+` keys `+where)
	if err != nil {
		return nil, err
	}
	all, err := scanKeys(rows)
	if err != nil {
		return nil, err
	}
	out := map[int64][]*Key{}
	if len(all) == 0 {
		return out, nil
	}
	rows, err = s.r.QueryContext(ctx, `SELECT ka.key_id, ka.app_id FROM key_apps ka JOIN keys k ON k.id=ka.key_id WHERE k.deleted_at IS NULL ORDER BY ka.key_id, ka.app_id`)
	if err != nil {
		return nil, err
	}
	if err := addKeyApps(rows, all); err != nil {
		return nil, err
	}
	for _, k := range all {
		out[k.ServiceID] = append(out[k.ServiceID], k)
	}
	return out, nil
}

func (s *Store) ListAllKeys(ctx context.Context, where string, args ...any) ([]*Key, error) {
	return s.queryKeys(ctx, where, args...)
}

func (s *Store) GetKey(ctx context.Context, id int64) (*Key, error) {
	keys, err := s.queryKeysPrep(ctx, `WHERE id=?`, keyAppsByID, id)
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, ErrNotFound
	}
	return keys[0], nil
}

// CandidateKeys returns keys of a service that are active and not exhausted.
// Cooldown and app restriction filtering happens in the pool.
//
// The pool reads app lists only through AllowsApp, which reads them only
// for a restricted key, so they are loaded only when some candidate is
// restricted. Restricted comes from the same keys row either way. This
// skips a query (and 18 allocs) per pick, inside the pick lock, on the
// common setup with no restricted keys. ListKeys and GetKey still load app
// lists, since the admin UI shows them; TestCandidateKeysAppListsOnlyWhenRestricted
// fails if AllowsApp starts reading them for an unrestricted key.
func (s *Store) CandidateKeys(ctx context.Context, serviceID int64) ([]*Key, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT `+keyCols+` FROM keys WHERE service_id=? AND status='active' AND deleted_at IS NULL`, serviceID)
	if err != nil {
		return nil, err
	}
	out, err := scanKeys(rows)
	if err != nil || !slices.ContainsFunc(out, func(k *Key) bool { return k.Restricted }) {
		return out, err
	}
	rows, err = s.r.QueryContext(ctx, keyAppsByService, serviceID)
	if err != nil {
		return nil, err
	}
	return out, addKeyApps(rows, out)
}

type NewKey struct {
	ServiceID  int64
	Label      string
	SecretEnc  []byte
	SecretFP   string
	Hint       string
	Tier       string
	Hidden     bool
	Restricted bool
	Weight     int
	Priority   int
	Notes      string
	QuotaLimit *int64
	AppIDs     []int64
	CreatedBy  int64
	MaxConc    *int64
	Account    KeyAccount
	// Handover marks a key another server handed over (see handover.go).
	Handover *KeyHandoverRef
}

// KeyHandoverRef ties a handed over key to the peer link it came through,
// the owner's key id and the end of its lease.
type KeyHandoverRef struct {
	LinkID      int64
	RemoteKeyID int64
	ValidUntil  time.Time
}

var ErrDuplicate = errors.New("duplicate")

// keysHighWater is the highest key id ever used: by a stored key, an event
// or lease of a deleted one, or the keys_seq counter.
const keysHighWater = `SELECT MAX(COALESCE((SELECT CAST(v AS INTEGER) FROM meta WHERE k='keys_seq'),0), COALESCE((SELECT MAX(id) FROM keys),0),
		COALESCE((SELECT MAX(key_id) FROM events),0), COALESCE((SELECT MAX(key_id) FROM leases),0))`

func (s *Store) CreateKey(ctx context.Context, nk NewKey) (*Key, error) {
	keys, dups, err := s.CreateKeys(ctx, []NewKey{nk})
	if err != nil {
		return nil, err
	}
	if len(dups) > 0 {
		return nil, ErrDuplicate
	}
	return keys[0], nil
}

// CreateKeys inserts keys in one transaction: either every new key is stored
// or none is. Secrets already in their service are skipped and their indexes
// in nks returned as dups; the created keys come back in input order.
func (s *Store) CreateKeys(ctx context.Context, nks []NewKey) ([]*Key, []int, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	// Never reuse a deleted key's id: events, leases and in-memory slots are
	// keyed by it, and a reused id would inherit another key's history.
	var hw sql.NullInt64
	if err := tx.QueryRowContext(ctx, keysHighWater).Scan(&hw); err != nil {
		return nil, nil, err
	}
	next := hw.Int64 + 1
	ids, dups := []int64{}, []int{}
	for i, nk := range nks {
		// A failed INSERT (a duplicate) rolls back only that statement, so the
		// transaction stays usable.
		ho := nk.Handover
		_, err := tx.ExecContext(ctx, `INSERT INTO keys(id,service_id,label,secret_enc,secret_fp,hint,tier,hidden,restricted,weight,priority,notes,quota_limit,created_by,created_at,max_concurrency,
		account_name,account_email,account_phone,account_ref,peer_link_id,peer_remote_key_id,peer_valid_until)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			next, nk.ServiceID, nk.Label, nk.SecretEnc, nk.SecretFP, nk.Hint, nk.Tier, b2i(nk.Hidden), b2i(nk.Restricted),
			nk.Weight, nk.Priority, nk.Notes, fromInt(nk.QuotaLimit), nk.CreatedBy, now(), fromInt(nk.MaxConc),
			nk.Account.Name, nk.Account.Email, nk.Account.Phone, nk.Account.Ref, ho.link(), ho.remote(), ho.until())
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				dups = append(dups, i)
				continue
			}
			return nil, nil, err
		}
		if err := setKeyApps(ctx, tx, next, nk.AppIDs); err != nil {
			return nil, nil, err
		}
		ids = append(ids, next)
		next++
	}
	if len(ids) > 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(k,v) VALUES('keys_seq',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, fmt.Sprint(ids[len(ids)-1])); err != nil {
			return nil, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	if len(ids) > 0 {
		s.keysChanged()
	}
	out := make([]*Key, 0, len(ids))
	for _, id := range ids {
		k, err := s.GetKey(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, k)
	}
	return out, dups, nil
}

func setKeyApps(ctx context.Context, tx *sql.Tx, keyID int64, appIDs []int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM key_apps WHERE key_id=?`, keyID); err != nil {
		return err
	}
	for _, a := range appIDs {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO key_apps(key_id,app_id) VALUES(?,?)`, keyID, a); err != nil {
			return err
		}
	}
	return nil
}

type KeyPatch struct {
	Label      *string
	SecretEnc  []byte
	SecretFP   string
	Hint       string
	Tier       *string
	Hidden     *bool
	Restricted *bool
	AppIDs     *[]int64
	Status     *string
	Weight     *int
	Priority   *int
	Notes      *string
	QuotaLimit **int64
	MaxConc    **int64
	Account    AccountPatch
}

// KeyAccount says who a key belongs to. Every field is optional.
type KeyAccount struct {
	Name, Email, Phone, Ref string
}

// AccountPatch changes the account fields that are set.
type AccountPatch struct {
	Name, Email, Phone, Ref *string
}

func (s *Store) UpdateKey(ctx context.Context, id int64, p KeyPatch) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	set := func(q string, args ...any) error {
		_, err := tx.ExecContext(ctx, `UPDATE keys SET `+q+` WHERE id=? AND deleted_at IS NULL`, append(args, id)...)
		if err != nil && strings.Contains(err.Error(), "UNIQUE") {
			return ErrDuplicate
		}
		return err
	}
	steps := []func() error{}
	if p.Label != nil {
		steps = append(steps, func() error { return set(`label=?`, *p.Label) })
	}
	if p.SecretEnc != nil {
		steps = append(steps, func() error {
			return set(`secret_enc=?, secret_fp=?, hint=?, status='active', consecutive_fails=0, cooldown_until=NULL, last_error='', peer_paused=0`, p.SecretEnc, p.SecretFP, p.Hint)
		})
	}
	if p.Tier != nil {
		steps = append(steps, func() error { return set(`tier=?`, *p.Tier) })
	}
	if p.Hidden != nil {
		steps = append(steps, func() error { return set(`hidden=?`, b2i(*p.Hidden)) })
	}
	if p.Restricted != nil {
		steps = append(steps, func() error { return set(`restricted=?`, b2i(*p.Restricted)) })
	}
	if p.Status != nil {
		steps = append(steps, func() error {
			// A person's status is theirs: a peer sync's resume no longer
			// touches it (peer_paused).
			if *p.Status == StatusActive {
				// A spent count would keep the key out of rotation for
				// good: the provider's next reading or a health check
				// sets it again.
				return set(`status='active', cooldown_until=NULL, consecutive_fails=0, peer_paused=0,
					quota_remaining=CASE WHEN quota_remaining<=0 THEN NULL ELSE quota_remaining END`)
			}
			return set(`status=?, peer_paused=0`, *p.Status)
		})
	}
	if p.Weight != nil {
		steps = append(steps, func() error { return set(`weight=?`, *p.Weight) })
	}
	if p.Priority != nil {
		steps = append(steps, func() error { return set(`priority=?`, *p.Priority) })
	}
	if p.Notes != nil {
		steps = append(steps, func() error { return set(`notes=?`, *p.Notes) })
	}
	if p.QuotaLimit != nil {
		steps = append(steps, func() error { return set(`quota_limit=?`, fromInt(*p.QuotaLimit)) })
	}
	if p.MaxConc != nil {
		steps = append(steps, func() error { return set(`max_concurrency=?`, fromInt(*p.MaxConc)) })
	}
	for col, v := range map[string]*string{"account_name": p.Account.Name, "account_email": p.Account.Email,
		"account_phone": p.Account.Phone, "account_ref": p.Account.Ref} {
		if v != nil {
			col, v := col, *v
			steps = append(steps, func() error { return set(col+`=?`, v) })
		}
	}
	for _, st := range steps {
		if err := st(); err != nil {
			return err
		}
	}
	if p.AppIDs != nil {
		if err := setKeyApps(ctx, tx, id, *p.AppIDs); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if p.SecretEnc != nil {
		s.keysChanged()
	}
	return nil
}

// DeleteKey removes a key. Events of a hidden key are deleted with it so they
// do not become visible to admins once the hidden flag is gone.
func (s *Store) DeleteKey(ctx context.Context, id int64) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE key_id=? AND EXISTS (SELECT 1 FROM keys WHERE id=? AND hidden=1)`, id, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM keys WHERE id=?`, id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.keysChanged()
	return nil
}

// CountKeys returns the number of stored keys.
func (s *Store) CountKeys(ctx context.Context) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM keys WHERE deleted_at IS NULL`).Scan(&n)
	return n, err
}

// AppsExist reports whether every id names an existing app.
func (s *Store) AppsExist(ctx context.Context, ids []int64) (bool, error) {
	seen := map[int64]bool{}
	for _, id := range ids {
		seen[id] = true
	}
	if len(seen) == 0 {
		return true, nil
	}
	args := make([]any, 0, len(seen))
	for id := range seen {
		args = append(args, id)
	}
	var n int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM apps WHERE deleted_at IS NULL AND id IN (`+placeholders(len(args))+`)`, args...).Scan(&n); err != nil {
		return false, err
	}
	return n == len(seen), nil
}

// MarkUsed records a hand-out of the key. A key trashed meanwhile keeps the
// usage it was trashed with. The write is group committed with other
// requests' writes and has committed when MarkUsed returns; like them it
// runs even when ctx is cancelled, so a hand-out is always counted.
func (s *Store) MarkUsed(ctx context.Context, id int64) error {
	return s.MarkUsedThen(ctx, id, nil)
}

// MarkUsedThen is MarkUsed that runs settled, when not nil, as soon as the
// write has committed (or failed), before the callers of its group commit
// wake. A count of writes in flight dropped there is never seen together
// with the committed write for longer than the commit takes to return.
func (s *Store) MarkUsedThen(_ context.Context, id int64, settled func()) error {
	return s.gw.submit(&wjob{stmts: []wstmt{{markUsed, []any{now(), id}}}, settled: settled, done: make(chan struct{})})
}

const markUsed = `UPDATE keys SET usage_total=usage_total+1, usage_today=usage_today+1, last_used_at=? WHERE id=? AND deleted_at IS NULL`

// KeyEffect is the state change produced by an outcome or health check.
type KeyEffect struct {
	Status           *string
	CooldownUntil    *time.Time
	ClearCooldown    bool
	ConsecutiveFails *int
	// IncFails adds one to consecutive_fails in the write itself, so
	// failures seen at once all count. With BackoffBase set the cooldown is
	// the backoff for the new count: BackoffBase doubled for each earlier
	// failure, up to BackoffMax, which must be set with it.
	IncFails       bool
	BackoffBase    time.Duration
	BackoffMax     time.Duration
	QuotaRemaining **int64
	QuotaLimit     **int64
	QuotaResetAt   **time.Time
	DecrementQuota bool
	MarkOK         bool
	LastError      *string
	Checked        bool
}

// okEffect reports whether e is exactly what a successful call records:
// failures reset and the OK time set, with the quota counted down or not.
func okEffect(e KeyEffect) (decrement, ok bool) {
	only := e.Status == nil && e.CooldownUntil == nil && !e.ClearCooldown && e.QuotaRemaining == nil &&
		e.QuotaLimit == nil && e.QuotaResetAt == nil && e.LastError == nil && !e.Checked
	return e.DecrementQuota, only && e.MarkOK && e.ConsecutiveFails != nil
}

const (
	applyOK          = `UPDATE keys SET consecutive_fails=?, last_ok_at=? WHERE id=? AND deleted_at IS NULL`
	applyOKDecrement = `UPDATE keys SET consecutive_fails=?, quota_remaining=` + decrementQuota + `, last_ok_at=? WHERE id=? AND deleted_at IS NULL`
	decrementQuota   = `CASE WHEN quota_remaining IS NULL THEN NULL WHEN quota_remaining>0 THEN quota_remaining-1 ELSE 0 END`
	// settleQuota runs after a write that may leave nothing left on a key.
	// An active key with none left is never picked, and only an exhausted
	// one with a reset time is brought back by ReactivateExhausted, so such
	// a key becomes exhausted, with a reset a day out when it has no future
	// one. The provider's own reading, when there is one, has already set
	// both.
	settleQuota = `UPDATE keys SET status='exhausted',
		quota_reset_at=CASE WHEN quota_reset_at IS NULL OR quota_reset_at<=? THEN ? ELSE quota_reset_at END,
		last_error=CASE WHEN status='active' THEN 'quota exhausted: none left' ELSE last_error END
		WHERE id=? AND deleted_at IS NULL AND (status='active' AND quota_remaining<=0 OR status='exhausted' AND quota_reset_at IS NULL)`
)

func settleArgs(id int64) []any {
	t := now()
	return []any{t, t + int64(24*time.Hour/time.Second), id}
}

// migrateKeyQuotaDeadEnds repairs keys written before quota numbers were
// stored as counts and a spent count exhausted the key: a negative number
// becomes 0, and an active key with nothing left, or an exhausted one with
// no reset time, turns exhausted with a reset a day out, so the
// reactivation sweep brings it back. Trashed keys are repaired too, so a
// restore does not bring back a key that is never picked.
func migrateKeyQuotaDeadEnds(db *sql.DB) error {
	for _, q := range []string{
		`UPDATE keys SET quota_remaining=0 WHERE quota_remaining<0`,
		`UPDATE keys SET quota_limit=0 WHERE quota_limit<0`,
	} {
		if _, err := db.Exec(q); err != nil {
			return err
		}
	}
	t := now()
	_, err := db.Exec(`UPDATE keys SET status='exhausted',
		quota_reset_at=CASE WHEN quota_reset_at IS NULL OR quota_reset_at<=? THEN ? ELSE quota_reset_at END,
		last_error=CASE WHEN status='active' THEN 'quota exhausted: none left' ELSE last_error END
		WHERE status='active' AND quota_remaining<=0 OR status='exhausted' AND quota_reset_at IS NULL`,
		t, t+int64(24*time.Hour/time.Second))
	return err
}

// count is a quota number as stored: never below zero.
func count(v *int64) any {
	if v == nil {
		return nil
	}
	return max(*v, 0)
}

// ApplyEffect writes an outcome's effect on a key, committed when it
// returns. The effect of a successful call, the common case, is group
// committed with other requests' writes; every other effect (a cooldown,
// a status change) is written directly. A trashed key is left as it was,
// so a restore brings it back unchanged.
func (s *Store) ApplyEffect(ctx context.Context, id int64, e KeyEffect) error {
	return s.ApplyEffectEvent(ctx, id, e, nil)
}

// ApplyEffectEvent is ApplyEffect that also records ev, when not nil. With
// a successful call's effect the event and the effect are one group commit
// job, so they commit together; with any other effect the event is written
// first, as AddEvent would, then the effect.
func (s *Store) ApplyEffectEvent(ctx context.Context, id int64, e KeyEffect, ev *NewEvent) error {
	if dec, ok := okEffect(e); ok {
		stmts := make([]wstmt, 0, 3)
		if ev != nil {
			stmts = append(stmts, s.eventStmt(ctx, *ev))
		}
		if !dec {
			stmts = append(stmts, wstmt{applyOK, []any{*e.ConsecutiveFails, now(), id}})
		} else {
			stmts = append(stmts, wstmt{applyOKDecrement, []any{*e.ConsecutiveFails, now(), id}}, wstmt{settleQuota, settleArgs(id)})
		}
		return s.gw.write(stmts...)
	}
	if ev != nil {
		s.AddEvent(ctx, *ev)
	}
	sets := []string{}
	args := []any{}
	add := func(q string, a ...any) { sets = append(sets, q); args = append(args, a...) }
	if e.Status != nil {
		// Disabled and banned are set by a person (or a provider's
		// suspension) and stay until a person changes them: a late proxy
		// result, health check or app report never moves a key out of them.
		add(`status=CASE WHEN status IN ('disabled','banned') THEN status ELSE ? END`, *e.Status)
	}
	// An automated cooldown only ever extends one that has not ended: a
	// late short one (busy, an egress failure) must not bring a rate
	// limited key back early. ClearCooldown is how a person, a good health
	// check or a new secret ends one.
	switch {
	case e.ClearCooldown:
		add(`cooldown_until=NULL`)
	case e.CooldownUntil != nil:
		add(`cooldown_until=MAX(COALESCE(cooldown_until,0),?)`, e.CooldownUntil.Unix())
	case e.IncFails && e.BackoffBase > 0:
		// The backoff for the count this write makes: the stored count is
		// the failures before this one.
		base := int64(min(e.BackoffBase, e.BackoffMax) / time.Second)
		add(`cooldown_until=MAX(COALESCE(cooldown_until,0),?+MIN(?<<MIN(consecutive_fails,10),?))`, now(), max(base, 1), int64(e.BackoffMax/time.Second))
	}
	if e.ConsecutiveFails != nil {
		add(`consecutive_fails=?`, *e.ConsecutiveFails)
	} else if e.IncFails {
		add(`consecutive_fails=consecutive_fails+1`)
	}
	if e.QuotaRemaining != nil {
		add(`quota_remaining=?`, count(*e.QuotaRemaining))
	} else if e.DecrementQuota {
		add(`quota_remaining=` + decrementQuota)
	}
	if e.QuotaLimit != nil {
		add(`quota_limit=?`, count(*e.QuotaLimit))
	}
	if e.QuotaResetAt != nil {
		add(`quota_reset_at=?`, fromTime(*e.QuotaResetAt))
	}
	if e.LastError != nil {
		add(`last_error=?`, s.Scrub(ctx, *e.LastError))
	}
	if e.Checked {
		add(`last_checked_at=?`, now())
	}
	if e.MarkOK {
		add(`last_ok_at=?`, now())
	}
	if len(sets) == 0 {
		return nil
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE keys SET `+strings.Join(sets, ", ")+` WHERE id=? AND deleted_at IS NULL`, append(args, id)...); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, settleQuota, settleArgs(id)...); err != nil {
		return err
	}
	return tx.Commit()
}

// ResetDailyUsage zeroes every key's usage today when day (YYYY-MM-DD, UTC)
// is not the day it last did, and reports whether it did. The day mark and
// the reset commit together: a reset whose mark failed to store would run
// again on the next tick and wipe the picks made since.
func (s *Store) ResetDailyUsage(ctx context.Context, day string) (bool, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO meta(k,v) VALUES('usage_day',?)
		ON CONFLICT(k) DO UPDATE SET v=excluded.v WHERE v<>excluded.v`, day)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE keys SET usage_today=0`); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// ReactivateExhausted turns exhausted keys back on when their reset time passed.
func (s *Store) ReactivateExhausted(ctx context.Context) (int64, error) {
	// The count starts again from the limit when one is known; a limit of
	// zero would only make the key exhausted again with nothing to reset.
	res, err := s.DB.ExecContext(ctx, `UPDATE keys SET status='active', consecutive_fails=0, cooldown_until=NULL,
		quota_remaining=CASE WHEN quota_limit>0 THEN quota_limit END, quota_reset_at=NULL, last_error=''
		WHERE status='exhausted' AND quota_reset_at IS NOT NULL AND quota_reset_at<=? AND deleted_at IS NULL`, now())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
