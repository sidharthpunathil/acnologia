package store

import (
	"context"
	"fmt"
	"testing"

	"pgregory.net/rapid"
)

// target_trusted follows the trust changes only: edits made from a copy of
// the service read earlier (a rotation switch, a settings edit, a handover
// sync) never bring back trust an untrust took away, nor take away trust a
// superadmin gave since.
func TestPropServiceTrustSurvivesStaleEdits(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	ctx := context.Background()
	n := 0
	rapid.Check(t, func(rt *rapid.T) {
		n++
		sv, err := s.CreateService(ctx, &Service{Slug: fmt.Sprint("svc-", n), Name: "Svc", Provider: "generic", BaseURL: "https://x.example",
			AuthType: "header", AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 60, MaxAttempts: 3, TargetTrusted: true})
		if err != nil {
			rt.Fatal(err)
		}
		trusted := true // the model: the last trust change
		copies := []*Service{}
		read := func(rt *rapid.T) *Service {
			cur, err := s.GetService(ctx, sv.ID)
			if err != nil {
				rt.Fatal(err)
			}
			return cur
		}
		rt.Repeat(map[string]func(*rapid.T){
			"read a copy": func(rt *rapid.T) {
				copies = append(copies, read(rt))
			},
			"edit from a copy": func(rt *rapid.T) {
				if len(copies) == 0 {
					rt.Skip("no copy")
				}
				c := *rapid.SampledFrom(copies).Draw(rt, "copy")
				c.Description = rapid.StringMatching(`[a-z ]{0,12}`).Draw(rt, "description")
				c.Rotation = rapid.SampledFrom([]string{"", "auto"}).Draw(rt, "rotation")
				if err := s.UpdateService(ctx, &c); err != nil {
					rt.Fatal(err)
				}
			},
			"untrust the provider": func(rt *rapid.T) {
				if _, err := s.UntrustProviderServices(ctx, "generic"); err != nil {
					rt.Fatal(err)
				}
				trusted = false
			},
			"edit that decides trust": func(rt *rapid.T) {
				if len(copies) == 0 {
					rt.Skip("no copy")
				}
				c := *rapid.SampledFrom(copies).Draw(rt, "copy")
				c.Name = rapid.StringMatching(`[A-Z][a-z]{0,8}`).Draw(rt, "name")
				b := rapid.Bool().Draw(rt, "trusted")
				if err := s.UpdateServiceTrust(ctx, &c, b); err != nil {
					rt.Fatal(err)
				}
				trusted = b
			},
			"switch rotation": func(rt *rapid.T) {
				if err := s.SetServiceRotation(ctx, sv.ID, rapid.SampledFrom([]string{"", "auto"}).Draw(rt, "mode")); err != nil {
					rt.Fatal(err)
				}
			},
			"superadmin trusts": func(rt *rapid.T) {
				if err := s.SetServiceTrusted(ctx, sv.ID); err != nil {
					rt.Fatal(err)
				}
				trusted = true
			},
			"": func(rt *rapid.T) {
				if got := read(rt).TargetTrusted; got != trusted {
					rt.Fatalf("target_trusted is %v, the last trust change made it %v", got, trusted)
				}
			},
		})
	})
}
