import { beforeEach, describe, expect, it, vi } from "vitest";
import type { AcnologiaEvent } from "../lib/types";

type Params = { service_id?: number; limit?: number; after_id?: number };
const listEvents = vi.fn<(p: Params) => Promise<{ events: AcnologiaEvent[] }>>();
vi.mock("../lib/api", () => ({ api: { listEvents: (p: Params) => listEvents(p) } }));

const { useEvents, mergeNewer, FEED_LIMIT, FEED_RESYNC_MS } = await import("./events");

const ev = (id: number): AcnologiaEvent => ({
  id,
  ts: new Date(Date.UTC(2026, 5, 1, 12, 0, id)).toISOString(),
  kind: "proxy",
  service_id: 1,
  service_slug: "serp",
  key_id: null,
  key_label: "",
  app_id: null,
  app_name: "",
  status_code: 200,
  latency_ms: 10,
  detail: "",
});
// Newest first, as a full read returns them.
const desc = (from: number, to: number) => Array.from({ length: from - to + 1 }, (_, i) => ev(from - i));

describe("mergeNewer", () => {
  it("puts newer events on top, newest first, and trims to the limit", () => {
    const feed = desc(FEED_LIMIT, 1);
    const out = mergeNewer(feed, [ev(FEED_LIMIT + 1), ev(FEED_LIMIT + 2)]);
    expect(out.map((e) => e.id).slice(0, 3)).toEqual([FEED_LIMIT + 2, FEED_LIMIT + 1, FEED_LIMIT]);
    expect(out).toHaveLength(FEED_LIMIT);
    // The rows it kept are the same objects.
    expect(out[2]).toBe(feed[0]);
  });

  it("returns the feed itself when nothing is new, and never doubles an event", () => {
    const feed = desc(5, 1);
    expect(mergeNewer(feed, [])).toBe(feed);
    expect(mergeNewer(feed, [ev(4), ev(5)])).toBe(feed);
    expect(mergeNewer(feed, [ev(5), ev(6)]).map((e) => e.id)).toEqual([6, 5, 4, 3, 2, 1]);
  });
});

describe("pollFeed", () => {
  beforeEach(async () => {
    listEvents.mockReset();
    vi.useRealTimers();
    // A full read for "all services" starts every case from the same feed.
    listEvents.mockResolvedValueOnce({ events: desc(10, 1) });
    await useEvents.getState().fetchFeed({});
    listEvents.mockReset();
  });

  it("asks only for events after the newest it holds", async () => {
    listEvents.mockResolvedValueOnce({ events: [ev(11), ev(12)] });
    await useEvents.getState().pollFeed({});
    expect(listEvents).toHaveBeenCalledWith({ after_id: 10, limit: FEED_LIMIT });
    expect(useEvents.getState().feed.map((e) => e.id)).toEqual([12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1]);
  });

  it("keeps the same feed when nothing arrived", async () => {
    const before = useEvents.getState().feed;
    listEvents.mockResolvedValueOnce({ events: [] });
    await useEvents.getState().pollFeed({});
    expect(useEvents.getState().feed).toBe(before);
  });

  it("reads in full for other filters, after a full page, and once a minute", async () => {
    listEvents.mockResolvedValueOnce({ events: desc(3, 1) });
    await useEvents.getState().pollFeed({ service_id: 2 });
    expect(listEvents).toHaveBeenLastCalledWith({ limit: FEED_LIMIT, service_id: 2 });

    // More arrived than the feed holds: the newest are read in full.
    listEvents.mockResolvedValueOnce({ events: Array.from({ length: FEED_LIMIT }, (_, i) => ev(4 + i)) });
    listEvents.mockResolvedValueOnce({ events: desc(FEED_LIMIT + 400, 401) });
    await useEvents.getState().pollFeed({ service_id: 2 });
    expect(listEvents).toHaveBeenLastCalledWith({ limit: FEED_LIMIT, service_id: 2 });
    expect(useEvents.getState().feed[0].id).toBe(FEED_LIMIT + 400);

    // A minute on, a poll reads in full again.
    vi.useFakeTimers({ now: Date.now() + FEED_RESYNC_MS });
    listEvents.mockResolvedValueOnce({ events: desc(FEED_LIMIT + 400, 401) });
    await useEvents.getState().pollFeed({ service_id: 2 });
    expect(listEvents).toHaveBeenLastCalledWith({ limit: FEED_LIMIT, service_id: 2 });
  });

  it("drops an answer that arrives after a newer full read", async () => {
    let answer: (v: { events: AcnologiaEvent[] }) => void = () => undefined;
    listEvents.mockReturnValueOnce(new Promise((r) => (answer = r)));
    const poll = useEvents.getState().pollFeed({});
    // The filter changes while the poll is out.
    listEvents.mockResolvedValueOnce({ events: desc(3, 1) });
    await useEvents.getState().fetchFeed({ service_id: 2 });
    answer({ events: [ev(11)] });
    await poll;
    expect(useEvents.getState().feed.map((e) => e.id)).toEqual([3, 2, 1]);
  });
});
