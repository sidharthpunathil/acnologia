package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// The list reads made faster (FillStats, FillTwins, DistinctKeyStatsGroups,
// ListKeysByService, ListProviders' counts, EventTotalsSince) answer
// exactly what the per row and per service queries they replaced answered,
// on random pools: deleted and hidden keys, deleted services, services
// that borrow keys, secrets held in several services, keys in flight. Each
// read is checked on both of its paths (by id and over every key).

// refFillStats is FillStats as it was: every key held, then counted.
func refFillStats(ctx context.Context, s *Store, svcs []*Service, includeHidden bool, inflight map[int64]int) error {
	byID := map[int64]*Service{}
	for _, sv := range svcs {
		byID[sv.ID] = sv
		sv.KeyCounts = KeyCounts{}
	}
	q := `SELECT id, service_id, status, tier, cooldown_until, quota_remaining, max_concurrency, secret_fp, hidden, restricted FROM keys WHERE deleted_at IS NULL`
	if !includeHidden {
		q += ` AND hidden=0`
	}
	rows, err := s.DB.QueryContext(ctx, q)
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
	rows.Close()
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
	rows2, err := s.DB.QueryContext(ctx, rq+` GROUP BY e.service_id`, time.Now().Add(-24*time.Hour).Unix())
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

// refFillTwins is FillTwins as it was: keys joined to keys on the secret.
func refFillTwins(ctx context.Context, s *Store, keys []*Key, includeHidden bool) error {
	if len(keys) == 0 {
		return nil
	}
	byID := map[int64]*Key{}
	args := []any{}
	for _, k := range keys {
		byID[k.ID] = k
		args = append(args, k.ID)
	}
	q := `SELECT k.id, t.id, t.label, sv.id, sv.slug, sv.name FROM keys k
		JOIN ` + liveKeys + ` t ON t.secret_fp=k.secret_fp AND t.service_id<>k.service_id
		JOIN ` + liveServices + ` sv ON sv.id=t.service_id
		WHERE k.id IN (` + placeholders(len(args)) + `)`
	if !includeHidden {
		q += ` AND t.hidden=0`
	}
	rows, err := s.DB.QueryContext(ctx, q+` ORDER BY sv.name, t.id`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var t KeyTwin
		if err := rows.Scan(&id, &t.KeyID, &t.Label, &t.ServiceID, &t.ServiceSlug, &t.ServiceName); err != nil {
			return err
		}
		if k := byID[id]; k != nil {
			k.Twins = append(k.Twins, t)
		}
	}
	return rows.Err()
}

// refDistinctKeyStats is DistinctKeyStats as it was, for one group.
func refDistinctKeyStats(ctx context.Context, s *Store, serviceIDs []int64, includeHidden bool) (int, int) {
	if len(serviceIDs) == 0 {
		return 0, 0
	}
	args := []any{}
	for _, id := range serviceIDs {
		args = append(args, id)
	}
	q := `SELECT secret_fp, status, cooldown_until, quota_remaining FROM keys WHERE deleted_at IS NULL AND service_id IN (` + placeholders(len(args)) + `)`
	if !includeHidden {
		q += ` AND hidden=0`
	}
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		panic(err)
	}
	defer rows.Close()
	seen, free := map[string]bool{}, map[string]bool{}
	t := time.Now()
	for rows.Next() {
		var fp string
		var k Key
		var cd, qr sql.NullInt64
		if err := rows.Scan(&fp, &k.Status, &cd, &qr); err != nil {
			panic(err)
		}
		k.CooldownUntil, k.QuotaRemaining = toTime(cd), toInt(qr)
		seen[fp] = true
		if k.Available(t) {
			free[fp] = true
		}
	}
	return len(seen), len(free)
}

// drawPool fills the store with a random pool and returns its service ids,
// deleted ones included.
func drawPool(t *rapid.T, s *Store) []int64 {
	ctx := context.Background()
	for _, q := range []string{`DELETE FROM key_apps`, `DELETE FROM keys`, `DELETE FROM services`, `DELETE FROM events`, `DELETE FROM apps`} {
		if _, err := s.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	nSvc := rapid.IntRange(1, 7).Draw(t, "services")
	var ids []int64
	for i := range nSvc {
		// Names repeat so twins tie on the service name.
		sv, err := s.CreateService(ctx, &Service{Slug: fmt.Sprint("s", i), Name: rapid.SampledFrom([]string{"A", "B", "b", "C"}).Draw(t, "name"),
			Provider: rapid.SampledFrom([]string{"p1", "p2", "p3"}).Draw(t, "provider"), BaseURL: "https://x.example",
			AuthType: "bearer", AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 1, MaxAttempts: 1,
			MaxConcurrency: rapid.IntRange(0, 2).Draw(t, "svc_conc")})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, sv.ID)
	}
	for _, id := range ids {
		if rapid.IntRange(0, 2).Draw(t, "borrows") == 0 {
			src := rapid.SampledFrom(ids).Draw(t, "source")
			if _, err := s.DB.ExecContext(ctx, `UPDATE services SET key_source_id=? WHERE id=?`, src, id); err != nil {
				t.Fatal(err)
			}
		}
		if rapid.IntRange(0, 5).Draw(t, "svc_deleted") == 0 {
			if _, err := s.DB.ExecContext(ctx, `UPDATE services SET deleted_at=1 WHERE id=?`, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	var apps []int64
	for i := range 2 {
		a, err := s.CreateApp(ctx, &App{Name: fmt.Sprint("a", i), Mode: "both", Active: true}, fmt.Sprint("h", i, time.Now().UnixNano()))
		if err != nil {
			t.Fatal(err)
		}
		apps = append(apps, a.ID)
	}
	nKeys := rapid.IntRange(0, 30).Draw(t, "keys")
	var nks []NewKey
	for i := range nKeys {
		nk := NewKey{ServiceID: rapid.SampledFrom(ids).Draw(t, "key_service"), Label: fmt.Sprint("k", i), SecretEnc: []byte("c"),
			SecretFP: rapid.SampledFrom([]string{"f1", "f2", "f3", "f4", "f5", "f6", ""}).Draw(t, "fp"), Hint: "x",
			Tier: rapid.SampledFrom([]string{"primary", "backup"}).Draw(t, "tier"), Weight: 1, Priority: rapid.IntRange(0, 2).Draw(t, "priority"),
			Hidden: rapid.IntRange(0, 3).Draw(t, "hidden") == 0, Restricted: rapid.IntRange(0, 3).Draw(t, "restricted") == 0}
		if rapid.Bool().Draw(t, "has_apps") {
			nk.AppIDs = []int64{rapid.SampledFrom(apps).Draw(t, "app")}
			if rapid.Bool().Draw(t, "two_apps") {
				nk.AppIDs = apps
			}
		}
		nks = append(nks, nk)
	}
	created, _, err := s.CreateKeys(ctx, nks)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	for _, k := range created {
		var cd, qr, mc any
		switch rapid.IntRange(0, 2).Draw(t, "cooldown") {
		case 1:
			cd = now - 100
		case 2:
			cd = now + 1000
		}
		switch rapid.IntRange(0, 3).Draw(t, "quota") {
		case 1:
			qr = 0
		case 2:
			qr = 5
		}
		if rapid.IntRange(0, 2).Draw(t, "key_conc") == 0 {
			mc = rapid.IntRange(1, 2).Draw(t, "key_conc_n")
		}
		var del any
		if rapid.IntRange(0, 5).Draw(t, "key_deleted") == 0 {
			del = 1
		}
		st := rapid.SampledFrom([]string{StatusActive, StatusActive, StatusExhausted, StatusInvalid, StatusBanned, StatusDisabled}).Draw(t, "status")
		if _, err := s.DB.ExecContext(ctx, `UPDATE keys SET status=?, cooldown_until=?, quota_remaining=?, max_concurrency=?, deleted_at=? WHERE id=?`,
			st, cd, qr, mc, del, k.ID); err != nil {
			t.Fatal(err)
		}
	}
	for i := range rapid.IntRange(0, 20).Draw(t, "events") {
		var key any
		if len(created) > 0 && rapid.Bool().Draw(t, "event_key") {
			key = rapid.SampledFrom(created).Draw(t, "event_key_id").ID
		}
		ts := now - int64(rapid.IntRange(0, 2*86400).Draw(t, "event_age"))
		if _, err := s.DB.ExecContext(ctx, `INSERT INTO events(ts,kind,service_id,key_id,app_id,status_code,latency_ms,detail,cost,data) VALUES(?,?,?,?,NULL,200,1,?,?,'')`,
			ts, rapid.SampledFrom([]string{"proxy", "lease", "cache_hit", "rate_limited", "busy", "quota_exhausted", "error"}).Draw(t, "kind"),
			rapid.SampledFrom(ids).Draw(t, "event_service"), key, fmt.Sprint("e", i), float64(rapid.IntRange(0, 3).Draw(t, "cost"))/1000); err != nil {
			t.Fatal(err)
		}
	}
	return ids
}

// withPaths runs f with the by id paths on, then off.
func withPaths(f func(path string)) {
	f("by id")
	saved := []int{fillStatsByIDMax, twinsByIDMax, distinctByIDMax}
	fillStatsByIDMax, twinsByIDMax, distinctByIDMax = -1, -1, -1
	defer func() { fillStatsByIDMax, twinsByIDMax, distinctByIDMax = saved[0], saved[1], saved[2] }()
	f("every key")
}

func statsOf(svcs []*Service) []string {
	out := []string{}
	for _, sv := range svcs {
		out = append(out, fmt.Sprintf("%d %+v in_flight=%d req=%d", sv.ID, sv.KeyCounts, sv.InFlight, sv.Requests24h))
	}
	return out
}

func TestPropFastListsMatchReference(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		ids := drawPool(t, s)
		hidden := rapid.Bool().Draw(t, "include_hidden")
		inflight := map[int64]int{}
		for id := range int64(40) {
			if rapid.IntRange(0, 4).Draw(t, "in_flight") == 0 {
				inflight[id] = rapid.IntRange(1, 3).Draw(t, "in_flight_n")
			}
		}
		live, err := s.ListServices(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// Any subset of the live services, in list order.
		var subset []int
		for i := range live {
			if rapid.Bool().Draw(t, "in_subset") {
				subset = append(subset, i)
			}
		}
		withPaths(func(path string) {
			for _, pick := range [][]int{nil, subset} {
				a, _ := s.ListServices(ctx)
				b, _ := s.ListServices(ctx)
				if pick != nil {
					var aa, bb []*Service
					for _, i := range pick {
						aa, bb = append(aa, a[i]), append(bb, b[i])
					}
					a, b = aa, bb
				}
				if err := s.FillStats(ctx, a, hidden, inflight); err != nil {
					t.Fatal(err)
				}
				if err := refFillStats(ctx, s, b, hidden, inflight); err != nil {
					t.Fatal(err)
				}
				if got, want := statsOf(a), statsOf(b); !reflect.DeepEqual(got, want) {
					t.Fatalf("%s: FillStats\n got %v\nwant %v", path, got, want)
				}
			}

			// Twins of every listed key, and of one service's keys.
			var keys, ref []*Key
			for _, sv := range live {
				k1, _ := s.ListKeys(ctx, sv.ID, hidden)
				k2, _ := s.ListKeys(ctx, sv.ID, hidden)
				keys, ref = append(keys, k1...), append(ref, k2...)
				one, oneRef := slices.Clone(k1), slices.Clone(k2)
				if err := s.FillTwins(ctx, one, hidden); err != nil {
					t.Fatal(err)
				}
				_ = refFillTwins(ctx, s, oneRef, hidden)
				if !sameJSON(one, oneRef) {
					t.Fatalf("%s: FillTwins of service %d differ", path, sv.ID)
				}
			}
			for _, k := range keys {
				k.Twins = nil
			}
			for _, k := range ref {
				k.Twins = nil
			}
			if err := s.FillTwins(ctx, keys, hidden); err != nil {
				t.Fatal(err)
			}
			_ = refFillTwins(ctx, s, ref, hidden)
			if !sameJSON(keys, ref) {
				t.Fatalf("%s: FillTwins differ\n got %s\nwant %s", path, mustJSON(keys), mustJSON(ref))
			}

			// Families: any groups of services, deleted ones included.
			var groups [][]int64
			for range rapid.IntRange(0, 3).Draw(t, "groups") {
				var g []int64
				for _, id := range ids {
					if rapid.Bool().Draw(t, "in_group") {
						g = append(g, id)
					}
				}
				groups = append(groups, g)
			}
			totals, avail, err := s.DistinctKeyStatsGroups(ctx, groups, hidden)
			if err != nil {
				t.Fatal(err)
			}
			for i, g := range groups {
				wt, wa := refDistinctKeyStats(ctx, s, g, hidden)
				if totals[i] != wt || avail[i] != wa {
					t.Fatalf("%s: group %v: got %d/%d want %d/%d", path, g, totals[i], avail[i], wt, wa)
				}
			}
		})

		// Every service's keys at once are each service's ListKeys, less
		// the encrypted secret.
		by, err := s.ListKeysByService(ctx, hidden)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			want, _ := s.ListKeys(ctx, id, hidden)
			for _, k := range want {
				k.SecretEnc = nil
			}
			got := by[id]
			if got == nil {
				got = []*Key{} // no keys: absent from the map
			}
			if !sameJSON(got, want) {
				t.Fatalf("ListKeysByService(%d)\n got %s\nwant %s", id, mustJSON(got), mustJSON(want))
			}
		}

		// Provider counts as GetProvider's subqueries count them.
		for _, slug := range []string{"p1", "p2", "p3"} {
			if _, err := s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO providers(slug,name,spec,created_at,updated_at) VALUES(?,?,'{}',0,0)`, slug, slug); err != nil {
				t.Fatal(err)
			}
		}
		ps, err := s.ListProviders(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range ps {
			one, err := s.GetProvider(ctx, p.Slug)
			if err != nil {
				t.Fatal(err)
			}
			if p.ServicesCount != one.ServicesCount || p.KeysCount != one.KeysCount {
				t.Fatalf("provider %s: list %d/%d, get %d/%d", p.Slug, p.ServicesCount, p.KeysCount, one.ServicesCount, one.KeysCount)
			}
		}

		// The overview's day totals.
		since := time.Now().Add(-24 * time.Hour)
		got, err := s.EventTotalsSince(ctx, since, hidden)
		if err != nil {
			t.Fatal(err)
		}
		var want EventTotals
		want.Requests, _ = s.CountEvents(ctx, since, hidden, "lease", "proxy")
		want.RateLimits, _ = s.CountEvents(ctx, since, hidden, "rate_limited", "busy", "quota_exhausted")
		want.CacheHits, _ = s.CountEvents(ctx, since, hidden, "cache_hit")
		want.Spend, _ = s.SpendSince(ctx, since, hidden)
		if got != want {
			t.Fatalf("EventTotalsSince %+v, want %+v", got, want)
		}
	})
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func sameJSON(a, b any) bool { return mustJSON(a) == mustJSON(b) }
