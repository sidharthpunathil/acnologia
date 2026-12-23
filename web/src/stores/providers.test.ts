import { beforeEach, describe, expect, it, vi } from "vitest";

// The service page draws its tabs only once the provider list has loaded
// (b4e7487): content that depends on it sits above the tabs, and arriving
// later it pushed them down. These cases check the store side of that gate
// for each way the list request can end and be raced: loaded stays false
// while the request is out, so the page shows its skeleton, and turns true
// whether the request succeeds or fails, so the page never hangs on it.

type Deferred = { resolve: (v: unknown) => void; reject: (e: unknown) => void };
const pending: Deferred[] = [];
vi.mock("../lib/api", () => ({
  api: {
    listProviders: () =>
      new Promise((resolve, reject) => {
        pending.push({ resolve, reject });
      }),
  },
}));

const { useProviders } = await import("./providers");

const list = { providers: [{ slug: "openai", name: "OpenAI", spec: { base_url: "https://api.openai.com", auth: { type: "bearer" } } }], strategies: [] };

beforeEach(() => {
  pending.length = 0;
  useProviders.setState({ providers: [], loaded: false, error: null });
});

const flush = () => new Promise((r) => setTimeout(r, 0));

describe("provider list gate", () => {
  const cases: { name: string; calls: ("ensure" | "fetch")[]; outcome: "ok" | "error" }[] = [
    { name: "one ensure, success", calls: ["ensure"], outcome: "ok" },
    { name: "one ensure, failure", calls: ["ensure"], outcome: "error" },
    { name: "two pages ensure at once, success", calls: ["ensure", "ensure"], outcome: "ok" },
    { name: "two pages ensure at once, failure", calls: ["ensure", "ensure"], outcome: "error" },
    { name: "ensure then a forced fetch, success", calls: ["ensure", "fetch"], outcome: "ok" },
    { name: "ensure then a forced fetch, failure", calls: ["ensure", "fetch"], outcome: "error" },
  ];
  for (const c of cases) {
    it(c.name, async () => {
      const runs = c.calls.map((k) => useProviders.getState()[k]().catch(() => undefined));
      await flush();
      expect(useProviders.getState().loaded).toBe(false);
      // Concurrent ensure calls share one request.
      expect(pending.length).toBe(c.calls.filter((k) => k === "fetch").length + 1);
      for (const p of pending) {
        if (c.outcome === "ok") p.resolve(list);
        else p.reject(new Error("offline"));
      }
      await Promise.all(runs);
      const s = useProviders.getState();
      expect(s.loaded).toBe(true);
      expect(s.error === null).toBe(c.outcome === "ok");
      expect(s.providers.length).toBe(c.outcome === "ok" ? 1 : 0);
    });
  }

  it("ensure after a failure asks again", async () => {
    const first = useProviders.getState().ensure().catch(() => undefined);
    await flush();
    pending[0].reject(new Error("offline"));
    await first;
    const second = useProviders.getState().ensure();
    await flush();
    expect(pending.length).toBe(2);
    pending[1].resolve(list);
    await second;
    expect(useProviders.getState().error).toBe(null);
    expect(useProviders.getState().loaded).toBe(true);
  });
});
