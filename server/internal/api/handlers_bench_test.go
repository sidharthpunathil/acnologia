//go:build !windows

package api

// Dashboard and agent handler benchmarks on a populated database: a few
// hundred services, thousands of keys and tens of thousands of events,
// served in process (no network).
//
//	go test ./internal/api -run XXX -bench 'Handlers' -benchmem -count=6
//	go test ./internal/api -run XXX -bench 'Handlers/services$' -cpuprofile cpu.out

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/sidharthpunathil/acnologia/server/internal/agent"
	"github.com/sidharthpunathil/acnologia/server/internal/catalog"
	"github.com/sidharthpunathil/acnologia/server/internal/config"
	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

const (
	hbServices = 300
	hbKeys     = 4000
	hbEvents   = 40000
	hbApps     = 30
	hbKeyless  = 40
)

type hbEnv struct {
	api    *Server
	h      http.Handler
	st     *store.Store
	cookie string
	token  string
	svcID  int64
	keyID  int64
	slug   string
}

var (
	hbOnce sync.Once
	hb     *hbEnv
	hbErr  error
)

// handlersEnv builds the populated server once per test binary.
func handlersEnv(b *testing.B) *hbEnv {
	hbOnce.Do(func() { hb, hbErr = newHBEnv() })
	if hbErr != nil {
		b.Fatal(hbErr)
	}
	return hb
}

func newHBEnv() (*hbEnv, error) {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError + 10})))
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "acn-hbench-")
	if err != nil {
		return nil, err
	}
	st, err := store.Open(dir)
	if err != nil {
		return nil, err
	}
	box, _ := crypto.New(bytes.Repeat([]byte{7}, 32))
	cat := &catalog.Catalog{Store: st}
	if err := cat.Boot(ctx); err != nil {
		return nil, err
	}
	ag := agent.New(agent.Config{}, st, cat, box)
	s := New(config.Config{Version: "test", MaxBodyBytes: 1 << 20}, st, testPool(st, box), cat, ag,
		fstest.MapFS{"index.html": {Data: []byte("ui")}}, []byte("# Acnologia {{BASE_URL}}\n\nSee {{BASE_URL}}/docs and {{BASE_URL}}/mcp.\n"))
	e := &hbEnv{api: s, h: s.Router(), st: st}

	// First run setup, through the handler, for a superadmin session.
	rec := e.do("POST", "/api/auth/setup", `{"email":"root@x.io","password":"supersecret1"}`, "")
	if rec.Code != 200 {
		return nil, fmt.Errorf("setup: %d %s", rec.Code, rec.Body)
	}
	for _, c := range rec.Result().Cookies() {
		e.cookie += c.Name + "=" + c.Value + "; "
	}

	builtins := providers.Builtins()
	r := rand.New(rand.NewPCG(1, 2))
	var svcIDs []int64
	for i := range hbServices {
		b := builtins[i%len(builtins)]
		slug := fmt.Sprintf("%s-%d", b.Slug, i)
		sv := &store.Service{Slug: slug, Name: b.Name + fmt.Sprint(" ", i), Provider: b.Slug, Category: b.Category,
			BaseURL: b.Spec.BaseURL, AuthType: b.Spec.Auth.Type, AuthName: b.Spec.Auth.Name, Strategy: "round_robin",
			CooldownSec: 60, MaxAttempts: 3}
		if sv.BaseURL == "" {
			sv.BaseURL = "https://example.com"
		}
		if sv.AuthType == "" {
			sv.AuthType = "bearer"
		}
		got, err := st.CreateService(ctx, sv)
		if err != nil {
			return nil, fmt.Errorf("service %s: %w", slug, err)
		}
		svcIDs = append(svcIDs, got.ID)
	}
	e.svcID, e.slug = svcIDs[0], fmt.Sprintf("%s-0", builtins[0].Slug)
	// Services with no keys yet, on the site of one that has them: the
	// shared keys report suggests a source for each.
	for i := range hbKeyless {
		b := builtins[i%len(builtins)]
		if b.Spec.BaseURL == "" {
			continue
		}
		sv := &store.Service{Slug: fmt.Sprintf("%s-new-%d", b.Slug, i), Name: b.Name + " new", Provider: b.Slug, Category: b.Category,
			BaseURL: b.Spec.BaseURL, AuthType: orDefault(b.Spec.Auth.Type, "bearer"), AuthName: b.Spec.Auth.Name, Strategy: "round_robin",
			CooldownSec: 60, MaxAttempts: 3}
		if _, err := st.CreateService(ctx, sv); err != nil {
			return nil, fmt.Errorf("service %s: %w", sv.Slug, err)
		}
	}

	var appIDs []int64
	for i := range hbApps {
		rec := e.do("POST", "/api/admin/apps", fmt.Sprintf(`{"name":"app-%d"}`, i), e.cookie)
		if rec.Code >= 300 {
			return nil, fmt.Errorf("app: %d %s", rec.Code, rec.Body)
		}
		if i == 0 {
			e.token = jsonField(rec.Body.Bytes(), "token")
		}
	}
	apps, _ := st.ListApps(ctx)
	for _, a := range apps {
		appIDs = append(appIDs, a.ID)
	}

	var nks []store.NewKey
	for i := range hbKeys {
		secret := fmt.Sprintf("sk-hbench-%06d-abcdefghijklmnop", i)
		if i%50 == 1 {
			// The same secret in two services: twins.
			secret = fmt.Sprintf("sk-hbench-%06d-abcdefghijklmnop", i-1)
		}
		enc, _ := box.Encrypt(secret)
		nk := store.NewKey{ServiceID: svcIDs[i%len(svcIDs)], Label: fmt.Sprintf("key %d", i), SecretEnc: enc,
			SecretFP: box.Fingerprint(secret), Hint: secret[len(secret)-4:], Tier: "primary", Weight: 1}
		if i%10 == 0 {
			nk.AppIDs = []int64{appIDs[i%len(appIDs)]}
		}
		if i%17 == 0 {
			nk.Hidden = true
		}
		nks = append(nks, nk)
	}
	if _, _, err := st.CreateKeys(ctx, nks); err != nil {
		return nil, err
	}
	if _, err := st.DB.ExecContext(ctx, `UPDATE keys SET status=CASE id%7 WHEN 4 THEN 'exhausted' WHEN 5 THEN 'invalid' WHEN 6 THEN 'disabled' ELSE 'active' END`); err != nil {
		return nil, err
	}
	var keyIDs []int64
	rows, _ := st.DB.QueryContext(ctx, `SELECT id FROM keys ORDER BY id`)
	for rows.Next() {
		var id int64
		_ = rows.Scan(&id)
		keyIDs = append(keyIDs, id)
	}
	rows.Close()
	e.keyID = keyIDs[1]

	// Events over the last 30 days, straight into the table.
	kinds := []string{"lease", "proxy", "proxy", "proxy", "rate_limited", "error", "cache_hit", "quota_exhausted"}
	tx, err := st.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	ins, err := tx.PrepareContext(ctx, `INSERT INTO events(ts,kind,service_id,key_id,app_id,status_code,latency_ms,detail,cost,data) VALUES(?,?,?,?,?,?,?,?,?,'')`)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	for i := range hbEvents {
		ki := r.IntN(len(keyIDs))
		k := keyIDs[ki]
		sid := svcIDs[ki%len(svcIDs)]
		ts := now - int64(r.IntN(30*86400))
		kind := kinds[r.IntN(len(kinds))]
		cost := 0.0
		if kind == "proxy" {
			cost = 0.002
		}
		if _, err := ins.ExecContext(ctx, ts, kind, sid, k, appIDs[i%len(appIDs)], 200, 120, fmt.Sprintf("GET /v1/items/%d", i%50), cost); err != nil {
			return nil, err
		}
	}
	ins.Close()
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	// Planner statistics, as the housekeeping prune leaves them on a server
	// that has been running.
	if _, err := st.DB.ExecContext(ctx, `PRAGMA optimize=0x10002`); err != nil {
		return nil, err
	}
	return e, nil
}

func jsonField(b []byte, name string) string {
	i := bytes.Index(b, []byte(`"`+name+`":"`))
	if i < 0 {
		return ""
	}
	rest := b[i+len(name)+4:]
	j := bytes.IndexByte(rest, '"')
	return string(rest[:j])
}

// sinkWriter is a ResponseWriter that keeps the status and drops the body,
// as a server writing to a socket would, so the benchmark does not time a
// recorder's growing buffer.
type sinkWriter struct {
	h    http.Header
	code int
	n    int
}

func (w *sinkWriter) Header() http.Header { return w.h }
func (w *sinkWriter) WriteHeader(c int) {
	if w.code == 0 {
		w.code = c
	}
}
func (w *sinkWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = 200
	}
	w.n += len(b)
	return len(b), nil
}

// sink serves req into a sinkWriter.
func (e *hbEnv) sink(req *http.Request) {
	e.h.ServeHTTP(&sinkWriter{h: http.Header{}}, req)
}

func (e *hbEnv) adminReq(path string) *http.Request {
	req := httptest.NewRequest("GET", path, nil)
	req.Host = "127.0.0.1:8080"
	req.RemoteAddr = "127.0.0.1:5000"
	req.Header.Set("X-Requested-With", "test")
	req.Header.Set("Cookie", e.cookie)
	return req
}

func (e *hbEnv) appReq(method, path, body string) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Host = "127.0.0.1:8080"
	req.RemoteAddr = "127.0.0.1:5000"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.token)
	return req
}

func (e *hbEnv) do(method, path, body, cookie string) *httptest.ResponseRecorder {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Host = "127.0.0.1:8080"
	req.RemoteAddr = "127.0.0.1:5000"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Requested-With", "test")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e *hbEnv) app(method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Host = "127.0.0.1:8080"
	req.RemoteAddr = "127.0.0.1:5000"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.token)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

// cpuPerOp reports the process CPU time (user and system) per op, which
// other work on a busy machine skews far less than wall time.
func cpuPerOp(b *testing.B) func() {
	start := cpuTime()
	return func() {
		if b.N > 0 {
			b.ReportMetric(float64(cpuTime()-start)/float64(b.N), "cpu-ns/op")
		}
	}
}

func cpuTime() time.Duration {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// BenchmarkHandlers times each read route the dashboard and agents hit most.
func BenchmarkHandlers(b *testing.B) {
	e := handlersEnv(b)
	admin := func(path string) func(b *testing.B) {
		return func(b *testing.B) {
			if rec := e.do("GET", path, "", e.cookie); rec.Code != 200 {
				b.Fatalf("%s: %d %.300s", path, rec.Code, rec.Body)
			}
			b.ReportAllocs()
			defer cpuPerOp(b)()
			for b.Loop() {
				e.sink(e.adminReq(path))
			}
		}
	}
	appGet := func(path string) func(b *testing.B) {
		return func(b *testing.B) {
			if rec := e.app("GET", path, ""); rec.Code != 200 {
				b.Fatalf("%s: %d %.300s", path, rec.Code, rec.Body)
			}
			b.ReportAllocs()
			defer cpuPerOp(b)()
			for b.Loop() {
				e.sink(e.appReq("GET", path, ""))
			}
		}
	}
	mcp := func(body string) func(b *testing.B) {
		return func(b *testing.B) {
			if rec := e.app("POST", "/mcp", body); rec.Code != 200 {
				b.Fatalf("mcp: %d %.300s", rec.Code, rec.Body)
			}
			b.ReportAllocs()
			defer cpuPerOp(b)()
			for b.Loop() {
				e.sink(e.appReq("POST", "/mcp", body))
			}
		}
	}
	b.Run("overview", admin("/api/admin/overview"))
	b.Run("services", admin("/api/admin/services"))
	b.Run("service", admin(fmt.Sprintf("/api/admin/services/%d", e.svcID)))
	b.Run("service_keys", admin(fmt.Sprintf("/api/admin/services/%d/keys", e.svcID)))
	b.Run("keys", admin("/api/admin/keys"))
	b.Run("keys_shared", admin("/api/admin/keys/shared"))
	b.Run("key_insights", admin(fmt.Sprintf("/api/admin/keys/%d/insights", e.keyID)))
	b.Run("events", admin("/api/admin/events?limit=100"))
	b.Run("usage", admin("/api/admin/usage"))
	b.Run("usage_explain", admin("/api/admin/usage/explain?days=30"))
	b.Run("apps", admin("/api/admin/apps"))
	b.Run("providers", admin("/api/admin/providers"))
	b.Run("provider", admin("/api/admin/providers/openai"))
	b.Run("groups", admin("/api/admin/groups"))
	b.Run("capabilities", admin("/api/admin/capabilities"))
	b.Run("me", admin("/api/admin/me"))
	b.Run("audit", admin("/api/admin/audit"))
	b.Run("openapi", admin("/api/openapi.json"))
	b.Run("llms", admin("/llms.txt"))
	b.Run("llms_full", admin("/llms-full.txt"))
	b.Run("v1_index", appGet("/api/v1/"))
	b.Run("v1_services", appGet("/api/v1/services"))
	b.Run("v1_guide", appGet("/api/v1/services/"+e.slug+"/guide"))
	b.Run("mcp_tools_list", mcp(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	b.Run("mcp_list_services", mcp(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"acnologia_list_services","arguments":{}}}`))
	b.Run("mcp_pool_status", mcp(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"acnologia_pool_status","arguments":{}}}`))
}
