package peer

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/sidharthpunathil/acnologia/server/internal/catalog"
	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
	"pgregory.net/rapid"
)

// TestPropKeysAgreeOnFirstUse: any number of callers racing to create the
// server identity on a store without one all get the identity that ends up
// stored; and a failed read (a cancelled context) returns an error and
// never replaces the stored identity.
func TestPropKeysAgreeOnFirstUse(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	box, err := crypto.New(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		if _, err := st.DB.Exec(`DELETE FROM meta WHERE k=?`, metaKey); err != nil {
			rt.Fatal(err)
		}
		n := rapid.IntRange(2, 32).Draw(rt, "callers")
		failing := rapid.IntRange(0, n-1).Draw(rt, "failingCallers")
		got := make([]string, n)
		errs := make([]error, n)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range n {
			wg.Go(func() {
				cctx := ctx
				if i < failing {
					c, cancel := context.WithCancel(ctx)
					cancel()
					cctx = c
				}
				<-start
				priv, err := Keys(cctx, st, box)
				if err != nil {
					errs[i] = err
					return
				}
				got[i] = ServerID(priv.Public().(ed25519.PublicKey))
			})
		}
		close(start)
		wg.Wait()
		stored, found, err := st.LookupMeta(ctx, metaKey)
		if err != nil {
			rt.Fatal(err)
		}
		final, err := Keys(ctx, st, box)
		if err != nil {
			rt.Fatal(err)
		}
		want := ServerID(final.Public().(ed25519.PublicKey))
		for i := range n {
			if i < failing && errs[i] == nil {
				rt.Fatalf("caller %d with a cancelled context got a key", i)
			}
			if i >= failing && (errs[i] != nil || got[i] != want) {
				rt.Fatalf("caller %d got %q (%v), stored identity is %q", i, got[i], errs[i], want)
			}
		}
		// Later failing reads leave the stored identity alone.
		if found {
			c, cancel := context.WithCancel(ctx)
			cancel()
			if _, err := Keys(c, st, box); err == nil {
				rt.Fatal("a failing read returned a key")
			}
			if again, _, _ := st.LookupMeta(ctx, metaKey); again != stored {
				rt.Fatal("a failing read replaced the stored identity")
			}
		}
	})
}

// TestPropManifestSlugsValidated: a peer manifest service whose slug is not
// a valid slug (upper case, slashes, dots, a leading dash, too long) is
// refused, every valid one gets a local service with a valid slug that
// shadows no local group, and the link records exactly the valid ones.
func TestPropManifestSlugsValidated(t *testing.T) {
	owner := httptest.NewServer(http.NotFoundHandler())
	defer owner.Close()
	y, _ := newSyncer(t, owner)
	ctx := context.Background()
	n := 0
	rapid.Check(t, func(rt *rapid.T) {
		n++
		prefix := fmt.Sprintf("p%d", n)
		link, err := y.Store.CreatePeerLink(ctx, &store.PeerLink{PeerID: fmt.Sprint("acn_srv_o", n), PeerName: "Owner", PeerURL: owner.URL,
			PeerPublicKey: "x", RemoteShareID: fmt.Sprint("sh", n), Status: LinkActive, Prefix: prefix}, 0)
		if err != nil {
			rt.Fatal(err)
		}
		slugs := rapid.SliceOfNDistinct(rapid.OneOf(
			rapid.StringMatching(`[a-z0-9][a-z0-9-]{0,10}`),
			rapid.StringMatching(`[a-z][a-z0-9-]{44,52}`),
			rapid.SampledFrom([]string{"Bad", "a/b", "a.b", "-lead", "", "x y", "..", "a%2fb"}),
		), 1, 5, rapid.ID[string]).Draw(rt, "slugs")
		var ms []ManifestService
		for _, s := range slugs {
			ms = append(ms, ManifestService{Slug: s, Name: s, Provider: "ghost"})
			if rapid.Bool().Draw(rt, "group") && catalog.ValidSlug(prefix+"-"+s) {
				_, _ = y.Store.CreateGroup(ctx, &store.ServiceGroup{Slug: prefix + "-" + s, Name: "G", Members: []string{"x"}})
			}
		}
		if err := y.apply(ctx, link, "acn_token", &Manifest{Status: LinkActive, Services: ms}); err != nil {
			rt.Fatal(err)
		}
		l, err := y.Store.GetPeerLink(ctx, link.ID)
		if err != nil {
			rt.Fatal(err)
		}
		for _, s := range slugs {
			id, ok := l.Services[s]
			if ok != catalog.ValidSlug(s) {
				rt.Fatalf("manifest slug %q: created %v", s, ok)
			}
			if !ok {
				continue
			}
			sv, err := y.Store.GetService(ctx, id)
			if err != nil {
				rt.Fatal(err)
			}
			if !catalog.ValidSlug(sv.Slug) {
				rt.Fatalf("service for %q got the invalid slug %q", s, sv.Slug)
			}
			if g, err := y.Store.GetGroupBySlug(ctx, sv.Slug); err == nil && g != nil {
				rt.Fatalf("service %q shadows group %q", sv.Slug, g.Slug)
			}
		}
	})
}
