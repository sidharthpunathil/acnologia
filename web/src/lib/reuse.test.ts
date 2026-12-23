import { describe, expect, it } from "vitest";
import { reuse, reuseRows, sameJSON } from "./reuse";

describe("sameJSON", () => {
  it("compares JSON values deeply", () => {
    expect(sameJSON({ a: 1, b: [1, { c: null }] }, { b: [1, { c: null }], a: 1 })).toBe(true);
    expect(sameJSON({ a: 1 }, { a: 1, b: undefined })).toBe(false);
    expect(sameJSON([1, 2], { 0: 1, 1: 2 })).toBe(false);
    expect(sameJSON({ a: [1] }, { a: [1, 2] })).toBe(false);
    expect(sameJSON(null, {})).toBe(false);
  });
});

describe("reuseRows", () => {
  const a = { id: 1, label: "a", tags: ["x"] };
  const b = { id: 2, label: "b", tags: [] as string[] };

  it("returns the previous list when every row is unchanged", () => {
    const prev = [a, b];
    expect(reuseRows(prev, [{ ...a, tags: ["x"] }, { ...b }])).toBe(prev);
  });

  it("keeps unchanged rows and takes changed, new and reordered ones", () => {
    const prev = [a, b];
    const changed = { ...b, label: "B" };
    const out = reuseRows(prev, [a, changed]);
    expect(out).not.toBe(prev);
    expect(out[0]).toBe(a);
    expect(out[1]).toBe(changed);

    const reordered = reuseRows(prev, [{ ...b }, { ...a, tags: ["x"] }]);
    expect(reordered).not.toBe(prev);
    expect(reordered[0]).toBe(b);
    expect(reordered[1]).toBe(a);

    expect(reuseRows(prev, [{ ...a, tags: ["x"] }])).toEqual([a]);
  });

  it("keeps an empty list empty and the same", () => {
    const empty: { id: number }[] = [];
    expect(reuseRows(empty, [])).toBe(empty);
    expect(reuseRows(undefined, [])).toEqual([]);
  });

  it("takes the fresh object for anything that differs", () => {
    const prev = { total: 3 };
    expect(reuse(prev, { total: 3 })).toBe(prev);
    const next = { total: 4 };
    expect(reuse(prev, next)).toBe(next);
    expect(reuse(undefined, next)).toBe(next);
  });
});
