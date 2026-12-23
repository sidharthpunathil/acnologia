import { create } from "zustand";
import { api } from "../lib/api";
import { reuseRows } from "../lib/reuse";
import type { AcnologiaEvent } from "../lib/types";

/** Events the Activity feed holds. */
export const FEED_LIMIT = 200;
/**
 * How often a live feed is read again in full, rather than only what is
 * new. A full read picks up what the server now says about events already
 * shown: one whose key was hidden since, a renamed key, events retention
 * removed.
 */
export const FEED_RESYNC_MS = 60_000;

interface FeedParams {
  service_id?: number;
}

interface EventsStore {
  /** Global feed for the Activity page, newest first. */
  feed: AcnologiaEvent[];
  feedLoaded: boolean;
  /** Per service recent events for the service page. */
  byService: Record<number, AcnologiaEvent[]>;
  /** Loads the newest FEED_LIMIT events in full. */
  fetchFeed: (params?: FeedParams) => Promise<void>;
  /**
   * Brings a loaded feed up to date. It asks only for events after the newest
   * one it holds (after_id) and puts them on top, and reads the feed in full
   * when it is not loaded for these filters, when more arrived than it holds,
   * or every FEED_RESYNC_MS.
   */
  pollFeed: (params?: FeedParams) => Promise<void>;
  fetchForService: (serviceId: number, limit?: number) => Promise<void>;
}

// Which filters the feed was last read in full for, when, and a counter so
// an answer that arrives after a newer full read is dropped.
let feedKey: string | null = null;
let feedSyncedAt = 0;
let feedGen = 0;

const keyOf = (p: FeedParams) => String(p.service_id ?? "");

/** The largest event id in `feed`, or 0. */
export function newestId(feed: readonly AcnologiaEvent[]): number {
  let top = 0;
  for (const e of feed) if (e.id > top) top = e.id;
  return top;
}

/**
 * The newest events first: `newer` (oldest first, as after_id returns them)
 * on top of `feed`, with any id the feed already holds left out, trimmed to
 * FEED_LIMIT. `feed` itself when nothing is new.
 */
export function mergeNewer(feed: AcnologiaEvent[], newer: AcnologiaEvent[]): AcnologiaEvent[] {
  if (newer.length === 0) return feed;
  const have = new Set(feed.map((e) => e.id));
  const fresh = newer.filter((e) => !have.has(e.id)).sort((a, b) => b.id - a.id);
  if (fresh.length === 0) return feed;
  return [...fresh, ...feed].slice(0, FEED_LIMIT);
}

export const useEvents = create<EventsStore>((set, get) => ({
  feed: [],
  feedLoaded: false,
  byService: {},

  fetchFeed: async (params = {}) => {
    const gen = ++feedGen;
    const res = await api.listEvents({ limit: FEED_LIMIT, ...params });
    // A newer full read (another filter) has the say.
    if (gen !== feedGen) return;
    feedKey = keyOf(params);
    feedSyncedAt = Date.now();
    set({ feed: reuseRows(get().feed, res.events ?? []), feedLoaded: true });
  },

  pollFeed: async (params = {}) => {
    const { feed, feedLoaded, fetchFeed } = get();
    if (!feedLoaded || feedKey !== keyOf(params) || Date.now() - feedSyncedAt >= FEED_RESYNC_MS || feed.length === 0) {
      return fetchFeed(params);
    }
    const gen = feedGen;
    const res = await api.listEvents({ ...params, after_id: newestId(feed), limit: FEED_LIMIT });
    if (gen !== feedGen) return;
    const newer = res.events ?? [];
    // A full page means more arrived than the feed holds: read the newest in full.
    if (newer.length >= FEED_LIMIT) return fetchFeed(params);
    const next = mergeNewer(get().feed, newer);
    if (next !== get().feed) set({ feed: next });
  },

  fetchForService: async (serviceId, limit = 30) => {
    const res = await api.listEvents({ service_id: serviceId, limit });
    const prev = get().byService[serviceId];
    const next = reuseRows(prev, res.events ?? []);
    if (next !== prev) set({ byService: { ...get().byService, [serviceId]: next } });
  },
}));
