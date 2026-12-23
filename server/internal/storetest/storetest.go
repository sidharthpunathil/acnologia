// Package storetest gives tests a fresh store and catalog without running
// every schema step and the built-in provider seeding again for each test.
// Only tests import it.
//
// The first call in a test binary opens a store in a new directory, which
// brings the schema to the latest version, boots a catalog into it, which
// seeds the built-in providers, closes it and keeps the database file. Every
// call then starts from a copy of that file. Open finds it at the latest
// version, and the catalog only has to load the providers back into the
// registry: what a fresh store.Open and catalog Boot would give, at a
// fraction of the cost.
package storetest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/sidharthpunathil/acnologia/server/internal/catalog"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

var template struct {
	once sync.Once
	db   []byte
	err  error
}

func build() {
	dir, err := os.MkdirTemp("", "acn-storetest")
	if err != nil {
		template.err = err
		return
	}
	defer func() { _ = os.RemoveAll(dir) }()
	st, err := store.Open(dir)
	if err != nil {
		template.err = err
		return
	}
	if err := (&catalog.Catalog{Store: st}).Boot(context.Background()); err != nil {
		st.Close()
		template.err = err
		return
	}
	// Closing the last connection checkpoints the write ahead log into the
	// database file; a log left behind would hold rows the copy misses.
	if err := st.Close(); err != nil {
		template.err = err
		return
	}
	if fi, err := os.Stat(filepath.Join(dir, store.DBFile+"-wal")); err == nil && fi.Size() > 0 {
		template.err = fmt.Errorf("the template database kept a %d byte write ahead log", fi.Size())
		return
	}
	template.db, template.err = os.ReadFile(filepath.Join(dir, store.DBFile))
}

// Open opens a store in a new temporary directory, with the latest schema
// and the built-in providers, and closes it when the test ends.
func Open(tb testing.TB) *store.Store {
	tb.Helper()
	template.once.Do(build)
	if template.err != nil {
		tb.Fatalf("template store: %v", template.err)
	}
	dir := tb.TempDir()
	if err := os.WriteFile(filepath.Join(dir, store.DBFile), template.db, 0o600); err != nil {
		tb.Fatal(err)
	}
	st, err := store.Open(dir)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { st.Close() })
	return st
}

// Catalog returns a catalog for a store Open made, its providers loaded.
// The store was booted already, so Boot would only read every built-in
// provider back and find nothing to add: loading them into the registry,
// its last step, is all that is left to do.
func Catalog(tb testing.TB, st *store.Store) *catalog.Catalog {
	tb.Helper()
	cat := &catalog.Catalog{Store: st}
	if err := cat.LoadAll(context.Background()); err != nil {
		tb.Fatal(err)
	}
	return cat
}
