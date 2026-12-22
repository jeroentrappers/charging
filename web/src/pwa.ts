// Service worker registration and updates. A new version installs in the
// background and waits: the running page keeps its own (old) assets until the
// user accepts the update, so an open tab never loses the chunks it still needs.

type Listener = () => void
const listeners = new Set<Listener>()
let reg: ServiceWorkerRegistration | null = null
let updateReady = false
let applying = false

function notify() {
  updateReady = true
  for (const fn of listeners) fn()
}

export function registerPWA() {
  if (!import.meta.env.PROD || !('serviceWorker' in navigator)) return
  const sw = navigator.serviceWorker
  let controlled = sw.controller != null
  sw.addEventListener('controllerchange', () => {
    if (applying) window.location.reload()
    else if (controlled) notify() // updated from another tab: this one is now outdated
    controlled = true
  })
  window.addEventListener('load', async () => {
    try {
      // Tells the worker this client can ask for the update (public/sw-migrate.js).
      await caches.open('pwa-prompt')
      reg = await sw.register('/sw.js', { scope: '/' })
    } catch {
      return // private mode, blocked: the site works without it
    }
    const r = reg
    if (r.waiting && sw.controller) notify()
    r.addEventListener('updatefound', () => {
      const w = r.installing
      w?.addEventListener('statechange', () => {
        if (w.state === 'installed' && sw.controller) notify()
      })
    })
    // Long-lived tabs: look for a new version when they come back into view.
    let checked = Date.now()
    document.addEventListener('visibilitychange', () => {
      if (document.hidden || Date.now() - checked < 3600_000) return
      checked = Date.now()
      r.update().catch(() => {})
    })
  })
}

/** Subscribe to "a new version is ready"; fires at once if it already is. */
export function onUpdateReady(fn: Listener): () => void {
  listeners.add(fn)
  if (updateReady) fn()
  return () => {
    listeners.delete(fn)
  }
}

/** Reload into the newest version available. */
export function applyUpdate() {
  if (!reg?.waiting) {
    window.location.reload()
    return
  }
  applying = true
  reg.waiting.postMessage({ type: 'SKIP_WAITING' })
  setTimeout(() => window.location.reload(), 3000) // in case controllerchange never comes
}
