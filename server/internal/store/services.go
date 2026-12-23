package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const serviceCols = `id, slug, name, provider, category, description, base_url, auth_type, auth_name, strategy, cooldown_sec, max_attempts, icon, created_at, max_concurrency, queue_timeout_sec, logo IS NOT NULL, logo_rev, target_trusted, egress_id, cache_ttl_sec, cost_per_request,
peer_link_id, peer_remote_slug, peer_provider, COALESCE((SELECT pl.peer_name FROM peer_links pl WHERE pl.id=services.peer_link_id),''),
COALESCE((SELECT pl.trusted FROM peer_links pl WHERE pl.id=services.peer_link_id),0),
rotation, key_source_id, COALESCE((SELECT k.slug FROM services k WHERE k.id=services.key_source_id AND k.deleted_at IS NULL),''), COALESCE((SELECT k.name FROM services k WHERE k.id=services.key_source_id AND k.deleted_at IS NULL),''), mcp_url`

func scanService(row interface{ Scan(...any) error }) (*Service, error) {
	var s Service
	var created int64
	var egress, ttl, link, src sql.NullInt64
	var cost sql.NullFloat64
	err := row.Scan(&s.ID, &s.Slug, &s.Name, &s.Provider, &s.Category, &s.Description, &s.BaseURL,
		&s.AuthType, &s.AuthName, &s.Strategy, &s.CooldownSec, &s.MaxAttempts, &s.Icon, &created, &s.MaxConcurrency, &s.QueueTimeoutSec, &s.HasLogo, &s.LogoRev, &s.TargetTrusted,
		&egress, &ttl, &cost, &link, &s.PeerRemoteSlug, &s.PeerProvider, &s.PeerName, &s.PeerTrusted,
		&s.Rotation, &src, &s.KeySourceSlug, &s.KeySourceName, &s.MCPURL)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	s.CreatedAt = time.Unix(created, 0).UTC()
	s.EgressID, s.CacheTTLSec, s.PeerLinkID, s.KeySourceID = toInt(egress), toInt(ttl), toInt(link), toInt(src)
	if cost.Valid {
		s.CostPerRequest = &cost.Float64
	}
	return &s, nil
}

func (s *Store) CreateService(ctx context.Context, sv *Service) (*Service, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	id, err := nextID(ctx, tx, servicesHighWater, "services_seq")
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO services(id,slug,name,provider,category,description,base_url,auth_type,auth_name,strategy,cooldown_sec,max_attempts,icon,created_at,max_concurrency,queue_timeout_sec,target_trusted,egress_id,cache_ttl_sec,cost_per_request,rotation,mcp_url)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, sv.Slug, sv.Name, sv.Provider, sv.Category, sv.Description, sv.BaseURL, sv.AuthType, sv.AuthName,
		sv.Strategy, sv.CooldownSec, sv.MaxAttempts, sv.Icon, now(), sv.MaxConcurrency, sv.QueueTimeoutSec, b2i(sv.TargetTrusted),
		fromInt(sv.EgressID), fromInt(sv.CacheTTLSec), fromFloat(sv.CostPerRequest), sv.Rotation, sv.MCPURL)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetService(ctx, id)
}

// UpdateService writes a service's settings from sv. It leaves
// target_trusted as stored: sv may have been read before an untrust
// (UntrustProviderServices), and writing its copy back would trust the
// target again. Trust changes go through UpdateServiceTrust,
// SetServiceTrusted and UntrustProviderServices only.
func (s *Store) UpdateService(ctx context.Context, sv *Service) error {
	return s.updateService(ctx, sv, nil)
}

// UpdateServiceTrust writes sv's settings and sets target_trusted to
// trusted in the same statement, for an edit that decides trust: a
// superadmin's explicit answer, or a change of target that revokes it.
func (s *Store) UpdateServiceTrust(ctx context.Context, sv *Service, trusted bool) error {
	return s.updateService(ctx, sv, &trusted)
}

func (s *Store) updateService(ctx context.Context, sv *Service, trusted *bool) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE services SET slug=?,name=?,provider=?,category=?,description=?,base_url=?,auth_type=?,auth_name=?,strategy=?,cooldown_sec=?,max_attempts=?,icon=?,max_concurrency=?,queue_timeout_sec=?,target_trusted=COALESCE(?,target_trusted),egress_id=?,cache_ttl_sec=?,cost_per_request=?,rotation=?,mcp_url=? WHERE id=? AND deleted_at IS NULL`,
		sv.Slug, sv.Name, sv.Provider, sv.Category, sv.Description, sv.BaseURL, sv.AuthType, sv.AuthName,
		sv.Strategy, sv.CooldownSec, sv.MaxAttempts, sv.Icon, sv.MaxConcurrency, sv.QueueTimeoutSec, trustArg(trusted),
		fromInt(sv.EgressID), fromInt(sv.CacheTTLSec), fromFloat(sv.CostPerRequest), sv.Rotation, sv.MCPURL, sv.ID)
	if err == nil && trusted != nil {
		sv.TargetTrusted = *trusted
	}
	return err
}

func trustArg(trusted *bool) any {
	if trusted == nil {
		return nil
	}
	return b2i(*trusted)
}

// SetServiceRotation sets a service's rotation mode and nothing else.
func (s *Store) SetServiceRotation(ctx context.Context, id int64, mode string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE services SET rotation=? WHERE id=? AND deleted_at IS NULL`, mode, id)
	return err
}

// DeleteService deletes a service; its keys go by cascade, and a trigger
// takes the events of its hidden keys with them.
func (s *Store) DeleteService(ctx context.Context, id int64) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM services WHERE id=?`, id)
	if err == nil {
		s.keysChanged()
	}
	return err
}

// GetService and GetServiceBySlug are cached until the next write to
// services or peer_links (authcache.go): a changed, trashed or deleted
// service is read again on the very next request.
func (s *Store) GetService(ctx context.Context, id int64) (*Service, error) {
	return cached(s.watch, watchServices, &s.caches.services, id, (*Service).clone, func() (*Service, int64, error) {
		sv, err := scanService(s.r.QueryRowContext(ctx, `SELECT `+serviceCols+` FROM services WHERE id=? AND deleted_at IS NULL`, id))
		return sv, 0, err
	})
}

func (s *Store) GetServiceBySlug(ctx context.Context, slug string) (*Service, error) {
	return cached(s.watch, watchServices, &s.caches.slugs, slug, (*Service).clone, func() (*Service, int64, error) {
		sv, err := scanService(s.r.QueryRowContext(ctx, `SELECT `+serviceCols+` FROM services WHERE slug=? AND deleted_at IS NULL`, slug))
		return sv, 0, err
	})
}

func (s *Store) ListServices(ctx context.Context) ([]*Service, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT `+serviceCols+` FROM services WHERE deleted_at IS NULL ORDER BY category, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Service{}
	for rows.Next() {
		sv, err := scanService(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sv)
	}
	return out, rows.Err()
}

// FillStats computes key counts and 24h request totals. Hidden keys are
// counted only when includeHidden is set.
func (s *Store) FillStats(ctx context.Context, svcs []*Service, includeHidden bool, inflight map[int64]int) error {
	byID := map[int64]*Service{}
	for _, sv := range svcs {
		byID[sv.ID] = sv
		sv.KeyCounts = KeyCounts{}
	}
	q := `SELECT id, service_id, status, tier, cooldown_until, quota_remaining, max_concurrency, secret_fp, hidden, restricted FROM keys WHERE deleted_at IS NULL`
	if !includeHidden {
		q += ` AND hidden=0`
	}
	rows, err := s.r.QueryContext(ctx, q)
	if err != nil {
		return err
	}
	type statKey struct {
		k      Key
		sid    int64
		fp     string
		hidden bool
	}
	all := []statKey{}
	ownFP := map[int64]map[string]bool{}
	for rows.Next() {
		var sk statKey
		var cd, qr, mc sql.NullInt64
		var hidden, restricted int
		if err := rows.Scan(&sk.k.ID, &sk.sid, &sk.k.Status, &sk.k.Tier, &cd, &qr, &mc, &sk.fp, &hidden, &restricted); err != nil {
			rows.Close()
			return err
		}
		sk.k.MaxConcurrency = toInt(mc)
		sk.k.CooldownUntil, sk.k.QuotaRemaining = toTime(cd), toInt(qr)
		sk.hidden, sk.k.Restricted = hidden != 0, restricted != 0
		all = append(all, sk)
		if ownFP[sk.sid] == nil {
			ownFP[sk.sid] = map[string]bool{}
		}
		ownFP[sk.sid][sk.fp] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	// Services that use another's keys, by source.
	borrowers := map[int64][]*Service{}
	for _, sv := range svcs {
		if sv.KeySourceID != nil && *sv.KeySourceID != sv.ID {
			borrowers[*sv.KeySourceID] = append(borrowers[*sv.KeySourceID], sv)
		}
	}
	t := time.Now()
	count := func(sv *Service, k *Key, shared bool) {
		c := &sv.KeyCounts
		c.Total++
		if shared {
			c.Shared++
		}
		if k.Tier == "backup" {
			c.Backup++
		}
		n := inflight[k.ID]
		if !shared {
			sv.InFlight += n
		}
		switch {
		case k.Available(t):
			c.Available++
			if lim := k.ConcurrencyLimit(sv); lim > 0 && n >= lim {
				c.Busy++
			}
		case k.Status == StatusActive && k.CooldownUntil != nil && k.CooldownUntil.After(t):
			c.Cooling++
		case k.Status == StatusExhausted || (k.Status == StatusActive && k.QuotaRemaining != nil):
			c.Exhausted++
		case k.Status == StatusInvalid:
			c.Invalid++
		case k.Status == StatusBanned:
			c.Banned++
		case k.Status == StatusDisabled:
			c.Disabled++
		}
	}
	for i := range all {
		sk := &all[i]
		if sv := byID[sk.sid]; sv != nil {
			count(sv, &sk.k, false)
		}
		if sk.hidden || sk.k.Restricted {
			continue
		}
		for _, b := range borrowers[sk.sid] {
			if !ownFP[b.ID][sk.fp] {
				count(b, &sk.k, true)
			}
		}
	}
	rq := `SELECT e.service_id, COUNT(*) FROM events e WHERE e.ts>? AND e.kind IN ('lease','proxy')`
	if !includeHidden {
		rq += notHidden
	}
	rows2, err := s.r.QueryContext(ctx, rq+` GROUP BY e.service_id`, time.Now().Add(-24*time.Hour).Unix())
	if err != nil {
		return err
	}
	defer rows2.Close()
	for rows2.Next() {
		var sid sql.NullInt64
		var n int
		if err := rows2.Scan(&sid, &n); err != nil {
			return err
		}
		if sv := byID[sid.Int64]; sv != nil {
			sv.Requests24h = n
		}
	}
	return rows2.Err()
}

func (s *Store) SetServiceLogo(ctx context.Context, id int64, data []byte, mime string) error {
	var d any
	if data != nil {
		d = data
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE services SET logo=?, logo_mime=?, logo_rev=logo_rev+1 WHERE id=?`, d, mime, id)
	return err
}

func (s *Store) ServiceLogo(ctx context.Context, id int64) ([]byte, string, error) {
	var data []byte
	var mime string
	err := s.r.QueryRowContext(ctx, `SELECT logo, logo_mime FROM services WHERE id=? AND logo IS NOT NULL AND deleted_at IS NULL`, id).Scan(&data, &mime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrNotFound
	}
	return data, mime, err
}

// UntrustProviderServices clears target_trusted on every service of a
// provider and returns the slugs of those that were trusted. A provider spec
// edit can move where health checks send keys, so hidden keys pause until a
// superadmin confirms each service again. Trashed services are included: a
// restore brings them back as they were, trust and all.
func (s *Store) UntrustProviderServices(ctx context.Context, provider string) ([]string, error) {
	rows, err := s.DB.QueryContext(ctx, `UPDATE services SET target_trusted=0 WHERE provider=? AND target_trusted=1 RETURNING slug`, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	slugs := []string{}
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err != nil {
			return nil, err
		}
		slugs = append(slugs, slug)
	}
	return slugs, rows.Err()
}

// SetServiceTrusted records that a superadmin vouched for the service's
// upstream target, so hidden keys may be sent to it.
func (s *Store) SetServiceTrusted(ctx context.Context, id int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE services SET target_trusted=1 WHERE id=?`, id)
	return err
}
