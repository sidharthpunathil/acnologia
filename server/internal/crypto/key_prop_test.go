package crypto

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"pgregory.net/rapid"
)

// TestPropMasterKeyFileNeverReplaced: LoadOrCreateKey makes a key only
// when master.key does not exist, and then returns that same key on every
// later call. A key file written as base64 or hex, with or without a byte
// order mark, CRLF, a trailing CR or spaces, reads as exactly its key. A
// master.key that exists but cannot be read, or does not hold a key, is an
// error and is left as it was.
func TestPropMasterKeyFileNeverReplaced(t *testing.T) {
	base := t.TempDir()
	canChmod := runtime.GOOS != "windows" && os.Geteuid() != 0
	rapid.Check(t, func(t *rapid.T) {
		dir, err := os.MkdirTemp(base, "")
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "master.key")
		key := rapid.SliceOfN(rapid.Byte(), 32, 32).Draw(t, "key")
		state := rapid.SampledFrom([]string{"absent", "unreadable", "writeonly", "directory", "base64", "hex", "short", "garbage"}).Draw(t, "state")
		if (state == "unreadable" || state == "writeonly") && !canChmod {
			state = "absent"
		}
		var body []byte
		switch state {
		case "base64", "hex", "short", "garbage":
			text := base64.StdEncoding.EncodeToString(key)
			switch state {
			case "hex":
				text = hex.EncodeToString(key)
			case "short":
				text = base64.StdEncoding.EncodeToString(key[:16])
			case "garbage":
				text = "not a key"
			}
			pre := rapid.SampledFrom([]string{"", "\ufeff", "  ", "\ufeff "}).Draw(t, "before")
			post := rapid.SampledFrom([]string{"", "\n", "\r\n", "\r", " \r\n\r\n", "\t"}).Draw(t, "after")
			body = []byte(pre + text + post)
			if err := os.WriteFile(path, body, 0o600); err != nil {
				t.Fatal(err)
			}
		case "unreadable", "writeonly":
			// A read that fails while the file is there, as a transient
			// error would: no permission at all, or write but not read.
			mode := os.FileMode(0o000)
			if state == "writeonly" {
				mode = 0o200
			}
			body = []byte(base64.StdEncoding.EncodeToString(key) + "\n")
			if err := os.WriteFile(path, body, mode); err != nil {
				t.Fatal(err)
			}
			defer os.Chmod(path, 0o600)
		case "directory":
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}

		got, err := LoadOrCreateKey("", dir)
		switch state {
		case "absent":
			if err != nil || len(got) != 32 {
				t.Fatalf("fresh dir: %x, %v", got, err)
			}
			again, err := LoadOrCreateKey("", dir)
			if err != nil || !bytes.Equal(again, got) {
				t.Fatalf("second call returned %x (%v), first %x", again, err, got)
			}
			return
		case "base64", "hex":
			if err != nil || !bytes.Equal(got, key) {
				t.Fatalf("%s file %q: %x, %v; want %x", state, body, got, err, key)
			}
		default:
			if err == nil {
				t.Fatalf("%s master.key: no error, key %x", state, got)
			}
		}
		// Whatever was there is still there.
		st, serr := os.Stat(path)
		switch {
		case state == "directory":
			if serr != nil || !st.IsDir() {
				t.Fatalf("the master.key directory was replaced: %v", serr)
			}
		default:
			_ = os.Chmod(path, 0o600)
			now, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(now, body) {
				t.Fatalf("%s master.key changed from %q to %q (%v)", state, body, now, err)
			}
		}
	})
}
