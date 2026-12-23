package keyscrub

import (
	"encoding/json"
	"fmt"
	"io"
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
