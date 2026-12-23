package api

import (
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// Folding ids out of a path is idempotent, keeps the segment count, and only
// ever replaces whole segments with {id}.
func TestPropFoldPathIDs(t *testing.T) {
	t.Parallel()
	seg := rapid.OneOf(
		rapid.StringMatching(`[a-z][a-z0-9_.:-]{0,12}`),
		rapid.StringMatching(`[0-9]{1,12}`),
		rapid.StringMatching(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`),
		rapid.StringMatching(`[A-Za-z0-9]{16,24}`),
		rapid.Just(""),
	)
	rapid.Check(t, func(t *rapid.T) {
		segs := rapid.SliceOfN(seg, 1, 8).Draw(t, "segs")
		path := "/" + strings.Join(segs, "/")
		got := foldPathIDs(path)
		if again := foldPathIDs(got); again != got {
			t.Fatalf("not idempotent: %q -> %q -> %q", path, got, again)
		}
		in, out := strings.Split(path, "/"), strings.Split(got, "/")
		if len(in) != len(out) {
			t.Fatalf("segment count changed: %q -> %q", path, got)
		}
		for i := range in {
			if out[i] != in[i] && out[i] != "{id}" {
				t.Fatalf("segment %d rewritten to %q, not {id}", i, out[i])
			}
		}
	})
}

// A request line splits back into the method and path it was built from,
// whatever queue note or query follows the path.
func TestPropSplitRequestLine(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		method := rapid.SampledFrom([]string{"GET", "POST", "PUT", "PATCH", "DELETE"}).Draw(t, "method")
		path := "/" + rapid.StringMatching(`[a-z0-9/_.-]{0,30}`).Draw(t, "path")
		tail := rapid.SampledFrom([]string{"", "?a=b", " (queued 120ms for a free key)", "?x=1 (queued 1s for a free key)", "#frag"}).Draw(t, "tail")
		m, p, ok := splitRequestLine(method + " " + path + tail)
		if !ok || m != method || p != path {
			t.Fatalf("split(%q) = %q %q %v", method+" "+path+tail, m, p, ok)
		}
	})
}
