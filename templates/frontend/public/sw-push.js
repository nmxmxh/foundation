// Foundation push notifications for the service worker.
//
// Owned by Foundation and replaced on `make foundation-update`. Put app
// choices in sw-push-themes.js, which is loaded first and is yours to edit.
//
// What this worker guarantees:
//
//   1. A notification is shown only to the account it was sent to. The page
//      binds the signed-in recipient (frontend-kit push.ts bindPushRecipient);
//      on a shared browser, or after sign-out, a queued message is dropped.
//   2. A message past its expires_at is never shown, and a shown one closes
//      when it expires: a ride request nobody can accept any more must not
//      sit on a lock screen.
//   3. Clicks open only paths on this origin.
//
// Payload (server-kit pushx.Notification, schema v1):
//   { v, id, recipient, theme, title, body, url, tag, image, actions, data, expires_at }
;(() => {
  const STATE_CACHE = 'foundation-push-state-v1'
  const BINDING = '/__foundation_push_binding'
  const CLOSE_WAIT_MAX_MS = 60_000

  // Built-in themes. An app theme with the same name is merged over these.
  //   whenFocused: 'show' | 'silent' | 'skip' — what to do when the app is
  //   open and focused, where it usually shows the change itself.
  const BUILT_IN = {
    default: { whenFocused: 'silent' },
    // Must be acted on: stays until dismissed, re-alerts, vibrates hard.
    urgent: { requireInteraction: true, renotify: true, vibrate: [180, 90, 180, 90, 260], whenFocused: 'show' },
    // A place or a route: shows the image (a map card) and re-alerts.
    map: { image: true, renotify: true, vibrate: [120, 60, 120], whenFocused: 'silent' },
    // A conversation: one short buzz, and nothing while the chat is open.
    message: { renotify: true, vibrate: [80], whenFocused: 'skip' },
    // Informational: no sound or vibration.
    quiet: { silent: true, whenFocused: 'skip' },
  }

  const config = () => self.foundationPush || {}

  const theme = (name) => {
    const own = (config().themes || {})[name] || {}
    const base = BUILT_IN[own.extends || name] || (BUILT_IN[name] ? {} : BUILT_IN.default)
    return { ...BUILT_IN.default, ...base, ...(BUILT_IN[name] || {}), ...own }
  }

  // "{fare} · {title}" fills from data first, then from the payload itself.
  const fill = (template, payload) =>
    String(template).replace(/\{([a-z0-9_]+)\}/g, (_, key) => {
      const value = payload.data?.[key] ?? payload[key]
      return typeof value === 'string' || typeof value === 'number' ? String(value) : ''
    })

  const clip = (text, limit) => (typeof text === 'string' ? text.slice(0, limit) : '')

  let bindingWrites = Promise.resolve()

  const readBinding = async () => {
    await bindingWrites
    const cache = await caches.open(STATE_CACHE)
    try {
      return JSON.parse((await (await cache.match(BINDING))?.text()) || '{}')
    } catch {
      return {}
    }
  }

  const sameOriginPath = (raw, fallback) => {
    try {
      const target = new URL(typeof raw === 'string' && raw.startsWith('/') && !raw.startsWith('//') ? raw : fallback, self.location.origin)
      if (target.origin !== self.location.origin) return new URL(fallback, self.location.origin)
      const allowed = config().paths
      if (Array.isArray(allowed) && allowed.length && !allowed.some((prefix) => target.pathname.startsWith(prefix))) {
        return new URL(fallback, self.location.origin)
      }
      return target
    } catch {
      return new URL('/', self.location.origin)
    }
  }

  // Images the API renders (map cards) are paths on the API origin, which the
  // page binds; anything else must be https.
  const imageURL = (raw, apiBase) => {
    if (typeof raw !== 'string' || !raw) return undefined
    try {
      if (raw.startsWith('/') && !raw.startsWith('//')) return new URL(raw, apiBase || self.location.origin).href
      const url = new URL(raw)
      return url.protocol === 'https:' ? url.href : undefined
    } catch {
      return undefined
    }
  }

  const expired = (iso) => typeof iso === 'string' && Date.parse(iso) <= Date.now()

  // Close anything on screen whose moment has passed.
  const sweep = async () => {
    const shown = await self.registration.getNotifications()
    shown.forEach((n) => {
      if (expired(n.data?.expiresAt)) n.close()
    })
  }

  const tell = async (message) => {
    const windows = await self.clients.matchAll({ type: 'window', includeUncontrolled: true })
    windows.forEach((client) => client.postMessage(message))
    return windows
  }

  self.addEventListener('message', (event) => {
    const data = event.data
    if (data?.type !== 'foundation:push-bind' || !event.source?.url) return
    if (new URL(event.source.url).origin !== self.location.origin) return
    const recipient = typeof data.recipient === 'string' ? data.recipient.slice(0, 64) : ''
    let apiBase = ''
    try {
      apiBase = data.apiBase ? new URL(data.apiBase, self.location.origin).origin : ''
    } catch {
      apiBase = ''
    }
    bindingWrites = bindingWrites.catch(() => {}).then(async () => {
      const cache = await caches.open(STATE_CACHE)
      await cache.put(BINDING, new Response(JSON.stringify({ recipient, apiBase })))
      if (!recipient) (await self.registration.getNotifications()).forEach((n) => n.close())
    })
    event.waitUntil(bindingWrites)
  })

  self.addEventListener('push', (event) => {
    event.waitUntil((async () => {
      await sweep()
      let payload
      try {
        payload = event.data?.json()
      } catch {
        return
      }
      if (!payload || payload.v !== 1 || typeof payload.id !== 'string' || typeof payload.title !== 'string') return
      if (expired(payload.expires_at)) return
      const binding = await readBinding()
      if (!binding.recipient || payload.recipient !== binding.recipient) return

      const look = theme(typeof payload.theme === 'string' ? payload.theme : 'default')
      const windows = await tell({ type: 'foundation:push', payload })
      const focused = windows.some((client) => client.visibilityState === 'visible' && client.focused)
      if (focused && look.whenFocused === 'skip') return

      const app = config()
      const target = sameOriginPath(payload.url, app.defaultUrl || '/')
      const url = target.pathname + target.search
      const tag = clip(payload.tag || payload.id, 64)
      const actions = (Array.isArray(payload.actions) ? payload.actions : look.actions || []).slice(0, 2)
        .filter((a) => a && typeof a.action === 'string' && typeof a.title === 'string')
      const options = {
        body: clip(look.body ? fill(look.body, payload) : payload.body, 240),
        tag,
        icon: look.icon || app.icon,
        badge: look.badge || app.badge,
        renotify: Boolean(look.renotify),
        requireInteraction: Boolean(look.requireInteraction),
        silent: Boolean(look.silent) || (focused && look.whenFocused === 'silent'),
        timestamp: Date.now(),
        actions: actions.map((a) => ({ action: a.action.slice(0, 32), title: a.title.slice(0, 24) })),
        data: {
          id: payload.id,
          url,
          recipient: binding.recipient,
          expiresAt: payload.expires_at,
          actions: Object.fromEntries(actions.map((a) => [a.action, typeof a.url === 'string' ? a.url : url])),
        },
      }
      if (look.vibrate && !options.silent) options.vibrate = look.vibrate
      if (look.image) options.image = imageURL(payload.image, binding.apiBase)
      const title = clip(look.title ? fill(look.title, payload) : payload.title, 80) || app.appName || 'Notification'
      await self.registration.showNotification(title, options)

      // Close it when it expires, if that is soon enough to wait for.
      const wait = payload.expires_at ? Date.parse(payload.expires_at) - Date.now() : Infinity
      if (wait <= CLOSE_WAIT_MAX_MS && look.closeAtExpiry !== false) {
        await new Promise((resolve) => setTimeout(resolve, Math.max(wait, 0)))
        ;(await self.registration.getNotifications({ tag })).forEach((n) => {
          if (n.data?.id === payload.id) n.close()
        })
      }
    })())
  })

  self.addEventListener('notificationclick', (event) => {
    event.notification.close()
    event.waitUntil((async () => {
      const data = event.notification.data || {}
      const binding = await readBinding()
      if (!binding.recipient || data.recipient !== binding.recipient) return
      // An expired notification still opens the app: the person tapped, and
      // the page shows what changed since.
      const raw = (event.action && data.actions?.[event.action]) || data.url
      const target = sameOriginPath(raw, config().defaultUrl || '/').href
      const windows = await tell({ type: 'foundation:push-click', id: data.id, action: event.action || '' })
      const open = windows.find((client) => new URL(client.url).origin === self.location.origin)
      if (open) {
        await open.focus()
        if ('navigate' in open) await open.navigate(target).catch(() => undefined)
        return
      }
      await self.clients.openWindow(target)
    })())
  })
})()
