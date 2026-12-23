// On its own so the Usage and sharing pages can label days without pulling
// in the chart card and recharts, which load as a separate chunk.

/** "Oct 4", or "Sat, Oct 4" with the weekday, for a UTC YYYY-MM-DD day. */
export function dayLabel(day: string, withWeekday = false): string {
  const d = new Date(day + "T00:00:00Z");
  return d.toLocaleDateString("en-US", {
    timeZone: "UTC",
    month: "short",
    day: "numeric",
    ...(withWeekday ? { weekday: "short" } : {}),
  });
}
