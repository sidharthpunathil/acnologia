package pool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/sidharthpunathil/acnologia/server/internal/catalog"
	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
	"pgregory.net/rapid"
)

// TestPropSecretGoesOnlyWhereItBelongs: across random services (base URLs
// on shared and different sites, IPs and bare hosts, auth placements, peer
// services, trashed ones), random key source links and random keys
// (hidden, restricted, disabled, trashed, twins), a pick hands a service
// only its own key, or a key of its source when CanShareKeys holds right
// now and the key is active, not hidden, not restricted, not trashed and
// not the same secret as one of the service's own. MayUse agrees, and a
// health check never runs a key against another service.
func TestPropSecretGoesOnlyWhereItBelongs(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	box, _ := crypto.New(bytes.Repeat([]byte{7}, 32))
	p := New(st, box)
	ctx := context.Background()
	n := 0
	rapid.Check(t, func(rt *rapid.T) {
		n++
		bases := []string{"https://api.example.com", "https://v2.example.com/x", "https://example.net", "http://10.0.0.1:80", "http://10.0.0.1:81", "http://intranet:8080"}
		auths := [][2]string{{"header", "X-Key"}, {"bearer", "Authorization"}, {"query", "api_key"}}
		var svcs []*store.Service
		for i := range rapid.IntRange(2, 4).Draw(rt, "services") {
			a := rapid.SampledFrom(auths).Draw(rt, "auth")
			prov := "generic"
			if rapid.IntRange(0, 5).Draw(rt, "peer") == 0 {
				prov = providers.PeerSlug
			}
			sv, err := st.CreateService(ctx, &store.Service{Slug: fmt.Sprintf("ks%d-%d", n, i), Name: "S", Provider: prov, BaseURL: rapid.SampledFrom(bases).Draw(rt, "base"),
				AuthType: a[0], AuthName: a[1], Strategy: "round_robin", CooldownSec: 1, MaxAttempts: 1})
			if err != nil {
				rt.Fatal(err)
			}
			if rapid.Bool().Draw(rt, "trusted") {
				if _, err := st.DB.Exec(`UPDATE services SET target_trusted=1 WHERE id=?`, sv.ID); err != nil {
					rt.Fatal(err)
				}
			}
			svcs = append(svcs, sv)
		}
		for _, sv := range svcs {
			if rapid.Bool().Draw(rt, "linked") {
				src := rapid.SampledFrom(svcs).Draw(rt, "source")
				if err := st.SetKeySource(ctx, sv.ID, &src.ID); err != nil {
					rt.Fatal(err)
				}
			}
		}
		secrets := []string{"alpha-secret", "beta-secret", "gamma-secret", "delta-secret"}
		for _, sv := range svcs {
			for _, sec := range rapid.SliceOfNDistinct(rapid.SampledFrom(secrets), 0, 3, rapid.ID[string]).Draw(rt, "keys") {
				enc, _ := box.Encrypt(sec)
				k, err := st.CreateKey(ctx, store.NewKey{ServiceID: sv.ID, Label: sec, SecretEnc: enc, SecretFP: sec, Tier: "primary", Weight: 1,
					Hidden: rapid.IntRange(0, 3).Draw(rt, "hidden") == 0, Restricted: rapid.IntRange(0, 3).Draw(rt, "restricted") == 0})
				if err != nil {
					rt.Fatal(err)
				}
				switch rapid.IntRange(0, 5).Draw(rt, "state") {
				case 0:
					s := store.StatusDisabled
					if err := st.UpdateKey(ctx, k.ID, store.KeyPatch{Status: &s}); err != nil {
						rt.Fatal(err)
					}
				case 1:
					if _, err := st.TrashKeyByID(ctx, k.ID, nil); err != nil {
						rt.Fatal(err)
					}
				}
			}
		}
		if rapid.IntRange(0, 3).Draw(rt, "trashService") == 0 {
			if _, err := st.TrashServiceByID(ctx, rapid.SampledFrom(svcs).Draw(rt, "trashed").ID, nil); err != nil {
				rt.Fatal(err)
			}
		}
		byID := map[int64]*store.Service{}
		for _, sv := range svcs {
			if got, err := st.GetService(ctx, sv.ID); err == nil {
				byID[sv.ID] = got
			}
		}
		twin := func(svcID, keyID int64) bool {
			var n int
			if err := st.DB.QueryRow(`SELECT COUNT(*) FROM keys o JOIN keys k ON k.id=? WHERE o.service_id=? AND o.deleted_at IS NULL AND o.secret_fp=k.secret_fp`,
				keyID, svcID).Scan(&n); err != nil {
				rt.Fatal(err)
			}
			return n > 0
		}
		trashed := func(keyID int64) bool {
			var n int
			if err := st.DB.QueryRow(`SELECT COUNT(*) FROM keys WHERE id=? AND deleted_at IS NOT NULL`, keyID).Scan(&n); err != nil {
				rt.Fatal(err)
			}
			return n > 0
		}
		for _, sv := range byID {
			allowHidden := rapid.Bool().Draw(rt, "allowHidden")
			for range 4 {
				pk, err := p.Pick(ctx, sv, 0, allowHidden, nil)
				if err != nil {
					break
				}
				k := pk.Key
				pk.Release()
				if !p.MayUse(ctx, sv, 0, allowHidden, k) {
					rt.Fatalf("service %d picked key %d that MayUse refuses", sv.ID, k.ID)
				}
				if k.ServiceID == sv.ID {
					continue
				}
				src := byID[k.ServiceID]
				switch {
				case sv.KeySourceID == nil || *sv.KeySourceID != k.ServiceID || src == nil:
					rt.Fatalf("service %d got key %d of unlinked service %d", sv.ID, k.ID, k.ServiceID)
				case !catalog.CanShareKeys(sv, src):
					rt.Fatalf("service %d (%s %s %s) got key %d of %d (%s %s %s) though they may not share", sv.ID, sv.BaseURL, sv.AuthType, sv.AuthName,
						k.ID, src.ID, src.BaseURL, src.AuthType, src.AuthName)
				case k.Status != store.StatusActive || k.Hidden || k.Restricted || trashed(k.ID) || twin(sv.ID, k.ID):
					rt.Fatalf("service %d got shared key %+v that is not shareable", sv.ID, k)
				}
			}
			// A check only ever runs a key against its own service.
			for _, other := range byID {
				if other.ID == sv.ID {
					continue
				}
				keys, _ := st.ListKeys(ctx, other.ID, true)
				for _, k := range keys {
					if err := p.Check(ctx, sv, k); !errors.Is(err, ErrWrongService) {
						rt.Fatalf("checking key %d of service %d against service %d: %v", k.ID, other.ID, sv.ID, err)
					}
				}
			}
		}
	})
}
