package api

import (
	"os"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/sidharthpunathil/acnologia/server/internal/catalog"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
	"github.com/sidharthpunathil/acnologia/server/internal/storetest"
)

// TestMain makes the package's tests cheaper without changing what they
// check: password hashes use the lowest bcrypt cost (the server keeps the
// default), and every test store is a copy of one database the schema and
// the built-in providers were written to once (internal/storetest).
func TestMain(m *testing.M) {
	serverDummyHash = dummyHash
	passwordCost = bcrypt.MinCost
	dummyHash, _ = bcrypt.GenerateFromPassword([]byte("acnologia-timing-equalizer"), passwordCost)
	os.Exit(m.Run())
}

// serverDummyHash is dummyHash as the server has it, before TestMain swaps
// in a cheap one.
var serverDummyHash []byte

// openTestStore opens a fresh store with the built-in providers, as
// store.Open and a catalog Boot would leave it.
func openTestStore(tb testing.TB) *store.Store { return storetest.Open(tb) }

// testCatalog returns the booted catalog of a store openTestStore made.
func testCatalog(tb testing.TB, st *store.Store) *catalog.Catalog { return storetest.Catalog(tb, st) }
