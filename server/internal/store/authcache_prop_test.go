package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// Property tests for the read caches (authcache.go): after any write, by
// any path, every cached read returns exactly what the database holds.

// uncachedAppByToken, uncachedAdmission and uncachedService read past the
// caches.
func uncachedAppByToken(s *Store, hash string) (*App, *AppToken, error) {
	r, _, err := s.readAppByToken(context.Background(), hash)
	return r.a, r.t, err
}

func uncachedService(s *Store, col string, v any) (*Service, error) {
	return scanService(s.r.QueryRowContext(context.Background(), `SELECT `+serviceCols+` FROM services WHERE `+col+`=? AND deleted_at IS NULL`, v))
}

type cacheFixture struct {
	s      *Store
	apps   []int64
	tokens map[string]int64 // hash -> app id
	tokIDs []int64
	svcs   []*Service
	links  []int64
	users  []int64
}

func newCacheFixture(t *testing.T) *cacheFixture {
	s := openTest(t)
	ctx := context.Background()
	f := &cacheFixture{s: s, tokens: map[string]int64{}}
	for i := range 2 {
		u, err := s.CreateUser(ctx, fmt.Sprintf("u%d@example.com", i), "U", "x", RoleAdmin)
		if err != nil {
			t.Fatal(err)
		}
		f.users = append(f.users, u.ID)
	}
	for i := range 3 {
		a, err := s.CreateApp(ctx, &App{Name: fmt.Sprint("app", i), Mode: "both", Active: true, TokenPrefix: "acn_x"}, fmt.Sprint("h", i, "-0"))
		if err != nil {
			t.Fatal(err)
		}
		f.apps = append(f.apps, a.ID)
		f.tokens[fmt.Sprint("h", i, "-0")] = a.ID
		future := time.Now().Add(time.Hour)
		tok, err := s.CreateAppToken(ctx, a.ID, "second", "p", fmt.Sprint("h", i, "-1"), f.users[i%2], &future)
		if err != nil {
			t.Fatal(err)
		}
		f.tokens[fmt.Sprint("h", i, "-1")] = a.ID
		f.tokIDs = append(f.tokIDs, tok.ID)
	}
	for i := range 2 {
		l, err := s.CreatePeerLink(ctx, &PeerLink{PeerID: fmt.Sprint("acn_srv_", i), PeerName: fmt.Sprint("peer", i), PeerURL: "https://o.example",
			PeerPublicKey: "k", RemoteShareID: fmt.Sprint("shr_", i), Status: "active", Prefix: "o", Mode: ShareModeProxy}, 0)
		if err != nil {
			t.Fatal(err)
		}
		f.links = append(f.links, l.ID)
	}
	for i := range 3 {
		sv, err := s.CreateService(ctx, &Service{Slug: fmt.Sprint("svc", i), Name: "S", Provider: "generic", BaseURL: "https://x.example",
			AuthType: "header", AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 1, MaxAttempts: 1})
		if err != nil {
			t.Fatal(err)
		}
		f.svcs = append(f.svcs, sv)
	}
	if err := s.SetServicePeer(ctx, f.svcs[2].ID, f.links[0], "remote"); err != nil {
		t.Fatal(err)
	}
	return f
}

// check reads everything through the caches twice (a fill, then a hit) and
// fails when either differs from the database.
func (f *cacheFixture) check(t interface {
	Fatalf(string, ...any)
}, step string) {
	ctx := context.Background()
	for range 2 {
		for h := range f.tokens {
			ga, gt, gerr := f.s.AppByToken(ctx, h)
			wa, wt, werr := uncachedAppByToken(f.s, h)
			if !sameErr(gerr, werr) || !reflect.DeepEqual(ga, wa) || !reflect.DeepEqual(gt, wt) {
				t.Fatalf("%s: token %s cached %+v %+v %v, stored %+v %+v %v", step, h, ga, gt, gerr, wa, wt, werr)
			}
			if wa != nil {
				gin, gerr := f.s.GetAdmissionLimits(ctx, wa.ID, wt.ID)
				win, werr := f.s.readAdmissionLimits(ctx, wa.ID, wt.ID)
				if !sameErr(gerr, werr) || !reflect.DeepEqual(gin, win) {
					t.Fatalf("%s: admission of %s cached %+v %v, stored %+v %v", step, h, gin, gerr, win, werr)
				}
			}
		}
		for _, sv := range f.svcs {
			for _, by := range []struct {
				col string
				v   any
				get func() (*Service, error)
			}{
				{"id", sv.ID, func() (*Service, error) { return f.s.GetService(ctx, sv.ID) }},
				{"slug", sv.Slug, func() (*Service, error) { return f.s.GetServiceBySlug(ctx, sv.Slug) }},
			} {
				got, gerr := by.get()
				want, werr := uncachedService(f.s, by.col, by.v)
				if !sameErr(gerr, werr) || !reflect.DeepEqual(got, want) {
					t.Fatalf("%s: service by %s %v cached %+v %v, stored %+v %v", step, by.col, by.v, got, gerr, want, werr)
				}
			}
		}
	}
}

// sameErr reports whether two reads failed alike: both not, or both with
// the same message.
func sameErr(a, b error) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return errors.Is(a, b) || a.Error() == b.Error()
}

// watchedColumns are the columns of the watched tables, for raw writes.
func watchedColumns(t *testing.T, s *Store) map[string][]string {
	out := map[string][]string{}
	for table := range watchedTables {
		rows, err := s.DB.Query(`SELECT name FROM pragma_table_info(?)`, table)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var c string
			if err := rows.Scan(&c); err != nil {
				t.Fatal(err)
			}
			if c != "id" {
				out[table] = append(out[table], c)
			}
		}
		rows.Close()
	}
	return out
}

// TestPropReadCachesNeverStale: whatever is written, through the store's
// own methods or as raw SQL on the writer (a statement, a transaction, a
// statement that returns rows, a group commit job, a rolled back
// transaction, a cascading delete), the next cached read of every token,
// admission limit and service equals the stored row. A revoked token, a
// disabled or trashed app and a changed service are therefore refused or
// seen on the very next request.
func TestPropReadCachesNeverStale(t *testing.T) {
	f := newCacheFixture(t)
	s := f.s
	ctx := context.Background()
	cols := watchedColumns(t, s)
	tables := []string{"apps", "app_tokens", "users", "services", "peer_links"}
	f.check(t, "start")
	rapid.Check(t, func(rt *rapid.T) {
		app := rapid.SampledFrom(f.apps).Draw(rt, "app")
		tok := rapid.SampledFrom(f.tokIDs).Draw(rt, "token")
		sv := rapid.SampledFrom(f.svcs).Draw(rt, "service")
		on := rapid.Bool().Draw(rt, "on")
		n := rapid.Int64Range(0, 50).Draw(rt, "n")
		var step string
		switch op := rapid.IntRange(0, 21).Draw(rt, "op"); op {
		case 0:
			step = "revoke token"
			_ = s.RevokeAppToken(ctx, app, tok)
		case 1:
			step = "revoke other tokens"
			_, _ = s.RevokeOtherAppTokens(ctx, app, tok)
		case 2:
			step = "enable or disable app"
			_ = s.PatchApp(ctx, app, AppPatch{Active: &on})
		case 3:
			step = "allowed services"
			allowed := []string{"svc0"}
			if on {
				allowed = nil
			}
			_ = s.PatchApp(ctx, app, AppPatch{AllowedServices: &allowed})
		case 4:
			step = "app limits"
			_ = s.SetAppLimits(ctx, app, AppLimits{DailyRequests: &n})
		case 5:
			step = "token limits"
			_ = s.SetAppTokenLimits(ctx, app, tok, AppLimits{MonthlyRequests: &n})
		case 6:
			step = "pinned tags"
			_ = s.SetAppTokenPinnedTags(ctx, app, tok, map[string]string{"team": fmt.Sprint(n)})
		case 7:
			step = "token default limits and tag budgets"
			_ = s.SetTokenDefaultLimits(ctx, app, AppLimits{DailyRequests: &n})
			_ = s.SetTagBudgets(ctx, app, []TagBudget{{Key: "team", AppLimits: AppLimits{DailyRequests: &n}}})
		case 8:
			step = "trash and restore app"
			if it, err := s.TrashAppByID(ctx, app, nil); err == nil && on {
				f.check(rt, step+" (trashed)")
				_, _ = s.RestoreTrash(ctx, it.ID)
			}
		case 9:
			step = "touch token"
			s.TouchAppToken(ctx, app, tok)
		case 10:
			step = "rename user"
			name := fmt.Sprint("n", n)
			_ = s.UpdateUser(ctx, rapid.SampledFrom(f.users).Draw(rt, "user"), UserPatch{Name: &name})
		case 11:
			step = "update service"
			c := *sv
			c.BaseURL = fmt.Sprintf("https://x%d.example", n)
			c.MaxConcurrency = int(n)
			_ = s.UpdateService(ctx, &c)
		case 12:
			step = "service rotation and trust"
			_ = s.SetServiceRotation(ctx, sv.ID, map[bool]string{true: "fallback", false: ""}[on])
			_, _ = s.UntrustProviderServices(ctx, "generic")
		case 13:
			step = "trash and restore service"
			if it, err := s.TrashServiceByID(ctx, sv.ID, nil); err == nil && on {
				f.check(rt, step+" (trashed)")
				_, _ = s.RestoreTrash(ctx, it.ID)
			}
		case 14:
			step = "peer link state"
			l, err := s.GetPeerLink(ctx, rapid.SampledFrom(f.links).Draw(rt, "link"))
			if err == nil {
				l.PeerName = fmt.Sprint("peer-", n)
				l.Trusted = on
				_ = s.SavePeerLinkState(ctx, l)
			}
		case 15, 16, 17, 18, 19:
			// A raw write of any column of any watched table, by each way a
			// statement reaches the writer.
			table := rapid.SampledFrom(tables).Draw(rt, "table")
			col := rapid.SampledFrom(cols[table]).Draw(rt, "column")
			val := rapid.SampledFrom([]any{nil, n, fmt.Sprint(n), `{"daily_requests":3}`, `[]`, `{bad`}).Draw(rt, "value")
			q := `UPDATE ` + table + ` SET ` + col + `=? WHERE id IN (SELECT id FROM ` + table + ` ORDER BY random() LIMIT 1)`
			step = fmt.Sprintf("raw %d: %s.%s=%v", op, table, col, val)
			switch op {
			case 15:
				_, _ = s.DB.Exec(q, val)
			case 16:
				if tx, err := s.DB.Begin(); err == nil {
					_, _ = tx.Exec(q, val)
					_ = tx.Commit()
				}
			case 17:
				if rows, err := s.DB.Query(q+` RETURNING 1`, val); err == nil {
					rows.Close()
				}
			case 18:
				_ = s.gw.write(wstmt{q, []any{val}}, wstmt{`UPDATE keys SET usage_total=usage_total+1 WHERE id=0`, nil})
			case 19:
				if tx, err := s.DB.Begin(); err == nil {
					_, _ = tx.Exec(q, val)
					// Read through the caches while the write is open but
					// not committed: what they keep must not outlive it.
					f.check(rt, step+" (open)")
					_ = tx.Rollback()
				}
			}
		case 20:
			step = "delete a user (tokens they made lose their creator)"
			_, _ = s.DB.Exec(`DELETE FROM users WHERE id=?`, rapid.SampledFrom(f.users).Draw(rt, "user"))
		case 21:
			step = "delete an app (its tokens go by cascade)"
			_ = s.DeleteApp(ctx, app)
		}
		f.check(rt, step)
	})
}

// TestReadCacheRevokeSeenByNextRead: with readers filling and hitting the
// token cache all along, a read that starts after RevokeAppToken returned
// always sees the token revoked, and one after PatchApp turned the app off
// sees it disabled.
func TestReadCacheRevokeSeenByNextRead(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	for i := range 30 {
		hash := fmt.Sprint("hash-", i)
		a, err := s.CreateApp(ctx, &App{Name: "a", Mode: "both", Active: true}, hash)
		if err != nil {
			t.Fatal(err)
		}
		_, tok, err := s.AppByToken(ctx, hash)
		if err != nil {
			t.Fatal(err)
		}
		var done atomic.Bool
		var revoked, disabled atomic.Bool
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				for !done.Load() {
					wantRevoked, wantDisabled := revoked.Load(), disabled.Load()
					a2, t2, err := s.AppByToken(ctx, hash)
					if err != nil {
						t.Error(err)
						return
					}
					if wantRevoked && t2.RevokedAt == nil {
						t.Error("a read after the revoke returned saw the token usable")
						return
					}
					if wantDisabled && a2.Active {
						t.Error("a read after the disable returned saw the app active")
						return
					}
				}
			})
		}
		time.Sleep(time.Millisecond)
		if err := s.RevokeAppToken(ctx, a.ID, tok.ID); err != nil {
			t.Fatal(err)
		}
		revoked.Store(true)
		time.Sleep(time.Millisecond)
		off := false
		if err := s.PatchApp(ctx, a.ID, AppPatch{Active: &off}); err != nil {
			t.Fatal(err)
		}
		disabled.Store(true)
		time.Sleep(time.Millisecond)
		done.Store(true)
		wg.Wait()
	}
}

// TestReadCacheTokenCountFollowsExpiry: an app's token count drops when one
// of its tokens expires, with no write; the cached app follows.
func TestReadCacheTokenCountFollowsExpiry(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	a, err := s.CreateApp(ctx, &App{Name: "a", Mode: "both", Active: true}, "h-main")
	if err != nil {
		t.Fatal(err)
	}
	soon := time.Now().Add(1100 * time.Millisecond)
	if _, err := s.CreateAppToken(ctx, a.ID, "soon", "p", "h-soon", 0, &soon); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.AppByToken(ctx, "h-main")
	if err != nil || got.TokenCount != 2 {
		t.Fatalf("before: %+v %v", got, err)
	}
	time.Sleep(time.Until(soon.Truncate(time.Second).Add(time.Second)) + 50*time.Millisecond)
	got, _, _ = s.AppByToken(ctx, "h-main")
	want, _, _ := uncachedAppByToken(s, "h-main")
	if got.TokenCount != 1 || !reflect.DeepEqual(got, want) {
		t.Fatalf("after the expiry: cached %+v, stored %+v", got, want)
	}
}

// TestReadCacheCopies: a caller changing what it was handed does not change
// what the next caller gets.
func TestReadCacheCopies(t *testing.T) {
	f := newCacheFixture(t)
	ctx := context.Background()
	a, tok, err := f.s.AppByToken(ctx, "h0-1")
	if err != nil {
		t.Fatal(err)
	}
	a.Name, a.AllowedServices, tok.PinnedTags["x"], *tok.ExpiresAt = "changed", append(a.AllowedServices, "x"), "y", time.Time{}
	sv, _ := f.s.GetServiceBySlug(ctx, "svc2")
	*sv.PeerLinkID, sv.BaseURL = 999, "https://changed.example"
	in, _ := f.s.GetAdmissionLimits(ctx, a.ID, tok.ID)
	in.TagBudgets = append(in.TagBudgets, TagBudget{Key: "x"})
	f.check(t, "after callers changed their copies")
}
