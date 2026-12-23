package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// decorations are the ways Windows tools save a text file: a byte order
// mark, CRLF line ends, a stray CR at the end.
var decorations = []string{"none", "bom", "crlf", "bom+crlf", "trailing-cr"}

func decorate(body, d string) string {
	if strings.Contains(d, "crlf") {
		body = strings.ReplaceAll(body, "\n", "\r\n")
	}
	if strings.HasPrefix(d, "bom") {
		body = "\ufeff" + body
	}
	if d == "trailing-cr" {
		body = strings.TrimSuffix(body, "\n") + "\r"
	}
	return body
}

// TestPropAccessPasswordCreatedOnce: with no access-password file,
// LoadOrCreateAccessPassword makes one of at least MinAccessPasswordLen
// characters, and every later call returns that password as not created.
// A stored password reads the same however Windows saved it, and one
// shorter than the minimum is refused.
func TestPropAccessPasswordCreatedOnce(t *testing.T) {
	base := t.TempDir()
	pw := rapid.StringMatching(`[!-~]([!-~ ]{0,30}[!-~])?`)
	rapid.Check(t, func(t *rapid.T) {
		dir, err := os.MkdirTemp(base, "")
		if err != nil {
			t.Fatal(err)
		}
		if rapid.Bool().Draw(t, "fresh") {
			first, created, err := LoadOrCreateAccessPassword(dir)
			if err != nil || !created || len(first) < MinAccessPasswordLen {
				t.Fatalf("fresh dir: %q created %v, %v", first, created, err)
			}
			for i := range rapid.IntRange(1, 4).Draw(t, "calls") {
				got, created, err := LoadOrCreateAccessPassword(dir)
				if err != nil || created || got != first {
					t.Fatalf("call %d: %q created %v (%v), first %q", i+2, got, created, err, first)
				}
			}
			return
		}
		p := pw.Draw(t, "password")
		d := rapid.SampledFrom(decorations).Draw(t, "decoration")
		body := decorate(p+rapid.SampledFrom([]string{"", "\n"}).Draw(t, "newline"), d)
		if err := os.WriteFile(filepath.Join(dir, AccessPasswordFile), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		got, created, err := LoadOrCreateAccessPassword(dir)
		if len(p) < MinAccessPasswordLen {
			if err == nil {
				t.Fatalf("short password %q accepted as %q", body, got)
			}
			return
		}
		if err != nil || created || got != p {
			t.Fatalf("file %q: %q created %v (%v), want %q", body, got, created, err, p)
		}
	})
}

// TestPropDotEnvIgnoresBOMAndCRLF: a .env file of NAME=value lines, with
// comments, blank lines, export prefixes and quoted values, sets the same
// variables to the same values whether or not it was saved with a byte
// order mark, CRLF line ends or a trailing CR.
func TestPropDotEnvIgnoresBOMAndCRLF(t *testing.T) {
	base := t.TempDir()
	name := rapid.StringMatching(`[A-Z_][A-Z0-9_]{0,8}`)
	value := rapid.StringMatching(`([!-~]([!-~ ]{0,20}[!-~])?)?`).Filter(func(v string) bool {
		return !strings.HasPrefix(v, `"`) && !strings.HasPrefix(v, `'`)
	})
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		prefix := fmt.Sprintf("ACNPROP%d_", n)
		names := rapid.SliceOfNDistinct(name, 1, 5, rapid.ID[string]).Draw(t, "names")
		want := map[string]string{}
		var lines []string
		for _, k := range names {
			for range rapid.IntRange(0, 1).Draw(t, "filler") {
				lines = append(lines, rapid.SampledFrom([]string{"", "# comment", "   ", "not a variable"}).Draw(t, "line"))
			}
			v := value.Draw(t, "value")
			want[prefix+k] = v
			written := v
			switch rapid.IntRange(0, 2).Draw(t, "quote") {
			case 1:
				written = `"` + v + `"`
			case 2:
				written = `'` + v + `'`
			}
			lines = append(lines, rapid.SampledFrom([]string{"", "export "}).Draw(t, "export")+prefix+k+rapid.SampledFrom([]string{"=", " = "}).Draw(t, "eq")+written)
		}
		body := strings.Join(lines, "\n") + rapid.SampledFrom([]string{"", "\n"}).Draw(t, "newline")
		read := func(text string) map[string]string {
			p := filepath.Join(base, fmt.Sprintf("%d-%d.env", n, len(text)))
			if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			for k := range want {
				os.Unsetenv(k)
			}
			LoadDotEnv(p)
			got := map[string]string{}
			for _, kv := range os.Environ() {
				if k, v, _ := strings.Cut(kv, "="); strings.HasPrefix(k, prefix) {
					got[k] = v
				}
			}
			for k := range got {
				os.Unsetenv(k)
			}
			return got
		}
		plain := read(body)
		if fmt.Sprint(plain) != fmt.Sprint(want) {
			t.Fatalf(".env %q set %v, want %v", body, plain, want)
		}
		d := rapid.SampledFrom(decorations[1:]).Draw(t, "decoration")
		dec := decorate(body, d)
		if got := read(dec); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf(".env saved with %s %q set %v, want %v", d, dec, got, want)
		}
	})
}
