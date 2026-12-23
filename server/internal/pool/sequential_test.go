package pool

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// The sequential strategy keeps every request on one key while it can serve,
// waits rather than spilling onto another key when it is busy or briefly
// cooling, and moves on only once the key is spent.
func TestSequentialUsesOneKeyUntilSpent(t *testing.T) {
	t.Parallel()
	p, st, sv, ids := leastUsedPool(t)
	ctx := context.Background()
	sv.Strategy = Sequential
	sv.MaxConcurrency = 1

	pick := func() (*Picked, error) {
		return p.PickFor(ctx, sv, 0, false, nil, 0, false, Request{Method: "POST", Path: "/send", Pin: "spread-me"})
	}
	for range 5 {
		pk, err := pick()
		if err != nil {
			t.Fatal(err)
		}
		if pk.Key.ID != ids[0] {
			t.Fatalf("picked key %d, want the first key %d", pk.Key.ID, ids[0])
		}
		pk.Release()
	}

	// The current key is busy: no other key takes the request.
	held, err := pick()
	if err != nil {
		t.Fatal(err)
	}
	var nk *NoKeyError
	if _, err := pick(); !errors.As(err, &nk) || !nk.Busy {
		t.Fatalf("a busy current key should make the request wait, got %v", err)
	}
	held.Release()

	// A short cooldown is waited out on the same key.
	soon := time.Now().Add(time.Minute)
	if err := st.ApplyEffect(ctx, ids[0], store.KeyEffect{CooldownUntil: &soon}); err != nil {
		t.Fatal(err)
	}
	if _, err := pick(); !errors.As(err, &nk) || nk.RetryAfter <= 0 {
		t.Fatalf("a briefly cooling current key should hold the pool, got %v", err)
	}

	exhausted := store.StatusExhausted
	// Out of quota: the next key takes over, and keeps every request.
	if err := st.ApplyEffect(ctx, ids[0], store.KeyEffect{Status: &exhausted}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		pk, err := pick()
		if err != nil {
			t.Fatal(err)
		}
		if pk.Key.ID != ids[1] {
			t.Fatalf("picked key %d, want the next key %d", pk.Key.ID, ids[1])
		}
		pk.Release()
	}

	later := time.Now().Add(time.Hour)
	// A long cooldown (a reset hours away) counts as spent too.
	if err := st.ApplyEffect(ctx, ids[1], store.KeyEffect{CooldownUntil: &later}); err != nil {
		t.Fatal(err)
	}
	pk, err := pick()
	if err != nil {
		t.Fatal(err)
	}
	if pk.Key.ID != ids[2] {
		t.Fatalf("picked key %d, want key %d after a long cooldown", pk.Key.ID, ids[2])
	}
	pk.Release()
}
