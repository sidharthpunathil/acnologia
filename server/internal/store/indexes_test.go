package store

import (
	"context"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

// seedSmall adds 20k events over 30 days for 50 keys and 10 apps, then
// gathers statistics the way Open does.
func seedSmall(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewPCG(3, 4))
	nowS := time.Now().Unix()
	for i := 0; i < 20000; i++ {
		if _, err := tx.Exec(`INSERT INTO events(ts,kind,service_id,key_id,app_id,status_code) VALUES(?,?,?,?,?,200)`,
			nowS-int64(r.IntN(30*86400)), "proxy", r.IntN(5)+1, r.IntN(50)+1, r.IntN(10)+1); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	optimize(ctx, s.DB)
}

// The per key and per app event reads use their indexes instead of scanning
// every event, and so do the full scans that used to hold the writer.
func TestEventIndexPlans(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	seedSmall(t, s)
	cases := []struct {
		name, q, want string
		args          []any
	}{
		{"KeyDailyStats", keyDailyStatsSQL, "events_key", []any{7, 0}},
		{"ShareServiceCounts", shareServiceCountsSQL, "events_app", []any{3, time.Now().AddDate(0, 0, -14).Unix()}},
		{"CreateKeys high water", `SELECT MAX(key_id) FROM events`, "events_key", nil},
		{"hidden key trigger", `DELETE FROM events WHERE key_id=?`, "events_key", []any{7}},
		{"lease prune", `SELECT rowid FROM leases WHERE created_at<? LIMIT 2000`, "leases_created", []any{0}},
		{"CreateKeys lease high water", keysHighWater, "leases_key", nil},
		{"key delete cascade", `DELETE FROM keys WHERE id=?`, "leases_key", []any{7}},
		{"app delete cascade", `DELETE FROM apps WHERE id=?`, "leases_app", []any{3}},
	}
	for _, c := range cases {
		plan := explain(t, s.DB, c.q, c.args...)
		if !strings.Contains(plan, c.want) {
			t.Errorf("%s: plan %q does not use %s", c.name, plan, c.want)
		}
	}
}

// The overview's counts and spend, a service's last day of requests, a
// share's per service counts and an app's hidden key usage read the range
// from an index alone, with or without the hidden key filter.
func TestCoveringEventIndexPlans(t *testing.T) {
	s := openTest(t)
	seedSmall(t, s)
	d := time.Now().Add(-24 * time.Hour).Unix()
	for _, hid := range []string{"", notHidden} {
		for _, c := range []struct {
			name, q, want string
			args          []any
		}{
			{"CountEvents", `SELECT COUNT(*) FROM events e WHERE e.ts>=?` + hid + ` AND e.kind IN (?,?)`, "COVERING INDEX events_ts", []any{d, "lease", "proxy"}},
			{"SpendSince", `SELECT COALESCE(SUM(e.cost),0) FROM events e WHERE e.ts>=?` + hid, "COVERING INDEX events_ts", []any{d}},
			{"FillStats", serviceRequestsSQL + hid + ` GROUP BY e.service_id`, "COVERING INDEX events_ts", []any{d}},
			{"ShareServiceCounts", shareServiceCountsSQL, "COVERING INDEX events_app", []any{3, d}},
			{"hidden key usage", `SELECT e.ts/86400, COALESCE(SUM(CASE WHEN e.kind IN ('proxy','lease') THEN 1 ELSE 0 END),0), COALESCE(SUM(e.cost),0)
				FROM events e WHERE e.app_id=? AND e.ts>=? AND e.key_id IN (SELECT id FROM keys WHERE hidden=1) GROUP BY 1`, "COVERING INDEX events_app", []any{3, d}},
		} {
			if plan := explain(t, s.DB, c.q, c.args...); !strings.Contains(plan, c.want) {
				t.Errorf("%s (hidden filter %v): plan %q does not use %s", c.name, hid != "", plan, c.want)
			}
		}
	}
}

// Open on a database made before the late indexes adds them, and a second
// Open leaves them alone.
func TestLateIndexesMigrate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, err := openBaseline(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ix := range lateIndexes {
		if _, err := s.DB.Exec(`DROP INDEX ` + ix.name); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	for i := 0; i < 2; i++ {
		s, err = Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, ix := range lateIndexes {
			var n int
			if err := s.DB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, ix.name).Scan(&n); err != nil || n != 1 {
				t.Fatalf("open %d: index %s missing (%v)", i, ix.name, err)
			}
		}
		s.Close()
	}
}

// A service's or key's event list walks its index backwards instead of
// sorting every event of the service or key, and lists the same events, newest
// first, as the id order.
func TestListEventsFilteredOrder(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	seedSmall(t, s)
	ctx := context.Background()
	for _, c := range []struct {
		f   EventFilter
		col string
		id  int64
	}{
		{EventFilter{ServiceID: 2, Limit: 50}, "service_id", 2},
		{EventFilter{KeyID: 7, Limit: 50}, "key_id", 7},
	} {
		plan := explain(t, s.DB, `SELECT e.id FROM events e WHERE e.`+c.col+`=? ORDER BY e.ts DESC, e.id DESC LIMIT 50`, c.id)
		if strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("%s: plan sorts: %s", c.col, plan)
		}
		evs, err := s.ListEvents(ctx, c.f)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := s.DB.Query(`SELECT id FROM events WHERE `+c.col+`=? ORDER BY ts DESC, id DESC LIMIT 50`, c.id)
		if err != nil {
			t.Fatal(err)
		}
		var want []int64
		for rows.Next() {
			var id int64
			_ = rows.Scan(&id)
			want = append(want, id)
		}
		rows.Close()
		if len(evs) != len(want) || len(want) != 50 {
			t.Fatalf("%s: got %d events, want %d", c.col, len(evs), len(want))
		}
		for i := range want {
			if evs[i].ID != want[i] {
				t.Fatalf("%s: event %d is %d, want %d", c.col, i, evs[i].ID, want[i])
			}
		}
	}
}
