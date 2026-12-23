package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// propStore opens one store for a whole property test; each check gets a
// fresh key from propKey.
func propStore(t *testing.T) (*Store, *Service) {
	t.Helper()
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sv, err := st.CreateService(context.Background(), &Service{Slug: "s", Name: "S", Provider: "serpapi", BaseURL: "https://x.example",
		AuthType: "query", AuthName: "api_key", Strategy: "round_robin", CooldownSec: 1, MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	return st, sv
}

var propKeySeq atomic.Int64

func propKey(t *rapid.T, st *Store, sv *Service) *Key {
	n := propKeySeq.Add(1)
	k, err := st.CreateKey(context.Background(), NewKey{ServiceID: sv.ID, Label: fmt.Sprint("k", n), SecretEnc: []byte("c"),
		SecretFP: fmt.Sprint("fp", n), Hint: "x", Tier: "primary", Weight: 1, Priority: 100})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func optInt(t *rapid.T, label string, lo, hi int64) *int64 {
	if rapid.Bool().Draw(t, label+"_null") {
		return nil
	}
	v := rapid.Int64Range(lo, hi).Draw(t, label)
	return &v
}

func mustGetKey(t *rapid.T, st *Store, id int64) *Key {
	k, err := st.GetKey(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// A key never sits active with nothing left: counting down to zero, or any
// reading of zero, takes it out as exhausted with a reset time, so the
// reactivation sweep brings it back. An exhausted key always has a reset.
func TestPropQuotaNeverDeadEnds(t *testing.T) {
	t.Parallel()
	st, sv := propStore(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		k := propKey(t, st, sv)
		status := rapid.SampledFrom([]string{StatusActive, StatusExhausted, StatusDisabled}).Draw(t, "status")
		limit := optInt(t, "limit", 0, 5)
		rem := optInt(t, "remaining", 1, 5)
		var reset any
		if status == StatusExhausted {
			reset = time.Now().Add(time.Hour).Unix()
		}
		if _, err := st.DB.ExecContext(ctx, `UPDATE keys SET status=?, quota_limit=?, quota_remaining=?, quota_reset_at=? WHERE id=?`,
			status, fromInt(limit), fromInt(rem), reset, k.ID); err != nil {
			t.Fatal(err)
		}
		zero := 0
		steps := rapid.IntRange(1, 12).Draw(t, "steps")
		for i := range steps {
			switch rapid.SampledFrom([]string{"ok", "ok_header", "reading", "reactivate"}).Draw(t, fmt.Sprint("op", i)) {
			case "ok":
				// The group committed success write.
				if err := st.ApplyEffect(ctx, k.ID, KeyEffect{ConsecutiveFails: &zero, MarkOK: true, DecrementQuota: true}); err != nil {
					t.Fatal(err)
				}
			case "ok_header":
				// A success that also read a limit header counts down too.
				l := rapid.Int64Range(0, 5).Draw(t, fmt.Sprint("lim", i))
				lp := &l
				if err := st.ApplyEffect(ctx, k.ID, KeyEffect{ConsecutiveFails: &zero, MarkOK: true, DecrementQuota: true, QuotaLimit: &lp}); err != nil {
					t.Fatal(err)
				}
			case "reading":
				// A bare remaining number, without a status of its own.
				r := rapid.Int64Range(-3, 5).Draw(t, fmt.Sprint("rem", i))
				rp := &r
				if err := st.ApplyEffect(ctx, k.ID, KeyEffect{QuotaRemaining: &rp}); err != nil {
					t.Fatal(err)
				}
			case "reactivate":
				// The clock passes the reset time.
				if _, err := st.DB.ExecContext(ctx, `UPDATE keys SET quota_reset_at=? WHERE id=? AND quota_reset_at IS NOT NULL`, time.Now().Add(-time.Second).Unix(), k.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := st.ReactivateExhausted(ctx); err != nil {
					t.Fatal(err)
				}
			}
			got := mustGetKey(t, st, k.ID)
			if got.Status == StatusActive && got.QuotaRemaining != nil && *got.QuotaRemaining <= 0 {
				t.Fatalf("step %d: key active with %d left, out of rotation for good", i, *got.QuotaRemaining)
			}
			if got.Status == StatusExhausted && got.QuotaResetAt == nil {
				t.Fatalf("step %d: exhausted key without a reset time never comes back", i)
			}
		}
	})
}

// Quota numbers are stored as counts: never negative, whatever a provider
// reported.
func TestPropQuotaStoredNonNegative(t *testing.T) {
	t.Parallel()
	st, sv := propStore(t)
	ctx := context.Background()
	num := rapid.OneOf(rapid.Int64(), rapid.SampledFrom([]int64{math.MinInt64, -1, 0, 1, math.MaxInt64}))
	rapid.Check(t, func(t *rapid.T) {
		k := propKey(t, st, sv)
		var e KeyEffect
		if rapid.Bool().Draw(t, "has_rem") {
			v := num.Draw(t, "rem")
			p := &v
			e.QuotaRemaining = &p
		}
		if rapid.Bool().Draw(t, "has_limit") {
			v := num.Draw(t, "limit")
			p := &v
			e.QuotaLimit = &p
		}
		if err := st.ApplyEffect(ctx, k.ID, e); err != nil {
			t.Fatal(err)
		}
		got := mustGetKey(t, st, k.ID)
		if got.QuotaRemaining != nil && *got.QuotaRemaining < 0 {
			t.Fatalf("quota_remaining stored as %d", *got.QuotaRemaining)
		}
		if got.QuotaLimit != nil && *got.QuotaLimit < 0 {
			t.Fatalf("quota_limit stored as %d", *got.QuotaLimit)
		}
		if _, err := st.ReactivateExhausted(ctx); err != nil {
			t.Fatal(err)
		}
		got = mustGetKey(t, st, k.ID)
		if got.QuotaRemaining != nil && *got.QuotaRemaining < 0 {
			t.Fatalf("reactivated with quota_remaining %d", *got.QuotaRemaining)
		}
	})
}

// drawEffect draws an automated effect: what an outcome, health check,
// egress failure or token refresh writes. None clears a cooldown.
func drawEffect(t *rapid.T, i int) KeyEffect {
	var e KeyEffect
	if rapid.Bool().Draw(t, fmt.Sprint("has_cd", i)) {
		d := time.Duration(rapid.Int64Range(-60, 6*3600).Draw(t, fmt.Sprint("cd", i))) * time.Second
		u := time.Now().Add(d)
		e.CooldownUntil = &u
	}
	if rapid.Bool().Draw(t, fmt.Sprint("inc", i)) {
		e.IncFails = true
		if rapid.Bool().Draw(t, fmt.Sprint("backoff", i)) {
			e.BackoffBase = time.Duration(rapid.Int64Range(1, 120).Draw(t, fmt.Sprint("base", i))) * time.Second
			e.BackoffMax = time.Hour
		}
	}
	if rapid.Bool().Draw(t, fmt.Sprint("has_st", i)) {
		s := rapid.SampledFrom([]string{StatusActive, StatusExhausted, StatusInvalid}).Draw(t, fmt.Sprint("st", i))
		e.Status = &s
	}
	if rapid.Bool().Draw(t, fmt.Sprint("has_err", i)) {
		m := rapid.StringMatching(`[a-z ]{0,12}`).Draw(t, fmt.Sprint("err", i))
		e.LastError = &m
	}
	e.MarkOK = rapid.Bool().Draw(t, fmt.Sprint("ok", i))
	e.Checked = rapid.Bool().Draw(t, fmt.Sprint("checked", i))
	return e
}

// No automated write shortens a cooldown that has not ended: a late busy or
// egress result cannot bring a rate limited key back early. Only a person,
// a good health check or a new secret clears one (ClearCooldown).
func TestPropCooldownNeverShortened(t *testing.T) {
	t.Parallel()
	st, sv := propStore(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		k := propKey(t, st, sv)
		steps := rapid.IntRange(1, 10).Draw(t, "steps")
		for i := range steps {
			before := mustGetKey(t, st, k.ID).CooldownUntil
			if err := st.ApplyEffect(ctx, k.ID, drawEffect(t, i)); err != nil {
				t.Fatal(err)
			}
			after := mustGetKey(t, st, k.ID).CooldownUntil
			if before != nil && before.After(time.Now()) && (after == nil || after.Before(*before)) {
				t.Fatalf("step %d: cooldown until %v cut to %v", i, before, after)
			}
		}
	})
}

// keyState is what a trashed key must come back with.
func keyState(t *rapid.T, db *sql.DB, id int64) string {
	var s string
	err := db.QueryRow(`SELECT printf('%s|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s', status, last_error, quote(cooldown_until), consecutive_fails,
		quote(quota_remaining), quote(quota_limit), quote(quota_reset_at), usage_total, usage_today, quote(last_used_at),
		quote(last_ok_at), quote(egress_id)) FROM keys WHERE id=?`, id).Scan(&s)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// A trashed key is frozen: late outcomes, usage marks and sweeps do not
// write to it, so a restore brings back the key as it was trashed.
func TestPropTrashedKeyFrozen(t *testing.T) {
	t.Parallel()
	st, sv := propStore(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		k := propKey(t, st, sv)
		status := rapid.SampledFrom([]string{StatusActive, StatusExhausted, StatusInvalid}).Draw(t, "status")
		if _, err := st.DB.ExecContext(ctx, `UPDATE keys SET status=?, last_error=?, quota_remaining=?, quota_limit=?, quota_reset_at=?, consecutive_fails=?, usage_total=?
			WHERE id=?`, status, rapid.StringMatching(`[a-z]{0,6}`).Draw(t, "err"), fromInt(optInt(t, "rem", 1, 9)), fromInt(optInt(t, "lim", 1, 9)),
			time.Now().Add(-time.Minute).Unix(), rapid.IntRange(0, 5).Draw(t, "fails"), rapid.IntRange(0, 50).Draw(t, "usage"), k.ID); err != nil {
			t.Fatal(err)
		}
		want := keyState(t, st.DB, k.ID)
		it, err := st.TrashKeyByID(ctx, k.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		zero := 0
		steps := rapid.IntRange(1, 8).Draw(t, "steps")
		for i := range steps {
			var err error
			switch rapid.SampledFrom([]string{"effect", "ok", "used", "reactivate"}).Draw(t, fmt.Sprint("op", i)) {
			case "effect":
				err = st.ApplyEffect(ctx, k.ID, drawEffect(t, i))
			case "ok":
				err = st.ApplyEffect(ctx, k.ID, KeyEffect{ConsecutiveFails: &zero, MarkOK: true, DecrementQuota: rapid.Bool().Draw(t, fmt.Sprint("dec", i))})
			case "used":
				err = st.MarkUsed(ctx, k.ID)
			case "reactivate":
				_, err = st.ReactivateExhausted(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if _, err := st.RestoreTrash(ctx, it.ID); err != nil {
			t.Fatal(err)
		}
		if got := keyState(t, st.DB, k.ID); got != want {
			t.Fatalf("restored key changed while trashed:\n trashed  %s\n restored %s", want, got)
		}
	})
}

// The repair step for keys written before these rules leaves every key,
// trashed or not, in a state the rules allow, keeps keys that already were,
// and changes nothing when run again.
func TestPropQuotaRepairMigration(t *testing.T) {
	t.Parallel()
	st, sv := propStore(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		k := propKey(t, st, sv)
		status := rapid.SampledFrom([]string{StatusActive, StatusExhausted, StatusDisabled, StatusInvalid}).Draw(t, "status")
		var reset any
		if rapid.Bool().Draw(t, "has_reset") {
			reset = time.Now().Add(time.Duration(rapid.Int64Range(-3600, 3600).Draw(t, "reset")) * time.Second).Unix()
		}
		var deleted any
		if rapid.Bool().Draw(t, "trashed") {
			deleted = time.Now().Unix()
		}
		if _, err := st.DB.ExecContext(ctx, `UPDATE keys SET status=?, quota_remaining=?, quota_limit=?, quota_reset_at=?, deleted_at=? WHERE id=?`,
			status, fromInt(optInt(t, "rem", -5, 5)), fromInt(optInt(t, "lim", -5, 5)), reset, deleted, k.ID); err != nil {
			t.Fatal(err)
		}
		before := keyState(t, st.DB, k.ID)
		var rem, lim sql.NullInt64
		if err := st.DB.QueryRow(`SELECT quota_remaining, quota_limit FROM keys WHERE id=?`, k.ID).Scan(&rem, &lim); err != nil {
			t.Fatal(err)
		}
		fine := (!rem.Valid || rem.Int64 >= 0) && (!lim.Valid || lim.Int64 >= 0) &&
			!(status == StatusActive && rem.Valid && rem.Int64 <= 0) && !(status == StatusExhausted && reset == nil)
		if err := migrateKeyQuotaDeadEnds(st.DB); err != nil {
			t.Fatal(err)
		}
		after := keyState(t, st.DB, k.ID)
		if fine && after != before {
			t.Fatalf("repair changed a key that was fine:\n before %s\n after  %s", before, after)
		}
		var gotStatus string
		var gotReset sql.NullInt64
		if err := st.DB.QueryRow(`SELECT status, quota_remaining, quota_limit, quota_reset_at FROM keys WHERE id=?`, k.ID).Scan(&gotStatus, &rem, &lim, &gotReset); err != nil {
			t.Fatal(err)
		}
		if rem.Valid && rem.Int64 < 0 || lim.Valid && lim.Int64 < 0 {
			t.Fatalf("negative quota left: %s", after)
		}
		if gotStatus == StatusActive && rem.Valid && rem.Int64 <= 0 {
			t.Fatalf("active key with nothing left: %s", after)
		}
		if gotStatus == StatusExhausted && !gotReset.Valid {
			t.Fatalf("exhausted key the sweep cannot bring back: %s", after)
		}
		if err := migrateKeyQuotaDeadEnds(st.DB); err != nil {
			t.Fatal(err)
		}
		if again := keyState(t, st.DB, k.ID); again != after {
			t.Fatalf("repair not idempotent:\n first  %s\n second %s", after, again)
		}
	})
}
