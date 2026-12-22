package api

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"time"
)

// bodyPrefetch is how much of a request body bodyDeadline reads before the
// handler runs: what net/http itself would read to discard a body the
// handler left unread.
const bodyPrefetch = 256 << 10

// bodyDeadline gives every request body bodyReadTimeout to arrive, so a
// client that sends one a byte at a time cannot hold a connection open,
// whatever the handler does with it: decode, a handler that reads its body
// another way (the OAuth routes), or one that never reads it (a locked
// route, a 401), whose body net/http reads anyway to reuse the connection.
//
// The deadline is lifted as soon as the body has been read: past that point
// net/http reads ahead on the connection, and a deadline that passed would
// end the request's context. So a body of up to bodyPrefetch is read here,
// before the handler runs, and the handler gets it from memory; a larger one
// lifts the deadline when the handler reads it to the end.
//
// The proxy reads its larger bodies under its own deadline (readProxyBody),
// so for it, and for forward proxy requests, only the deadline is set.
func bodyDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength == 0 || r.Body == nil || r.Body == http.NoBody || r.Method == http.MethodConnect {
			next.ServeHTTP(w, r)
			return
		}
		rc := http.NewResponseController(w)
		if rc.SetReadDeadline(time.Now().Add(bodyReadTimeout)) != nil {
			next.ServeHTTP(w, r) // in process: no socket to bound
			return
		}
		body := &deadlineBody{Reader: r.Body, orig: r.Body, rc: rc}
		if !strings.HasPrefix(r.URL.Path, "/proxy/") && !isForwardRequest(r) {
			head, err := io.ReadAll(io.LimitReader(r.Body, bodyPrefetch))
			if err != nil {
				// The deadline stays, so the rest is not waited for either.
				w.Header().Set("Connection", "close")
				writeErr(w, 400, "bad_body", "could not read the request body in time")
				return
			}
			if len(head) < bodyPrefetch {
				body.lift() // the whole body is in
			}
			body.Reader = io.MultiReader(bytes.NewReader(head), r.Body)
		}
		// A copy, so net/http still sees its own body and what was read of it.
		r2 := r.WithContext(r.Context())
		r2.Body = body
		next.ServeHTTP(w, r2)
	})
}

// deadlineBody lifts the read deadline once the body has been read to its
// end. After any other error the deadline stays, so nothing waits on the
// rest of a body that stopped arriving.
type deadlineBody struct {
	io.Reader
	orig   io.Closer
	rc     *http.ResponseController
	lifted bool
}

func (b *deadlineBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		b.lift()
	}
	return n, err
}

func (b *deadlineBody) Close() error { return b.orig.Close() }

func (b *deadlineBody) lift() {
	if !b.lifted {
		b.lifted = true
		_ = b.rc.SetReadDeadline(time.Time{})
	}
}
