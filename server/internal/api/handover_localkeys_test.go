package api

import (
	"context"
	"fmt"
	"testing"
)

// A service holding keys another server handed over follows that server's
// base URL and auth, so keys added here would follow it too. Neither the
// add keys route nor the app MCP's add_keys takes keys for it.
func TestHandoverServiceRefusesLocalKeys(t *testing.T) {
	t.Parallel()
	a, b := newEnv(t), newEnv(t)
	a.addKeys(map[string]any{"secret": "ownerkey-for-handover"})
	sh := a.newShare(map[string]any{"name": "Keys", "services": []string{"serpapi"}, "mode": "handover", "private_network": true})
	link := b.connect(sh.Invite, 201)
	held := handedKeys(t, b, link.ID)
	if len(held) != 1 {
		t.Fatalf("handed %+v", held)
	}
	sv, err := b.st.GetService(context.Background(), held[0].ServiceID)
	if err != nil || sv.PeerLinkID == nil {
		t.Fatalf("handover service %+v %v", sv, err)
	}

	var res struct {
		Error struct{ Code string } `json:"error"`
	}
	b.do(b.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", sv.ID), map[string]any{"keys": []map[string]any{{"secret": "local-key-added-here", "hidden": true}}}, 409, &res)
	if res.Error.Code != "peer_service" {
		t.Fatalf("add keys: %+v", res.Error)
	}

	appID, tok := b.app(map[string]any{"name": "agent"})
	b.do(b.super, "PUT", "/api/admin/apps/"+itoa(int(appID))+"/mcp", map[string]any{"core": true, "manage": true}, 200, nil)
	m := &mcpClient{e: b, tok: tok}
	if out, isErr := m.tool("add_keys", map[string]any{"service": sv.Slug, "keys": []any{map[string]any{"secret": "local-key-added-by-mcp"}}}); !isErr {
		t.Fatalf("MCP add_keys on a handover service: %v", out)
	}
	if local, err := b.st.ServiceHasLocalKeys(context.Background(), sv.ID); err != nil || local {
		t.Fatalf("a local key landed on the handover service: %v %v", local, err)
	}
}
