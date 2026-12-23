import { useCallback, useEffect, useMemo, useState } from "react";
import { Link as RouterLink, useParams } from "react-router-dom";
import {
  RiAddLine,
  RiFileList3Line,
  RiInformationLine,
  RiPulseLine,
  RiRefreshLine,
  RiSparkling2Line,
} from "@remixicon/react";
import { AcnKeyPool } from "@/components/foundations/icons/acn";
import { useTitle } from "../../hooks/useTitle";
import { useServices } from "../../stores/services";
import { useProviders } from "../../stores/providers";
import { useKeys } from "../../stores/keys";
import { KeySourcePanel } from "./KeySourcePanel";
import { useApps } from "../../stores/apps";
import { useEvents } from "../../stores/events";
import { useInsights } from "../../stores/insights";
import { useAuth } from "../../stores/auth";
import { toast } from "../../stores/toast";
import { api, ApiError, errorMessage } from "../../lib/api";
import { can } from "../../lib/perms";
import { STRATEGY_LABEL, compact, num } from "../../lib/format";
import type { Key } from "../../lib/types";
import { LiveClockProvider, liveClock, useClockFlips } from "../../hooks/useNow";
import { usePoll } from "../../hooks/usePoll";
import { isBusy } from "../../components/StatusPill";
import { providerGivesReset } from "../../components/KeyBits";
import { ServiceLogo } from "../../components/EntityLogo";
import { EventsList } from "../../components/EventsList";
import { Breadcrumb, BreadcrumbItem } from "@/components/base/breadcrumb/breadcrumb";
import { Button } from "@/components/base/buttons/button";
import { Skeleton } from "@/components/base/skeleton/skeleton";
import { ButtonSpinner } from "@/components/base/spinner/spinner";
import { Tab as TabItem, TabList, TabPanel, Tabs } from "@/components/base/tabs/tabs";
import { cx } from "@/utils/cx";
import { KeysTable } from "./KeysTable";
import { KeyEditModal } from "./KeyEditModal";
import { AddKeysModal } from "./AddKeysModal";
import { RevealModal } from "./RevealModal";
import { KeyDrawer } from "./KeyDrawer";
import { IntegratePanel } from "./IntegratePanel";
import { TryItPanel } from "./TryItPanel";
import { LlmBriefButton } from "./LlmBrief";
import { ServiceSettings } from "./ServiceSettings";
import { ServiceMcpPanel } from "./ServiceMcpPanel";
import { ServiceChat } from "./ServiceChat";
import { OAuthAccountsPanel, OAuthConnectButton } from "./OAuthAccountsPanel";
import { liveStatus } from "./keyUtil";
import { EmptyState, PageHeader, StatTile } from "@/components/acn";
import { ActionIcon, CARD } from "./parts";
import { OffersBlock } from "../../components/OfferBits";
import { ApisBlock } from "../../components/ApisBlock";
import { OfferCheckButton, OfferCheckedLine } from "../../components/OfferCheck";
import { docProviderSlug } from "../../lib/peerProviders";
import { PeerProviderNote } from "./PeerProviderNote";
import { KeyRingArt, LostPathArt, PulseArt } from "@/components/foundations/illustrations";

type Tab = "keys" | "mcp" | "activity" | "integrate" | "settings";

const EMPTY_KEYS: Key[] = [];
/** Ticks every second; the times on screen read it themselves (hooks/useNow.ts). */
const CLOCK = liveClock(1000);

export function ServicePage() {
  const id = Number(useParams().id);
  const role = useAuth((s) => s.user?.role);
  const service = useServices((s) => s.services.find((x) => x.id === id));
  const fetchOne = useServices((s) => s.fetchOne);
  const keys = useKeys((s) => s.byService[id]) ?? EMPTY_KEYS;
  const keysLoaded = useKeys((s) => s.byService[id] !== undefined);
  const sharedKeys = useKeys((s) => s.sharedByService[id]) ?? EMPTY_KEYS;
  const fetchKeys = useKeys((s) => s.fetch);
  const { apps, fetch: fetchApps } = useApps();
  const events = useEvents((s) => s.byService[id]);
  const fetchEvents = useEvents((s) => s.fetchForService);
  // The page's own use of the clock is a cooldown that ends (liveStatus): it
  // renders again when the clock passes one. The times in the key rows and
  // events tick by themselves.
  const flips = useMemo(() => keys.flatMap((k) => (k.cooldown_until ? [Date.parse(k.cooldown_until)] : [])), [keys]);
  const now = useClockFlips(CLOCK, flips);
  useTitle(service?.name ?? "Service");
  const ensureProviders = useProviders((s) => s.ensure);
  const providersLoaded = useProviders((s) => s.loaded);
  const provider = useProviders((s) => (service ? s.providers.find((p) => p.slug === service.provider) : undefined));
  // A service another server shares classifies with acnologia-peer but is
  // described by the owner's provider: its name, link and offers.
  const docSlug = service ? docProviderSlug(service) : "";
  const shown = useProviders((s) => (docSlug ? s.providers.find((p) => p.slug === docSlug) : undefined)) ?? provider;

  const [tab, setTab] = useState<Tab>("keys");
  const [notFound, setNotFound] = useState(false);
  const [adding, setAdding] = useState(false);
  const [editing, setEditing] = useState<Key | null>(null);
  const [revealing, setRevealing] = useState<Key | null>(null);
  const [refreshing, setRefreshing] = useState(false);
  const [openKey, setOpenKey] = useState<Key | null>(null);
  const [checking, setChecking] = useState(false);
  const [chatting, setChatting] = useState(false);
  const [mcpToolCount, setMcpToolCount] = useState<number | undefined>(undefined);
  const checkService = useInsights((s) => s.checkService);

  const hasMcp = Boolean(service?.mcp_url || provider?.spec?.mcp?.url);
  const hasHealthCheck = Boolean(provider?.spec?.health || hasMcp);

  const perms = { manage: can.manage(role), hidden: can.hidden(role), reveal: can.reveal(role), super: can.users(role) };
  const fetchProviders = useProviders((s) => s.fetch);

  const refresh = useCallback(
    async (quiet = false) => {
      if (!quiet) setRefreshing(true);
      try {
        await Promise.all([fetchOne(id), fetchKeys(id), fetchEvents(id)]);
      } catch (e) {
        if (e instanceof ApiError && e.status === 404) setNotFound(true);
        else if (!quiet) toast.error(errorMessage(e));
      } finally {
        if (!quiet) setRefreshing(false);
      }
    },
    [id, fetchOne, fetchKeys, fetchEvents],
  );

  useEffect(() => {
    setNotFound(false);
    setMcpToolCount(undefined);
    void refresh(true);
  }, [refresh]);
  // Every 4s while the tab is visible, so in use and busy counts stay live.
  usePoll(() => refresh(true), 4000);

  useEffect(() => {
    // App names power the restricted allow list. Members may not be allowed to list apps.
    if (perms.manage) fetchApps().catch(() => undefined);
    ensureProviders().catch(() => undefined);
  }, [perms.manage, fetchApps, ensureProviders]);

  useEffect(() => {
    if (!hasMcp || !service) {
      setMcpToolCount(undefined);
      if (tab === "mcp") setTab("keys");
      return;
    }
    let live = true;
    api
      .getServiceMcp(service.id)
      .then((v) => {
        if (live) setMcpToolCount(v.tool_count);
      })
      .catch(() => undefined);
    return () => {
      live = false;
    };
  }, [hasMcp, service, tab]);

  // Keep the editing modal pointed at the freshest copy of the key.
  const editingKey = useMemo(() => (editing ? keys.find((k) => k.id === editing.id) ?? editing : null), [editing, keys]);

  // Live counts so a finished cooldown shows as available without waiting for a refetch.
  const counts = useMemo(() => {
    if (!service) return null;
    // The server counts busy keys inside available; the Available tile shows only free ones.
    if (!keysLoaded) {
      const kc = service.key_counts;
      return {
        ...kc,
        busy: kc.busy ?? 0,
        banned: kc.banned ?? 0,
        available: Math.max(0, kc.available - (kc.busy ?? 0)),
        inUse: service.in_flight ?? 0,
      };
    }
    const max = service.max_concurrency ?? 0;
    const c = { total: keys.length, available: 0, busy: 0, cooling: 0, exhausted: 0, invalid: 0, banned: 0, disabled: 0, backup: 0, inUse: 0 };
    for (const k of keys) {
      c.inUse += k.in_flight ?? 0;
      const s = liveStatus(k, now);
      if (s === "active") {
        if (isBusy(k, max)) c.busy++;
        else c.available++;
      } else c[s]++;
      if (k.tier === "backup") c.backup++;
    }
    return c;
  }, [service, keys, keysLoaded, now]);

  const checkAll = async () => {
    setChecking(true);
    try {
      const res = await checkService(id);
      const clean = res.invalid === 0 && res.failed === 0 && res.checked > 0;
      if (clean) toast.success(res.message);
      else toast.info(res.message || "Check finished.");
      await fetchKeys(id).catch(() => undefined);
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setChecking(false);
    }
  };

  if (notFound)
    return (
      <EmptyState
        art={LostPathArt}
        as="h1"
        title="Service not found"
        body="It may have been deleted, or the link is wrong."
        action={
          <RouterLink
            to="/"
            className="inline-flex h-9 items-center rounded-2lg bg-button-primary px-3 text-body-medium text-text-white shadow-xs outline-none focus-visible:ring-2 focus-visible:ring-border-focus-ring focus-visible:ring-offset-2"
          >
            Back to catalog
          </RouterLink>
        }
      />
    );
  // The skeleton also waits for the provider list: the offers card and the
  // health check note above the tabs come from it, and drawing the page
  // without them pushed the tabs down by the card's height when it arrived
  // (a layout shift of about 0.2 on a phone). The list is fetched once per
  // session, so this waits only on a first visit.
  if (!service || !counts || !providersLoaded) return <ServiceSkeleton />;

  const tabs = [
    { id: "keys" as Tab, label: "Keys", count: counts.total },
    ...(hasMcp ? [{ id: "mcp" as Tab, label: "MCP", count: mcpToolCount }] : []),
    { id: "activity" as Tab, label: "Activity", count: events?.length },
    { id: "integrate" as Tab, label: "Integrate" },
    { id: "settings" as Tab, label: "Settings" },
  ];

  const rowSkeleton = (label: string) => (
    <div className={CARD} role="status" aria-label={label}>
      {[0, 1, 2].map((i) => (
        <div key={i} className="flex items-center gap-4 border-b border-separator-border px-5 py-4 last:border-b-0">
          <Skeleton shape="text" className="h-4 w-32" />
          <Skeleton shape="text" className="h-3.5 flex-1" />
        </div>
      ))}
    </div>
  );

  return (
    <LiveClockProvider clock={CLOCK}>
      <div>
        <Breadcrumb className="mb-3">
          <BreadcrumbItem href="/">Catalog</BreadcrumbItem>
          <BreadcrumbItem current>{service.name}</BreadcrumbItem>
        </Breadcrumb>
        <PageHeader
          leading={
            <>
              <ServiceLogo service={service} size="md" className="mt-0.5 sm:hidden" />
              <ServiceLogo service={service} size="lg" className="hidden sm:flex" />
            </>
          }
          title={service.name}
          meta={
            <div className="flex flex-wrap items-center gap-x-1.5 gap-y-0.5">
              <span>{service.slug}</span>
              <span aria-hidden="true">·</span>
              <RouterLink
                to={`/providers/${shown?.slug ?? service.provider}`}
                className="rounded-sm underline-offset-2 outline-none hover:text-text-primary hover:underline focus-visible:ring-2 focus-visible:ring-border-focus-ring"
              >
                {shown?.name ?? docSlug}
              </RouterLink>
              {service.peer_link_id && (
                <>
                  <span aria-hidden="true">·</span>
                  <RouterLink
                    to="/sharing"
                    className="rounded-sm underline-offset-2 outline-none hover:text-text-primary hover:underline focus-visible:ring-2 focus-visible:ring-border-focus-ring"
                  >
                    via {service.peer_name || "another server"}
                  </RouterLink>
                </>
              )}
              <span aria-hidden="true">·</span>
              <span>{STRATEGY_LABEL[service.strategy]}</span>
              {service.max_concurrency > 0 && (
                <>
                  <span aria-hidden="true">·</span>
                  <span>{service.max_concurrency} per key</span>
                </>
              )}
              <span aria-hidden="true">·</span>
              <span className="wrap-anywhere min-w-0 max-w-full" dir="ltr">
                {service.mcp_url || service.base_url}
              </span>
            </div>
          }
          actions={
            <>
              <ActionIcon icon={RiRefreshLine} label="Reload" size="medium" busy={refreshing} disabled={refreshing} onClick={() => void refresh()} />
              <LlmBriefButton service={service} />
              {/* Icon only until the header has room, so its actions keep one row. */}
              <span className="2xl:hidden">
                <ActionIcon icon={RiSparkling2Line} label="Ask AI" size="medium" onClick={() => setChatting(true)} />
              </span>
              <Button variant="secondary" leadingIcon={RiSparkling2Line} onClick={() => setChatting(true)} className="max-2xl:hidden">
                Ask AI
              </Button>
              {perms.manage && keys.length > 0 && hasHealthCheck && (
                <Button
                  variant="secondary"
                  leadingIcon={checking ? ButtonSpinner : RiPulseLine}
                  disabled={checking}
                  onClick={() => void checkAll()}
                  className="flex-1 sm:flex-none"
                >
                  {checking ? "Checking" : "Check all"}
                </Button>
              )}
              {perms.manage && service.auth_type === "oauth2" && <OAuthConnectButton onClick={() => setTab("keys")} className="flex-1 sm:flex-none" />}
              {perms.manage && service.auth_type !== "oauth2" && !service.peer_link_id && (
                <Button variant="primary" leadingIcon={RiAddLine} onClick={() => setAdding(true)} className="flex-1 sm:flex-none">
                  Add keys
                </Button>
              )}
            </>
          }
          className="mb-0"
        />
        {service.description && <p className="mt-4 max-w-2xl text-body-2-regular text-text-secondary">{service.description}</p>}
        {perms.manage && keys.length > 0 && provider && !hasHealthCheck && (
          <p className="mt-3 flex items-start gap-1.5 text-body-2-regular text-text-secondary">
            <RiInformationLine className="mt-0.5 size-3.5 shrink-0" aria-hidden />
            This provider has no health check. Validity comes from real requests.
          </p>
        )}

        {/* Phones: two columns, and the tiles that read 0 for momentary states drop out to keep the keys close. */}
        <div className="mt-6 grid grid-cols-2 gap-2.5 sm:mt-8 sm:grid-cols-4 lg:grid-cols-7" role="group" aria-label="Key pool summary">
          <StatTile
            label="Available"
            value={num(counts.available)}
            tone={counts.available > 0 ? "success" : counts.busy > 0 ? undefined : "error"}
            sub={counts.backup ? `${counts.backup} backup` : undefined}
          />
          <StatTile
            className={cx(!counts.busy && "max-sm:hidden")}
            label="Busy"
            value={num(counts.busy)}
            tone={counts.busy ? "accent" : undefined}
            sub="at their concurrency limit"
          />
          <StatTile
            className={cx(!counts.cooling && "max-sm:hidden")}
            label="Cooling"
            value={num(counts.cooling)}
            tone={counts.cooling ? "warning" : undefined}
          />
          <StatTile label="Out of quota" value={num(counts.exhausted)} tone={counts.exhausted ? "warning" : undefined} />
          {/* Banned keys count as invalid here; the sub line splits them out. */}
          <StatTile
            label="Invalid"
            value={num(counts.invalid + counts.banned)}
            tone={counts.invalid + counts.banned ? "error" : undefined}
            sub={counts.banned ? `${counts.banned} banned` : undefined}
          />
          <StatTile
            className={cx(!counts.inUse && "max-sm:hidden")}
            label="In use"
            value={num(counts.inUse)}
            tone={counts.inUse > 0 ? "accent" : undefined}
            sub="requests running now"
          />
          <StatTile label="Requests, 24h" value={compact(service.requests_24h)} />
        </div>

        {service.peer_link_id && perms.manage && <PeerProviderNote service={service} canPull={perms.hidden} className="mt-4" />}
        <OffersBlock
          spec={shown?.spec}
          className="mt-4"
          showEmpty={perms.super && !!shown && !service.peer_link_id}
          checked={shown ? <OfferCheckedLine provider={shown} /> : undefined}
          action={
            perms.super && shown && !service.peer_link_id ? (
              <OfferCheckButton provider={shown} onDone={() => void fetchProviders().catch(() => undefined)} />
            ) : undefined
          }
        />

        <ApisBlock spec={shown?.spec} service={service.slug} className="mt-4" />

        <Tabs selectedKey={tab} onSelectionChange={(k) => setTab(k as Tab)} className="mt-10 gap-6">
          <div className="-mx-4 overflow-x-auto px-4 [scrollbar-width:none] sm:mx-0 sm:px-0 [&::-webkit-scrollbar]:hidden">
            <TabList aria-label="Service sections" className="min-w-max">
              {tabs.map((t) => (
                <TabItem key={t.id} id={t.id} count={t.count}>
                  {t.label}
                </TabItem>
              ))}
            </TabList>
          </div>

          {/* Only the selected panel mounts, so each switch settles in with fade-up instead of swapping in place. */}
          <TabPanel id="keys" className="fade-up">
            {service.auth_type === "oauth2" && <OAuthAccountsPanel service={service} canManage={perms.manage} onChange={() => void fetchKeys(service.id).catch(() => undefined)} />}
            <KeySourcePanel
              service={service}
              shared={sharedKeys}
              manage={perms.manage}
              className="mb-4"
              onChange={() => {
                void fetchOne(service.id).catch(() => undefined);
                void fetchKeys(service.id).catch(() => undefined);
              }}
            />
            {!keysLoaded ? (
              rowSkeleton("Loading keys")
            ) : keys.length === 0 && (service.key_source_id || service.auth_type === "oauth2") ? null : keys.length === 0 ? (
              <EmptyState
                art={KeyRingArt}
                as="h2"
                icon={AcnKeyPool}
                title="No keys in this pool yet"
                body={
                  service.peer_link_id
                    ? "Keys here come from the other server."
                    : perms.manage
                      ? "Paste a key from each account you own. Acnologia rotates through them and rests any key that hits a limit."
                      : "No keys here yet. Ask an admin to add some."
                }
                action={
                  perms.manage && !service.peer_link_id ? (
                    <Button variant="primary" leadingIcon={RiAddLine} onClick={() => setAdding(true)}>
                      Add keys
                    </Button>
                  ) : undefined
                }
              />
            ) : (
              <KeysTable
                keys={keys}
                apps={apps}
                now={now}
                perms={perms}
                serviceMax={service.max_concurrency ?? 0}
                quotaUnit={provider?.spec?.quota?.unit}
                resetExact={providerGivesReset(provider)}
                strategy={service.strategy}
                onOpen={setOpenKey}
                onEdit={setEditing}
                onReveal={setRevealing}
              />
            )}
          </TabPanel>

          {hasMcp && (
            <TabPanel id="mcp" className="fade-up">
              <ServiceMcpPanel service={service} canManage={perms.manage} onCount={setMcpToolCount} />
            </TabPanel>
          )}

          <TabPanel id="activity" className="fade-up">
            {events === undefined ? (
              rowSkeleton("Loading activity")
            ) : events.length === 0 ? (
              <EmptyState
                art={PulseArt}
                as="h2"
                icon={RiFileList3Line}
                title="No activity yet"
                body="Requests, rate limits and health checks for this service show up here. Send a test request from the Integrate tab."
                action={
                  <Button variant="secondary" onClick={() => setTab("integrate")}>
                    Show integration code
                  </Button>
                }
              />
            ) : (
              <EventsList events={events} now={now} showService={false} />
            )}
          </TabPanel>

          <TabPanel id="integrate" className="fade-up">
            {perms.manage && <TryItPanel service={service} />}
            <IntegratePanel service={service} />
          </TabPanel>

          <TabPanel id="settings" className="fade-up">
            <ServiceSettings service={service} canManage={perms.manage} />
          </TabPanel>
        </Tabs>

        {perms.manage && (
          <AddKeysModal
            open={adding}
            onClose={() => setAdding(false)}
            service={service}
            apps={apps}
            existingCount={keys.length}
            canHidden={perms.hidden}
          />
        )}
        <KeyEditModal
          k={editingKey}
          apps={apps}
          canHidden={perms.hidden}
          serviceMax={service.max_concurrency ?? 0}
          onClose={() => setEditing(null)}
        />
        <RevealModal k={revealing} onClose={() => setRevealing(null)} />
        <KeyDrawer keyId={openKey?.id ?? null} seed={openKey} onClose={() => setOpenKey(null)} />
        <ServiceChat service={service} open={chatting} onClose={() => setChatting(false)} />
      </div>
    </LiveClockProvider>
  );
}

function ServiceSkeleton() {
  return (
    <div role="status" aria-label="Loading service">
      <Skeleton shape="text" className="h-3.5 w-20" />
      <div className="mt-5 flex items-center gap-4">
        <Skeleton className="size-14 rounded-2xl" />
        <div>
          <Skeleton shape="text" className="h-7 w-48" />
          <Skeleton shape="text" className="mt-2 h-3.5 w-72 max-w-full" />
        </div>
      </div>
      <div className="mt-8 grid grid-cols-2 gap-2.5 sm:grid-cols-4 lg:grid-cols-7">
        {[0, 1, 2, 3, 4, 5, 6].map((i) => (
          <Skeleton key={i} className={cx("h-[74px] rounded-3xl", i > 3 && "hidden sm:block")} />
        ))}
      </div>
      {/* The tabs and the first rows, so the page below (and the footer) does not jump when they arrive. */}
      <Skeleton className="mt-10 h-9 w-80 max-w-full rounded-xl" />
      <Skeleton className="mt-6 h-80 rounded-3xl" />
    </div>
  );
}
