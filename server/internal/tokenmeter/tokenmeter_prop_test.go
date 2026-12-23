package tokenmeter

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// stepReader hands out body in reads of the given sizes, then err.
type stepReader struct {
	body  []byte
	sizes []int
	i     int
	err   error
}

func (s *stepReader) Read(p []byte) (int, error) {
	if len(s.body) == 0 {
		return 0, s.err
	}
	n := len(s.body)
	if len(s.sizes) > 0 {
		n = min(n, s.sizes[s.i%len(s.sizes)])
		s.i++
	}
	n = copy(p, s.body[:n])
	s.body = s.body[n:]
	return n, nil
}

func (s *stepReader) Close() error { return nil }

// TestPropMeterPassesThrough (TM1): the meter hands on every byte and the
// error exactly as read, keeps at most 16 KiB of head and 128 KiB of tail
// plus the last read, and its counts are the largest token numbers (below
// 10^12) found in the first 16 KiB or the last 64 KiB of the answer; the
// model comes from the head.
func TestPropMeterPassesThrough(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var body bytes.Buffer
		for range rapid.IntRange(0, 8).Draw(t, "pieces") {
			switch rapid.IntRange(0, 3).Draw(t, "kind") {
			case 0:
				n := rapid.SampledFrom([]int{0, 10, 1000, meterHead - 5, meterTail, 70 << 10}).Draw(t, "filler")
				body.Write(bytes.Repeat([]byte{rapid.SampledFrom([]byte("x \n{}\":0")).Draw(t, "byte")}, n))
			case 1:
				name := rapid.SampledFrom([]string{"input_tokens", "prompt_tokens", "promptTokenCount", "output_tokens", "completion_tokens", "candidatesTokenCount", "total_tokens"}).Draw(t, "field")
				num := rapid.StringMatching(`[0-9]{1,15}`).Draw(t, "count")
				fmt.Fprintf(&body, `"%s"%s:%s%s,`, name, rapid.SampledFrom([]string{"", " "}).Draw(t, "sp"), rapid.SampledFrom([]string{"", " ", "\n"}).Draw(t, "sp2"), num)
			case 2:
				fmt.Fprintf(&body, `"model":"%s",`, rapid.StringMatching(`[a-z0-9.-]{1,20}`).Draw(t, "model"))
			default:
				body.WriteString(`data: {"type":"delta"}` + "\n\n")
			}
		}
		raw := body.Bytes()
		sizes := rapid.SliceOfN(rapid.SampledFrom([]int{1, 3, 512, 4096, 32 << 10, 200 << 10}), 0, 4).Draw(t, "read sizes")
		end := rapid.SampledFrom([]error{io.EOF, io.ErrUnexpectedEOF, errors.New("reset")}).Draw(t, "end")
		m := New(&stepReader{body: raw, sizes: sizes, err: end})
		var got []byte
		buf := make([]byte, 64<<10)
		var err error
		for {
			var n int
			n, err = m.Read(buf)
			got = append(got, buf[:n]...)
			if len(m.head) > meterHead || len(m.tail) > 2*meterTail+n {
				t.Fatalf("head %d, tail %d after a read of %d", len(m.head), len(m.tail), n)
			}
			if err != nil {
				break
			}
		}
		if err != end || !bytes.Equal(got, raw) {
			t.Fatalf("passed on %d bytes and %v, read %d bytes and %v", len(got), err, len(raw), end)
		}
		head, tail := raw[:min(len(raw), meterHead)], raw[max(0, len(raw)-meterTail):]
		wantIn := max(maxMatch(tokenInRe, head), maxMatch(tokenInRe, tail))
		wantOut := max(maxMatch(tokenOutRe, head), maxMatch(tokenOutRe, tail))
		in, out := m.Counts()
		if in != wantIn || out != wantOut {
			t.Fatalf("counts %d/%d, want %d/%d", in, out, wantIn, wantOut)
		}
		if in < 0 || out < 0 || in >= 1e12 || out >= 1e12 {
			t.Fatalf("counts %d/%d out of range", in, out)
		}
		wantModel := ""
		if sm := modelRe.FindSubmatch(head); sm != nil {
			wantModel = string(sm[1])
		}
		if m.Model() != wantModel {
			t.Fatalf("model %q, want %q", m.Model(), wantModel)
		}
	})
}

// TestPropMeterableOnlyPlainLLMAnswers (TM1): only an uncompressed JSON or
// event stream answer of an LLM service is metered.
func TestPropMeterableOnlyPlainLLMAnswers(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		cat := rapid.SampledFrom([]string{"LLM", "llm", " Llm ", "Search", "", "llms"}).Draw(t, "category")
		ce := rapid.SampledFrom([]string{"", "identity", "gzip", "br", " GZIP "}).Draw(t, "encoding")
		ct := rapid.SampledFrom([]string{"application/json", "text/event-stream", "application/problem+json; charset=utf-8", "text/html", "", "application/octet-stream"}).Draw(t, "type")
		resp := &http.Response{Header: http.Header{}}
		if ce != "" {
			resp.Header.Set("Content-Encoding", ce)
		}
		if ct != "" {
			resp.Header.Set("Content-Type", ct)
		}
		enc := strings.ToLower(strings.TrimSpace(ce))
		want := strings.EqualFold(strings.TrimSpace(cat), "llm") && (enc == "" || enc == "identity") &&
			(strings.Contains(ct, "json") || strings.Contains(ct, "event-stream"))
		if got := Meterable(cat, resp); got != want {
			t.Fatalf("Meterable(%q, %q, %q) = %v", cat, ce, ct, got)
		}
	})
}
