package api

import (
	"slices"
	"strings"
	"testing"

	"github.com/sidharthpunathil/acnologia/server/internal/mcpbridge"
	"pgregory.net/rapid"
)

// TestPropBridgeAcceptsServerGroups: the acn CLI's --groups check
// (mcpbridge) accepts any comma list of the control MCP's own groups and
// "all", in any order, with any spacing and empty items, and refuses a list
// with any name the server does not serve.
func TestPropBridgeAcceptsServerGroups(t *testing.T) {
	var ids []string
	for _, g := range ctlGroups {
		ids = append(ids, g.ID)
	}
	sep := rapid.SampledFrom([]string{",", ", ", " ,", " , ", ",,", ",\t"})
	rapid.Check(t, func(t *rapid.T) {
		names := rapid.SliceOfN(rapid.SampledFrom(append(slices.Clone(ids), "all")), 0, 8).Draw(t, "groups")
		bad := ""
		if rapid.Bool().Draw(t, "unknown") {
			bad = rapid.SampledFrom([]string{"Keys", "key", "everything", "admin2", "sharing-x", "ALL", "powers"}).Draw(t, "name")
			// Group names are matched without case, so a known one in
			// other letters is not unknown.
			if low := strings.ToLower(bad); slices.Contains(ids, low) || low == "all" {
				bad = ""
			}
		}
		parts := slices.Clone(names)
		if bad != "" {
			parts = slices.Insert(parts, rapid.IntRange(0, len(parts)).Draw(t, "at"), bad)
		}
		var b strings.Builder
		b.WriteString(rapid.SampledFrom([]string{"", " ", ","}).Draw(t, "lead"))
		for i, p := range parts {
			if i > 0 {
				b.WriteString(sep.Draw(t, "sep"))
			}
			b.WriteString(p)
		}
		b.WriteString(rapid.SampledFrom([]string{"", " ", ","}).Draw(t, "trail"))
		f := mcpbridge.Filters{Groups: b.String()}
		err := f.Normalize()
		if bad == "" && err != nil {
			t.Fatalf("--groups %q refused: %v", b.String(), err)
		}
		if bad != "" && err == nil {
			t.Fatalf("--groups %q with unknown group %q accepted", b.String(), bad)
		}
	})
}
