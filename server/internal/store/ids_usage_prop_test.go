package store

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// App, service, key and app token ids only go up: whatever is created,
// deleted (the newest rows too), pruned or made at once by concurrent
// writers, a new row never takes an id one of its kind already had, so a
// stale reference can never point at someone else's row.
func TestPropIDsNeverReusedByUsage(t *testing.T) {
	tmpl := templateDir(t)
	rapid.Check(t, firstChecks(30, func(rt *rapid.T) {
		s, err := Open(freshCopy(t, rt, tmpl))
		if err != nil {
			rt.Fatal(err)
		}
		defer s.Close()
		ctx := context.Background()
		issued := map[string]int64{}
		live := map[string][]int64{}
		n := 0
		fresh := func(kind string, id int64) {
			if id <= issued[kind] {
				rt.Fatalf("a new %s got id %d, ids up to %d were handed out already", kind, id, issued[kind])
			}
			issued[kind] = id
			live[kind] = append(live[kind], id)
		}
		drop := func(kind string, i int) {
			live[kind] = append(live[kind][:i], live[kind][i+1:]...)
		}
		newService := func() int64 {
			n++
			sv, err := s.CreateService(ctx, &Service{Slug: fmt.Sprintf("svc%d", n), Name: "Svc", Provider: "generic", BaseURL: "https://x.example",
				AuthType: "header", AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 60, MaxAttempts: 3})
			if err != nil {
				rt.Fatal(err)
			}
			return sv.ID
		}
		newApp := func() int64 {
			n++
			a, err := s.CreateApp(ctx, &App{Name: fmt.Sprintf("app%d", n), Mode: "both", Active: true, TokenPrefix: "acn_x"}, fmt.Sprintf("hash-app-%d", n))
			if err != nil {
				rt.Fatal(err)
			}
			return a.ID
		}
		rt.Repeat(map[string]func(*rapid.T){
			"create service": func(rt *rapid.T) { fresh("service", newService()) },
			"create app": func(rt *rapid.T) {
				id := newApp()
				fresh("app", id)
				// The app's first token is an app token too.
				var tok int64
				if err := s.DB.QueryRow(`SELECT MAX(id) FROM app_tokens WHERE app_id=?`, id).Scan(&tok); err != nil {
					rt.Fatal(err)
				}
				fresh("token", tok)
			},
			"create key": func(rt *rapid.T) {
				if len(live["service"]) == 0 {
					rt.Skip("no service")
				}
				n++
				fp := fmt.Sprintf("fp-%d", n)
				ks, _, err := s.CreateKeys(ctx, []NewKey{{ServiceID: rapid.SampledFrom(live["service"]).Draw(rt, "service"), Label: fp, SecretEnc: []byte("x"), SecretFP: fp,
					Hidden: rapid.Bool().Draw(rt, "hidden")}})
				if err != nil {
					rt.Fatal(err)
				}
				fresh("key", ks[0].ID)
			},
			"create token": func(rt *rapid.T) {
				if len(live["app"]) == 0 {
					rt.Skip("no app")
				}
				n++
				tk, err := s.CreateAppToken(ctx, rapid.SampledFrom(live["app"]).Draw(rt, "app"), "t", "acn_y", fmt.Sprintf("hash-tok-%d", n), 0, nil)
				if err != nil {
					rt.Fatal(err)
				}
				fresh("token", tk.ID)
			},
			"concurrent apps": func(rt *rapid.T) {
				k := rapid.IntRange(2, 4).Draw(rt, "writers")
				ids := make(chan int64, k)
				errs := make(chan error, k)
				n++
				batch := n
				for i := range k {
					go func() {
						a, err := s.CreateApp(ctx, &App{Name: fmt.Sprintf("par%d-%d", batch, i), Mode: "both", Active: true, TokenPrefix: "acn_p"}, fmt.Sprintf("hash-par-%d-%d", batch, i))
						if err != nil {
							errs <- err
							return
						}
						ids <- a.ID
					}()
				}
				var got []int64
				for range k {
					select {
					case id := <-ids:
						got = append(got, id)
					case err := <-errs:
						rt.Fatal(err)
					}
				}
				seen := map[int64]bool{}
				for _, id := range got {
					if seen[id] || id <= issued["app"] {
						rt.Fatalf("concurrent creators got ids %v, ids up to %d were handed out already", got, issued["app"])
					}
					seen[id] = true
				}
				for _, id := range got {
					if id > issued["app"] {
						issued["app"] = id
					}
					live["app"] = append(live["app"], id)
				}
			},
			"delete newest": func(rt *rapid.T) {
				kind := rapid.SampledFrom([]string{"service", "app", "key"}).Draw(rt, "kind")
				if len(live[kind]) == 0 {
					rt.Skip("none")
				}
				i := len(live[kind]) - 1
				if !rapid.Bool().Draw(rt, "newest") {
					i = rapid.IntRange(0, i).Draw(rt, "i")
				}
				id := live[kind][i]
				var err error
				switch kind {
				case "service":
					err = s.DeleteService(ctx, id)
					// Its keys go with it.
					defer func() {
						var keys []int64
						for _, k := range live["key"] {
							var one int
							if s.DB.QueryRow(`SELECT 1 FROM keys WHERE id=?`, k).Scan(&one) == nil {
								keys = append(keys, k)
							}
						}
						live["key"] = keys
					}()
				case "app":
					err = s.DeleteApp(ctx, id)
				case "key":
					err = s.DeleteKey(ctx, id)
				}
				if err != nil {
					rt.Fatal(err)
				}
				drop(kind, i)
			},
			"prune": func(rt *rapid.T) {
				if err := s.Prune(ctx, time.Nanosecond); err != nil {
					rt.Fatal(err)
				}
			},
		})
	}))
}

func TestPropUsageLedgerOnlyGrows(t *testing.T) {
	tmpl := templateDir(t)
	rapid.Check(t, firstChecks(30, func(rt *rapid.T) {
		s, err := Open(freshCopy(t, rt, tmpl))
		if err != nil {
			rt.Fatal(err)
		}
		defer s.Close()
		ctx := context.Background()
		a, err := s.CreateApp(ctx, &App{Name: "ledger", Mode: "both", Active: true, TokenPrefix: "acn_l"}, "hash-ledger")
		if err != nil {
			rt.Fatal(err)
		}
		type row struct {
			requests, hits int64
			cost           float64
		}
		snapshot := func() map[string]row {
			rows, err := s.DB.Query(`SELECT day, requests, cache_hits, cost FROM app_usage WHERE app_id=?`, a.ID)
			if err != nil {
				rt.Fatal(err)
			}
			defer rows.Close()
			out := map[string]row{}
			for rows.Next() {
				var d string
				var r row
				if err := rows.Scan(&d, &r.requests, &r.hits, &r.cost); err != nil {
					rt.Fatal(err)
				}
				out[d] = r
			}
			return out
		}
		// Rows from earlier days, as a server that ran then left them.
		for i := range rapid.IntRange(0, 4).Draw(rt, "old days") {
			ago := rapid.SampledFrom([]int{1, 20, 40, 200, 366, 400}).Draw(rt, fmt.Sprint("ago", i))
			day := time.Now().UTC().AddDate(0, 0, -ago).Format("2006-01-02")
			if _, err := s.DB.Exec(`INSERT OR IGNORE INTO app_usage(app_id, day, requests, cost) VALUES(?,?,?,?)`, a.ID, day, 3, 0.5); err != nil {
				rt.Fatal(err)
			}
		}
		today := time.Now().UTC().Format("2006-01-02")
		trashID := ""
		rt.Repeat(map[string]func(*rapid.T){
			"record": func(rt *rapid.T) {
				if trashID != "" {
					rt.Skip("the app is in the trash")
				}
				cost := rapid.SampledFrom([]float64{0, 0.001, 0.25, 1}).Draw(rt, "cost")
				hit := rapid.Bool().Draw(rt, "cache hit")
				before := snapshot()
				if err := s.RecordAppUsage(ctx, a.ID, cost, hit); err != nil {
					rt.Fatal(err)
				}
				after := snapshot()
				b, g := before[today], after[today]
				// A cache hit is no request and costs nothing; it is
				// counted as a hit.
				want := row{requests: b.requests + 1, hits: b.hits, cost: b.cost + cost}
				if hit {
					want = row{requests: b.requests, hits: b.hits + 1, cost: b.cost}
				}
				if g.requests != want.requests || g.hits != want.hits || g.cost < want.cost-1e-9 || g.cost > want.cost+1e-9 {
					rt.Fatalf("today %+v -> %+v after a call of %v (hit %v)", b, g, cost, hit)
				}
				for d, r := range before {
					if d != today && after[d] != r {
						rt.Fatalf("recording today changed %s: %+v -> %+v", d, r, after[d])
					}
				}
			},
			"prune": func(rt *rapid.T) {
				before := snapshot()
				if err := s.Prune(ctx, time.Duration(rapid.IntRange(1, 400).Draw(rt, "retention days"))*24*time.Hour); err != nil {
					rt.Fatal(err)
				}
				after := snapshot()
				month := time.Now().UTC().Format("2006-01")
				keep := time.Now().UTC().AddDate(0, 0, -367).Format("2006-01-02")
				for d, r := range before {
					if (d[:7] == month || d >= keep) && after[d] != r {
						rt.Fatalf("a prune changed the kept row %s: %+v -> %+v", d, r, after[d])
					}
				}
			},
			"trash and restore": func(rt *rapid.T) {
				before := snapshot()
				if trashID == "" {
					it, err := s.TrashAppByID(ctx, a.ID, nil)
					if err != nil {
						rt.Fatal(err)
					}
					trashID = it.ID
				} else {
					if _, err := s.RestoreTrash(ctx, trashID); err != nil {
						rt.Fatal(err)
					}
					trashID = ""
				}
				after := snapshot()
				for d, r := range before {
					if after[d] != r {
						rt.Fatalf("the trash changed the usage row %s: %+v -> %+v", d, r, after[d])
					}
				}
			},
		})
	}))
}

// firstChecks runs prop in full for the first n of rapid's checks and
// skips the rest, so a property that opens a database per check stays
// fast. Once a check fails every later one runs, so rapid can shrink it.
func firstChecks(n int, prop func(*rapid.T)) func(*rapid.T) {
	var runs atomic.Int32
	var failed atomic.Bool
	return func(t *rapid.T) {
		if !failed.Load() && runs.Add(1) > int32(n) {
			return
		}
		defer func() {
			if t.Failed() {
				failed.Store(true)
			}
		}()
		prop(t)
	}
}
