package api

import (
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
)

// A proxied request body is read into memory before it is sent upstream,
// so it can be retried on another key. These bound what that costs.
const (
	// The bodies held at once, server wide and for one app, are capped at
	// these multiples of ACNOLOGIA_MAX_BODY_MB, with a floor so a small
	// body limit does not refuse many small requests.
	proxyBodyServerFactor = 8
	proxyBodyServerFloor  = 256 << 20
	proxyBodyAppFactor    = 4
	proxyBodyAppFloor     = 64 << 20
	// minProxyBodyRate is the average rate, after the first
	// bodyReadTimeout, at which a client must send a proxied body.
	minProxyBodyRate = 8 << 10 // bytes a second
)

// errBodyBudget ends a body read that would go over the budget.
var errBodyBudget = errors.New("too many request bodies are held")

// bodyBudget counts the proxied request bytes held in memory, for the whole
// server and for each app. The zero value is ready to use.
type bodyBudget struct {
	mu    sync.Mutex
	total int64
	by    map[int64]int64
}

// take holds n more bytes for app, unless that would go over either cap.
func (b *bodyBudget) take(app, n, serverMax, appMax int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.total+n > serverMax || b.by[app]+n > appMax {
		return false
	}
	if b.by == nil {
		b.by = map[int64]int64{}
	}
	b.total += n
	b.by[app] += n
	return true
}

// give hands back n bytes app held.
func (b *bodyBudget) give(app, n int64) {
	if n <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.total -= n
	if b.by[app] -= n; b.by[app] <= 0 {
		delete(b.by, app)
	}
}

// bodyCaps are the server and per app caps of the body budget.
func (s *Server) bodyCaps() (server, app int64) {
	m := s.Cfg.MaxBodyBytes
	return max(proxyBodyServerFactor*m, proxyBodyServerFloor), max(proxyBodyAppFactor*m, proxyBodyAppFloor)
}

// budgetReader charges what it reads to the budget, past what was taken up
// front for the Content-Length.
type budgetReader struct {
	r          io.Reader
	s          *Server
	app        int64
	read, held int64
	start      time.Time
	rc         *http.ResponseController
}

func (br *budgetReader) Read(p []byte) (int, error) {
	// The client must keep up an average rate, so a body trickled a byte
	// at a time cannot hold the connection (and the bytes so far) open.
	if br.rc != nil {
		_ = br.rc.SetReadDeadline(br.start.Add(bodyReadTimeout + time.Duration(br.read/minProxyBodyRate)*time.Second))
	}
	n, err := br.r.Read(p)
	br.read += int64(n)
	if over := br.read - br.held; over > 0 {
		serverMax, appMax := br.s.bodyCaps()
		if !br.s.bodies.take(br.app, over, serverMax, appMax) {
			return n, errBodyBudget
		}
		br.held += over
	}
	return n, err
}

// readProxyBody reads a proxied request body within ACNOLOGIA_MAX_BODY_MB,
// the body budget and the minimum rate. The caller calls release once the
// body is no longer needed. On an error it has answered the client.
func (s *Server) readProxyBody(w http.ResponseWriter, r *http.Request, appID int64) (body []byte, release func(), ok bool) {
	br := &budgetReader{r: http.MaxBytesReader(w, r.Body, s.Cfg.MaxBodyBytes), s: s, app: appID, start: time.Now()}
	if r.ContentLength != 0 {
		// Only a request with a body gets a read deadline: with none, the
		// server is already reading ahead on the connection.
		br.rc = http.NewResponseController(w)
	}
	release = func() { s.bodies.give(appID, br.held) }
	// A declared length is taken up front, so a request that cannot fit is
	// refused before any of it is read.
	if n := min(r.ContentLength, s.Cfg.MaxBodyBytes+1); n > 0 {
		serverMax, appMax := s.bodyCaps()
		if !s.bodies.take(appID, n, serverMax, appMax) {
			dropBody(w, r)
			writeBodyBusy(w)
			return nil, nil, false
		}
		br.held = n
	}
	body, err := io.ReadAll(br)
	if br.rc != nil {
		// A deadline left on the connection would end the request later.
		_ = br.rc.SetReadDeadline(time.Time{})
	}
	if err != nil {
		release()
		dropBody(w, r)
		var mbe *http.MaxBytesError
		switch {
		case errors.As(err, &mbe):
			writeErr(w, 413, "body_too_large", "request body is too large")
		case errors.Is(err, errBodyBudget):
			writeBodyBusy(w)
		default:
			writeErr(w, 400, "bad_body", "could not read the request body")
		}
		return nil, nil, false
	}
	// Hand back what was taken for a length the body did not reach.
	if extra := br.held - int64(len(body)); extra > 0 {
		s.bodies.give(appID, extra)
		br.held -= extra
	}
	return body, release, true
}

// dropBody closes an HTTP/1 connection after the answer instead of reading
// the rest of a refused or stalled body to reuse it.
func dropBody(w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor == 1 {
		w.Header().Set("Connection", "close")
	}
}

func writeBodyBusy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	writeErr(w, 503, "proxy_bodies_busy", "too many request bodies are being sent through the proxy at once; retry shortly")
}
