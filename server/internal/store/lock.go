package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// LockFile is the file in the data dir an open store holds a lock on.
const LockFile = "acnologia.lock"

// ErrLocked is returned by Open when another process has the data dir open.
// Key slots, the request pacer and the breakers live in memory, so two
// servers on one database would each hand out the same capped key.
var ErrLocked = errors.New("the data dir is in use by another Acnologia process")

// lockDataDir takes the exclusive lock on dataDir's lock file, or fails at
// once with ErrLocked. The lock lasts until the returned file is closed, or
// the process ends, however it ends.
func lockDataDir(dataDir string) (*os.File, error) {
	path := filepath.Join(dataDir, LockFile)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if err := lockFile(f); err != nil {
		f.Close()
		if errors.Is(err, errWouldBlock) {
			return nil, fmt.Errorf("%w (%s); stop the other server first", ErrLocked, dataDir)
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return f, nil
}
