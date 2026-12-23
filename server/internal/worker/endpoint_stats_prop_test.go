package worker

import (
	"context"
	"flag"
	"fmt"
	"strconv"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// fewChecks lowers rapid's check count for a property that writes many
// events, unless -rapid.checks was given.
func fewChecks(t *testing.T, n int) {
	f := flag.Lookup("rapid.checks")
	if f == nil || f.Value.String() != f.DefValue {
		return
	}
	_ = f.Value.Set(strconv.Itoa(n))
	t.Cleanup(func() { _ = f.Value.Set(f.DefValue) })
}

// foldable is whether a fold counts an event: an answer the provider gave
// (proxy) or a call it never answered (an error with no status), on a
// service that exists.
func foldable(kind string, status int, detail string, live bool) bool {
	if !live {
		return false
	}
	switch kind {
	case "proxy":
		_, _, ok := store.ParseProxyDetail(detail)
		return ok
	case "error":
		_, _, ok := store.ParseTransportFailure(detail)
		return ok && status == 0
	}
	return false
}

func statSums(t *rapid.T, st *store.Store) int64 {
	var n int64
	if err := st.DB.QueryRow(`SELECT COALESCE(SUM(calls),0) FROM endpoint_stats`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func statCursor(t *rapid.T, st *store.Store) int64 {
	v, _, err := st.LookupMeta(context.Background(), "endpoint_stats_cursor")
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.ParseInt(v, 10, 64)
	return n
}

// TestPropEndpointStatsFoldOnce: through interleaved event writes (answers,
// unanswered calls, other kinds, services that are gone), folds of any
// batch size, folds whose write fails, and prunes of folded events, every
// foldable event at or below the cursor is counted exactly once, nothing
// past it is counted, and the cursor only moves forward.
func TestPropEndpointStatsFoldOnce(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	var svcs []int64
	for _, slug := range []string{"one", "two"} {
		sv, err := st.CreateService(ctx, &store.Service{Slug: slug, Name: slug, Provider: "generic", BaseURL: "https://x.example",
			AuthType: "bearer", Strategy: "round_robin", MaxAttempts: 1})
		if err != nil {
			t.Fatal(err)
		}
		svcs = append(svcs, sv.ID)
	}
	live := map[int64]bool{svcs[0]: true, svcs[1]: true}
	tmpl := func(sid int64, method, path string) string {
		if !live[sid] {
			return ""
		}
		return path
	}
	for _, q := range []string{
		`CREATE TABLE prop_fail_fold(on_ INTEGER NOT NULL)`,
		`INSERT INTO prop_fail_fold(on_) VALUES(0)`,
		`CREATE TRIGGER prop_fail_fold BEFORE UPDATE ON meta WHEN NEW.k='endpoint_stats_cursor' AND (SELECT on_ FROM prop_fail_fold)=1
			BEGIN SELECT RAISE(ABORT, 'disk full'); END`,
	} {
		if _, err := st.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	// The first fold sets the cursor.
	if _, err := st.FoldEndpointStats(ctx, tmpl, 0, 0); err != nil {
		t.Fatal(err)
	}
	details := []string{"GET /v1/a", "POST /v1/b?x=1", "get /v1/a", "GET", "", "upstream: GET /v1/a: dial tcp: refused",
		"upstream: GET /v1/a: context canceled", "MCP search: timeout", "upstream: FETCH x: boom"}
	rapid.Check(t, func(t *rapid.T) {
		if _, err := st.DB.Exec(`UPDATE prop_fail_fold SET on_=0`); err != nil {
			t.Fatal(err)
		}
		base, sum0 := statCursor(t, st), statSums(t, st)
		counted := map[int64]bool{} // event id -> foldable, this check's events
		cursor := base
		for range rapid.IntRange(1, 20).Draw(t, "steps") {
			switch rapid.IntRange(0, 4).Draw(t, "op") {
			case 0, 1: // events are written
				for range rapid.IntRange(1, 6).Draw(t, "events") {
					kind := rapid.SampledFrom([]string{"proxy", "proxy", "error", "key_cooling", "lease"}).Draw(t, "kind")
					sid := rapid.SampledFrom([]int64{svcs[0], svcs[1], 9999, 0}).Draw(t, "service")
					status := rapid.SampledFrom([]int{0, 200, 404, 429, 500}).Draw(t, "status")
					detail := rapid.SampledFrom(details).Draw(t, "detail")
					var sidArg any
					if sid != 0 {
						sidArg = sid
					}
					res, err := st.DB.Exec(`INSERT INTO events(ts,kind,service_id,status_code,latency_ms,detail) VALUES(?,?,?,?,?,?)`,
						time.Now().Unix(), kind, sidArg, status, 50, detail)
					if err != nil {
						t.Fatal(err)
					}
					id, _ := res.LastInsertId()
					counted[id] = foldable(kind, status, detail, live[sid])
				}
			case 2: // a fold
				fail := rapid.IntRange(0, 3).Draw(t, "fail") == 0
				if fail {
					_, _ = st.DB.Exec(`UPDATE prop_fail_fold SET on_=1`)
				}
				_, _ = st.FoldEndpointStats(ctx, tmpl, rapid.IntRange(1, 5).Draw(t, "size"), rapid.IntRange(1, 3).Draw(t, "batches"))
				if fail {
					_, _ = st.DB.Exec(`UPDATE prop_fail_fold SET on_=0`)
				}
			case 3: // folded events are pruned
				if _, err := st.DB.Exec(`DELETE FROM events WHERE id<=? AND id>?`, statCursor(t, st)-rapid.Int64Range(0, 3).Draw(t, "keep"), base); err != nil {
					t.Fatal(err)
				}
			case 4: // the worker restarts: nothing in memory
			}
			now := statCursor(t, st)
			if now < cursor {
				t.Fatalf("the cursor moved back from %d to %d", cursor, now)
			}
			cursor = now
			var want int64
			for id, ok := range counted {
				if ok && id <= cursor {
					want++
				}
			}
			if got := statSums(t, st) - sum0; got != want {
				t.Fatalf("cursor %d: %d calls counted, want %d", cursor, got, want)
			}
		}
		// Catch up, so the next check starts with nothing pending.
		if _, err := st.FoldEndpointStats(ctx, tmpl, 0, 0); err != nil {
			t.Fatal(err)
		}
	})
}

// TestPropGenericTemplatesCapped: however many distinct uncovered paths a
// service's calls use, over however many folds, it keeps rows for at most
// maxGenericTemplates templates plus the shared /{other} row.
func TestPropGenericTemplatesCapped(t *testing.T) {
	fewChecks(t, 8)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	w := &Worker{Store: st}
	seq := 0
	rapid.Check(t, func(t *rapid.T) {
		seq++
		sv, err := st.CreateService(ctx, &store.Service{Slug: fmt.Sprintf("cap%d", seq), Name: "Cap", Provider: "generic", BaseURL: "https://x.example",
			AuthType: "bearer", Strategy: "round_robin", MaxAttempts: 1})
		if err != nil {
			t.Fatal(err)
		}
		w.FoldEndpointStats(ctx)
		path := 0
		for range rapid.IntRange(1, 3).Draw(t, "folds") {
			n := rapid.SampledFrom([]int{1, 60, 140, 201}).Draw(t, "paths")
			tx, err := st.DB.Begin()
			if err != nil {
				t.Fatal(err)
			}
			for range n {
				path++
				detail := fmt.Sprintf("GET /v1/%s/x", rapid.SampledFrom([]string{"a", "b"}).Draw(t, "prefix")+strconv.Itoa(path%7)+"z"+strconv.Itoa(path))
				if rapid.IntRange(0, 9).Draw(t, "again") == 0 {
					detail = "GET /v1/a1z1/x"
				}
				if _, err := tx.Exec(`INSERT INTO events(ts,kind,service_id,status_code,latency_ms,detail) VALUES(?,?,?,?,?,?)`,
					time.Now().Unix(), "proxy", sv.ID, 200, 40, detail); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			w.FoldEndpointStats(ctx)
			var generic int
			if err := st.DB.QueryRow(`SELECT COUNT(DISTINCT method||' '||path) FROM endpoint_stats WHERE service_id=? AND path<>?`,
				sv.ID, otherTemplate).Scan(&generic); err != nil {
				t.Fatal(err)
			}
			if generic > maxGenericTemplates {
				t.Fatalf("service %d keeps %d generic templates", sv.ID, generic)
			}
		}
	})
}
