package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// Property tests for the sharing invariants: who owns a key's status, which
// share moves are final, and what the owner records against what a receiver
// holds.

func propService(t *rapid.T, s *Store, slug string) *Service {
	sv, err := s.CreateService(context.Background(), &Service{Slug: slug, Name: slug, Provider: "serpapi", BaseURL: "https://x.example",
		AuthType: "query", AuthName: "api_key", Strategy: "round_robin", CooldownSec: 1, MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	return sv
}

func propShareKey(t *rapid.T, s *Store, serviceID int64, secret string, h *KeyHandoverRef) *Key {
	k, err := s.CreateKey(context.Background(), NewKey{ServiceID: serviceID, Label: secret, SecretEnc: []byte(secret), SecretFP: secret,
		Hint: "…", Tier: "primary", Hidden: true, Weight: 1, Priority: 100, Handover: h})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// TestPropPeerResumeKeepsPersonStatus: a key a person disabled, or the
// provider banned, stays so through any number of peer sync pauses and
// resumes and handover renewals, until a person changes it. A resume still
// turns on every other key, so a sync's own pause is undone.
func TestPropPeerResumeKeepsPersonStatus(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	ctx := context.Background()
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		peerSvc := propService(t, s, fmt.Sprintf("peer-%d", n))
		handSvc := propService(t, s, fmt.Sprintf("hand-%d", n))
		link, err := s.CreatePeerLink(ctx, &PeerLink{PeerID: "acn_srv_o", PeerURL: "https://o.example", PeerPublicKey: "k",
			RemoteShareID: fmt.Sprintf("shr_%d", n), Status: "active", Prefix: "o", Mode: ShareModeHandover}, 0)
		if err != nil {
			t.Fatal(err)
		}
		var keys []*Key
		for i := range rapid.IntRange(1, 3).Draw(t, "peerKeys") {
			keys = append(keys, propShareKey(t, s, peerSvc.ID, fmt.Sprintf("peer-%d-%d", n, i), nil))
		}
		handed := propShareKey(t, s, handSvc.ID, fmt.Sprintf("hand-%d", n), &KeyHandoverRef{LinkID: link.ID, RemoteKeyID: 1, ValidUntil: time.Now().Add(time.Hour)})
		all := append(append([]*Key{}, keys...), handed)
		// pinned is the status a person (or the provider's ban) gave a key,
		// which no sync may change.
		pinned := map[int64]string{}
		status := func(id int64) string {
			var st string
			if err := s.DB.QueryRow(`SELECT status FROM keys WHERE id=?`, id).Scan(&st); err != nil {
				t.Fatal(err)
			}
			return st
		}
		resumed := false
		steps := rapid.IntRange(1, 25).Draw(t, "steps")
		for range steps {
			k := rapid.SampledFrom(all).Draw(t, "key")
			resumed = false
			switch rapid.IntRange(0, 4).Draw(t, "action") {
			case 0: // a person sets the status
				st := rapid.SampledFrom([]string{StatusActive, StatusDisabled}).Draw(t, "status")
				if err := s.UpdateKey(ctx, k.ID, KeyPatch{Status: &st}); err != nil {
					t.Fatal(err)
				}
				delete(pinned, k.ID)
				if st == StatusDisabled {
					pinned[k.ID] = st
				}
			case 1: // the provider suspends the account
				before := status(k.ID)
				st := StatusBanned
				if err := s.ApplyEffect(ctx, k.ID, KeyEffect{Status: &st}); err != nil {
					t.Fatal(err)
				}
				if before != StatusDisabled && before != StatusBanned {
					pinned[k.ID] = StatusBanned
				}
			case 2: // the sync pauses the peer service
				if err := s.SetServiceKeysStatus(ctx, peerSvc.ID, StatusDisabled, "share paused by Owner"); err != nil {
					t.Fatal(err)
				}
			case 3: // the sync resumes it
				if err := s.SetServiceKeysStatus(ctx, peerSvc.ID, StatusActive, ""); err != nil {
					t.Fatal(err)
				}
				resumed = true
			case 4: // the owner renews the handed over key, maybe rotated
				var enc []byte
				if rapid.Bool().Draw(t, "rotated") {
					enc = []byte(rapid.StringMatching(`[a-z]{20}`).Draw(t, "secret"))
				}
				if err := s.RenewHandoverKey(ctx, handed.ID, time.Now().Add(time.Hour), enc, "fp-"+string(enc), "…"); err != nil {
					t.Fatal(err)
				}
			}
			for id, want := range pinned {
				if got := status(id); got != want {
					t.Fatalf("key %d: a person or the provider set %s, now %s", id, want, got)
				}
			}
			if resumed {
				for _, k := range keys {
					if _, ok := pinned[k.ID]; !ok && status(k.ID) != StatusActive {
						t.Fatalf("key %d stayed %s after a resume", k.ID, status(k.ID))
					}
				}
			}
		}
	})
}

// TestPropRevokedShareIsTerminal: whatever order a dashboard edit (made from
// a copy read earlier), a revoke, a pause, a redeem and a claim land in, a
// revoked share stays revoked with its app off, a redeemed or claimed share
// never goes back to pending, its mode stops changing once it leaves
// pending, and a claimed reveal share's app stays off.
func TestPropRevokedShareIsTerminal(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	ctx := context.Background()
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		person := rapid.Bool().Draw(t, "person")
		in := &Share{ID: fmt.Sprintf("shr_p%d", n), Name: "s", Services: []string{"svc"}}
		if person {
			in.Recipient, in.Mode = RecipientPerson, ShareModeReveal
		} else {
			in.Mode = rapid.SampledFrom([]string{ShareModeProxy, ShareModeHandover}).Draw(t, "mode")
		}
		code := fmt.Sprintf("code-%d", n)
		sh, err := s.CreateShare(ctx, in, code, 0)
		if err != nil {
			t.Fatal(err)
		}
		snaps := []*Share{sh}
		revoked, left, claimed := false, false, false
		mode := sh.Mode
		check := func() {
			cur, err := s.GetShare(ctx, sh.ID)
			if err != nil {
				t.Fatal(err)
			}
			var active int
			if err := s.DB.QueryRow(`SELECT active FROM apps WHERE id=?`, *cur.AppID).Scan(&active); err != nil {
				t.Fatal(err)
			}
			switch {
			case revoked && (cur.Status != ShareRevoked || active != 0):
				t.Fatalf("revoked share is %s with app active=%d", cur.Status, active)
			case left && cur.Status == SharePending:
				t.Fatal("a redeemed share went back to pending")
			case left && cur.Mode != mode:
				t.Fatalf("mode changed from %s to %s after redeem", mode, cur.Mode)
			case claimed && cur.Mode == ShareModeReveal && active != 0:
				t.Fatal("a claimed reveal share's app is on")
			}
			if !left {
				mode = cur.Mode
			}
		}
		for range rapid.IntRange(1, 20).Draw(t, "steps") {
			switch rapid.IntRange(0, 5).Draw(t, "action") {
			case 0: // read a copy for a later edit
				cur, err := s.GetShare(ctx, sh.ID)
				if err != nil {
					t.Fatal(err)
				}
				snaps = append(snaps, cur)
			case 1: // save an edit made on some earlier copy
				cp := *rapid.SampledFrom(snaps).Draw(t, "snapshot")
				cp.Name = rapid.StringMatching(`[a-z]{1,8}`).Draw(t, "name")
				if !person {
					cp.Mode = rapid.SampledFrom([]string{ShareModeProxy, ShareModeHandover}).Draw(t, "newMode")
				}
				switch rapid.IntRange(0, 2).Draw(t, "ends") {
				case 0:
					cp.ExpiresAt = nil
				case 1:
					f := time.Now().Add(time.Hour)
					cp.ExpiresAt = &f
				case 2:
					p := time.Now().Add(-time.Hour)
					cp.ExpiresAt = &p
				}
				err := s.UpdateShare(ctx, &cp)
				if err != nil && !(revoked && errors.Is(err, ErrShareRevoked)) {
					t.Fatalf("update: %v", err)
				}
			case 2: // revoke
				if _, err := s.SetShareStatus(ctx, sh.ID, ShareRevoked); err != nil && !errors.Is(err, ErrShareRevoked) {
					t.Fatal(err)
				}
				revoked = true
			case 3: // pause, resume or expire, where the dashboard offers it
				cur, _ := s.GetShare(ctx, sh.ID)
				next := map[string]string{ShareActive: SharePaused, SharePaused: ShareActive}[cur.Status]
				if rapid.Bool().Draw(t, "expire") && (cur.Status == ShareActive || cur.Status == SharePaused) {
					next = ShareExpired
				}
				if next != "" {
					if _, err := s.SetShareStatus(ctx, sh.ID, next); err != nil {
						t.Fatal(err)
					}
				}
			case 4: // the other server redeems the invite
				if person {
					continue
				}
				if _, err := s.RedeemShare(ctx, sh.ID, code, PeerBinding{ID: "acn_srv_r", Name: "R", URL: "https://r.example", PublicKey: "pk"},
					"acn_x", fmt.Sprintf("tok-%d-%d", n, len(snaps))); err == nil {
					left = true
				}
			case 5: // the person claims the link
				if !person {
					continue
				}
				if _, err := s.RedeemClaim(ctx, code, ClaimRedeem{Reveals: []RevealRecord{{KeyID: 1, Service: "svc"}}}); err == nil {
					left, claimed = true, true
				}
			}
			check()
		}
	})
}

// TestPropHandoverRecordCoversReceiver: however the owner's records and the
// receiver's renewals of overlapping syncs interleave, the owner's
// valid_until for a live handed over key is never earlier than the lease
// the receiver holds, so the owner never says "lease ended" while the
// receiver may still use the key.
func TestPropHandoverRecordCoversReceiver(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	ctx := context.Background()
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		sv := propService(t, s, fmt.Sprintf("rec-%d", n))
		link, err := s.CreatePeerLink(ctx, &PeerLink{PeerID: "acn_srv_o", PeerURL: "https://o.example", PeerPublicKey: "k",
			RemoteShareID: fmt.Sprintf("shr_r%d", n), Status: "active", Prefix: "o", Mode: ShareModeHandover}, 0)
		if err != nil {
			t.Fatal(err)
		}
		shareID := fmt.Sprintf("shr_r%d", n)
		const remoteKey = 7
		clock := time.Now().Truncate(time.Second)
		// Each sync's answer is recorded by the owner, then (maybe much
		// later, in any order) applied by the receiver.
		type answer struct {
			until            time.Time
			recorded, landed bool
		}
		var answers []*answer
		var held *Key
		for range rapid.IntRange(1, 30).Draw(t, "steps") {
			switch rapid.IntRange(0, 2).Draw(t, "action") {
			case 0: // a sync starts
				clock = clock.Add(time.Duration(rapid.IntRange(0, 5).Draw(t, "dt")) * time.Second)
				answers = append(answers, &answer{until: clock.Add(time.Hour)})
			case 1: // the owner records one sync's answer
				var open []*answer
				for _, a := range answers {
					if !a.recorded {
						open = append(open, a)
					}
				}
				if len(open) == 0 {
					continue
				}
				a := rapid.SampledFrom(open).Draw(t, "record")
				if _, err := s.RecordHandover(ctx, shareID, "acn_srv_r", HandoverRecord{KeyID: remoteKey, Service: "svc", ValidUntil: a.until}); err != nil {
					t.Fatal(err)
				}
				a.recorded = true
			case 2: // the receiver applies one recorded answer
				var ready []*answer
				for _, a := range answers {
					if a.recorded && !a.landed {
						ready = append(ready, a)
					}
				}
				if len(ready) == 0 {
					continue
				}
				a := rapid.SampledFrom(ready).Draw(t, "land")
				if held == nil {
					held = propShareKey(t, s, sv.ID, fmt.Sprintf("rec-%d", n), &KeyHandoverRef{LinkID: link.ID, RemoteKeyID: remoteKey, ValidUntil: a.until})
				} else if err := s.RenewHandoverKey(ctx, held.ID, a.until, nil, "", ""); err != nil {
					t.Fatal(err)
				}
				a.landed = true
			}
			if held == nil {
				continue
			}
			k, err := s.GetKey(ctx, held.ID)
			if err != nil {
				t.Fatal(err)
			}
			hs, err := s.ListHandovers(ctx, shareID)
			if err != nil || len(hs) != 1 {
				t.Fatalf("records %v %v", hs, err)
			}
			if hs[0].ValidUntil.Before(*k.PeerValidUntil) {
				t.Fatalf("owner records %v, receiver holds the key until %v", hs[0].ValidUntil, *k.PeerValidUntil)
			}
		}
	})
}

// TestPropHandoverCountScopeBound: under a count scope of N, the keys a
// share was ever handed that still exist (live or in the trash) are never
// more than N, whatever the owner trashes, restores, deletes or adds.
func TestPropHandoverCountScopeBound(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		count := rapid.IntRange(1, 3).Draw(t, "count")
		sc := &KeyScope{Mode: ScopeCount, Count: count}
		const (
			live = iota
			trashed
			gone
		)
		state := map[int64]int{}
		var next int64
		add := func() {
			next++
			state[next] = live
		}
		for range rapid.IntRange(1, 4).Draw(t, "keys") {
			add()
		}
		given := map[int64]bool{}
		ids := func(want int) []int64 {
			var out []int64
			for id := int64(1); id <= next; id++ {
				if state[id] == want {
					out = append(out, id)
				}
			}
			return out
		}
		for range rapid.IntRange(1, 30).Draw(t, "steps") {
			switch rapid.IntRange(0, 4).Draw(t, "action") {
			case 0: // a sync hands keys over
				var keys []*Key
				for _, id := range ids(live) {
					keys = append(keys, &Key{ID: id, Status: StatusActive, Priority: int(id % 3)})
				}
				res := ResolveHandoverScope(sc, keys, 1, true, given, ids(trashed))
				for id := range res.IDs {
					given[id] = true
				}
			case 1:
				if l := ids(live); len(l) > 0 {
					state[rapid.SampledFrom(l).Draw(t, "trash")] = trashed
				}
			case 2:
				if tr := ids(trashed); len(tr) > 0 {
					state[rapid.SampledFrom(tr).Draw(t, "restore")] = live
				}
			case 3:
				if ex := append(ids(live), ids(trashed)...); len(ex) > 0 {
					state[rapid.SampledFrom(ex).Draw(t, "delete")] = gone
				}
			case 4:
				add()
			}
			held := 0
			for id := range given {
				if state[id] != gone {
					held++
				}
			}
			if held > count {
				t.Fatalf("%d keys handed over and still existing under a count of %d", held, count)
			}
		}
	})
}

// Schema step 7 marks keys a sync paused before the upgrade, so their link
// still resumes, leaves keys a person disabled alone, and is safe to run on
// a database that already has the column.
func TestMigratePeerPausedKeys(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	ctx := context.Background()
	sv, err := s.CreateService(ctx, &Service{Slug: "own-w", Name: "W", Provider: "acnologia-peer", BaseURL: "https://o.example/proxy/w",
		AuthType: "bearer", Strategy: "round_robin", CooldownSec: 1, MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	paused, err := s.CreateKey(ctx, NewKey{ServiceID: sv.ID, Label: "a", SecretEnc: []byte("a"), SecretFP: "a", Tier: "primary", Weight: 1})
	if err != nil {
		t.Fatal(err)
	}
	person, err := s.CreateKey(ctx, NewKey{ServiceID: sv.ID, Label: "b", SecretEnc: []byte("b"), SecretFP: "b", Tier: "primary", Weight: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`ALTER TABLE keys DROP COLUMN peer_paused`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE keys SET status='disabled', last_error=CASE id WHEN ? THEN 'share paused by Owner' ELSE '' END`, paused.ID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := migratePeerPausedKeys(s.DB); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetServiceKeysStatus(ctx, sv.ID, StatusActive, ""); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]string{paused.ID: StatusActive, person.ID: StatusDisabled} {
		k, err := s.GetKey(ctx, id)
		if err != nil || k.Status != want {
			t.Fatalf("key %d: %v %v, want %s", id, k.Status, err, want)
		}
	}
}
