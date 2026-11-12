# Push Delivery Adapter

`pushx` drains an application outbox through bounded notification transport adapters.
It supports Web Push (RFC 8291/8292), Firebase Cloud Messaging (FCM v1 REST), and Apple Push Notification service (APNs HTTP/2).

## Public contract

- `Store.Claim`: atomically leases eligible delivery records.
- `Store.Complete`: records an outcome for the same tenant, recipient, and lease attempt.
- `Sender.Send`: returns `accepted`, `retry`, `expired`, or `rejected`.
- `Runner.Once`: handles one batch. `Runner.Run` adds cancellation, wake signals, and adaptive idle waits.
- `WebPush`: encrypts browser payloads and signs requests with VAPID keys.
- `FCMSender`: delivers messages using FCM v1 REST API with bearer token authentication.
- `APNsSender`: delivers notifications via Apple APNs HTTP/2 with ES256 token authentication.
- `NewAdapter`: wraps the runner into a managed `adapter.Provider`.
- `Notification.Payload`: encodes a themed notification for Foundation's service worker (`templates/frontend/public/sw-push.js`).
- `GenerateVAPIDKeys`, `WebPushConfigFromEnv`: key pairs and the `WEB_PUSH_*` environment. `make push-keys` runs `cmd/vapidkeys`.
- `SignPath`, `VerifyPath`: expiring signed URLs for images the operating system fetches without a session.
- `mapcard.Render`: a map-styled PNG of a route, its ends, and a vehicle, for the `map` theme.

## Lifetime and urgency

Each `Delivery` can carry `Urgency`, `Deadline`, and `Topic`.

- `Deadline` is when the message stops being useful. The runner never sends it later and returns `Lapsed`.
  A retry that would wake after the deadline also lapses.
  Senders pass the time left as the provider TTL: Web Push `TTL`, FCM `android.ttl`, APNs `apns-expiration`.
  Without a deadline the TTL is one hour.
- `Urgency` follows RFC 8030: `very-low`, `low`, `normal` (default), `high`.
  FCM Android uses `HIGH` priority for `high`. APNs uses priority 10, or 5 for `low` and `very-low`.
- `Topic` collapses messages: a newer one replaces a pending one with the same topic. It is at most 32 base64url characters.

`Lapsed` is terminal, and the destination is healthy: a store must not count it against the subscription.

## Notifications and themes

`Notification` is schema v1 for `sw-push.js`. The worker shows a notification only to the recipient the page bound with frontend-kit `bindPushRecipient`.
It drops a message past `ExpiresAt` and closes a shown one when it expires. Clicks open paths on the app's own origin only.

Themes are presentation presets: `default`, `urgent`, `map`, `message`, and `quiet`.
Each app extends them in its own `public/sw-push-themes.js`, with title and body templates such as `{fare} · {title}`.
Image paths resolve against the API origin the page binds, so the API can render images such as map cards.

## Resource budget

Defaults use eight records per batch, one active send, eight seconds per attempt, and five seconds per store operation.
Idle waits grow from 250 milliseconds to 30 seconds. A coalesced wake signal interrupts the wait.

Retries stop after five attempts. Retry delays cannot exceed five minutes.
The Web Push, FCM, and APNs adapters cap payloads at 3000 bytes.
Expired destinations must remove their device token or subscription. Rejected messages stop retrying.

## Security

Web Push and APNs enforce HTTPS and explicit provider host allowlists. Redirects remain disabled.
Private keys, device tokens, payloads, and authentication secrets must never appear in logs.
Missing credentials must disable delivery in the host application.
Notification image URLs that reach private data must be signed with `SignPath` and checked with `VerifyPath`, because the operating system fetches them without a session.
Keep a VAPID pair stable: browsers subscribed with the old public key stop receiving after a change.
