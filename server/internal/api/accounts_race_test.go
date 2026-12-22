package api

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// send runs one request on the test server without failing the test, for
// requests started in a goroutine.
func (e *env) send(c *http.Client, method, path string, body []byte) (int, string) {
	req, _ := http.NewRequest(method, e.srv.URL+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// deleteUser reads its target under userMu: a delete that waited on the
// lock while the target was promoted and the only other superadmin demoted
// must not remove the last active superadmin.
func TestDeleteUserRereadsTargetUnderLock(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var m store.User
	e.do(e.super, "POST", "/api/admin/users", map[string]any{"email": "m@x.io", "password": "memberpass12", "role": "member"}, 201, &m)
	root, _ := e.st.GetUserByEmail(ctx, "root@x.io")

	e.api.userMu.Lock()
	done := make(chan int)
	go func() {
		code, _ := e.send(e.super, "DELETE", "/api/admin/users/"+itoa(int(m.ID)), nil)
		done <- code
	}()
	time.Sleep(100 * time.Millisecond) // the delete is waiting on userMu
	super, member := store.RoleSuperadmin, store.RoleMember
	if err := e.st.UpdateUser(ctx, m.ID, store.UserPatch{Role: &super}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.UpdateUser(ctx, root.ID, store.UserPatch{Role: &member}); err != nil {
		t.Fatal(err)
	}
	e.api.userMu.Unlock()
	if code := <-done; code != 400 {
		t.Fatalf("delete of the last active superadmin answered %d, want 400", code)
	}
	if n, _ := e.st.CountSuperadmins(ctx); n != 1 {
		t.Fatalf("%d active superadmins left, want 1", n)
	}
}
