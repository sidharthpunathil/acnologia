// @vitest-environment jsdom
import { describe, expect, it } from "vitest";
import { safeAppPath, safeHref, withLogoVersion } from "./url";

describe("safeHref", () => {
  it.each([
    ["https://example.com/a?b=1", "https://example.com/a?b=1"],
    ["http://example.com", "http://example.com/"],
    ["javascript:alert(1)", undefined],
    ["data:text/html,hi", undefined],
    ["/relative", undefined],
    ["", undefined],
    [null, undefined],
  ])("%s", (input, want) => {
    expect(safeHref(input)).toBe(want);
  });
});

describe("safeAppPath", () => {
  it("keeps an in app path with its query and hash", () => {
    expect(safeAppPath("/services/3?tab=keys#top")).toBe("/services/3?tab=keys#top");
  });

  it.each(["//evil.example/x", "https://evil.example/x", "javascript:alert(1)", "services/3", "", null])("refuses %s", (input) => {
    expect(safeAppPath(input)).toBeUndefined();
  });
});

describe("withLogoVersion", () => {
  const inline = [
    "data:image/png;base64,iVBORw0KGgo=",
    "data:image/svg+xml;utf8,<svg xmlns='http://www.w3.org/2000/svg'/>?x=1",
    "DATA:image/png;base64,AAAA",
    "Data:,hello?",
    "blob:https://dash.example/1f2e-33",
    "Blob:http://localhost:5173/abc?x",
    "BLOB:null/abc",
  ];
  const served = ["/api/v1/logos/3", "/api/v1/logos/3?size=64", "https://cdn.example/logo.png", "https://cdn.example/l.png?a=1&b=2", "logo.svg", "datafile.png", "/blobs/x.png"];

  it.each(inline.flatMap((u) => [0, 1, 7, 1234567].map((v) => [u, v] as const)))("leaves %s alone at v=%i", (url, v) => {
    expect(withLogoVersion(url, v)).toBe(url);
  });

  it.each(served)("leaves %s alone at v=0", (url) => {
    expect(withLogoVersion(url, 0)).toBe(url);
  });

  it.each(served.flatMap((u) => [1, 42, 1234567].map((v) => [u, v] as const)))("adds one v= to %s at v=%i", (url, v) => {
    const got = withLogoVersion(url, v);
    expect(got.startsWith(url)).toBe(true);
    const added = got.slice(url.length);
    expect(added).toBe((url.includes("?") ? "&" : "?") + `v=${v}`);
    expect(got.split("v=").length - 1).toBe(1);
  });
});
