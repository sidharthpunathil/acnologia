package keyscrub

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"testing"

	"pgregory.net/rapid"
)

// A streamed scrub gives the same bytes as scrubbing the whole body at once,
// however the body is cut into reads. Secrets are multi part keys whose
// parts share starts and extend one another, so one form can be a prefix of
// a longer one that the next read completes.
func TestPropStreamScrubEqualsWhole(t *testing.T) {
	t.Parallel()
	alpha := rapid.StringMatching(`[ab1/+"=]{1,6}`)
	rapid.Check(t, func(t *rapid.T) {
		base := rapid.StringMatching(`[ab1]{8,10}`).Draw(t, "base")
		parts := map[string]string{"a": base}
		for i, n := 0, rapid.IntRange(1, 3).Draw(t, "parts"); i < n; i++ {
			parts[string(rune('b'+i))] = base + alpha.Draw(t, "ext")
		}
		js, _ := json.Marshal(parts)
		secret := string(js)
		forms := Forms(secret)
		// The body mixes forms, their prefixes and filler.
		var body []byte
		for i, n := 0, rapid.IntRange(1, 8).Draw(t, "pieces"); i < n; i++ {
			switch rapid.IntRange(0, 2).Draw(t, "kind") {
			case 0:
				body = append(body, rapid.SampledFrom(forms).Draw(t, "form")...)
			case 1:
				f := rapid.SampledFrom(forms).Draw(t, "form")
				body = append(body, f[:rapid.IntRange(0, len(f)).Draw(t, "cut")]...)
			default:
				body = append(body, alpha.Draw(t, "filler")...)
			}
		}
		var cuts []int
		for i, n := 0, rapid.IntRange(0, 6).Draw(t, "cuts"); i < n; i++ {
			cuts = append(cuts, rapid.IntRange(0, len(body)).Draw(t, "cut"))
		}
		chunks := splitAt(body, sortedInts(cuts)...)
		shown := fmt.Sprintf("%q", chunks)
		got, err := io.ReadAll(NewReader(&chunkedReader{chunks: chunks}, secret))
		if err != nil {
			t.Fatal(err)
		}
		if want := Bytes(body, forms); string(got) != string(want) {
			t.Fatalf("secret %s chunks %s:\nstream %q\nwhole  %q", secret, shown, got, want)
		}
	})
}

func sortedInts(a []int) []int {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j] < a[j-1]; j-- {
			a[j], a[j-1] = a[j-1], a[j]
		}
	}
	return a
}

// TestPropScrubLeavesNoForm (391f4ba): for any secret (characters each
// escaping changes, unicode, quotes, a multi part JSON or Basic secret), any
// body of its forms, overlapping and back to back copies, cut prefixes and
// filler, and any cutting of the stream into reads of any size, the scrubbed
// stream holds no form of the secret (raw, query, path or JSON escaped, of
// the secret or a part) and nothing else changes: a body without a form
// comes back as it is. Secrets hold no "[" or "]", which the mark itself
// uses.
func TestPropScrubLeavesNoForm(t *testing.T) {
	char := `[A-Za-z0-9 +/=&"\\%?#:é日-]`
	single := rapid.StringMatching(char + `{4,14}`)
	part := rapid.StringMatching(char + `{8,12}`)
	filler := rapid.StringMatching(`[a-z0-9 ,{}:"\\%+/-]{0,8}`)
	rapid.Check(t, func(t *rapid.T) {
		var secret string
		switch rapid.IntRange(0, 2).Draw(t, "shape") {
		case 0:
			secret = single.Draw(t, "secret")
		case 1:
			js, _ := json.Marshal(map[string]string{"app_id": part.Draw(t, "id"), "app_key": part.Draw(t, "key")})
			secret = string(js)
		case 2:
			secret = rapid.StringMatching(`[a-z0-9]{3,8}`).Draw(t, "login") + ":" + part.Draw(t, "password")
		}
		forms := Forms(secret)
		var body []byte
		for i, n := 0, rapid.IntRange(0, 10).Draw(t, "pieces"); i < n; i++ {
			f := rapid.SampledFrom(forms).Draw(t, "form")
			switch rapid.IntRange(0, 3).Draw(t, "kind") {
			case 0:
				body = append(body, f...)
			case 1: // two copies sharing an end and a start
				k := rapid.IntRange(0, len(f)-1).Draw(t, "overlap")
				body = append(append(body, f...), f[k:]...)
			case 2:
				body = append(body, f[:rapid.IntRange(0, len(f)).Draw(t, "cut")]...)
			default:
				body = append(body, filler.Draw(t, "filler")...)
			}
		}
		var cuts []int
		for i, n := 0, rapid.IntRange(0, 8).Draw(t, "cuts"); i < n; i++ {
			cuts = append(cuts, rapid.IntRange(0, len(body)).Draw(t, "cut"))
		}
		chunks := splitAt(body, sortedInts(cuts)...)
		size := rapid.SampledFrom([]int{1, 2, 7, 64, 1 << 16}).Draw(t, "read size")
		r := NewReader(&chunkedReader{chunks: chunks}, secret)
		var got []byte
		buf := make([]byte, size)
		for {
			n, err := r.Read(buf)
			got = append(got, buf[:n]...)
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if hasAnyForm(got, forms) {
			t.Fatalf("secret %q body %q: scrubbed stream %q holds a form", secret, body, got)
		}
		whole := Bytes(body, forms)
		if hasAnyForm(whole, forms) {
			t.Fatalf("secret %q: Bytes left a form in %q", secret, whole)
		}
		if !Contains(body, forms) && (!bytes.Equal(got, body) || !bytes.Equal(whole, body)) {
			t.Fatalf("body %q without the key changed to %q", body, got)
		}
		// Every form is in Forms: the raw, escaped and JSON spellings of
		// the secret and of its parts.
		js, _ := json.Marshal(secret)
		for _, v := range []string{secret, url.QueryEscape(secret), url.PathEscape(secret), string(js[1 : len(js)-1])} {
			if !Contains([]byte(v), forms) {
				t.Fatalf("form %q of %q missing from Forms", v, secret)
			}
		}
	})
}
