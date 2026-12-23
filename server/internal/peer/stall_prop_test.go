package peer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// stallOwner answers as an owner would, except that one endpoint of one
// owner host waits until released (or the call gives up).
type stallOwner struct {
	host     string // the owner that stalls
	endpoint string // manifest, logo or keys
	release  chan struct{}
	reached  chan struct{}
	once     sync.Once
	manifest []byte
}

func (o *stallOwner) RoundTrip(r *http.Request) (*http.Response, error) {
	ok := func(body string) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	var ep string
	switch p := r.URL.Path; {
	case strings.HasSuffix(p, "/manifest"):
		ep = "manifest"
	case strings.HasSuffix(p, "/logo"):
		ep = "logo"
	case strings.HasSuffix(p, "/keys"):
		ep = "keys"
	}
	if r.URL.Host == o.host && ep == o.endpoint {
		o.once.Do(func() { close(o.reached) })
		select {
		case <-o.release:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	switch ep {
	case "manifest":
		return ok(string(o.manifest))
	case "logo":
		return &http.Response{StatusCode: 404, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	case "keys":
		return ok(`{"keys":[]}`)
	}
	return ok(`{}`)
}

var stallLinks atomic.Int64

func stallLink(t *rapid.T, y *Syncer, host, mode string) *store.PeerLink {
	enc, _ := y.Box.Encrypt("acn_token_for_the_link")
	n := stallLinks.Add(1)
	link, err := y.Store.CreatePeerLink(context.Background(), &store.PeerLink{PeerID: "acn_srv_" + host, PeerName: host, PeerURL: "http://" + host,
		PeerPublicKey: "x", RemoteShareID: fmt.Sprintf("st%d", n), TokenEnc: enc, Status: LinkActive, Prefix: fmt.Sprintf("s%d", n), Mode: mode}, 0)
	if err != nil {
		t.Fatal(err)
	}
	return link
}

// TestPropOwnerStallBlocksNoOneElse (29c396e): while one owner stalls its
// manifest, a logo or its handed over keys for as long as it likes, a
// disconnect, a sync of another link, or a refusal heard on any link
// finishes at once: no call to an owner holds the sync lock.
func TestPropOwnerStallBlocksNoOneElse(t *testing.T) {
	y, _ := propSyncer(t)
	widget, _ := json.Marshal(map[string]any{"base_url": "https://api.widget.example", "auth": map[string]any{"type": "header", "name": "X-Key"}, "use_standard_rules": true,
		"examples": []any{map[string]any{"name": "List", "method": "GET", "path": "/items"}},
		"tests":    []any{map[string]any{"name": "ok", "status": 200, "body": "{}", "expect": "ok"}}})
	runs := 0
	rapid.Check(t, func(t *rapid.T) {
		// Each run imports a provider and builds services: 40 runs cover
		// every stall and action many times over.
		if runs++; runs > 40 {
			return
		}
		// A provider new to this server each time, so its logo is fetched.
		prov := fmt.Sprintf("widget%d", stallLinks.Load())
		manifest, _ := json.Marshal(Manifest{Status: LinkActive, Services: []ManifestService{{Slug: "widgets", Name: "Widgets", Provider: prov}},
			Providers: []ManifestProvider{{Slug: prov, Name: "Widget", Version: 1, Shared: true, Spec: widget}}})
		o := &stallOwner{host: "stall.invalid", endpoint: rapid.SampledFrom([]string{"manifest", "logo", "keys"}).Draw(t, "stalls"),
			release: make(chan struct{}), reached: make(chan struct{}), manifest: manifest}
		y.Client = func(bool) *http.Client { return &http.Client{Transport: o} }
		modeA := ModeProxy
		if o.endpoint == "keys" {
			modeA = ModeHandover
		}
		a := stallLink(t, y, "stall.invalid", modeA)
		b := stallLink(t, y, "ok.invalid", rapid.SampledFrom([]string{ModeProxy, ModeHandover}).Draw(t, "mode b"))
		ctx := context.Background()
		synced := make(chan struct{})
		go func() {
			defer close(synced)
			_, _ = y.Sync(ctx, a.ID)
		}()
		select {
		case <-o.reached:
		case <-time.After(5 * time.Second):
			close(o.release)
			t.Fatalf("the sync of the stalling owner never called %s", o.endpoint)
		}
		defer func() {
			close(o.release)
			<-synced
		}()
		action := rapid.SampledFrom([]string{"disconnect other", "sync other", "refusal on stalled", "refusal on other", "disconnect stalled"}).Draw(t, "action")
		start := time.Now()
		switch action {
		case "disconnect other":
			_, _ = y.Disconnect(ctx, b.ID)
		case "sync other":
			_, _ = y.Sync(ctx, b.ID)
		case "refusal on stalled":
			y.MarkRemoteState(ctx, a.ID, rapid.SampledFrom([]string{LinkPaused, LinkExpired, LinkRevoked}).Draw(t, "state"))
		case "refusal on other":
			y.MarkRemoteState(ctx, b.ID, rapid.SampledFrom([]string{LinkPaused, LinkExpired, LinkRevoked}).Draw(t, "state"))
		case "disconnect stalled":
			_, _ = y.Disconnect(ctx, a.ID)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("%s took %v while the owner stalled its %s", action, d, o.endpoint)
		}
	})
}

// TestPropManifestCapped (29c396e): however many services and providers a
// manifest lists, a sync takes at most maxManifestEntries of each.
func TestPropManifestCapped(t *testing.T) {
	y, _ := propSyncer(t)
	runs := 0
	rapid.Check(t, func(t *rapid.T) {
		// Building hundreds of services is slow: a few full runs suffice.
		if runs++; runs > 3 {
			return
		}
		ns := rapid.SampledFrom([]int{0, 1, 199, 200, 201, 1000}).Draw(t, "services")
		np := rapid.SampledFrom([]int{0, 3, 201, 1000}).Draw(t, "providers")
		m := &Manifest{Status: LinkActive}
		for i := range ns {
			m.Services = append(m.Services, ManifestService{Slug: fmt.Sprintf("svc%d", i), Name: "S", Provider: "nope"})
		}
		for i := range np {
			m.Providers = append(m.Providers, ManifestProvider{Slug: fmt.Sprintf("p%d", i), Name: "P", Version: 1})
		}
		link := propLink(t, y, ModeProxy)
		if err := y.apply(context.Background(), link, "acn_token_for_the_link", m); err != nil {
			t.Fatal(err)
		}
		got, err := y.Store.GetPeerLink(context.Background(), link.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Services) > maxManifestEntries || len(got.Services) != min(ns, maxManifestEntries) {
			t.Fatalf("%d services listed, %d taken", ns, len(got.Services))
		}
		var stored Manifest
		_ = json.Unmarshal(got.Manifest, &stored)
		if len(stored.Services) > maxManifestEntries || len(stored.Providers) > maxManifestEntries {
			t.Fatalf("stored manifest keeps %d services and %d providers", len(stored.Services), len(stored.Providers))
		}
		if (ns > maxManifestEntries || np > maxManifestEntries) != strings.Contains(got.LastError, "only the first") {
			t.Fatalf("%d services, %d providers: last error %q", ns, np, got.LastError)
		}
	})
}
