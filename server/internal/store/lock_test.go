package store

import (
	"errors"
	"testing"
)

// One process per data dir: a second open is refused while the first is
// open, and allowed once it has closed.
func TestOpenLocksDataDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := Open(dir); !errors.Is(err, ErrLocked) {
		if b != nil {
			b.Close()
		}
		t.Fatalf("second open: %v, want ErrLocked", err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := Open(dir)
	if err != nil {
		t.Fatalf("open after close: %v", err)
	}
	b.Close()
}
