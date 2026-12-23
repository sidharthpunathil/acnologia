import { create } from "zustand";
import { api } from "../lib/api";
import type { DeleteResult, Key, KeyPatch, NewKeyInput } from "../lib/types";
import { useInsights } from "./insights";
import { reuseRows } from "../lib/reuse";

interface KeysStore {
  byService: Record<number, Key[]>;
  /** Keys a service uses from its key source (another service of the same account). */
  sharedByService: Record<number, Key[]>;
  loading: Record<number, boolean>;
  fetch: (serviceId: number) => Promise<void>;
  add: (serviceId: number, keys: NewKeyInput[]) => Promise<number>;
  update: (key: Key, patch: KeyPatch) => Promise<Key>;
  remove: (key: Key) => Promise<DeleteResult>;
  check: (key: Key) => Promise<Key>;
  reset: (key: Key) => Promise<Key>;
  reveal: (key: Key) => Promise<string>;
}

export const useKeys = create<KeysStore>((set, get) => {
  const replace = (k: Key) => {
    useInsights.getState().patchKey(k);
    const list = get().byService[k.service_id] ?? [];
    if (!list.length) return;
    set({
      byService: { ...get().byService, [k.service_id]: list.map((x) => (x.id === k.id ? k : x)) },
    });
  };

  return {
    byService: {},
    sharedByService: {},
    loading: {},

    fetch: async (serviceId) => {
      set({ loading: { ...get().loading, [serviceId]: true } });
      try {
        const res = await api.listKeys(serviceId);
        // Unchanged lists keep their identity, so a poll that changed nothing renders nothing.
        const { byService, sharedByService } = get();
        const keys = reuseRows(byService[serviceId], res.keys ?? []);
        const shared = reuseRows(sharedByService[serviceId], res.shared ?? []);
        if (keys !== byService[serviceId] || shared !== sharedByService[serviceId]) {
          set({
            byService: { ...byService, [serviceId]: keys },
            sharedByService: { ...sharedByService, [serviceId]: shared },
          });
        }
      } finally {
        set({ loading: { ...get().loading, [serviceId]: false } });
      }
    },

    add: async (serviceId, keys) => {
      const res = await api.addKeys(serviceId, keys);
      await get().fetch(serviceId);
      return res?.keys?.length ?? keys.length;
    },

    update: async (key, patch) => {
      const k = await api.updateKey(key.id, patch);
      replace(k);
      return k;
    },

    remove: async (key) => {
      const res = await api.deleteKey(key.id);
      const ins = useInsights.getState();
      useInsights.setState({ rows: ins.rows.filter((r) => r.id !== key.id) });
      const list = get().byService[key.service_id] ?? [];
      set({ byService: { ...get().byService, [key.service_id]: list.filter((x) => x.id !== key.id) } });
      return res;
    },

    check: async (key) => {
      const k = await api.checkKey(key.id);
      replace(k);
      return k;
    },

    reset: async (key) => {
      const k = await api.resetKey(key.id);
      if (k && typeof k === "object" && "id" in k) replace(k);
      else await get().fetch(key.service_id);
      return k;
    },

    reveal: async (key) => {
      const res = await api.revealKey(key.id);
      return res.secret;
    },
  };
});
