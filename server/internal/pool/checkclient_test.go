package pool

import (
	"context"
	"net/http"
	"testing"

	"github.com/sidharthpunathil/acnologia/server/internal/egress"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// A service on an untrusted peer link is health checked through the public
// address client even with an egress proxy set: the proxy would resolve the
// peer owner's host itself, out of the check's reach.
func TestCheckClientKeepsPublicOnlyOverEgress(t *testing.T) {
	t.Parallel()
	p, st, sv, ids := leastUsedPool(t)
	ctx := context.Background()
	enc, _ := p.Box.Encrypt("http://127.0.0.1:9")
	eg, err := st.CreateEgress(ctx, &store.EgressProxy{Name: "corp", URLEnc: enc, URLHint: "127.0.0.1:9"})
	if err != nil {
		t.Fatal(err)
	}
	p.Egress = egress.New(st, p.Box, nil)
	p.PublicClient = &http.Client{}
	k := mustKey(t, st, ids[0])
	k.EgressID = &eg.ID
	link := int64(1)
	peer := *sv
	peer.EgressID, peer.PeerLinkID, peer.PeerTrusted = &eg.ID, &link, false
	c, err := p.checkClient(ctx, &peer, k)
	if err != nil || c != p.PublicClient {
		t.Fatalf("untrusted peer service: got %v, %v; want the public client", c, err)
	}
	// A trusted link, or a service of this server, still uses the egress proxy.
	peer.PeerTrusted = true
	if c, err := p.checkClient(ctx, &peer, k); err != nil || c == p.PublicClient || c == p.Client {
		t.Fatalf("trusted peer service: got %v, %v; want the egress client", c, err)
	}
}
