// Structural sharing for polled answers. A page that polls every few seconds
// gets the same rows back most of the time; keeping the objects it already
// has lets memoized work and React's bail outs skip what did not change.
// Only an object equal, field for field, to the fresh one is kept, so what a
// page shows is always exactly the latest answer.

/** Deep equality for JSON values: plain objects, arrays and primitives. */
export function sameJSON(a: unknown, b: unknown): boolean {
  if (a === b) return true;
  if (typeof a !== "object" || typeof b !== "object" || a === null || b === null) return false;
  if (Array.isArray(a)) {
    if (!Array.isArray(b) || a.length !== b.length) return false;
    for (let i = 0; i < a.length; i++) if (!sameJSON(a[i], b[i])) return false;
    return true;
  }
  if (Array.isArray(b)) return false;
  const ak = Object.keys(a);
  if (ak.length !== Object.keys(b).length) return false;
  for (const k of ak) {
    if (!Object.prototype.hasOwnProperty.call(b, k)) return false;
    if (!sameJSON((a as Record<string, unknown>)[k], (b as Record<string, unknown>)[k])) return false;
  }
  return true;
}

/** `prev` when it equals `next`, otherwise `next`. */
export function reuse<T>(prev: T | undefined, next: T): T {
  return prev !== undefined && sameJSON(prev, next) ? prev : next;
}

/**
 * `next`, with every row that equals the row of the same id in `prev` swapped
 * for that earlier object. When every row is kept, in the same order, the
 * result is `prev` itself.
 */
export function reuseRows<T extends { id: number }>(prev: readonly T[] | undefined, next: T[]): T[] {
  if (!prev) return next;
  if (prev.length === 0) return next.length === 0 ? (prev as T[]) : next;
  const byId = new Map<number, T>();
  for (const r of prev) byId.set(r.id, r);
  let same = prev.length === next.length;
  const out = next.map((r, i) => {
    const old = byId.get(r.id);
    if (old !== undefined && sameJSON(old, r)) {
      if (prev[i] !== old) same = false;
      return old;
    }
    same = false;
    return r;
  });
  return same ? (prev as T[]) : out;
}
