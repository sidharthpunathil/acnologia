// Package catalog owns providers: seeding built-ins, validating, testing,
// versioning and hot-loading specs into the engine registry. Every change,
// manual or AI made, goes through Publish.
package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

type Catalog struct {
	Store *store.Store
}

// Input is a provider as edited by a person or an agent.
type Input struct {
	Slug        string          `json:"slug"`
	Name        string          `json:"name"`
	Category    string          `json:"category"`
	Description string          `json:"description"`
	Website     string          `json:"website"`
	DocsURL     string          `json:"docs_url"`
	Color       string          `json:"color"`
	Status      string          `json:"status"`
	Spec        json.RawMessage `json:"spec"`
}

// ValidationError carries every problem plus the test report.
type ValidationError struct {
	Errors []string
	Report providers.TestReport
}

func (e *ValidationError) Error() string {
	if len(e.Errors) > 0 {
		return strings.Join(e.Errors, "; ")
	}
	return fmt.Sprintf("%d fixture test(s) failed", e.Report.Failed)
}

var (
	slugRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	colorRe = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
)

// Check validates an input without saving it. It returns the parsed spec, the
// problems found, and the fixture test report.
func Check(in *Input) (*providers.Spec, []string, providers.TestReport) {
	var errs []string
	in.Slug = strings.TrimSpace(strings.ToLower(in.Slug))
	in.Name = strings.TrimSpace(in.Name)
	if !slugRe.MatchString(in.Slug) {
		errs = append(errs, "slug must be lowercase letters, digits and hyphens (max 48)")
	}
	if in.Name == "" {
		errs = append(errs, "name is required")
	}
	if in.Color != "" && !colorRe.MatchString(in.Color) {
		errs = append(errs, "color must look like #1a73e8")
	}
	in.Website, in.DocsURL = strings.TrimSpace(in.Website), strings.TrimSpace(in.DocsURL)
	if in.Website != "" && !httpURL(in.Website) {
		errs = append(errs, "website must be an http(s) URL")
	}
	if in.DocsURL != "" && !httpURL(in.DocsURL) {
		errs = append(errs, "docs_url must be an http(s) URL")
	}
	if in.Status == "" {
		in.Status = "active"
	}
	if in.Status != "active" && in.Status != "disabled" {
		errs = append(errs, "status must be active or disabled")
	}
	if len(in.Spec) == 0 || string(in.Spec) == "null" {
		return nil, append(errs, "spec is required"), providers.TestReport{Results: []providers.TestResult{}}
	}
	spec, err := providers.DecodeSpec(in.Spec)
	if err != nil {
		return nil, append(errs, "spec is not valid JSON for a provider: "+err.Error()), providers.TestReport{Results: []providers.TestResult{}}
	}
	errs = append(errs, spec.Validate()...)
	if len(spec.Tests) == 0 {
		errs = append(errs, "add at least one fixture test so changes can be verified")
	}
	rep := spec.RunTests()
	// Store the normalized form.
	in.Spec, _ = json.Marshal(spec)
	return spec, errs, rep
}

// httpURL reports whether s is an absolute http(s) URL with a host. Links
// such as javascript: would run in the dashboard when clicked.
func httpURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// Publisher is who publishes a provider version.
type Publisher struct {
	// Name labels the version in its history: an email, "peer <name>".
	Name string
	// User is the person for the audit log; nil for the system.
	User *store.User
	// Super vouches for where the spec sends keys: a superadmin acting in
	// person, or a peer owner's own spec synced over a link a superadmin
	// confirmed. An admin, the Assistant or an AI run never does.
	Super bool
}

// Publish validates, tests, saves a new version and swaps the live spec.
// Requests already in flight keep the spec they started with.
func (c *Catalog) Publish(ctx context.Context, in Input, source string, by Publisher, note string) (*store.Provider, providers.TestReport, error) {
	return c.publish(ctx, in, source, "", by, note, publishOpts{})
}

// PublishNew publishes like Publish but only creates: a slug that exists,
// even one added a moment ago, is store.ErrProviderExists.
func (c *Catalog) PublishNew(ctx context.Context, in Input, source string, by Publisher, note string) (*store.Provider, providers.TestReport, error) {
	return c.publish(ctx, in, source, "", by, note, publishOpts{createOnly: true})
}

// publishOpts are the guards a publish adds to the save.
type publishOpts struct {
	// expect is the version the change was made from; another current
	// version is store.ErrVersionConflict.
	expect int
	// keepRaw stores in.Spec as given once it validates, so top level
	// fields the Spec type does not know survive.
	keepRaw    bool
	createOnly bool
}

// PublishVersion publishes like Publish but keeps the provider's source
// (builtin, ai, peer:...) and labels only the new version with
// versionSource. The offers refresh publishes this way.
func (c *Catalog) PublishVersion(ctx context.Context, in Input, versionSource string, by Publisher, note string) (*store.Provider, providers.TestReport, error) {
	cur, err := c.Store.GetProvider(ctx, strings.TrimSpace(strings.ToLower(in.Slug)))
	if err != nil {
		return nil, providers.TestReport{}, err
	}
	return c.publish(ctx, in, cur.Source, versionSource, by, note, publishOpts{})
}

// PublishVersionFrom is PublishVersion for a change made from version
// expect: it is store.ErrVersionConflict when the provider has moved on, so
// it never reverts an edit made meanwhile. The spec is stored as given once
// it validates. The offers refresh publishes this way.
func (c *Catalog) PublishVersionFrom(ctx context.Context, in Input, expect int, versionSource string, by Publisher, note string) (*store.Provider, providers.TestReport, error) {
	cur, err := c.Store.GetProvider(ctx, strings.TrimSpace(strings.ToLower(in.Slug)))
	if err != nil {
		return nil, providers.TestReport{}, err
	}
	if cur.Version != expect {
		return nil, providers.TestReport{}, store.ErrVersionConflict
	}
	return c.publish(ctx, in, cur.Source, versionSource, by, note, publishOpts{expect: expect, keepRaw: true})
}

func (c *Catalog) publish(ctx context.Context, in Input, source, versionSource string, by Publisher, note string, opt publishOpts) (*store.Provider, providers.TestReport, error) {
	raw := in.Spec
	spec, errs, rep := Check(&in)
	if len(errs) > 0 || rep.Failed > 0 {
		return nil, rep, &ValidationError{Errors: errs, Report: rep}
	}
	if opt.keepRaw {
		in.Spec = raw
	}
	if opt.createOnly {
		if _, err := c.Store.GetProvider(ctx, in.Slug); err == nil {
			return nil, rep, store.ErrProviderExists
		}
	}
	existing, err := c.Store.GetProvider(ctx, in.Slug)
	builtin, found := false, err == nil
	if err == nil {
		builtin = existing.Builtin
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, rep, err
	}
	// The spec's auth, hosts, MCP endpoint and health check decide where
	// each key is sent. Only a superadmin may move that for hidden keys, so
	// anyone else changing it revokes trust in every service of the provider
	// before the new spec goes live.
	var untrusted []string
	if found && !by.Super {
		if changed := keyTargetChanges(existing.Spec, spec); len(changed) > 0 {
			untrusted, err = c.Store.UntrustProviderServices(ctx, in.Slug)
			if err != nil {
				return nil, rep, err
			}
			for _, slug := range untrusted {
				c.Store.AddAudit(ctx, by.User, "service.untrust", slug, fmt.Sprintf("provider %s spec changed %s; hidden keys paused until a superadmin confirms the service",
					in.Slug, strings.Join(changed, ", ")))
			}
		}
	}
	p := &store.Provider{
		Slug: in.Slug, Name: in.Name, Category: in.Category, Description: in.Description, Website: in.Website,
		DocsURL: in.DocsURL, Color: in.Color, Status: in.Status, Builtin: builtin, Source: source, Spec: in.Spec,
		VersionSource: versionSource, ExpectVersion: opt.expect, CreateOnly: opt.createOnly,
	}
	saved, err := c.Store.SaveProvider(ctx, p, by.Name, note)
	if err != nil {
		return nil, rep, err
	}
	providers.Set(saved.Slug, spec)
	slog.Info("provider published", "slug", saved.Slug, "version", saved.Version, "source", source, "untrusted_services", len(untrusted))
	return saved, rep, nil
}

// keyTargetChanges lists the parts of a spec that decide where a key is
// sent (auth, hosts, mcp.url, the site of base_url, health.method,
// health.path, health.query, health.from_origin) and differ between the
// stored spec and the new one.
func keyTargetChanges(oldRaw json.RawMessage, next *providers.Spec) []string {
	old, err := providers.DecodeSpec(oldRaw)
	if err != nil {
		return []string{"auth", "health"}
	}
	var out []string
	if !old.Auth.Equal(next.Auth) {
		out = append(out, "auth")
	}
	if providers.HostSetChanged(old, next) {
		out = append(out, "hosts")
	}
	// A service without an mcp_url of its own sends its keys to the spec's
	// MCP endpoint, and an absolute one ignores the service's base URL.
	if specMCPURL(old) != specMCPURL(next) {
		out = append(out, "mcp.url")
	}
	// base_url's site is what absolute hosts and mcp.url must sit on.
	if providers.HostSite(old.BaseURL) != providers.HostSite(next.BaseURL) {
		out = append(out, "base_url")
	}
	oh, nh := old.Health, next.Health
	if (oh == nil) != (nh == nil) {
		return append(out, "health")
	}
	if oh == nil {
		return out
	}
	method := func(h *providers.Health) string {
		if m := strings.ToUpper(strings.TrimSpace(h.Method)); m != "" {
			return m
		}
		return "GET"
	}
	if method(oh) != method(nh) {
		out = append(out, "health.method")
	}
	if oh.Path != nh.Path {
		out = append(out, "health.path")
	}
	if !maps.Equal(oh.Query, nh.Query) {
		out = append(out, "health.query")
	}
	if oh.FromOrigin != nh.FromOrigin {
		out = append(out, "health.from_origin")
	}
	return out
}

func specMCPURL(s *providers.Spec) string {
	if s.MCP == nil {
		return ""
	}
	return strings.TrimSpace(s.MCP.URL)
}

// Rollback republishes an older version as a new version.
func (c *Catalog) Rollback(ctx context.Context, slug string, version int, by Publisher) (*store.Provider, error) {
	old, err := c.Store.ProviderVersionSnapshot(ctx, slug, version)
	if err != nil {
		return nil, err
	}
	cur, err := c.Store.GetProvider(ctx, slug)
	if err != nil {
		return nil, err
	}
	in := Input{Slug: slug, Name: old.Name, Category: old.Category, Description: old.Description, Website: old.Website,
		DocsURL: old.DocsURL, Color: old.Color, Status: old.Status, Spec: old.Spec}
	p, _, err := c.Publish(ctx, in, cur.Source, by, fmt.Sprintf("rollback to v%d", version))
	return p, err
}

// Delete removes a provider that no service uses.
func (c *Catalog) Delete(ctx context.Context, slug string) error {
	p, err := c.Store.GetProvider(ctx, slug)
	if err != nil {
		return err
	}
	if p.Builtin {
		return errors.New("built-in providers can be disabled but not deleted")
	}
	if p.ServicesCount > 0 {
		return fmt.Errorf("%d service(s) still use this provider", p.ServicesCount)
	}
	// Services in the trash may still name it. Whoever adds the slug again
	// picks a new spec, so they come back untrusted.
	if _, err := c.Store.UntrustProviderServices(ctx, slug); err != nil {
		return err
	}
	if err := c.Store.DeleteProvider(ctx, slug); err != nil {
		return err
	}
	providers.Remove(slug)
	return nil
}

// Boot seeds built-in providers on first run and loads every spec.
func (c *Catalog) Boot(ctx context.Context) error {
	// One query for every stored provider instead of several per built-in:
	// each statement on SQLite pays for its own read lock, which was most
	// of a restart's Boot.
	stored, err := c.Store.ListProviderSpecs(ctx)
	if err != nil {
		return err
	}
	bySlug := make(map[string]*store.Provider, len(stored))
	for _, p := range stored {
		bySlug[p.Slug] = p
	}
	for _, b := range providers.Builtins() {
		if cur, ok := bySlug[b.Slug]; ok {
			c.backfillStored(ctx, cur, b)
			// Already seeded: only fill in a logo that is still missing, so
			// existing installs get logos added in newer releases. The peer
			// provider first shipped a drawn SVG; it now uses Acnologia's own
			// mark, so only its stored type is read.
			missing, stale := !cur.HasLogo, false
			if !missing && b.Slug == providers.PeerSlug {
				_, mime, lerr := c.Store.ProviderLogo(ctx, b.Slug)
				missing = errors.Is(lerr, store.ErrNotFound)
				stale = lerr == nil && mime == "image/svg+xml"
			}
			if missing || stale {
				if data, mime := providers.SeedLogo(b.Slug); data != nil {
					_ = c.Store.SetProviderLogo(ctx, b.Slug, data, mime)
				}
			}
			continue
		}
		spec, _ := json.Marshal(b.Spec)
		p := &store.Provider{Slug: b.Slug, Name: b.Name, Category: b.Category, Description: b.Description, Website: b.Website,
			DocsURL: b.DocsURL, Color: b.Color, Status: "active", Builtin: true, Source: "builtin", Spec: spec}
		if _, err := c.Store.SaveProvider(ctx, p, "system", "built-in"); err != nil {
			return err
		}
		logo, mime := b.Logo, b.LogoMime
		if logo == nil {
			logo, mime = providers.SeedLogo(b.Slug)
		}
		if logo != nil {
			if err := c.Store.SetProviderLogo(ctx, b.Slug, logo, mime); err != nil {
				return err
			}
		}
	}
	return c.LoadAll(ctx)
}

// backfillStored runs the backfills on a stored built-in provider. Each one
// sees the provider as the one before it left it: it is read again only
// after a backfill wrote, which on most starts none does.
// The stored spec's top level is parsed once and shared by every check.
func (c *Catalog) backfillStored(ctx context.Context, cur *store.Provider, b providers.Builtin) {
	top := parseSpecTop(cur.Spec)
	wrote := c.backfillOffers(ctx, cur, top, b)
	// The token prices check the version the start began with, as before.
	if c.backfillTokenPrices(ctx, cur, top, b) {
		wrote = true
	}
	reread := func() bool {
		p, err := c.Store.GetProvider(ctx, b.Slug)
		if err != nil {
			return false
		}
		cur, top = p, parseSpecTop(p.Spec)
		return true
	}
	if wrote && !reread() {
		return
	}
	if c.backfillGuideOn(ctx, cur, top, b) && !reread() {
		return
	}
	c.backfillAffinityOn(ctx, cur, top, b)
}

// specTop is a stored spec's top level. The backfills only read it; one
// that adds a field writes to a copy. nil means the spec is unreadable.
type specTop map[string]json.RawMessage

func parseSpecTop(spec []byte) specTop {
	var raw map[string]json.RawMessage
	if json.Unmarshal(spec, &raw) != nil {
		return nil
	}
	return raw
}

// backfillOffers gives a built-in provider seeded by an older release the
// offers this release ships, but only while nobody has edited it (version 1),
// so an operator's own spec is never overwritten.
func (c *Catalog) backfillOffers(ctx context.Context, cur *store.Provider, top specTop, b providers.Builtin) bool {
	if !cur.Builtin || cur.Version != 1 || len(b.Spec.Offers) == 0 || top == nil {
		return false
	}
	if _, ok := top["offers"]; ok {
		return false
	}
	raw := maps.Clone(top)
	offers, err := json.Marshal(b.Spec.Offers)
	if err != nil {
		return false
	}
	raw["offers"] = offers
	spec, err := json.Marshal(raw)
	if err != nil {
		return false
	}
	next := *cur
	next.Spec = spec
	if _, err := c.Store.SaveProvider(ctx, &next, "system", "built-in offers added"); err != nil {
		slog.Warn("could not add offers to built-in provider", "slug", cur.Slug, "err", err)
		return false
	}
	return true
}

// guideAddedNote labels the version that gave a built-in provider its guide.
const guideAddedNote = "built-in guide added"

// backfillGuide gives a built-in provider seeded by an older release the
// usage guide this release ships. A guide is documentation only and never
// changes how requests are handled, so it is added even after the spec was
// edited, as long as the stored spec has none. It is added once: an
// operator who removes it later keeps it removed.
func (c *Catalog) backfillGuide(ctx context.Context, b providers.Builtin) {
	if b.Spec.Guide == nil {
		return
	}
	if cur, err := c.Store.GetProvider(ctx, b.Slug); err == nil {
		c.backfillGuideOn(ctx, cur, parseSpecTop(cur.Spec), b)
	}
}

// backfillGuideOn is backfillGuide on the stored provider cur. It reports
// whether it wrote a new version.
func (c *Catalog) backfillGuideOn(ctx context.Context, cur *store.Provider, top specTop, b providers.Builtin) bool {
	if b.Spec.Guide == nil || !cur.Builtin || top == nil {
		return false
	}
	if g, ok := top["guide"]; ok && string(g) != "null" {
		return false
	}
	vs, err := c.Store.ProviderVersions(ctx, b.Slug)
	if err != nil {
		return false
	}
	for _, v := range vs {
		if v.Note == guideAddedNote {
			return false
		}
	}
	guide, err := json.Marshal(b.Spec.Guide)
	if err != nil {
		return false
	}
	raw := maps.Clone(top)
	raw["guide"] = guide
	spec, err := json.Marshal(raw)
	if err != nil {
		return false
	}
	next := *cur
	next.Spec = spec
	if _, err := c.Store.SaveProvider(ctx, &next, "system", guideAddedNote); err != nil {
		slog.Warn("could not add a guide to built-in provider", "slug", cur.Slug, "err", err)
		return false
	}
	return true
}

// LoadAll installs every stored spec. A spec is validated as on publish
// first: one that is unreadable or fails (a rule with an unknown outcome,
// a negative price) is left out, so the provider runs on the standard rules
// with no offers until it is fixed and published again.
func (c *Catalog) LoadAll(ctx context.Context) error {
	ps, err := c.Store.ListProviderSpecs(ctx)
	if err != nil {
		return err
	}
	for _, p := range ps {
		spec, err := providers.DecodeSpec(p.Spec)
		if err != nil {
			slog.Error("provider spec unreadable, using standard rules", "slug", p.Slug, "err", err)
			providers.Remove(p.Slug)
			continue
		}
		if errs := spec.Validate(); len(errs) > 0 {
			slog.Error("provider spec is invalid, using standard rules until it is published again", "slug", p.Slug, "problems", strings.Join(errs, "; "))
			providers.Remove(p.Slug)
			continue
		}
		providers.Set(p.Slug, spec)
	}
	return nil
}

// ServiceDefaults builds a new service from a provider's spec.
func ServiceDefaults(p *store.Provider) (*store.Service, error) {
	spec, err := providers.DecodeSpec(p.Spec)
	if err != nil {
		return nil, err
	}
	return &store.Service{
		Slug: p.Slug, Name: p.Name, Provider: p.Slug, Category: p.Category, Description: p.Description,
		BaseURL: spec.BaseURL, AuthType: spec.Auth.Type, AuthName: spec.Auth.Name, Strategy: spec.Defaults.Strategy,
		CooldownSec: max(spec.Defaults.CooldownSec, 1), MaxAttempts: max(spec.Defaults.MaxAttempts, 1),
		MaxConcurrency: spec.Defaults.MaxConcurrency, QueueTimeoutSec: spec.Defaults.QueueTimeoutSec,
	}, nil
}

// ValidSlug reports whether s can be a provider or service slug.
func ValidSlug(s string) bool { return slugRe.MatchString(s) }

// UniqueServiceSlug returns base, or base-2, base-3... if taken. A slug is
// taken by a service, a group or a capability: all answer at /proxy/{slug}.
// A long base is shortened so the numbered slug stays within the 48
// characters ValidSlug allows.
func UniqueServiceSlug(ctx context.Context, st *store.Store, base string) string {
	free := func(slug string) bool {
		taken, err := st.SlugTaken(ctx, slug)
		return err == nil && !taken
	}
	numbered := func(n int64) string {
		sfx := fmt.Sprintf("-%d", n)
		b := base
		if len(b)+len(sfx) > 48 && len(sfx) < 48 {
			b = strings.TrimRight(b[:48-len(sfx)], "-")
		}
		return b + sfx
	}
	if free(base) {
		return base
	}
	for i := int64(2); i < 100; i++ {
		if slug := numbered(i); free(slug) {
			return slug
		}
	}
	n := time.Now().Unix()
	for i := range int64(100) {
		if slug := numbered(n + i); free(slug) {
			return slug
		}
	}
	return numbered(n + 100)
}
