// Notification themes for {{PROJECT_NAME}}.
//
// This file is yours: Foundation creates it once and never overwrites it.
// Foundation's sw-push.js (updated with Foundation) reads it to show push
// notifications. The server picks a theme by name (pushx.Notification.Theme).
//
// Built-in themes, which an entry here extends or overrides:
//   default  quiet while the app is focused
//   urgent   stays until dismissed, re-alerts, vibrates (a request with a timer)
//   map      shows the image, a map card the API renders (a place or a route)
//   message  one buzz, and nothing while the app is focused
//   quiet    no sound or vibration
//
// Theme fields:
//   extends            built-in theme to start from
//   title, body        templates: "{fare} · {title}" fills from data, then the payload
//   icon, badge        image paths on this origin
//   image              true to show the payload's image
//   vibrate            pattern in milliseconds
//   requireInteraction stay until the person acts on it
//   renotify           alert again when it replaces one with the same tag
//   silent             no sound or vibration
//   whenFocused        'show' | 'silent' | 'skip' while the app is open and focused
//   closeAtExpiry      false to leave it on screen after expires_at
self.foundationPush = {
  appName: '{{PROJECT_NAME}}',
  icon: '/favicon.ico',
  badge: '/favicon.ico',
  // Where a notification without a URL opens.
  defaultUrl: '/',
  // Path prefixes a click may open. Empty allows any path on this origin.
  paths: [],
  themes: {},
}
