package store

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"
)

// Shared keys: one account's key often works for several services (Omkar
// Cloud runs each API on its own host with one key). A service can name a
// key source and use that service's keys as well as its own, and keys whose
// secret is the same in several services are reported as twins.

// SetKeySource links a service to the service whose keys it may use, or
// clears the link with nil.
func (s *Store) SetKeySource(ctx context.Context, serviceID int64, source *int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE services SET key_source_id=? WHERE id=?`, fromInt(source), serviceID)
	return err
}

// ClearKeySourcesOf drops every link to a service, for when it is deleted.
func (s *Store) ClearKeySourcesOf(ctx context.Context, sourceID int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE services SET key_source_id=NULL WHERE key_source_id=?`, sourceID)
	return err
}

// SharedCandidateKeys returns the source's keys a linked service may use:
// active, neither hidden nor restricted to some apps, and not the same
// secret as one of the linked service's own keys.
func (s *Store) SharedCandidateKeys(ctx context.Context, sourceID, serviceID int64) ([]*Key, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT `+keyCols+` FROM keys WHERE service_id=? AND status='active' AND hidden=0 AND restricted=0 AND deleted_at IS NULL
		AND EXISTS (SELECT 1 FROM services WHERE id=keys.service_id AND deleted_at IS NULL)
		AND secret_fp NOT IN (SELECT secret_fp FROM keys WHERE service_id=? AND deleted_at IS NULL)`, sourceID, serviceID)
	if err != nil {
		return nil, err
	}
	return scanKeys(rows)
}

// KeyTwin is a key in another service with the same secret.
type KeyTwin struct {
	KeyID       int64  `json:"key_id"`
	Label       string `json:"label"`
	ServiceID   int64  `json:"service_id"`
	ServiceSlug string `json:"service_slug"`
	ServiceName string `json:"service_name"`
}

// FillTwins sets Twins on each key that has the same secret in another
// service. Hidden twins are listed only when includeHidden is set.
//
// secret_fp has no index of its own, so joining keys to keys on it read
// every key once per key asked about: the Keys page took seconds with a few
// thousand keys. This reads the keys table once instead, and matches the
// secrets here: for a few keys, only the keys holding their secrets; for
// many (more than twinsByIDMax), every live key.
func (s *Store) FillTwins(ctx context.Context, keys []*Key, includeHidden bool) error {
	if len(keys) == 0 {
		return nil
	}
	byID := make(map[int64]*Key, len(keys))
	for _, k := range keys {
		byID[k.ID] = k
	}
	q := `SELECT k.id, k.service_id, k.secret_fp, k.label, k.hidden, k.deleted_at IS NULL, sv.id IS NOT NULL, COALESCE(sv.slug,''), COALESCE(sv.name,'')
		FROM keys k LEFT JOIN services sv ON sv.id=k.service_id AND sv.deleted_at IS NULL WHERE `
	var args []any
	if len(byID) <= twinsByIDMax {
		ids := make([]any, 0, len(byID))
		for id := range byID {
			ids = append(ids, id)
		}
		ph := placeholders(len(ids))
		q += `(k.deleted_at IS NULL OR k.id IN (` + ph + `)) AND k.secret_fp IN (SELECT secret_fp FROM keys WHERE id IN (` + ph + `))`
		args = append(append(args, ids...), ids...)
	} else {
		q += `k.deleted_at IS NULL`
	}
	rows, err := s.r.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	type twinRow struct {
		t    KeyTwin
		fp   string
		ok   bool // live, in a live service, and visible
		mine bool // one of keys
	}
	all := []twinRow{}
	holders := map[string][]*Key{}
	for rows.Next() {
		var r twinRow
		var hidden int
		var liveKey, liveSvc bool
		if err := rows.Scan(&r.t.KeyID, &r.t.ServiceID, &r.fp, &r.t.Label, &hidden, &liveKey, &liveSvc, &r.t.ServiceSlug, &r.t.ServiceName); err != nil {
			return err
		}
		r.ok = liveKey && liveSvc && (hidden == 0 || includeHidden)
		if k := byID[r.t.KeyID]; k != nil {
			holders[r.fp] = append(holders[r.fp], k)
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	twins := all[:0]
	for _, r := range all {
		if r.ok && len(holders[r.fp]) > 0 {
			twins = append(twins, r)
		}
	}
	// Each key's twins by service name, then key id.
	slices.SortFunc(twins, func(a, b twinRow) int {
		return cmp.Or(strings.Compare(a.t.ServiceName, b.t.ServiceName), cmp.Compare(a.t.KeyID, b.t.KeyID))
	})
	for _, r := range twins {
		for _, k := range holders[r.fp] {
			if k.ServiceID != r.t.ServiceID {
				k.Twins = append(k.Twins, r.t)
			}
		}
	}
	return nil
}

// twinsByIDMax is the most keys FillTwins looks up by id; more read every
// live key, which is cheaper than a long IN list and stays within SQLite's
// bound parameter limit.
var twinsByIDMax = 400

// DuplicateKeyGroups lists secrets stored in more than one service, as the
// keys that hold them. Hidden keys are left out.
func (s *Store) DuplicateKeyGroups(ctx context.Context) ([][]KeyTwin, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT k.id, k.label, k.secret_fp, sv.id, sv.slug, sv.name FROM `+liveKeys+` k JOIN `+liveServices+` sv ON sv.id=k.service_id
		WHERE k.hidden=0 AND k.secret_fp IN (SELECT secret_fp FROM keys WHERE hidden=0 AND deleted_at IS NULL GROUP BY secret_fp HAVING COUNT(DISTINCT service_id)>1)
		ORDER BY k.secret_fp, sv.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := [][]KeyTwin{}
	last := ""
	for rows.Next() {
		var t KeyTwin
		var fp string
		if err := rows.Scan(&t.KeyID, &t.Label, &fp, &t.ServiceID, &t.ServiceSlug, &t.ServiceName); err != nil {
			return nil, err
		}
		if fp != last || len(out) == 0 {
			out = append(out, nil)
			last = fp
		}
		out[len(out)-1] = append(out[len(out)-1], t)
	}
	return out, rows.Err()
}

// DistinctKeyStats counts the distinct secrets across services, and how many
// of them could take a request now, so one key stored in two services of an
// account counts once. Hidden keys count only when includeHidden is set.
func (s *Store) DistinctKeyStats(ctx context.Context, serviceIDs []int64, includeHidden bool) (total, available int, err error) {
	if len(serviceIDs) == 0 {
		return 0, 0, nil
	}
	totals, avail, err := s.DistinctKeyStatsGroups(ctx, [][]int64{serviceIDs}, includeHidden)
	if err != nil {
		return 0, 0, err
	}
	return totals[0], avail[0], nil
}

// DistinctKeyStatsGroups is DistinctKeyStats for several groups of services
// at once (the service list's families), in one query. A service may be in
// more than one group.
func (s *Store) DistinctKeyStatsGroups(ctx context.Context, groups [][]int64, includeHidden bool) (totals, available []int, err error) {
	totals, available = make([]int, len(groups)), make([]int, len(groups))
	in := map[int64][]int{} // service id: the groups it is in
	args := []any{}
	for g, ids := range groups {
		for _, id := range ids {
			if _, ok := in[id]; !ok {
				args = append(args, id)
			}
			if gs := in[id]; len(gs) == 0 || gs[len(gs)-1] != g {
				in[id] = append(gs, g)
			}
		}
	}
	if len(args) == 0 {
		return totals, available, nil
	}
	q := `SELECT service_id, secret_fp, status, cooldown_until, quota_remaining FROM keys WHERE deleted_at IS NULL`
	if !includeHidden {
		q += ` AND hidden=0`
	}
	// A long IN list costs more than reading every key and skipping here.
	if len(args) <= distinctByIDMax {
		q += ` AND service_id IN (` + placeholders(len(args)) + `)`
	} else {
		args = nil
	}
	rows, err := s.r.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	seen, free := make([]map[string]bool, len(groups)), make([]map[string]bool, len(groups))
	for g := range groups {
		seen[g], free[g] = map[string]bool{}, map[string]bool{}
	}
	t := time.Now()
	for rows.Next() {
		var sid int64
		var fp string
		var k Key
		var cd, qr sql.NullInt64
		if err := rows.Scan(&sid, &fp, &k.Status, &cd, &qr); err != nil {
			return nil, nil, err
		}
		gs := in[sid]
		if len(gs) == 0 {
			continue
		}
		k.CooldownUntil, k.QuotaRemaining = toTime(cd), toInt(qr)
		ok := k.Available(t)
		for _, g := range gs {
			seen[g][fp] = true
			if ok {
				free[g][fp] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	for g := range groups {
		totals[g], available[g] = len(seen[g]), len(free[g])
	}
	return totals, available, nil
}

// distinctByIDMax is the most services DistinctKeyStatsGroups selects by id.
var distinctByIDMax = 50
