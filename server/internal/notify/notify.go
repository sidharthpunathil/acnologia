// Package notify delivers pool events to webhooks: Slack, Discord, Telegram
// or any URL that accepts signed JSON.
//
// Emit never blocks the request path. Events go into a buffered queue; each
// webhook has its own worker and queue, so a receiver that fails or hangs
// delays only its own alerts. Deliveries are retried. Repeats of the same event about
// the same subject are dropped for a while, so a dead pool does not page
// someone once per request.
package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// Event types.
const (
	KeyInvalid   = "key.invalid"
	KeyBanned    = "key.banned"
	KeyExhausted = "key.exhausted"
	KeyRecovered = "key.recovered"
	QuotaLow     = "quota.low"
	PoolEmpty    = "pool.empty"
	ServiceDown  = "service.down"
	ServiceUp    = "service.up"
	AppLimit     = "app.limit"
	Test         = "test"
	// Sharing between servers. These are never dropped as repeats.
	ShareCreated  = "share.created"
	ShareRedeemed = "share.redeemed"
	SharePaused   = "share.paused"
	ShareResumed  = "share.resumed"
	ShareRevoked  = "share.revoked"
	ShareUpdated  = "share.updated"
	// Share timers and key handover. Never dropped as repeats.
	ShareExpired       = "share.expired"
	ShareHandover      = "share.handover"
	ShareHandoverWiped = "share.handover_wiped"
	ShareRevokePush    = "share.revoke_push"
	// Sharing with people. Never dropped as repeats. share.revealed is
	// sent once per key, with ids only.
	ShareClaimLink       = "share.claim_link"
	ShareClaimed         = "share.claimed"
	ShareRevealed        = "share.revealed"
	PeerHandoverReceived = "peer.handover_received"
	PeerHandoverWiped    = "peer.handover_wiped"
	// ProviderOffersChanged is a provider refresh publishing new offers.
	// Never dropped as a repeat.
	ProviderOffersChanged = "provider.offers_changed"
	// ShareExpiring warns 24 hours and 1 hour before a share's timer ends,
	// once each.
	ShareExpiring = "share.expiring"
	// AppLimitNear is an app past 80% of a request limit or budget, once
	// per limit and period.
	AppLimitNear = "app.limit_near"
	// KeyCooling is a key that started resting after a rate limit, with
	// until in its data.
	KeyCooling = "key.cooling"
	// JobDone is a background job that finished, done or failed. Never
	// dropped as a repeat.
	JobDone = "job.done"
)

// Types lists every event a webhook can subscribe to, with a description.
var Types = []struct {
	Type        string `json:"type"`
	Description string `json:"description"`
}{
	{KeyInvalid, "A key was rejected by the provider"},
	{KeyBanned, "A provider suspended the account behind a key"},
	{KeyExhausted, "A key ran out of quota"},
	{KeyRecovered, "A bad or exhausted key works again"},
	{QuotaLow, "A key has less than 10% of its quota left"},
	{PoolEmpty, "A request found no usable key in a service"},
	{ServiceDown, "A provider keeps failing and Acnologia stopped sending it traffic"},
	{ServiceUp, "A provider that was down answers again"},
	{AppLimit, "An app reached its request or budget limit"},
	{ShareCreated, "A share to another server was created"},
	{ShareRedeemed, "Another server redeemed a share invite"},
	{SharePaused, "A share to another server was paused"},
	{ShareResumed, "A paused share was resumed"},
	{ShareRevoked, "A share was revoked, or the other server left it"},
	{ShareUpdated, "A share's services, providers, limits or expiry changed"},
	{ShareExpired, "A share's timer ended and it expired"},
	{ShareHandover, "Keys were handed over to another server for the first time (renewals are not sent)"},
	{ShareHandoverWiped, "Keys handed over to another server are known to be deleted there"},
	{ShareRevokePush, "The result of telling another server to delete handed over keys"},
	{ShareClaimLink, "A new claim link was issued for a share with a person"},
	{ShareClaimed, "A person redeemed the claim link of a share"},
	{ShareRevealed, "A key was revealed to a person by a reveal share (one event per key, ids only)"},
	{PeerHandoverReceived, "Another server handed keys over to this one"},
	{PeerHandoverWiped, "Keys another server handed over were deleted here, with the reason"},
	{ProviderOffersChanged, "A provider refresh published new offers, prices or limits"},
	{ShareExpiring, "A share's timer ends within 24 hours, and again within 1 hour (once each)"},
	{AppLimitNear, "An app used 80% of a request limit or budget (once per limit and period)"},
	{KeyCooling, "A key started resting after a rate limit, until the time in its data"},
	{JobDone, "A background job (check all keys, peer sync, MCP sync) finished"},
}

// OptIn are the frequent events a webhook gets only when it lists them: a
// webhook that takes every event (no list) does not get them, so adding
// them did not flood existing channels. The event streams always carry them.
var OptIn = map[string]bool{KeyCooling: true, JobDone: true}

func ValidType(t string) bool {
	for _, x := range Types {
		if x.Type == t {
			return true
		}
	}
	return false
}

// Event is what a webhook receives.
type Event struct {
	Type      string         `json:"type"`
	TS        time.Time      `json:"ts"`
	Message   string         `json:"message"`
	ServiceID int64          `json:"service_id,omitempty"`
	Service   string         `json:"service,omitempty"`
	KeyID     int64          `json:"key_id,omitempty"`
	Key       string         `json:"key,omitempty"`
	AppID     int64          `json:"app_id,omitempty"`
	App       string         `json:"app,omitempty"`
	Data      map[string]any `json:"data,omitempty"`
}

func (e Event) subject() string {
	return fmt.Sprintf("%d/%d/%d", e.ServiceID, e.KeyID, e.AppID)
}

// clears lists the events a recovery makes stale, so the next failure after
// a recovery is reported even inside the quiet window.
var clears = map[string][]string{
	KeyRecovered: {KeyInvalid, KeyExhausted, KeyBanned, QuotaLow},
	ServiceUp:    {ServiceDown},
}

type Notifier struct {
	Store  *store.Store
	Box    *crypto.Box
	Client *http.Client
	// Quiet is how long a repeat of the same event about the same subject is dropped.
	Quiet time.Duration

	queue chan Event
	// wakeCh is closed when an event is recorded, waking event streams;
	// done is closed when Run returns, ending them.
	wakeCh   chan struct{}
	done     chan struct{}
	doneOnce sync.Once
	mu       sync.Mutex
	seen     map[string]time.Time
	hooks    []*store.Webhook
	when     time.Time
	now      func() time.Time
	// sleep waits between retries; it returns early with an error when ctx ends.
	sleep func(context.Context, time.Duration) error
}

// hookQueue is how many events wait for one webhook before new ones are dropped.
const hookQueue = 64

func New(s *store.Store, box *crypto.Box, c *http.Client) *Notifier {
	return &Notifier{Store: s, Box: box, Client: c, Quiet: 10 * time.Minute,
		queue: make(chan Event, 512), seen: map[string]time.Time{}, now: time.Now, sleep: sleepCtx,
		wakeCh: make(chan struct{}), done: make(chan struct{})}
}

// Emit queues an event. It is safe on a nil Notifier and never blocks.
func (n *Notifier) Emit(e Event) {
	if n == nil {
		return
	}
	if e.TS.IsZero() {
		e.TS = n.now().UTC()
	}
	n.mu.Lock()
	for _, t := range clears[e.Type] {
		delete(n.seen, t+"|"+e.subject())
	}
	k := e.Type + "|" + e.subject()
	if last, ok := n.seen[k]; ok && n.now().Sub(last) < n.Quiet && !strings.HasPrefix(e.Type, "share.") && !strings.HasPrefix(e.Type, "peer.") && !strings.HasPrefix(e.Type, "provider.") && !strings.HasPrefix(e.Type, "job.") {
		n.mu.Unlock()
		return
	}
	n.seen[k] = n.now()
	n.mu.Unlock()
	select {
	case n.queue <- e:
	default:
		slog.Warn("webhook queue full, dropping event", "type", e.Type)
	}
}

// record keeps the event in the events table, where the event list and the
// event streams read it, and wakes the streams. Test events are not kept.
func (n *Notifier) record(ctx context.Context, e Event) {
	if n.Store == nil || e.Type == Test {
		return
	}
	n.Store.AddEvent(context.WithoutCancel(ctx), store.NewEvent{Kind: e.Type, ServiceID: e.ServiceID, KeyID: e.KeyID,
		AppID: e.AppID, Detail: e.Message, Data: e.Data})
	n.mu.Lock()
	close(n.wakeCh)
	n.wakeCh = make(chan struct{})
	n.mu.Unlock()
}

// Wake returns a channel closed when the next event is recorded. On a nil
// Notifier it never closes.
func (n *Notifier) Wake() <-chan struct{} {
	if n == nil {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.wakeCh
}

// Done returns a channel closed once Run has returned: the server is
// shutting down and long lived streams should end. On a nil Notifier, or
// before Run starts, it stays open.
func (n *Notifier) Done() <-chan struct{} {
	if n == nil {
		return nil
	}
	return n.done
}

// Invalidate makes the next delivery reload webhooks from the database.
func (n *Notifier) Invalidate() {
	if n == nil {
		return
	}
	n.mu.Lock()
	n.when = time.Time{}
	n.mu.Unlock()
}

// loadHooks returns the webhooks, cached for 30 seconds. ok is false when
// they could not be read, so the caller does not take the empty list as
// every webhook having been deleted.
func (n *Notifier) loadHooks(ctx context.Context) (hooks []*store.Webhook, ok bool) {
	n.mu.Lock()
	if !n.when.IsZero() && n.now().Sub(n.when) < 30*time.Second {
		h := n.hooks
		n.mu.Unlock()
		return h, true
	}
	n.mu.Unlock()
	hooks, err := n.Store.ListWebhooks(ctx)
	if err != nil {
		slog.Warn("cannot load webhooks", "err", err)
		return nil, false
	}
	n.mu.Lock()
	n.hooks, n.when = hooks, n.now()
	n.mu.Unlock()
	return hooks, true
}

// job is one event for one webhook.
type job struct {
	h *store.Webhook
	e Event
}

// hookWorker is one webhook's queue and the means to stop its goroutine.
type hookWorker struct {
	q    chan job
	stop context.CancelFunc
	// url is the encrypted URL of the webhook it was started for. A new
	// webhook can take a deleted one's id, and a webhook's URL can change:
	// either way the worker stops rather than deliver to the old URL.
	url []byte
}

// Run delivers queued events until ctx ends. Each webhook has its own worker
// and queue, so a receiver that fails or hangs delays only its own alerts and
// each webhook still sees events in order. The worker of a webhook that was
// deleted or turned off stops, dropping what it had queued. Run returns
// after every worker has.
func (n *Notifier) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	defer n.doneOnce.Do(func() { close(n.done) })
	workers := map[int64]*hookWorker{}
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-n.queue:
			n.record(ctx, e)
			hooks, ok := n.loadHooks(ctx)
			if ok {
				stopGone(workers, hooks)
			}
			for _, h := range hooks {
				if !h.Active || !h.Wants(e.Type) || (len(h.Events) == 0 && OptIn[e.Type]) {
					continue
				}
				w, ok := workers[h.ID]
				if !ok {
					wctx, stop := context.WithCancel(ctx)
					w = &hookWorker{q: make(chan job, hookQueue), stop: stop, url: h.URLEnc}
					workers[h.ID] = w
					wg.Go(func() { n.work(wctx, w.q) })
				}
				select {
				case w.q <- job{h, e}:
				default:
					slog.Warn("webhook queue full, dropping event", "webhook", h.ID, "type", e.Type)
				}
			}
		}
	}
}

// stopGone stops the workers of webhooks that are no longer listed, no
// longer active, or listed with another URL (a changed URL, or a new
// webhook that took the id of a deleted one).
func stopGone(workers map[int64]*hookWorker, hooks []*store.Webhook) {
	live := make(map[int64][]byte, len(hooks))
	for _, h := range hooks {
		if h.Active {
			live[h.ID] = h.URLEnc
		}
	}
	for id, w := range workers {
		if u, ok := live[id]; !ok || !bytes.Equal(u, w.url) {
			w.stop()
			delete(workers, id)
		}
	}
}

// work delivers one webhook's events in order until ctx ends.
func (n *Notifier) work(ctx context.Context, q <-chan job) {
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-q:
			if ctx.Err() != nil {
				return
			}
			n.deliverWithRetry(ctx, j.h, j.e)
		}
	}
}

func (n *Notifier) deliverWithRetry(ctx context.Context, h *store.Webhook, e Event) {
	var status int
	var err error
	for attempt, wait := range []time.Duration{0, 2 * time.Second, 10 * time.Second} {
		if attempt > 0 && n.sleep(ctx, wait) != nil {
			break // shutting down; the last error is recorded below
		}
		status, err = n.Deliver(ctx, h, e)
		if err == nil {
			break
		}
		if status >= 400 && status < 500 && status != 429 {
			break // the receiver rejected the payload; retrying will not help
		}
	}
	msg := ""
	if err != nil {
		msg = err.Error()
		slog.Warn("webhook delivery failed", "webhook", h.ID, "type", e.Type, "err", err)
	}
	_ = n.Store.RecordWebhookDelivery(context.WithoutCancel(ctx), h.ID, status, msg)
}

// sleepCtx waits d, or returns ctx's error as soon as ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Deliver sends one event to one webhook and returns the HTTP status.
func (n *Notifier) Deliver(ctx context.Context, h *store.Webhook, e Event) (int, error) {
	u, err := n.Box.Decrypt(h.URLEnc)
	if err != nil {
		return 0, fmt.Errorf("cannot decrypt webhook URL")
	}
	// Messages quote upstream errors, which can echo a key; the payload
	// leaves the server, so scrub it here.
	e.Message = n.Store.Scrub(ctx, e.Message)
	if len(e.Data) > 0 {
		data := make(map[string]any, len(e.Data))
		for k, v := range e.Data {
			if s, ok := v.(string); ok {
				v = n.Store.Scrub(ctx, s)
			}
			data[k] = v
		}
		e.Data = data
	}
	body, err := Payload(h.Format, e)
	if err != nil {
		return 0, err
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Acnologia-Webhooks/1")
	if h.Format == "json" && len(h.SecretEnc) > 0 {
		if secret, err := n.Box.Decrypt(h.SecretEnc); err == nil {
			ts := strconv.FormatInt(n.now().Unix(), 10)
			setHeader(req.Header, "Timestamp", ts)
			setHeader(req.Header, "Signature", "sha256="+Sign(secret, ts, body))
		}
	}
	setHeader(req.Header, "Event", e.Type)
	resp, err := n.Client.Do(req)
	if err != nil {
		// The URL is itself a secret (Slack, Discord and Telegram put the
		// token in it), and transport errors quote it.
		return 0, errors.New(strings.ReplaceAll(err.Error(), u, h.URLHint))
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	if resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("receiver answered %d%s", resp.StatusCode, receiverText(resp.Header.Get("Content-Type"), rb))
	}
	return resp.StatusCode, nil
}

// receiverText is a short, readable form of an error body: HTML pages are
// left out and long bodies are cut so the dashboard stays legible.
func receiverText(_ string, body []byte) string {
	// Invalid bytes become U+FFFD, so the stored error is valid text.
	s := strings.Join(strings.Fields(strings.ToValidUTF8(string(body), "\uFFFD")), " ")
	// Some receivers label short plain answers as HTML (Slack's "no_team"), so
	// judge by the body rather than the content type: markup is left out.
	if s == "" || strings.HasPrefix(s, "<") {
		return ""
	}
	if r := []rune(s); len(r) > 160 {
		s = string(r[:160]) + "…"
	}
	return ": " + s
}

// Sign is the HMAC-SHA256 of "<timestamp>.<body>" in hex. Receivers should
// recompute it and reject old timestamps.
func Sign(secret, ts string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts))
	m.Write([]byte("."))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// Text is the one-line human form used by chat formats.
func Text(e Event) string { return "Acnologia: " + e.Message }

// Messages carry text other people chose: peer server names, share and key
// labels, the message an app reports with a lease. Chat formats show it as
// text, never as markup, so it cannot ping a channel or dress a link up as
// another. Slack reads <!channel>, <@U..> and <url|label>; Discord reads
// markdown, and allowed_mentions already stops its pings. Telegram gets no
// parse_mode, so it shows plain text as is.
var (
	slackEscape   = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	discordEscape = strings.NewReplacer("\\", "\\\\", "*", "\\*", "_", "\\_", "~", "\\~", "`", "\\`", "|", "\\|",
		"[", "\\[", "]", "\\]", "(", "\\(", ")", "\\)", "<", "\\<", ">", "\\>", "#", "\\#")
)

// Payload renders the body for a webhook format.
func Payload(format string, e Event) ([]byte, error) {
	switch format {
	case "slack":
		return json.Marshal(map[string]string{"text": slackEscape.Replace(Text(e))})
	case "discord":
		return json.Marshal(map[string]any{"content": discordEscape.Replace(Text(e)), "allowed_mentions": map[string]any{"parse": []string{}}})
	case "telegram":
		return json.Marshal(map[string]any{"text": Text(e), "disable_web_page_preview": true})
	case "json", "":
		return json.Marshal(e)
	}
	return nil, fmt.Errorf("unknown webhook format %q", format)
}

var Formats = []string{"json", "slack", "discord", "telegram"}

func ValidFormat(f string) bool {
	for _, x := range Formats {
		if x == f {
			return true
		}
	}
	return false
}

// setHeader sets X-Acnologia-<name> and the old X-Cogito-<name>. The old
// header is kept for existing receivers that verify it; drop it in a later release.
func setHeader(h http.Header, name, value string) {
	h.Set("X-Acnologia-"+name, value)
	h.Set("X-Cogito-"+name, value)
}
