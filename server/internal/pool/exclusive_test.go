package pool

import (
	"context"
	"testing"
	"time"
)

// An exclusive pick reserves its key before its lease is written, so a pick
// by another app in between is never handed the same key.
func TestExclusivePickReservesKeyBeforeLease(t *testing.T) {
	t.Parallel()
	p, _, sv, ids := leastUsedPool(t)
	ctx := context.Background()

	pk, err := p.PickWaitOpts(ctx, sv, 1, false, nil, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	if pk.Key.ID != ids[0] {
		t.Fatalf("exclusive pick took key %d, want the least used %d", pk.Key.ID, ids[0])
	}
	if !p.ExclusiveHeld(pk.Key.ID) {
		t.Fatal("an exclusive pick should hold its key before the lease is written")
	}
	// least_used would pick the same key again if nothing held it.
	other, err := p.Pick(ctx, sv, 2, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if other.Key.ID == pk.Key.ID {
		t.Fatalf("another app got key %d while an exclusive pick held it", other.Key.ID)
	}
	other.Release()

	// The lease takes the reservation over, and ending it frees the key.
	p.HoldLease(pk, "lse_test", time.Now().Add(time.Minute))
	if !p.ExclusiveHeld(pk.Key.ID) {
		t.Fatal("the lease should keep the key held")
	}
	p.ReleaseLease("lse_test")
	if p.ExclusiveHeld(pk.Key.ID) {
		t.Fatal("ending the lease should free the key")
	}

	// An exclusive pick released without a lease frees its reservation too.
	pk2, err := p.PickWaitOpts(ctx, sv, 1, false, nil, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	pk2.Release()
	if p.ExclusiveHeld(pk2.Key.ID) {
		t.Fatal("releasing an exclusive pick should drop its reservation")
	}
}
