package store

import (
	"context"
	"fmt"
	"testing"

	"pgregory.net/rapid"
)

// Event ids only go up: whatever was deleted in between (a hidden key with
// its events, the newest rows, a prune), a new event never takes an id
// already handed out, so a reader polling with AfterID sees it.
func TestPropEventIDsNeverReused(t *testing.T) {
	t.Parallel()
	tmpl := templateDir(t)
	rapid.Check(t, func(rt *rapid.T) {
		s, err := Open(freshCopy(t, rt, tmpl))
		if err != nil {
			rt.Fatal(err)
		}
		defer s.Close()
		ctx := context.Background()
		sv, err := s.CreateService(ctx, &Service{Slug: "svc", Name: "Svc", Provider: "generic", BaseURL: "https://x.example",
			AuthType: "header", AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 60, MaxAttempts: 3})
		if err != nil {
			rt.Fatal(err)
		}
		var keys []int64 // live keys
		var issued int64 // the largest event id handed out so far
		n := 0
		maxID := func() int64 {
			var id int64
			if err := s.DB.QueryRow(`SELECT COALESCE(MAX(id),0) FROM events`).Scan(&id); err != nil {
				rt.Fatal(err)
			}
			return id
		}
		rt.Repeat(map[string]func(*rapid.T){
			"add key": func(rt *rapid.T) {
				n++
				hidden := rapid.Bool().Draw(rt, "hidden")
				fp := fmt.Sprintf("fp-%d", n)
				ks, _, err := s.CreateKeys(ctx, []NewKey{{ServiceID: sv.ID, Label: fp, SecretEnc: []byte("x"), SecretFP: fp, Hidden: hidden}})
				if err != nil {
					rt.Fatal(err)
				}
				keys = append(keys, ks[0].ID)
			},
			"add event": func(rt *rapid.T) {
				var key int64
				if len(keys) > 0 && rapid.Bool().Draw(rt, "keyed") {
					key = rapid.SampledFrom(keys).Draw(rt, "key")
				}
				s.AddEvent(ctx, NewEvent{Kind: "proxy", ServiceID: sv.ID, KeyID: key, StatusCode: 200})
				id := maxID()
				if id <= issued {
					rt.Fatalf("new event got id %d, ids up to %d were handed out already", id, issued)
				}
				issued = id
			},
			"delete key": func(rt *rapid.T) {
				if len(keys) == 0 {
					rt.Skip("no keys")
				}
				i := rapid.IntRange(0, len(keys)-1).Draw(rt, "i")
				if err := s.DeleteKey(ctx, keys[i]); err != nil {
					rt.Fatal(err)
				}
				keys = append(keys[:i], keys[i+1:]...)
			},
			"delete newest events": func(rt *rapid.T) {
				k := rapid.IntRange(1, 3).Draw(rt, "k")
				if _, err := s.DB.Exec(`DELETE FROM events WHERE id IN (SELECT id FROM events ORDER BY id DESC LIMIT ?)`, k); err != nil {
					rt.Fatal(err)
				}
			},
		})
	})
}

// The counterexample: a hidden key's events were the newest, it went, and
// the next event took one of their ids, so a cursor at it read nothing.
func TestEventCursorAfterHiddenKeyDelete(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	ctx := context.Background()
	sv, err := s.CreateService(ctx, &Service{Slug: "svc", Name: "Svc", Provider: "generic", BaseURL: "https://x.example",
		AuthType: "header", AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 60, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	ks, _, err := s.CreateKeys(ctx, []NewKey{{ServiceID: sv.ID, Label: "h", SecretEnc: []byte("x"), SecretFP: "fp-h", Hidden: true}})
	if err != nil {
		t.Fatal(err)
	}
	s.AddEvent(ctx, NewEvent{Kind: "proxy", ServiceID: sv.ID})
	s.AddEvent(ctx, NewEvent{Kind: "proxy", ServiceID: sv.ID, KeyID: ks[0].ID})
	all, err := s.ListEvents(ctx, EventFilter{AfterID: -1})
	if err != nil || len(all) != 2 {
		t.Fatalf("events %d %v", len(all), err)
	}
	cursor := all[1].ID
	if err := s.DeleteKey(ctx, ks[0].ID); err != nil {
		t.Fatal(err)
	}
	s.AddEvent(ctx, NewEvent{Kind: "proxy", ServiceID: sv.ID, Detail: "after"})
	after, err := s.ListEvents(ctx, EventFilter{AfterID: cursor})
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 1 || after[0].Detail != "after" {
		t.Fatalf("a reader at id %d sees %d new events, want the one written after", cursor, len(after))
	}
}

// The rebuild keeps every event as it was, and ids carry on above the
// largest one it copied.
func TestEventIDsRebuildKeepsEvents(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	old, err := open(dir, Options{}, migrations[:6])
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := range 3 {
		old.AddEvent(ctx, NewEvent{Kind: "proxy", StatusCode: 200 + i, Detail: fmt.Sprint("e", i), Data: map[string]any{"n": i}})
	}
	old.Close()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	evs, err := s.ListEvents(ctx, EventFilter{AfterID: -1})
	if err != nil || len(evs) != 3 {
		t.Fatalf("events after the rebuild: %d %v", len(evs), err)
	}
	for i, e := range evs {
		if e.ID != int64(i+1) || e.StatusCode != 200+i || e.Detail != fmt.Sprint("e", i) || string(e.Data) != fmt.Sprintf(`{"n":%d}`, i) {
			t.Fatalf("event %d changed: %+v", i, e)
		}
	}
	if _, err := s.DB.Exec(`DELETE FROM events WHERE id=3`); err != nil {
		t.Fatal(err)
	}
	s.AddEvent(ctx, NewEvent{Kind: "proxy"})
	var id int64
	if err := s.DB.QueryRow(`SELECT MAX(id) FROM events`).Scan(&id); err != nil || id != 4 {
		t.Fatalf("next id %d %v, want 4", id, err)
	}
}
