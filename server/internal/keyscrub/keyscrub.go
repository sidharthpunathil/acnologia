// Package keyscrub replaces a secret, in every spelling an upstream may
// echo it, in proxied headers, bodies and streams.
package keyscrub

import (
	"bytes"
	"encoding/json"
	"io"
	"net/url"
	"slices"
	"strings"

	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/providers"
)

// Some upstreams echo the key they were called with (account endpoints, error
// pages that quote the request). A caller that may not lease the key must not
// read it that way, so the proxy replaces it in the relayed body as well as
// in the headers.

// Mark replaces an echoed key.
const Mark = "[key]"

var scrubMark = []byte(Mark)

// Text replaces the secret, and each part of a multi part or OAuth secret,
// in msg. It is for messages and header values; bodies use Bytes or
// NewReader, which also catch the escaped spellings.
func Text(msg, secret string) string {
	for _, v := range providers.SecretVariants(secret) {
		msg = crypto.Scrub(msg, v)
	}
	return msg
}

// Forms are the spellings of a secret an upstream may echo: raw, query
// escaped and path escaped, for the secret and each of its parts (an OAuth
// key's access token and extra fields, a multi part key's values).
func Forms(secret string) [][]byte {
	if secret == "" {
		return nil
	}
	var out [][]byte
	seen := map[string]bool{}
	var cands []string
	for _, v := range providers.SecretVariants(secret) {
		cands = append(cands, v, url.QueryEscape(v), url.PathEscape(v))
		// JSON escaped, as encoding/json writes it and with "/" escaped as "\/".
		if b, err := json.Marshal(v); err == nil && len(b) >= 2 {
			js := string(b[1 : len(b)-1])
			cands = append(cands, js, strings.ReplaceAll(js, "/", `\/`))
		}
	}
	for _, f := range cands {
		if f != "" && !seen[f] {
			seen[f] = true
			out = append(out, []byte(f))
		}
	}
	return out
}

// firstForm finds the earliest form in b, the longest one on a tie.
func firstForm(b []byte, forms [][]byte) (int, int) {
	at, n := -1, 0
	for _, f := range forms {
		if i := bytes.Index(b, f); i >= 0 && (at < 0 || i < at || (i == at && len(f) > n)) {
			at, n = i, len(f)
		}
	}
	return at, n
}

// Contains reports whether b holds any of forms.
func Contains(b []byte, forms [][]byte) bool {
	at, _ := firstForm(b, forms)
	return at >= 0
}

// Bytes replaces every form of the secret in b.
func Bytes(b []byte, forms [][]byte) []byte {
	if len(forms) == 0 {
		return b
	}
	if at, _ := firstForm(b, forms); at < 0 {
		return b
	}
	var out []byte
	for {
		at, n := firstForm(b, forms)
		if at < 0 {
			return append(out, b...)
		}
		out = append(append(out, b[:at]...), scrubMark...)
		b = b[at+n:]
	}
}

// Longest is the length of the longest form.
func Longest(forms [][]byte) int {
	n := 0
	for _, f := range forms {
		n = max(n, len(f))
	}
	return n
}

// Clip scrubs a body and cuts it to at most n bytes. Read it Longest(forms)
// bytes past n, so a key that n would split is still replaced whole. When
// the read stopped before the end (cut), a tail that could begin a form is
// dropped too: the rest of the key never arrived to be matched.
func Clip(b []byte, forms [][]byte, n int, cut bool) []byte {
	b = Bytes(b, forms)
	if len(b) > n {
		b, cut = b[:n], true
	}
	if cut {
		b = b[:len(b)-keyPrefixTail(b, forms)]
	}
	return b
}

// keyPrefixTail is how many trailing bytes of b could be the start of a form
// that the next read completes.
func keyPrefixTail(b []byte, forms [][]byte) int {
	longest := Longest(forms)
	for j := max(0, len(b)-longest+1); j < len(b); j++ {
		for _, f := range forms {
			if bytes.HasPrefix(f, b[j:]) {
				return len(b) - j
			}
		}
	}
	return 0
}

// scrubReadSize is how much a scrubReader reads from upstream at a time.
const scrubReadSize = 32 << 10

// scrubReader replaces the secret in a stream. It holds back only bytes that
// could begin the secret, so a streamed reply (server-sent events) is not
// delayed unless a chunk ends in what looks like the start of the key.
//
// Both buffers are reused for the whole stream: pending never holds more
// than a held back tail plus one read, and out is refilled only once the
// caller has taken all of it.
type scrubReader struct {
	r       io.Reader
	forms   [][]byte
	pending []byte // read, not yet released; a held back tail sits at the front
	out     []byte // released, not yet returned
	off     int    // how much of out was returned
	err     error
}

// NewReader returns r with every form of secret replaced by Mark. With no
// secret it returns r itself.
func NewReader(r io.Reader, secret string) io.Reader {
	forms := Forms(secret)
	if len(forms) == 0 {
		return r
	}
	return &scrubReader{r: r, forms: forms}
}

func (s *scrubReader) Read(p []byte) (int, error) {
	for s.off == len(s.out) {
		if s.err != nil {
			return 0, s.err
		}
		s.pending = slices.Grow(s.pending, scrubReadSize)
		held := len(s.pending)
		n, err := s.r.Read(s.pending[held : held+scrubReadSize])
		s.pending = s.pending[:held+n]
		if err != nil {
			s.err = err
		}
		s.release(err != nil)
	}
	n := copy(p, s.out[s.off:])
	s.off += n
	return n, nil
}

// release moves scrubbed bytes from pending to out, which the caller has
// emptied. At the end of the stream everything goes; before it, a tail that
// may start the key stays, moved to the front of pending.
//
// A match is replaced only when it starts before that tail. One that starts
// inside it may be the start of a longer form (a multi part key's part and
// the part it extends), which the next read decides, as Bytes would on the
// whole body.
func (s *scrubReader) release(final bool) {
	s.out, s.off = s.out[:0], 0
	rest := s.pending
	for {
		hold := len(rest)
		if !final {
			hold -= keyPrefixTail(rest, s.forms)
		}
		at, n := firstForm(rest, s.forms)
		if at < 0 || at >= hold {
			s.out = append(s.out, rest[:hold]...)
			rest = rest[hold:]
			break
		}
		s.out = append(append(s.out, rest[:at]...), scrubMark...)
		rest = rest[at+n:]
	}
	s.pending = s.pending[:copy(s.pending, rest)]
}
