package api

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/sidharthpunathil/acnologia/server/internal/catalog"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// TestMain makes the package's tests cheaper without changing what they
// check: password hashes use the lowest bcrypt cost, and every test store is
// a copy of one database the schema and the built-in providers were written
// to once.
func TestMain(m *testing.M) {
	passwordCost = bcrypt.MinCost
	dummyHash, _ = bcrypt.GenerateFromPassword([]byte("acnologia-timing-equalizer"), passwordCost)
	code := m.Run()
	if templateDir != "" {
		_ = os.RemoveAll(templateDir)
	}
	os.Exit(code)
}

var (
	templateOnce sync.Once
	templateDir  string
	templateDB   []byte
	templateErr  error
)

// buildTemplate opens a store in a new directory, which runs every schema
// step, boots the catalog into it, which seeds the built-in providers, then
// closes it and keeps the database file. Closing the last connection
// checkpoints the write ahead log, so the one file holds it all.
func buildTemplate() {
	templateDir, templateErr = os.MkdirTemp("", "acn-api-template")
	if templateErr != nil {
		return
	}
	st, err := store.Open(templateDir)
	if err != nil {
		templateErr = err
		return
	}
	cat := &catalog.Catalog{Store: st}
	if err := cat.Boot(context.Background()); err != nil {
		st.Close()
		templateErr = err
		return
	}
	if err := st.Close(); err != nil {
		templateErr = err
		return
	}
	// A write ahead log left behind would hold rows the copy misses.
	if fi, err := os.Stat(filepath.Join(templateDir, store.DBFile+"-wal")); err == nil && fi.Size() > 0 {
		templateErr = fmt.Errorf("the template database kept a %d byte write ahead log", fi.Size())
		return
	}
	templateDB, templateErr = os.ReadFile(filepath.Join(templateDir, store.DBFile))
}

// openTestStore opens a store in a new temporary directory, starting from a
// copy of the template database: the same schema and seeded providers a
// fresh store.Open and catalog Boot give, without running them again.
// Callers still boot their catalog, which on a seeded database only reads.
func openTestStore(tb testing.TB) *store.Store {
	tb.Helper()
	templateOnce.Do(buildTemplate)
	if templateErr != nil {
		tb.Fatalf("template store: %v", templateErr)
	}
	dir := tb.TempDir()
	if err := os.WriteFile(filepath.Join(dir, store.DBFile), templateDB, 0o600); err != nil {
		tb.Fatal(err)
	}
	st, err := store.Open(dir)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { st.Close() })
	return st
}

// testCatalog returns the catalog for a store openTestStore made. The
// template database was booted already, so Boot would only read every
// built-in provider back and find nothing to add: loading the providers
// into the registry, the last step of Boot, is all that is left to do.
func testCatalog(tb testing.TB, st *store.Store) *catalog.Catalog {
	tb.Helper()
	cat := &catalog.Catalog{Store: st}
	if err := cat.LoadAll(context.Background()); err != nil {
		tb.Fatal(err)
	}
	return cat
}
