// Service worker registration and updates. A new version installs in the
// background and waits: the running page keeps its own (old) assets until the
// user accepts the update, so an open tab never loses the chunks it still needs.
// When the app goes to the background it switches by itself, unless that would
// cost the user something (see maySwitch); what they had set up is carried over.

type Listener = () => void
const listeners = new Set<Listener>()
let reg: ServiceWorkerRegistration | null = null
let updateReady = false
let applying = false
const OPEN_LOCK = 'charging-open'

function notify() {
  updateReady = true
  if (document.hidden) void switchUnseen()
  for (const fn of listeners) fn()
}

export function registerPWA() {
  if (!import.meta.env.PROD || !('serviceWorker' in navigator)) return
  const sw = navigator.serviceWorker
  let controlled = sw.controller != null
  // Held while this page is open, so another tab can tell (see maySwitch).
  void navigator.locks?.request(OPEN_LOCK, { mode: 'shared' }, () => new Promise(() => {})).catch(() => {})
  document.addEventListener('visibilitychange', () => {
    if (document.hidden && updateReady) void switchUnseen()
  })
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

// Text being entered, or a panel with fields: the user is in the middle of something.
const FIELDS = 'textarea, input:not([type=checkbox]):not([type=range])'
const inUse = () => [...document.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>(FIELDS)].some((el) => el.value !== '')

// Other open tabs would lose the files of their version.
async function maySwitch(): Promise<boolean> {
  if (inUse() || !navigator.locks) return false
  const { held = [] } = await navigator.locks.query()
  return held.filter((l) => l.name === OPEN_LOCK).length <= 1
}

async function switchUnseen() {
  if (applying || !(await maySwitch().catch(() => false)) || !document.hidden) return
  applyUpdate(true)
}

// What the page wants back after the reload; only read by the next load.
const RESUME_KEY = 'charging.resume'
let resumeState: () => unknown = () => null

export function setResumeState(fn: () => unknown) {
  resumeState = fn
}

export function takeResumeState<T>(): T | null {
  try {
    const raw = sessionStorage.getItem(RESUME_KEY)
    sessionStorage.removeItem(RESUME_KEY)
    const saved = raw ? (JSON.parse(raw) as { at: number; path: string; state: T }) : null
    return saved && saved.path === window.location.pathname && Date.now() - saved.at < 86400_000 ? saved.state : null
  } catch {
    return null
  }
}

/** Reload into the newest version available; `resume` keeps what the user set up. */
export function applyUpdate(resume = false) {
  if (resume) {
    try {
      sessionStorage.setItem(RESUME_KEY, JSON.stringify({ at: Date.now(), path: window.location.pathname, state: resumeState() }))
    } catch {
      /* no storage: the page starts from its address */
    }
  }
  if (!reg?.waiting) {
    window.location.reload()
    return
  }
  applying = true
  reg.waiting.postMessage({ type: 'SKIP_WAITING' })
  setTimeout(() => window.location.reload(), 3000) // in case controllerchange never comes
}
