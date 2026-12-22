package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"github.com/sidharthpunathil/acnologia/server/internal/agent"
	"github.com/sidharthpunathil/acnologia/server/internal/catalog"
	"github.com/sidharthpunathil/acnologia/server/internal/config"
	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// A local install listens on loopback with no access password, and the
// first caller of setup becomes superadmin. A web page that rebinds its name
// to 127.0.0.1 is same origin with the server, but its Host is still its own
// name, so setup refuses it and takes a loopback Host or the public URL's.
func TestSetupRefusesForeignHostWhenLoopbackOnly(t *testing.T) {
	newServer := func(addr, public string) (*Server, *store.Store) {
		st, err := store.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		box, _ := crypto.New(bytes.Repeat([]byte{7}, 32))
		cat := &catalog.Catalog{Store: st}
		if err := cat.Boot(context.Background()); err != nil {
			t.Fatal(err)
		}
		s := New(config.Config{Version: "test", MaxBodyBytes: 1 << 20, Addr: addr, PublicURL: public}, st, testPool(st, box), cat,
			agent.New(agent.Config{}, st, cat, box), fstest.MapFS{"index.html": {Data: []byte("ui")}}, []byte("# Acnologia"))
		return s, st
	}
	setup := func(s *Server, host string) int {
		r := httptest.NewRequest("POST", "/api/auth/setup", bytes.NewBufferString(`{"email":"root@x.io","password":"supersecret1"}`))
		r.Host = host
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.PublicHandler().ServeHTTP(w, r)
		return w.Code
	}
	s, st := newServer("127.0.0.1:8080", "")
	if code := setup(s, "attacker.example:8080"); code != http.StatusForbidden {
		t.Fatalf("rebound host: %d", code)
	}
	if n, _ := st.CountUsers(context.Background()); n != 0 {
		t.Fatalf("%d users after a refused setup", n)
	}
	if code := setup(s, "evil.localhost.attacker.example"); code != http.StatusForbidden {
		t.Fatalf("lookalike host: %d", code)
	}
	if code := setup(s, "127.0.0.1:8080"); code != http.StatusOK {
		t.Fatalf("loopback host: %d", code)
	}
	s, _ = newServer("127.0.0.1:8080", "https://keys.example.com")
	if code := setup(s, "keys.example.com"); code != http.StatusOK {
		t.Fatalf("public URL host: %d", code)
	}
	// A server listening on every interface is reached by any name.
	s, _ = newServer("0.0.0.0:8080", "")
	if code := setup(s, "my-server.example:8080"); code != http.StatusOK {
		t.Fatalf("public listener: %d", code)
	}
}
