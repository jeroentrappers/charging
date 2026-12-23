import { Component, type ReactNode } from 'react'
import i18n from './i18n'
import { applyUpdate } from './pwa'

const KEY = 'charging.chunkReload'
const RETRY_AFTER_MS = 5 * 60_000

// A lazily loaded chunk that is gone (replaced by a deploy) or unreachable.
function isChunkError(e: unknown): boolean {
  return /dynamically imported module|module script failed|unable to preload/i.test(String((e as Error)?.message ?? e))
}

// Allows one automatic reload per five minutes. Without working sessionStorage
// it allows none, since a loop could not be detected.
function mayReload(): boolean {
  try {
    if (Date.now() - Number(sessionStorage.getItem(KEY) ?? 0) < RETRY_AFTER_MS) return false
    sessionStorage.setItem(KEY, String(Date.now()))
    return sessionStorage.getItem(KEY) != null
  } catch {
    return false
  }
}

interface Props {
  children: ReactNode
  fallback?: ReactNode // for an optional part of a page: show this, never reload
}

export class ErrorBoundary extends Component<Props, { failed: boolean }> {
  state = { failed: false }

  static getDerivedStateFromError() {
    return { failed: true }
  }

  componentDidCatch(e: unknown) {
    if (this.props.fallback === undefined && isChunkError(e) && navigator.onLine && mayReload()) applyUpdate()
  }

  render() {
    if (!this.state.failed) return this.props.children
    if (this.props.fallback !== undefined) return this.props.fallback
    return (
      <div className="app-error" role="alert">
        <p>{i18n.t('app.error')}</p>
        <button className="btn primary" onClick={() => applyUpdate()}>{i18n.t('app.reload')}</button>
      </div>
    )
  }
}
