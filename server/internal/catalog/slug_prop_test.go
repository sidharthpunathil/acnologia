package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
	"pgregory.net/rapid"
)

// TestPropUniqueServiceSlugIsFree: whatever services, groups and
// capabilities already hold slugs around the base (the base itself, its
// numbered variants, the time based fallback), the slug UniqueServiceSlug
// returns is free, so a new service never shadows a group or another
// service at /proxy/{slug}, and it is a valid slug whenever the base is
// one, long bases included.
func TestPropUniqueServiceSlugIsFree(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	n := 0
	rapid.Check(t, func(rt *rapid.T) {
		n++
		for _, q := range []string{`DELETE FROM services`, `DELETE FROM service_groups`, `DELETE FROM capabilities`} {
			if _, err := st.DB.Exec(q); err != nil {
				rt.Fatal(err)
			}
		}
		base := rapid.OneOf(
			rapid.StringMatching(`[a-z][a-z0-9]{0,8}`),
			rapid.StringMatching(`[a-z][a-z0-9-]{44,46}[a-z0-9]`), // 46 to 48 characters
		).Draw(rt, "base")
		var cands []string
		cands = append(cands, base)
		for i := 2; i < 100; i++ {
			cands = append(cands, fmt.Sprintf("%s-%d", base, i))
		}
		now := time.Now().Unix()
		for d := range int64(3) {
			cands = append(cands, fmt.Sprintf("%s-%d", base, now+d))
		}
		var taken []string
		if rapid.Bool().Draw(rt, "allTaken") {
			taken = cands
		} else {
			taken = rapid.SliceOfDistinct(rapid.SampledFrom(cands), rapid.ID[string]).Draw(rt, "taken")
		}
		// Long bases also collide in their shortened forms.
		if len(base) > 44 {
			for i := 2; i < 5; i++ {
				sfx := fmt.Sprintf("-%d", i)
				taken = append(taken, strings.TrimRight(base[:48-len(sfx)], "-")+sfx)
			}
		}
		taken = slices.Compact(slices.Sorted(slices.Values(taken)))
		for i, slug := range taken {
			var q string
			switch rapid.IntRange(0, 2).Draw(rt, "holder") {
			case 0:
				q = `INSERT INTO services(slug,name,provider,base_url,auth_type,auth_name,strategy,cooldown_sec,max_attempts,created_at) VALUES(?,'S','generic','https://x','bearer','Authorization','round_robin',30,3,1)`
			case 1:
				q = `INSERT INTO service_groups(slug,name,created_at) VALUES(?,'G',1)`
			case 2:
				q = `INSERT INTO capabilities(slug,name,created_at,updated_at) VALUES(?,'C',1,1)`
			}
			if _, err := st.DB.Exec(q, slug); err != nil {
				rt.Fatal(i, err)
			}
		}
		got := UniqueServiceSlug(ctx, st, base)
		if slices.Contains(taken, got) {
			rt.Fatalf("UniqueServiceSlug(%q) = %q, which a service, group or capability holds", base, got)
		}
		if busy, err := st.SlugTaken(ctx, got); err != nil || busy {
			rt.Fatalf("UniqueServiceSlug(%q) = %q, which is taken (%v)", base, got, err)
		}
		if ValidSlug(base) && !ValidSlug(got) {
			rt.Fatalf("UniqueServiceSlug(%q) = %q is not a valid slug", base, got)
		}
	})
}
