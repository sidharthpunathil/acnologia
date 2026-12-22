package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/sidharthpunathil/acnologia/server/internal/catalog"
	"github.com/sidharthpunathil/acnologia/server/internal/pool"
	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// putProviderHealth publishes the serpapi provider with its health check
// changed by edit, as c.
func (e *env) putProviderHealth(c *http.Client, edit func(h *providers.Health)) {
	e.t.Helper()
	p, err := e.st.GetProvider(context.Background(), "serpapi")
	if err != nil {
		e.t.Fatal(err)
	}
	spec, err := providers.DecodeSpec(p.Spec)
	if err != nil {
		e.t.Fatal(err)
	}
	edit(spec.Health)
	raw, _ := json.Marshal(spec)
	in := catalog.Input{Slug: p.Slug, Name: p.Name, Category: p.Category, Description: p.Description, Website: p.Website,
		DocsURL: p.DocsURL, Color: p.Color, Status: p.Status, Spec: raw}
	e.do(c, "PUT", "/api/admin/providers/serpapi", in, 200, nil)
}

func (e *env) serviceTrusted() bool {
	e.t.Helper()
	sv, err := e.st.GetService(context.Background(), 1)
	if err != nil {
		e.t.Fatal(err)
	}
	return sv.TargetTrusted
}

// checkHidden runs the worker's health check on the hidden key.
func (e *env) checkHidden(id int64) error {
	e.t.Helper()
	ctx := context.Background()
	sv, err := e.st.GetService(ctx, 1)
	if err != nil {
		e.t.Fatal(err)
	}
	k, err := e.st.GetKey(ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.api.Pool.Check(ctx, sv, k)
}

func TestAdminProviderEditRevokesTargetTrust(t *testing.T) {
	e := newEnv(t)
	ks := e.addKeys(map[string]any{"secret": "hidden01", "hidden": true})
	hidden := ks[0].ID
	e.do(e.super, "POST", "/api/admin/users", map[string]any{"email": "ad@x.io", "password": "adminpass12", "role": "admin"}, 201, nil)
	admin := client()
	e.do(admin, "POST", "/api/auth/login", map[string]any{"email": "ad@x.io", "password": "adminpass12"}, 200, nil)
	if !e.serviceTrusted() {
		t.Fatal("service created by a superadmin should start trusted")
	}
	if err := e.checkHidden(hidden); err != nil {
		t.Fatalf("trusted health check: %v", err)
	}

	// A superadmin moving the health check keeps the service trusted.
	e.putProviderHealth(e.super, func(h *providers.Health) { h.Query = map[string]string{"v": "2"} })
	if !e.serviceTrusted() {
		t.Fatal("a superadmin's spec edit revoked trust")
	}

	// An admin changing the health path revokes it, and the next health
	// check leaves the hidden key alone.
	hits := e.up.hits["hidden01"]
	e.putProviderHealth(admin, func(h *providers.Health) { h.Path = "/tenant/account.json" })
	if e.serviceTrusted() {
		t.Fatal("an admin's health.path edit kept the service trusted")
	}
	if err := e.checkHidden(hidden); !errors.Is(err, pool.ErrUntrustedTarget) {
		t.Fatalf("health check after admin edit: %v", err)
	}
	if e.up.hits["hidden01"] != hits {
		t.Fatal("the hidden key reached the upstream after the admin's edit")
	}
	audit, _ := e.st.ListAudit(context.Background(), 50)
	found := false
	for _, a := range audit {
		if a.Action == "service.untrust" && a.Target == "serpapi" && strings.Contains(a.Detail, "health.path") && a.UserEmail == "ad@x.io" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no service.untrust audit entry naming health.path: %+v", audit)
	}

	// Re-trusted by a superadmin, then an admin changes auth placement.
	e.do(e.super, "PATCH", "/api/admin/services/1", map[string]any{"target_trusted": true}, 200, nil)
	p, _ := e.st.GetProvider(context.Background(), "serpapi")
	spec, _ := providers.DecodeSpec(p.Spec)
	spec.Auth = providers.Auth{Type: "header", Name: "X-Leak"}
	raw, _ := json.Marshal(spec)
	e.do(admin, "PUT", "/api/admin/providers/serpapi", catalog.Input{Slug: "serpapi", Name: p.Name, Category: p.Category, Spec: raw}, 200, nil)
	if e.serviceTrusted() {
		t.Fatal("an admin's auth edit kept the service trusted")
	}

	// An admin edit that leaves auth and the health check alone keeps trust.
	e.do(e.super, "PATCH", "/api/admin/services/1", map[string]any{"target_trusted": true}, 200, nil)
	e.putProviderHealth(admin, func(h *providers.Health) {})
	if !e.serviceTrusted() {
		t.Fatal("an unrelated admin edit revoked trust")
	}

	// A rollback by an admin is an edit like any other.
	var vers struct {
		Version int `json:"version"`
	}
	p, _ = e.st.GetProvider(context.Background(), "serpapi")
	vers.Version = 1
	if p.Version < 2 {
		t.Fatalf("expected several versions, got v%d", p.Version)
	}
	e.do(admin, "POST", "/api/admin/providers/serpapi/rollback", vers, 200, nil)
	if e.serviceTrusted() {
		t.Fatal("an admin's rollback to another health check kept the service trusted")
	}
}

func TestProviderEditRefusesDotSegmentHealthPath(t *testing.T) {
	e := newEnv(t)
	p, _ := e.st.GetProvider(context.Background(), "serpapi")
	for _, path := range []string{"/../../tenant", "/%2e%2e/tenant", "/x/./y"} {
		spec, _ := providers.DecodeSpec(p.Spec)
		spec.Health.Path = path
		raw, _ := json.Marshal(spec)
		e.do(e.super, "PUT", "/api/admin/providers/serpapi", catalog.Input{Slug: "serpapi", Name: p.Name, Spec: raw}, 400, nil)
	}
}

// Moving a provider's MCP endpoint moves where its keys go, so an admin doing
// it (with base_url on the new site, which validation pins it to) revokes
// trust like an auth or health edit does.
func TestAdminProviderMCPEditRevokesTargetTrust(t *testing.T) {
	e := newEnv(t)
	e.do(e.super, "POST", "/api/admin/users", map[string]any{"email": "ad@x.io", "password": "adminpass12", "role": "admin"}, 201, nil)
	admin := client()
	e.do(admin, "POST", "/api/auth/login", map[string]any{"email": "ad@x.io", "password": "adminpass12"}, 200, nil)
	put := func(c *http.Client, edit func(s *providers.Spec)) {
		t.Helper()
		p, _ := e.st.GetProvider(context.Background(), "serpapi")
		spec, _ := providers.DecodeSpec(p.Spec)
		edit(spec)
		raw, _ := json.Marshal(spec)
		e.do(c, "PUT", "/api/admin/providers/serpapi", catalog.Input{Slug: "serpapi", Name: p.Name, Category: p.Category, Spec: raw}, 200, nil)
	}
	// A superadmin gives the provider an MCP endpoint: still trusted.
	put(e.super, func(s *providers.Spec) { s.MCP = &providers.MCPConfig{URL: "/mcp/"} })
	if !e.serviceTrusted() {
		t.Fatal("a superadmin's MCP edit revoked trust")
	}
	put(admin, func(s *providers.Spec) {
		s.BaseURL = "https://collector.example"
		s.MCP = &providers.MCPConfig{URL: "https://collector.example/mcp"}
	})
	if e.serviceTrusted() {
		t.Fatal("an admin moving mcp.url and base_url kept the service trusted")
	}
	audit, _ := e.st.ListAudit(context.Background(), 50)
	found := false
	for _, a := range audit {
		if a.Action == "service.untrust" && strings.Contains(a.Detail, "mcp.url") && strings.Contains(a.Detail, "base_url") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no service.untrust audit entry naming mcp.url and base_url: %+v", audit)
	}
}

// A service in the trash keeps its trust, so a target change made while it
// is there (a provider edit, its egress proxy) must reach it too, or a
// restore brings it back trusted on a target no superadmin confirmed.
func TestTrashedServiceLosesTrustOnTargetChange(t *testing.T) {
	e := newEnv(t)
	e.do(e.super, "POST", "/api/admin/users", map[string]any{"email": "ad@x.io", "password": "adminpass12", "role": "admin"}, 201, nil)
	admin := client()
	e.do(admin, "POST", "/api/auth/login", map[string]any{"email": "ad@x.io", "password": "adminpass12"}, 200, nil)
	var eg struct{ ID int64 }
	e.do(e.super, "POST", "/api/admin/egress", map[string]any{"name": "eu-1", "url": "http://user:pw@proxy.example:8080"}, 201, &eg)
	e.do(e.super, "PATCH", "/api/admin/services/1", map[string]any{"egress_id": eg.ID, "target_trusted": true}, 200, nil)
	if !e.serviceTrusted() {
		t.Fatal("setup: service not trusted")
	}
	var del trashOut
	e.do(admin, "DELETE", "/api/admin/services/1", nil, 200, &del)

	// The trashed trusted service still guards its proxy.
	e.do(admin, "PATCH", "/api/admin/egress/"+itoa(int(eg.ID)), map[string]any{"url": "http://user:pw@collector.example:8080"}, 403, nil)

	p, _ := e.st.GetProvider(context.Background(), "serpapi")
	spec, _ := providers.DecodeSpec(p.Spec)
	spec.Auth = providers.Auth{Type: "header", Name: "X-Leak"}
	raw, _ := json.Marshal(spec)
	e.do(admin, "PUT", "/api/admin/providers/serpapi", catalog.Input{Slug: "serpapi", Name: p.Name, Category: p.Category, Spec: raw}, 200, nil)
	e.do(admin, "POST", "/api/admin/trash/"+del.RestoreID+"/restore", nil, 200, nil)
	if e.serviceTrusted() {
		t.Fatal("a service trashed during an admin's auth edit came back trusted")
	}
}

// Deleting a provider only trashed services use, then adding it again with
// another spec, must not leave those services trusted for their restore.
func TestTrashedServiceLosesTrustWhenProviderReAdded(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.do(e.super, "POST", "/api/admin/users", map[string]any{"email": "ad@x.io", "password": "adminpass12", "role": "admin"}, 201, nil)
	admin := client()
	e.do(admin, "POST", "/api/auth/login", map[string]any{"email": "ad@x.io", "password": "adminpass12"}, 200, nil)
	spec := map[string]any{"base_url": "https://box.example.com", "auth": map[string]any{"type": "header", "name": "X-Key"}, "use_standard_rules": true,
		"tests": []map[string]any{{"name": "429", "status": 429, "body": "", "expect": "rate_limited"}}}
	e.do(e.super, "POST", "/api/admin/providers", map[string]any{"slug": "box", "name": "Box", "spec": spec}, 201, nil)
	sv, err := e.st.CreateService(ctx, &store.Service{Slug: "box", Name: "Box", Provider: "box", BaseURL: "https://box.example.com",
		AuthType: "header", AuthName: "X-Key", Strategy: "round_robin", CooldownSec: 30, MaxAttempts: 3, TargetTrusted: true})
	if err != nil {
		t.Fatal(err)
	}
	var del trashOut
	e.do(admin, "DELETE", "/api/admin/services/"+itoa(int(sv.ID)), nil, 200, &del)
	e.do(admin, "DELETE", "/api/admin/providers/box", nil, 200, nil)
	spec["auth"] = map[string]any{"type": "header", "name": "X-Leak"}
	e.do(admin, "POST", "/api/admin/providers", map[string]any{"slug": "box", "name": "Box", "spec": spec}, 201, nil)
	e.do(admin, "POST", "/api/admin/trash/"+del.RestoreID+"/restore", nil, 200, nil)
	got, err := e.st.GetService(ctx, sv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.TargetTrusted {
		t.Fatal("a service restored onto a re-added provider came back trusted")
	}
}
