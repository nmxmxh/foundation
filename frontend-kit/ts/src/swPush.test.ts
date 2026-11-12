import { existsSync, readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { applicationServerKey } from "./push";

// Runs templates/frontend/public/sw-push.js against a simulated service worker.
// Apps vendor frontend-kit without templates/, so there the suite skips.
const workerPath = fileURLToPath(new URL("../../../templates/frontend/public/sw-push.js", import.meta.url));
const source = existsSync(workerPath) ? readFileSync(workerPath, "utf8") : "";

type Listener = (event: Record<string, unknown>) => void;

function worker(themes: Record<string, unknown> = {}, windows: Array<Record<string, unknown>> = []) {
  const listeners: Record<string, Listener> = {};
  const store = new Map<string, Response>();
  const shown: Array<{ title: string; options: Record<string, any>; close: () => void; data: any; closed?: boolean }> = [];
  const self = {
    location: { origin: "https://app.test", href: "https://app.test/sw.js" },
    foundationPush: { appName: "Trips", icon: "/icon.png", defaultUrl: "/home", themes },
    addEventListener: (type: string, fn: Listener) => { listeners[type] = fn; },
    registration: {
      showNotification: vi.fn(async (title: string, options: Record<string, any>) => {
        const entry = { title, options, data: options.data, close: () => { entry.closed = true; } } as (typeof shown)[number];
        shown.push(entry);
      }),
      getNotifications: async (filter?: { tag?: string }) => shown.filter((n) => !n.closed && (!filter?.tag || n.options.tag === filter.tag)),
    },
    clients: { matchAll: async () => windows, openWindow: vi.fn() },
  };
  const caches = { open: async () => ({ match: async (k: string) => store.get(k)?.clone(), put: async (k: string, v: Response) => { store.set(k, v); } }) };
  new Function("self", "caches", source)(self, caches);
  const fire = async (type: string, event: Record<string, unknown>) => {
    const pending: Promise<unknown>[] = [];
    listeners[type]({ ...event, waitUntil: (p: Promise<unknown>) => pending.push(p) });
    await Promise.all(pending);
  };
  const bind = (recipient: string, apiBase = "http://localhost:8080") =>
    fire("message", { data: { type: "foundation:push-bind", recipient, apiBase }, source: { url: "https://app.test/home" } });
  const push = (payload: unknown) => fire("push", { data: { json: () => payload } });
  return { self, shown, fire, bind, push };
}

const offer = (over: Record<string, unknown> = {}) => ({
  v: 1, id: "offer-1", recipient: "user_9", theme: "map", title: "New ride request", body: "Pickup: Ikeja City Mall",
  url: "/home?offer=1", image: "/v1/notification-maps/offer/1.png?exp=1&sig=s", ...over,
});

describe.skipIf(!source)("sw-push.js", () => {
  beforeEach(() => vi.useRealTimers());

  it("shows a themed notification only to the bound recipient", async () => {
    const w = worker();
    await w.push(offer());
    expect(w.shown).toHaveLength(0); // nobody signed in
    await w.bind("someone_else");
    await w.push(offer());
    expect(w.shown).toHaveLength(0);
    await w.bind("user_9");
    await w.push(offer());
    expect(w.shown).toHaveLength(1);
    const { title, options } = w.shown[0];
    expect(title).toBe("New ride request");
    expect(options.image).toBe("http://localhost:8080/v1/notification-maps/offer/1.png?exp=1&sig=s");
    expect(options.renotify).toBe(true);
    expect(options.vibrate).toEqual([120, 60, 120]);
    expect(options.data.url).toBe("/home?offer=1");
  });

  it("drops expired messages, refuses off-origin links, and closes a notification when it expires", async () => {
    const w = worker();
    await w.bind("user_9");
    await w.push(offer({ expires_at: new Date(Date.now() - 1000).toISOString() }));
    expect(w.shown).toHaveLength(0);
    await w.push(offer({ url: "https://evil.test/steal", image: "http://evil.test/pixel.png" }));
    expect(w.shown[0].options.data.url).toBe("/home");
    expect(w.shown[0].options.image).toBeUndefined();
    await w.push(offer({ id: "offer-2", tag: "offer-2", expires_at: new Date(Date.now() + 60).toISOString() }));
    expect(w.shown[1].closed).toBe(true);
  });

  it("applies app themes, templates, and focus rules", async () => {
    const focused = { visibilityState: "visible", focused: true, url: "https://app.test/home", postMessage: vi.fn(), focus: vi.fn(), navigate: vi.fn(async () => undefined) };
    const w = worker({ "ride-offer": { extends: "urgent", title: "{fare} · {title}", image: true } }, [focused]);
    await w.bind("user_9");
    await w.push(offer({ theme: "ride-offer", data: { fare: "₦5,085" } }));
    expect(w.shown[0].title).toBe("₦5,085 · New ride request");
    expect(w.shown[0].options.requireInteraction).toBe(true);
    expect(w.shown[0].options.silent).toBe(false); // urgent shows even in front of the app
    expect(focused.postMessage).toHaveBeenCalledWith(expect.objectContaining({ type: "foundation:push" }));
    await w.push(offer({ id: "m1", theme: "message", title: "New message" }));
    expect(w.shown).toHaveLength(1); // the open chat already shows it

    await w.fire("notificationclick", { notification: w.shown[0], action: "" });
    expect(focused.navigate).toHaveBeenCalledWith("https://app.test/home?offer=1");
  });

  it("clears notifications on sign-out and ignores other payload shapes", async () => {
    const w = worker();
    await w.bind("user_9");
    await w.push(offer());
    await w.push({ title: "legacy", body: "no version" });
    expect(w.shown).toHaveLength(1);
    await w.bind("");
    expect(w.shown[0].closed).toBe(true);
  });
});

describe("applicationServerKey", () => {
  it("decodes a base64url VAPID key", () => {
    expect(Array.from(applicationServerKey("AQID_w"))).toEqual([1, 2, 3, 255]);
  });
});
