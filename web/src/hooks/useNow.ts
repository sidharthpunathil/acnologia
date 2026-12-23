import { createContext, createElement, useContext, useEffect, useState, useSyncExternalStore, type ReactNode } from "react";

/** Current time in ms, re-rendering every `intervalMs`. Used for countdowns. */
export function useNow(intervalMs = 1000): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const t = window.setInterval(() => setNow(Date.now()), intervalMs);
    return () => window.clearInterval(t);
  }, [intervalMs]);
  return now;
}

/*
 * A shared clock for pages that show many times relative to now (the key
 * lists, the key drawer, the activity feed). useNow re-renders the whole page
 * on every tick; with a LiveClock instead, each time on screen (TimeAgo, a
 * countdown, "4m ago") reads the clock itself and only the text that changed
 * renders again. The page renders only when its own logic would change: a
 * cooldown ending, a key turning "unused 7 days" (useClockFlips).
 */

export interface LiveClock {
  /** The time of the last tick, or the time now while nothing listens. */
  read: () => number;
  subscribe: (listener: () => void) => () => void;
}

const clocks = new Map<number, LiveClock>();

/** The clock that ticks every `everyMs`, shared by everything that asks for it. */
export function liveClock(everyMs = 1000): LiveClock {
  let clock = clocks.get(everyMs);
  if (clock) return clock;
  const listeners = new Set<() => void>();
  let now = 0;
  let timer: number | undefined;
  clock = {
    read: () => (timer === undefined ? Date.now() : now),
    subscribe: (listener) => {
      if (listeners.size === 0) {
        now = Date.now();
        timer = window.setInterval(() => {
          now = Date.now();
          for (const l of [...listeners]) l();
        }, everyMs);
      }
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
        if (listeners.size === 0) {
          window.clearInterval(timer);
          timer = undefined;
        }
      };
    },
  };
  clocks.set(everyMs, clock);
  return clock;
}

const LiveClockContext = createContext<LiveClock | null>(null);

/** Times rendered inside read `clock` themselves (useNowText) instead of the `now` they are passed. */
export function LiveClockProvider({ clock, children }: { clock: LiveClock; children: ReactNode }) {
  return createElement(LiveClockContext.Provider, { value: clock }, children);
}

const noSubscribe = () => () => undefined;

/**
 * `text(now)`, kept current. Under a LiveClockProvider it reads the shared
 * clock and renders again only when the text changes; anywhere else it is
 * `text(now)` with the `now` passed in, as before.
 */
export function useNowText(text: (now: number) => string, now: number): string {
  const clock = useContext(LiveClockContext);
  return useSyncExternalStore(
    clock ? clock.subscribe : noSubscribe,
    () => text(clock ? clock.read() : now),
    () => text(now),
  );
}

/** A time as text that keeps itself current: see useNowText. */
export function NowText({ text, now }: { text: (now: number) => string; now: number }) {
  return useNowText(text, now);
}

/**
 * The time for a page's own logic on `clock`. The page renders again on a
 * tick only when the clock passes one of `flips` (ms since the epoch), such
 * as a cooldown's end, so a check like `until <= now` stays exact without a
 * render every second.
 */
export function useClockFlips(clock: LiveClock, flips: readonly number[]): number {
  useSyncExternalStore(clock.subscribe, () => {
    const now = clock.read();
    let passed = 0;
    for (const t of flips) if (t <= now) passed++;
    return passed;
  });
  return clock.read();
}
