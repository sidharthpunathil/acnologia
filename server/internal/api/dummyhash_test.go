package api

import (
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// The login timing equalizer must cost what a real password check costs,
// and must be a valid hash, or an unknown email would answer faster.
func TestDummyHashMatchesDefaultCost(t *testing.T) {
	cost, err := bcrypt.Cost(serverDummyHash)
	if err != nil {
		t.Fatal(err)
	}
	if cost != bcrypt.DefaultCost {
		t.Fatalf("dummyHash cost is %d, want bcrypt.DefaultCost (%d)", cost, bcrypt.DefaultCost)
	}
	if err := bcrypt.CompareHashAndPassword(serverDummyHash, []byte("acnologia-timing-equalizer")); err != nil {
		t.Fatalf("dummyHash does not match its password: %v", err)
	}
}
