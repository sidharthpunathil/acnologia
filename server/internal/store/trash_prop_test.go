package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// TestPropTrashInvisibleAndRestorable: in any sequence of creating,
// trashing, restoring and purging keys, services and apps (with token
// rotations and app deletes between), a trashed key, service or app never
// shows to the serving and listing reads, its fingerprint or slug carries
// exactly one trash mark, and a restore either brings back exactly the
// original or fails with ErrRestoreConflict or ErrRestoreBlocked and
// changes nothing. An app token resolves to its app only while the app
// exists and is out of the trash, and shows revoked once rotated away.
func TestPropTrashInvisibleAndRestorable(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if _, err := s.DB.Exec(`INSERT INTO providers(slug,name,spec,created_at,updated_at) VALUES('custom','Custom','{}',0,0)`); err != nil {
		t.Fatal(err)
	}
	n := 0
	rapid.Check(t, func(rt *rapid.T) {
		if _, err := s.DB.Exec(`DELETE FROM trash; DELETE FROM keys; DELETE FROM services; DELETE FROM apps`); err != nil {
			rt.Fatal(err)
		}
		type msvc struct {
			slug  string
			trash string // its trash item, "" when live
		}
		type mkey struct {
			service int64
			fp      string
			trash   string // the trash item that holds it: its own or its service's
		}
		type mapp struct {
			trash  string
			tokens map[string]bool // hash -> still valid
		}
		type mitem struct {
			kind   string
			target int64
		}
		svcs := map[int64]*msvc{}
		keys := map[int64]*mkey{}
		apps := map[int64]*mapp{}
		items := map[string]mitem{}
		ids := func(m any) []int64 {
			var out []int64
			switch x := m.(type) {
			case map[int64]*msvc:
				for id := range x {
					out = append(out, id)
				}
			case map[int64]*mkey:
				for id := range x {
					out = append(out, id)
				}
			case map[int64]*mapp:
				for id := range x {
					out = append(out, id)
				}
			}
			slices.Sort(out)
			return out
		}
		rows := func() string {
			var b strings.Builder
			for _, q := range []string{`SELECT id, secret_fp, COALESCE(deleted_at,0) FROM keys ORDER BY id`, `SELECT id, slug, COALESCE(deleted_at,0) FROM services ORDER BY id`,
				`SELECT id, '', COALESCE(deleted_at,0) FROM apps ORDER BY id`, `SELECT 0, id, 0 FROM trash ORDER BY id`} {
				r, err := s.DB.Query(q)
				if err != nil {
					rt.Fatal(err)
				}
				for r.Next() {
					var id, del int64
					var v string
					_ = r.Scan(&id, &v, &del)
					fmt.Fprintf(&b, "%d %s %v;", id, v, del > 0)
				}
				r.Close()
			}
			return b.String()
		}
		actions := map[string]func(*rapid.T){
			"create service": func(rt *rapid.T) {
				slug := rapid.SampledFrom([]string{"s1", "s2", "s3"}).Draw(rt, "slug")
				sv, err := s.CreateService(ctx, &Service{Slug: slug, Name: slug, Provider: "custom", BaseURL: "http://127.0.0.1:1",
					AuthType: "bearer", AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 1, MaxAttempts: 1})
				if err != nil {
					return // the slug is taken by a live service
				}
				svcs[sv.ID] = &msvc{slug: slug}
			},
			"create key": func(rt *rapid.T) {
				var live []int64
				for _, id := range ids(svcs) {
					if svcs[id].trash == "" {
						live = append(live, id)
					}
				}
				if len(live) == 0 {
					return
				}
				sid := rapid.SampledFrom(live).Draw(rt, "service")
				fp := rapid.SampledFrom([]string{"fa", "fb", "fc"}).Draw(rt, "fp")
				k, err := s.CreateKey(ctx, NewKey{ServiceID: sid, Label: fp, SecretEnc: []byte(fp), SecretFP: fp, Tier: "primary", Weight: 1})
				if errors.Is(err, ErrDuplicate) {
					return
				}
				if err != nil {
					rt.Fatal(err)
				}
				keys[k.ID] = &mkey{service: sid, fp: fp}
			},
			"create app": func(rt *rapid.T) {
				n++
				h := fmt.Sprint("tok-", n)
				a, _, err := s.CreateAppWithToken(ctx, &App{Name: "a", Mode: "both", Active: true}, "Default", "p", h, 0)
				if err != nil {
					rt.Fatal(err)
				}
				apps[a.ID] = &mapp{tokens: map[string]bool{h: true}}
			},
			"rotate or delete app": func(rt *rapid.T) {
				var live []int64
				for _, id := range ids(apps) {
					if apps[id].trash == "" {
						live = append(live, id)
					}
				}
				if len(live) == 0 {
					return
				}
				id := rapid.SampledFrom(live).Draw(rt, "app")
				if rapid.Bool().Draw(rt, "delete") {
					if err := s.DeleteApp(ctx, id); err != nil {
						rt.Fatal(err)
					}
					delete(apps, id)
					return
				}
				n++
				h := fmt.Sprint("tok-", n)
				if _, err := s.RotateAppToken(ctx, id, "r", "p", h, 0, false); err != nil {
					rt.Fatal(err)
				}
				for old := range apps[id].tokens {
					apps[id].tokens[old] = false
				}
				apps[id].tokens[h] = true
			},
			"trash": func(rt *rapid.T) {
				var it *TrashItem
				var err error
				switch rapid.IntRange(0, 2).Draw(rt, "kind") {
				case 0:
					var live []int64
					for _, id := range ids(keys) {
						if keys[id].trash == "" {
							live = append(live, id)
						}
					}
					if len(live) == 0 {
						return
					}
					id := rapid.SampledFrom(live).Draw(rt, "key")
					if it, err = s.TrashKeyByID(ctx, id, nil); err != nil {
						rt.Fatal(err)
					}
					keys[id].trash = it.ID
				case 1:
					var live []int64
					for _, id := range ids(svcs) {
						if svcs[id].trash == "" {
							live = append(live, id)
						}
					}
					if len(live) == 0 {
						return
					}
					id := rapid.SampledFrom(live).Draw(rt, "service")
					if it, err = s.TrashServiceByID(ctx, id, nil); err != nil {
						rt.Fatal(err)
					}
					svcs[id].trash = it.ID
					for _, k := range keys {
						if k.service == id && k.trash == "" {
							k.trash = it.ID
						}
					}
				case 2:
					var live []int64
					for _, id := range ids(apps) {
						if apps[id].trash == "" {
							live = append(live, id)
						}
					}
					if len(live) == 0 {
						return
					}
					id := rapid.SampledFrom(live).Draw(rt, "app")
					if it, err = s.TrashAppByID(ctx, id, nil); err != nil {
						rt.Fatal(err)
					}
					apps[id].trash = it.ID
				}
				items[it.ID] = mitem{it.Kind, it.TargetID}
			},
			"restore or purge": func(rt *rapid.T) {
				var tids []string
				for id := range items {
					tids = append(tids, id)
				}
				if len(tids) == 0 {
					return
				}
				slices.Sort(tids)
				tid := rapid.SampledFrom(tids).Draw(rt, "item")
				it := items[tid]
				if rapid.Bool().Draw(rt, "purge") {
					if _, err := s.PurgeTrash(ctx, tid); err != nil {
						rt.Fatal(err)
					}
					delete(items, tid)
					switch it.kind {
					case TrashKey:
						delete(keys, it.target)
					case TrashApp:
						delete(apps, it.target)
					case TrashService:
						delete(svcs, it.target)
						for kid, k := range keys {
							if k.service == it.target {
								if k.trash != tid {
									delete(items, k.trash)
								}
								delete(keys, kid)
							}
						}
					}
					return
				}
				// What the restore should do.
				var wantErr error
				switch it.kind {
				case TrashKey:
					k := keys[it.target]
					if svcs[k.service].trash != "" {
						wantErr = ErrRestoreBlocked
					}
					for _, o := range keys {
						if o != k && o.service == k.service && o.fp == k.fp && o.trash == "" {
							wantErr = ErrRestoreConflict
						}
					}
				case TrashService:
					for id, o := range svcs {
						if id != it.target && o.trash == "" && o.slug == svcs[it.target].slug {
							wantErr = ErrRestoreConflict
						}
					}
				}
				before := rows()
				_, err := s.RestoreTrash(ctx, tid)
				if wantErr != nil {
					if !errors.Is(err, wantErr) {
						rt.Fatalf("restore of %s %d: %v, want %v", it.kind, it.target, err, wantErr)
					}
					if after := rows(); after != before {
						rt.Fatalf("a refused restore changed the database:\n%s\n%s", before, after)
					}
					return
				}
				if err != nil {
					rt.Fatalf("restore of %s %d: %v", it.kind, it.target, err)
				}
				delete(items, tid)
				switch it.kind {
				case TrashKey:
					keys[it.target].trash = ""
				case TrashApp:
					apps[it.target].trash = ""
				case TrashService:
					svcs[it.target].trash = ""
					for _, k := range keys {
						if k.trash == tid {
							k.trash = ""
						}
					}
				}
			},
			"": func(rt *rapid.T) {
				listed := map[int64]bool{}
				ls, err := s.ListServices(ctx)
				if err != nil {
					rt.Fatal(err)
				}
				for _, sv := range ls {
					listed[sv.ID] = true
				}
				for id, sv := range svcs {
					var slug string
					if err := s.DB.QueryRow(`SELECT slug FROM services WHERE id=?`, id).Scan(&slug); err != nil {
						rt.Fatal(err)
					}
					if sv.trash == "" {
						if !listed[id] || slug != sv.slug {
							rt.Fatalf("live service %d: listed %v, slug %q want %q", id, listed[id], slug, sv.slug)
						}
						continue
					}
					if listed[id] || slug != ".trash."+sv.trash {
						rt.Fatalf("trashed service %d: listed %v, slug %q", id, listed[id], slug)
					}
					if g, err := s.GetServiceBySlug(ctx, sv.slug); err == nil && g.ID == id {
						rt.Fatalf("trashed service %d found by its slug", id)
					}
				}
				for _, sid := range ids(svcs) {
					all, err := s.ListKeys(ctx, sid, true)
					if err != nil {
						rt.Fatal(err)
					}
					cand, err := s.CandidateKeys(ctx, sid)
					if err != nil {
						rt.Fatal(err)
					}
					shown := map[int64]bool{}
					for _, k := range append(all, cand...) {
						shown[k.ID] = true
					}
					for kid, k := range keys {
						if k.service != sid {
							continue
						}
						var fp string
						if err := s.DB.QueryRow(`SELECT secret_fp FROM keys WHERE id=?`, kid).Scan(&fp); err != nil {
							rt.Fatal(err)
						}
						if k.trash != "" {
							if shown[kid] || fp != fpPrefix(k.trash)+k.fp {
								rt.Fatalf("trashed key %d: shown %v, fingerprint %q", kid, shown[kid], fp)
							}
						} else if fp != k.fp || !slices.ContainsFunc(all, func(x *Key) bool { return x.ID == kid }) {
							rt.Fatalf("live key %d: fingerprint %q want %q", kid, fp, k.fp)
						}
					}
				}
				la, err := s.ListApps(ctx)
				if err != nil {
					rt.Fatal(err)
				}
				live := 0
				for id, a := range apps {
					if a.trash == "" {
						live++
					} else if slices.ContainsFunc(la, func(x *App) bool { return x.ID == id }) {
						rt.Fatalf("trashed app %d listed", id)
					}
					for h, valid := range a.tokens {
						// A revoked token still resolves, marked revoked: the
						// caller refuses it.
						got, tok, err := s.AppByToken(ctx, h)
						if ok := err == nil && got.ID == id; ok != (a.trash == "") || ok && (tok.RevokedAt == nil) != valid {
							rt.Fatalf("token %s of app %d (trashed %v, valid %v) resolves: %v %+v", h, id, a.trash != "", valid, err, tok)
						}
					}
				}
				if len(la) != live {
					rt.Fatalf("%d apps listed, want %d", len(la), live)
				}
			},
		}
		check := actions[""]
		delete(actions, "")
		names := make([]string, 0, len(actions))
		for name := range actions {
			names = append(names, name)
		}
		slices.Sort(names)
		for range rapid.IntRange(1, 40).Draw(rt, "steps") {
			actions[rapid.SampledFrom(names).Draw(rt, "action")](rt)
			check(rt)
		}
	})
}
