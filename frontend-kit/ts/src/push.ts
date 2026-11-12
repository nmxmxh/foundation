// Web Push for the page: subscribe this browser, and tell Foundation's
// service worker (public/sw-push.js) who is signed in, so it shows a
// notification only to the account it was sent to.

export type PushState = "unsupported" | "unavailable" | "blocked" | "off" | "on";

export interface PushOptions {
  /** VAPID public key from the server; empty or null when push is off. */
  publicKey?: string | null;
  /** Saves the subscription on the server (endpoint and keys). */
  save: (subscription: PushSubscriptionJSON) => Promise<unknown>;
  /** Worker script. Defaults to /sw.js, or /sw.js?mode=push in development so the worker skips caching. */
  scriptUrl?: string;
}

export interface PushMessage {
  type: "foundation:push" | "foundation:push-click";
  payload?: { id: string; theme?: string; url?: string; data?: Record<string, string> };
  id?: string;
  action?: string;
}

const dev = () => Boolean((import.meta as ImportMeta & { env?: { DEV?: boolean } }).env?.DEV);

export function pushSupported(): boolean {
  return typeof window !== "undefined" && "serviceWorker" in navigator && "PushManager" in window && "Notification" in window;
}

async function registration(scriptUrl?: string): Promise<ServiceWorkerRegistration> {
  const existing = await navigator.serviceWorker.getRegistration("/");
  if (existing) return existing;
  return navigator.serviceWorker.register(scriptUrl ?? (dev() ? "/sw.js?mode=push" : "/sw.js"));
}

/** VAPID keys are base64url; PushManager wants the raw bytes. */
export function applicationServerKey(base64url: string): Uint8Array<ArrayBuffer> {
  const padded = base64url.replace(/-/g, "+").replace(/_/g, "/") + "=".repeat((4 - (base64url.length % 4)) % 4);
  const raw = atob(padded);
  const bytes = new Uint8Array(new ArrayBuffer(raw.length));
  for (let i = 0; i < raw.length; i++) bytes[i] = raw.charCodeAt(i);
  return bytes;
}

/** Whether this browser will show this app's notifications while it is closed. */
export async function readPushState(): Promise<PushState> {
  if (!pushSupported()) return "unsupported";
  if (Notification.permission === "denied") return "blocked";
  const existing = await navigator.serviceWorker.getRegistration("/");
  const subscription = await existing?.pushManager.getSubscription();
  return subscription && Notification.permission === "granted" ? "on" : "off";
}

/** Asks once for permission, subscribes, and saves the subscription. */
export async function enablePush(options: PushOptions): Promise<PushState> {
  if (!pushSupported()) return "unsupported";
  if (!options.publicKey) return "unavailable";
  if ((await Notification.requestPermission()) !== "granted") return "blocked";
  const worker = await registration(options.scriptUrl);
  await navigator.serviceWorker.ready;
  const subscription =
    (await worker.pushManager.getSubscription()) ??
    (await worker.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: applicationServerKey(options.publicKey) }));
  await options.save(subscription.toJSON());
  return "on";
}

/** Unsubscribes this browser; remove forgets it on the server. */
export async function disablePush(remove?: (endpoint: string) => Promise<unknown>): Promise<void> {
  if (!pushSupported()) return;
  const subscription = await (await navigator.serviceWorker.getRegistration("/"))?.pushManager.getSubscription();
  if (!subscription) return;
  await remove?.(subscription.endpoint).catch(() => undefined);
  await subscription.unsubscribe();
}

/**
 * Tells the worker who is signed in. Call after sign-in with the account's
 * public id, and with "" on sign-out, which also clears notifications on
 * screen. apiBase is where the worker resolves image paths (map cards).
 */
export async function bindPushRecipient(recipient: string, apiBase?: string): Promise<void> {
  if (typeof navigator === "undefined" || !("serviceWorker" in navigator)) return;
  const worker = await navigator.serviceWorker.getRegistration("/");
  const target = worker?.active ?? worker?.waiting ?? worker?.installing;
  target?.postMessage({ type: "foundation:push-bind", recipient, apiBase: apiBase ?? "" });
}

/** Listens for pushes the worker received and clicks on its notifications. */
export function onPushMessage(handler: (message: PushMessage) => void): () => void {
  if (typeof navigator === "undefined" || !("serviceWorker" in navigator)) return () => undefined;
  const listener = (event: MessageEvent) => {
    const data = event.data as PushMessage | undefined;
    if (data?.type === "foundation:push" || data?.type === "foundation:push-click") handler(data);
  };
  navigator.serviceWorker.addEventListener("message", listener);
  return () => navigator.serviceWorker.removeEventListener("message", listener);
}
