package store

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"pgregory.net/rapid"
)

// Key ids are never reused: whatever was deleted in between (one key, the
// newest, a whole service's keys, a wiped handover, a purged trash item,
// with their events and leases pruned, across a restart), every id
// CreateKeys hands out is above every id it handed out before.
func TestPropKeyIDsNeverReused(t *testing.T) {
	tmpl := templateDir(t)
	rapid.Check(t, func(rt *rapid.T) {
		dir := freshCopy(t, rt, tmpl)
		s, err := Open(dir)
		if err != nil {
			rt.Fatal(err)
		}
		defer func() { s.Close() }()
		ctx := context.Background()
		sv, err := s.CreateService(ctx, &Service{Slug: "svc", Name: "Svc", Provider: "generic", BaseURL: "https://x.example",
			AuthType: "header", AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 60, MaxAttempts: 3})
		if err != nil {
			rt.Fatal(err)
		}
		var live, trashed []int64
		trashOf := map[int64]string{}
		var issued int64
		n := 0
		pick := func(rt *rapid.T, ids []int64, label string) (int, int64) {
			if len(ids) == 0 {
				rt.Skip("none")
			}
			i := rapid.IntRange(0, len(ids)-1).Draw(rt, label)
			return i, ids[i]
		}
		rt.Repeat(map[string]func(*rapid.T){
			"create keys": func(rt *rapid.T) {
				var nks []NewKey
				for range rapid.IntRange(1, 3).Draw(rt, "batch") {
					fp := fmt.Sprint("fp-", n)
					if n > 0 && rapid.IntRange(0, 3).Draw(rt, "dup") == 0 {
						fp = fmt.Sprint("fp-", rapid.IntRange(0, n-1).Draw(rt, "dupOf"))
					} else {
						n++
					}
					nks = append(nks, NewKey{ServiceID: sv.ID, Label: fp, SecretEnc: []byte("x"), SecretFP: fp, Hidden: rapid.Bool().Draw(rt, "hidden")})
				}
				ks, _, err := s.CreateKeys(ctx, nks)
				if err != nil {
					rt.Fatal(err)
				}
				for _, k := range ks {
					if k.ID <= issued {
						rt.Fatalf("new key got id %d, ids up to %d were handed out already", k.ID, issued)
					}
					issued = k.ID
					live = append(live, k.ID)
					if rapid.Bool().Draw(rt, "event") {
						s.AddEvent(ctx, NewEvent{Kind: "proxy", ServiceID: sv.ID, KeyID: k.ID, StatusCode: 200})
					}
				}
			},
			"delete key": func(rt *rapid.T) {
				i, id := pick(rt, live, "i")
				if err := s.DeleteKey(ctx, id); err != nil {
					rt.Fatal(err)
				}
				live = append(live[:i], live[i+1:]...)
			},
			"wipe newest": func(rt *rapid.T) {
				if len(live) == 0 {
					rt.Skip("none")
				}
				if _, err := s.WipeKeys(ctx, []int64{live[len(live)-1]}); err != nil {
					rt.Fatal(err)
				}
				live = live[:len(live)-1]
			},
			"trash key": func(rt *rapid.T) {
				i, id := pick(rt, live, "i")
				it, err := s.TrashKeyByID(ctx, id, nil)
				if err != nil {
					rt.Fatal(err)
				}
				trashOf[id] = it.ID
				live = append(live[:i], live[i+1:]...)
				trashed = append(trashed, id)
			},
			"restore key": func(rt *rapid.T) {
				i, id := pick(rt, trashed, "i")
				if _, err := s.RestoreTrash(ctx, trashOf[id]); errors.Is(err, ErrRestoreConflict) {
					return // a key with its secret was added since: it stays in the trash
				} else if err != nil {
					rt.Fatal(err)
				}
				trashed = append(trashed[:i], trashed[i+1:]...)
				live = append(live, id)
			},
			"purge key": func(rt *rapid.T) {
				i, id := pick(rt, trashed, "i")
				if _, err := s.PurgeTrash(ctx, trashOf[id]); err != nil {
					rt.Fatal(err)
				}
				trashed = append(trashed[:i], trashed[i+1:]...)
			},
			"delete service keys": func(rt *rapid.T) {
				if err := s.DeleteServiceKeys(ctx, sv.ID); err != nil {
					rt.Fatal(err)
				}
				live, trashed = nil, nil
			},
			"prune key history": func(rt *rapid.T) {
				for _, q := range []string{`DELETE FROM events WHERE key_id NOT IN (SELECT id FROM keys)`, `DELETE FROM leases WHERE key_id NOT IN (SELECT id FROM keys)`} {
					if _, err := s.DB.ExecContext(ctx, q); err != nil {
						rt.Fatal(err)
					}
				}
			},
			"restart": func(rt *rapid.T) {
				if rapid.IntRange(0, 3).Draw(rt, "restartNow") != 0 {
					rt.Skip("not this time") // a reopen is slow; keep it rare
				}
				if err := s.Close(); err != nil {
					rt.Fatal(err)
				}
				if s, err = Open(dir); err != nil {
					rt.Fatal(err)
				}
			},
		})
	})
}
