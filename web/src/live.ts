// Live availability over a websocket (server: internal/live). The page tells the
// feed which chargers it shows; the server pushes changes to their availability
// (including going stale) within a few seconds. One shared connection per tab.
//
// The connection is closed while the tab is hidden and reopened when it is shown
// again. On (re)connect the watch list is re-sent and the server answers with
// the current state of those chargers, so the page catches up without a refetch.
import { API_BASE } from './api'
import type { LiveUpdate } from './cluster'

/** The server's cap on watched ids per connection (internal/live MaxWatch). */
export const MAX_WATCH = 1000

type Listener = (updates: LiveUpdate[]) => void

function liveURL(): string {
  const u = new URL(API_BASE + '/live', window.location.href)
  u.protocol = u.protocol === 'https:' ? 'wss:' : 'ws:'
  return u.toString()
}

class LiveFeed {
  private ws: WebSocket | null = null
  private ids: number[] = []
  private listeners = new Set<Listener>()
  private retries = 0
  private retryTimer: ReturnType<typeof setTimeout> | null = null

  constructor() {
    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', () => {
        if (document.hidden) this.close()
        else this.ensure()
      })
      // Back online: don't sit out the retry delay.
      window.addEventListener('online', () => {
        this.close()
        this.retries = 0
        this.ensure()
      })
    }
  }

  /** Replace the set of watched chargers (an empty list closes the feed). */
  watch(ids: number[]) {
    this.ids = ids
    if (ids.length === 0) {
      this.close()
      return
    }
    this.ensure()
    this.send()
  }

  /** Receive updates; returns an unsubscribe function. */
  subscribe(fn: Listener): () => void {
    this.listeners.add(fn)
    return () => {
      this.listeners.delete(fn)
    }
  }

  private send() {
    if (this.ws?.readyState === WebSocket.OPEN) {
      this.ws.send(JSON.stringify({ type: 'watch', ids: this.ids }))
    }
  }

  private ensure() {
    if (this.ws || this.retryTimer || this.ids.length === 0) return
    if (typeof document !== 'undefined' && document.hidden) return
    if (typeof WebSocket === 'undefined') return
    let ws: WebSocket
    try {
      ws = new WebSocket(liveURL())
    } catch {
      this.scheduleRetry()
      return
    }
    this.ws = ws
    ws.onopen = () => {
      this.retries = 0
      this.send()
    }
    ws.onmessage = (ev) => {
      try {
        const msg = JSON.parse(ev.data as string)
        if (msg?.type === 'status' && Array.isArray(msg.updates) && msg.updates.length > 0) {
          for (const fn of this.listeners) fn(msg.updates as LiveUpdate[])
        }
      } catch {
        /* ignore malformed frames */
      }
    }
    ws.onclose = () => {
      if (this.ws === ws) {
        this.ws = null
        this.scheduleRetry()
      }
    }
  }

  private scheduleRetry() {
    if (this.retryTimer || this.ids.length === 0) return
    // 1s, 2s, 4s … capped at 30s, with jitter so a server restart doesn't get
    // every tab back at the same instant.
    const delay = Math.min(30000, 1000 * 2 ** this.retries) * (0.75 + Math.random() / 2)
    this.retries++
    this.retryTimer = setTimeout(() => {
      this.retryTimer = null
      this.ensure()
    }, delay)
  }

  private close() {
    if (this.retryTimer) {
      clearTimeout(this.retryTimer)
      this.retryTimer = null
    }
    const ws = this.ws
    this.ws = null
    ws?.close()
  }
}

export const liveFeed = new LiveFeed()
