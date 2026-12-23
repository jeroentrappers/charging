import { lazy, Suspense, useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import type { TFunction } from 'i18next'
import { api, type Charger, type LiveStatus, type PricePoint, type ReportAgg, type ReportValue, type TariffComponent, type TariffElement, type TariffRestrictions } from './api'
import { incomplete } from './tariff'
import { AvailBadge, availOf, ago, eur, money, plugLabel, priceOf, sourceConfidence, REPORT_TYPES } from './ui'
import { ErrorBoundary } from './ErrorBoundary'

const PriceChart = lazy(() => import('./PriceChart'))

// Human text for a report's typed value (site hours / observed kW / €/kWh).
function reportValueText(a: ReportAgg, t: TFunction): string {
  const v = a.value
  if (!v) return ''
  if (a.type === 'site_hours' && (v.close || v.open)) return t('report.hoursVal', { close: v.close ?? '—', open: v.open || '—' })
  if (a.type === 'slower_than_rated' && v.kw) return t('report.kwVal', { kw: v.kw })
  if (a.type === 'price_incorrect' && v.price != null) return `€${v.price}/kWh`
  return ''
}

function isIdle(type: string): boolean {
  return type === 'PARKING_TIME'
}
// Tesla's congestion fee: per minute, only above a battery level on a busy site.
function isCongestion(type: string): boolean {
  return type === 'CONGESTION_TIME'
}
// An element that only carries the congestion fee says nothing about the
// charging price at a given hour, so the timeline skips it.
function congestionOnly(el: TariffElement): boolean {
  return el.price_components.length > 0 && el.price_components.every((c) => isCongestion(c.type))
}
function mins(seconds: number): number {
  return Math.round(seconds / 60)
}
// OCPI prices TIME/PARKING_TIME per hour; drivers think in €/min, so show both.
// The tariff's own currency is used: not every register publishes euros.
function valueText(c: TariffComponent, t: TFunction, cur?: string): string {
  switch (c.type) {
    case 'ENERGY': return `${money(c.price, cur)} ${t('unit.kwh')}`
    case 'FLAT': return `${money(c.price, cur)} ${t('unit.session')}`
    case 'TIME':
    case 'PARKING_TIME':
    case 'CONGESTION_TIME': {
      const perMin = c.price > 0 ? ` (${money(c.price / 60, cur)}${t('unit.min')})` : ''
      return `${money(c.price, cur)} ${t('unit.hour')}${perMin}`
    }
    default: return money(c.price, cur)
  }
}
function restrictionText(r: TariffRestrictions | undefined, t: TFunction): string {
  if (!r) return ''
  const parts: string[] = []
  if (r.start_time || r.end_time) parts.push(`${r.start_time ?? '00:00'}–${r.end_time ?? '24:00'}`)
  if (r.day_of_week?.length) parts.push(r.day_of_week.map((d) => d.slice(0, 3).toLowerCase()).join(', '))
  if (r.min_duration != null) parts.push(t('restr.afterMin', { n: mins(r.min_duration) }))
  if (r.max_duration != null) parts.push(t('restr.uptoMin', { n: mins(r.max_duration) }))
  if (r.min_power != null || r.max_power != null) {
    parts.push(r.min_power != null && r.max_power != null ? t('restr.powerRange', { min: r.min_power, max: r.max_power })
      : r.min_power != null ? t('restr.minPower', { n: r.min_power }) : t('restr.maxPower', { n: r.max_power }))
  }
  if (r.min_kwh != null || r.max_kwh != null) {
    parts.push(r.min_kwh != null && r.max_kwh != null ? t('restr.kwhRange', { min: r.min_kwh, max: r.max_kwh })
      : r.min_kwh != null ? t('restr.fromKwh', { n: r.min_kwh }) : t('restr.uptoKwh', { n: r.max_kwh }))
  }
  if (r.min_vehicle_soc != null) parts.push(t('restr.fromSoc', { n: r.min_vehicle_soc }))
  if (r.min_congestion_threshold != null) parts.push(t('restr.busyFrom', { n: r.min_congestion_threshold }))
  return parts.join(' · ')
}

// ---- time-of-day timeline ----
// Many tariffs charge a per-hour "connection" fee only during the day (free at
// night). A 24h bar makes that instantly readable.

function parseHour(s?: string): number | null {
  if (!s) return null
  const m = /^(\d{1,2}):(\d{2})$/.exec(s)
  return m ? Number(m[1]) + Number(m[2]) / 60 : null
}
function elemWindow(el: TariffElement): { start: number; end: number } | null {
  const r = el.restrictions
  if (!r || (!r.start_time && !r.end_time)) return null
  return { start: parseHour(r.start_time) ?? 0, end: parseHour(r.end_time) ?? 24 }
}
function inWindow(w: { start: number; end: number }, h: number): boolean {
  if (w.start === w.end) return true
  return w.start < w.end ? h >= w.start && h < w.end : h >= w.start || h < w.end
}
// First matching element for a given hour (a window-less element matches always).
function applicableAt(elements: TariffElement[], h: number): number {
  for (let i = 0; i < elements.length; i++) {
    const w = elemWindow(elements[i])
    if (!w || inWindow(w, h)) return i
  }
  const fallback = elements.findIndex((e) => !elemWindow(e))
  return fallback < 0 ? 0 : fallback
}
function compPrice(el: TariffElement, type: string): number {
  return el.price_components.find((c) => c.type === type)?.price ?? 0
}
// uniqueComponents drops exact-duplicate (type, price) lines. Some sources
// (EnergyVision) repeat the same price under several priceGroupIndex values, so
// a tariff can carry the same line more than once; the ingest parser dedupes new
// data, this guards the display for any legacy/edge rows.
function uniqueComponents<T extends { type: string; price: number }>(comps: T[]): T[] {
  const seen = new Set<string>()
  return comps.filter((c) => {
    const k = c.type + '|' + c.price
    if (seen.has(k)) return false
    seen.add(k)
    return true
  })
}
function hasTimeWindows(elements: TariffElement[]): boolean {
  return elements.some((e) => elemWindow(e) != null)
}
function hh(h: number): string {
  return String(Math.floor(h)).padStart(2, '0') + ':' + String(Math.round((h % 1) * 60)).padStart(2, '0')
}

function TariffTimeline({ elements: all, t }: { elements: TariffElement[]; t: TFunction }) {
  const elements = all.filter((el) => !congestionOnly(el))
  const slots = Array.from({ length: 24 }, (_, h) => applicableAt(elements, h))
  const segs: { from: number; to: number; el: number }[] = []
  for (let h = 0; h < 24; h++) {
    if (h === 0 || slots[h] !== slots[h - 1]) segs.push({ from: h, to: h + 1, el: slots[h] })
    else segs[segs.length - 1].to = h + 1
  }
  return (
    <div className="timeline">
      <div className="timeline-bar">
        {segs.map((s, i) => {
          const el = elements[s.el]
          const paid = compPrice(el, 'TIME') > 0 || compPrice(el, 'PARKING_TIME') > 0
          const fee = compPrice(el, 'TIME') || compPrice(el, 'PARKING_TIME')
          return (
            <div key={i} className={`tl-seg ${paid ? 'paid' : 'free'}`} style={{ flexGrow: s.to - s.from }}
              title={`${hh(s.from)}–${hh(s.to)}`}>
              <span className="tl-h">{hh(s.from)}</span>
              <span className="tl-rate">{paid ? `€${fee.toFixed(2)}${t('unit.hour')}` : t('detail.freeConn')}</span>
            </div>
          )
        })}
        <span className="tl-end">24:00</span>
      </div>
      <div className="tl-legend">
        <span><i className="tl-dot paid" /> {t('detail.payConnected')}</span>
        <span><i className="tl-dot free" /> {t('detail.freeConnected')}</span>
      </div>
    </div>
  )
}

// Navigation targets for the destination chooser. On mobile these universal
// links hand off to the installed app (Waze / Google Maps / Apple Maps — the
// "intent"); on the web they open the provider's site. Waze is listed first as
// most drivers reach for it.
function navOptions(lat: number, lon: number): { key: string; label: string; href: string }[] {
  const ua = typeof navigator !== 'undefined' ? navigator.userAgent : ''
  const isIOS = /iPad|iPhone|iPod/.test(ua)
  const dest = `${lat},${lon}`
  const opts = [
    { key: 'waze', label: 'Waze', href: `https://waze.com/ul?ll=${dest}&navigate=yes` },
    { key: 'google', label: 'Google Maps', href: `https://www.google.com/maps/dir/?api=1&destination=${dest}` },
  ]
  if (isIOS) opts.push({ key: 'apple', label: 'Apple Maps', href: `https://maps.apple.com/?daddr=${dest}` })
  opts.push({ key: 'osm', label: 'OpenStreetMap', href: `https://www.openstreetmap.org/directions?to=${dest}` })
  return opts
}

// A clear "when does this apply" header for a tariff element.
function whenLabel(el: TariffElement, hasWindows: boolean, t: TFunction): string {
  const txt = restrictionText(el.restrictions, t)
  if (txt) return `${t('detail.when')} ${txt}`
  return hasWindows ? t('detail.otherwise') : t('detail.allTimes')
}

export function ChargerDetail({ charger, onClose }: { charger: Charger; onClose: () => void }) {
  const { t } = useTranslation()
  const [history, setHistory] = useState<PricePoint[] | null>(null)
  const [live, setLive] = useState<LiveStatus | null>(null)
  const [liveLoading, setLiveLoading] = useState(false)
  const [reports, setReports] = useState<ReportAgg[]>(charger.reports ?? [])
  const [pending, setPending] = useState<string | null>(null) // value-type awaiting input
  const [inputVal, setInputVal] = useState('')
  const [sending, setSending] = useState(false)
  const [thanks, setThanks] = useState(false)
  const [feedbackOpen, setFeedbackOpen] = useState(false) // community section collapsed by default — it is bulky
  const [navOpen, setNavOpen] = useState(false) // navigate-app chooser

  useEffect(() => {
    let alive = true
    setHistory(null)
    api.priceHistory(charger.id).then((r) => alive && setHistory(r.history)).catch(() => alive && setHistory([]))
    return () => {
      alive = false
    }
  }, [charger.id])

  // Esc closes the drawer (standard fly-out behaviour).
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onClose()
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [onClose])

  // On open, ask for the freshest status. Only Monta chargers (with creds
  // configured) come back as a live reading; otherwise the stored badge stands.
  const liveSeq = useRef(0) // the latest request; answers to older ones are dropped
  function refreshLive() {
    const seq = ++liveSeq.current
    setLiveLoading(true)
    api
      .live(charger.id)
      .then((r) => seq === liveSeq.current && setLive(r))
      .catch(() => {})
      .finally(() => seq === liveSeq.current && setLiveLoading(false))
  }
  useEffect(() => {
    setLive(null)
    refreshLive()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [charger.id])

  // Community reports: seed from the list payload, then fetch the authoritative
  // active set.
  useEffect(() => {
    setReports(charger.reports ?? [])
    setPending(null)
    let alive = true
    api.reports(charger.id).then((r) => alive && setReports(r.reports)).catch(() => {})
    return () => {
      alive = false
    }
  }, [charger.id, charger.reports])

  function submitReport(type: string, value?: ReportValue) {
    setSending(true)
    api
      .addReport(charger.id, type, value)
      .then((r) => {
        setReports(r.reports)
        setThanks(true)
        setTimeout(() => setThanks(false), 2500)
      })
      .catch(() => {})
      .finally(() => {
        setSending(false)
        setPending(null)
        setInputVal('')
      })
  }

  function chooseType(rt: { key: string; value?: 'time' | 'kw' | 'price' }) {
    if (rt.value) {
      setPending(pending === rt.key ? null : rt.key)
      setInputVal('')
    } else {
      submitReport(rt.key)
    }
  }

  function confirmValue(rt: { key: string; value?: 'time' | 'kw' | 'price' }) {
    let value: ReportValue | undefined
    if (rt.value === 'time') value = inputVal ? { close: inputVal } : undefined
    else if (rt.value === 'kw') value = inputVal ? { kw: Number(inputVal) } : undefined
    else if (rt.value === 'price') value = inputVal ? { price: Number(inputVal) } : undefined
    submitReport(rt.key, value)
  }

  const chart = (history ?? [])
    .filter((h) => h.comparable_price_eur != null)
    .slice()
    .reverse()
    .map((h) => ({ t: h.observed_from.slice(0, 10), price: h.comparable_price_eur as number }))

  const matrix = Object.entries(charger.comparable_prices).sort(([a], [b]) => a.localeCompare(b))
  const current = (history ?? []).find((h) => h.observed_to == null) ?? (history ?? [])[0] ?? null
  const elements = current?.price_components?.elements ?? []
  // Components are shown in the currency they were published in (see money()).
  const tariffCurrency = current?.price_components?.currency || current?.currency
  const hasIdle = elements.some((el) => el.price_components.some((c) => isIdle(c.type) && c.price > 0))
  const hasCongestion = elements.some((el) => el.price_components.some((c) => isCongestion(c.type) && c.price > 0))

  return (
    <div className="overlay" onClick={onClose}>
      <div className="detail" role="dialog" aria-modal="true" onClick={(e) => e.stopPropagation()}>
        <div className="detail-head">
          <div>
            <h2>{charger.name || 'Charger'}</h2>
            <div className="muted">{charger.address || `${charger.cpo_id}`}</div>
          </div>
          <button className="btn" onClick={onClose}>{t('detail.close')}</button>
        </div>

        <div style={{ marginTop: 8 }}>
          <AvailBadge a={availOf(charger)} /> <span className="muted">· {t('detail.updated', { ago: ago(charger.status_updated_at, t) })}</span>
        </div>
        {live?.source === 'live' && (
          <div className="live-row" style={{ marginTop: 6 }}>
            <span className={`badge ${live.available ? 'free' : 'busy'}`}>● {t('detail.live')}: {t(live.available ? 'avail.free' : 'avail.busy')}</span>
            <span className="muted"> · {t('detail.updated', { ago: ago(live.checked_at, t) })}</span>
            <button className="btn" onClick={refreshLive} disabled={liveLoading} style={{ marginLeft: 8 }}>
              {liveLoading ? t('detail.checking') : t('detail.refresh')}
            </button>
          </div>
        )}

        <div className="kv">
          <div className="cell"><div className="k">{t('detail.priceThisSession')}</div><div className="v">{eur(priceOf(charger))}</div></div>
          {/* Not the user's session, so labelled as what it is. */}
          {priceOf(charger) == null && charger.comparable_price_eur != null && (
            <div className="cell"><div className="k">{t('detail.referencePrice')}</div><div className="v">{eur(charger.comparable_price_eur)}</div></div>
          )}
          <div className="cell"><div className="k">{t('detail.power')}</div><div className="v">{charger.power_kw} kW {charger.current_type}</div></div>
          <div className="cell"><div className="k">{t('detail.plug')}</div><div className="v">{plugLabel(charger.plug_type)}</div></div>
          <div className="cell"><div className="k">{t('detail.distance')}</div><div className="v">{Math.round(charger.distance_m)} m</div></div>
        </div>

        {priceOf(charger) === 0 && <p className="warn-note">{t('detail.freeClaimed')}</p>}
        {incomplete(charger.price_components) && <p className="warn-note">{t('detail.priceIncomplete')}</p>}

        {/* Where the price came from + how fresh — so users can judge trust. */}
        {charger.price_updated_at && (
          <p className="provenance">
            {t('detail.priceConfirmed', { ago: ago(charger.price_updated_at, t) })}
            {charger.source && <> · {t('detail.viaSource', { source: charger.source })}</>}
            {' '}
            <span className={`conf conf-${sourceConfidence(charger.source_type)}`}>
              {t(`confidence.${sourceConfidence(charger.source_type)}`)}
            </span>
          </p>
        )}

        {/* Community feedback — shown alongside operator data, never replacing it.
            Collapsed by default; it is bulky and secondary to the price/tariff. */}
        <button
          className="section-toggle"
          aria-expanded={feedbackOpen}
          onClick={() => setFeedbackOpen((o) => !o)}
        >
          {t('report.community')}{reports.length ? ` · ${reports.length}` : ''} {feedbackOpen ? '▾' : '▸'}
        </button>
        {feedbackOpen && (
          <>
            {reports.length > 0 ? (
              <ul className="reports">
                {reports.map((r) => (
                  <li key={r.type} className={r.flags ? 'rep flag' : 'rep'}>
                    <span className="rep-label">{t(`report.type.${r.type}`, r.type)}</span>
                    {reportValueText(r, t) && <span className="rep-val"> · {reportValueText(r, t)}</span>}
                    <span className="rep-meta"> · {t('report.byN', { count: r.count })} · {ago(r.last_at, t)}</span>
                  </li>
                ))}
              </ul>
            ) : (
              <p className="muted" style={{ fontSize: 13, margin: '0 0 6px' }}>{t('report.none')}</p>
            )}

            <div className="report-actions">
              <span className="seg-label">{t('report.add')}</span>
              <div className="report-chips">
                {REPORT_TYPES.map((rt) => (
                  <span key={rt.key} className="report-chip-wrap">
                    <button className={`chip ${pending === rt.key ? 'on' : ''}`} disabled={sending} onClick={() => chooseType(rt)}>
                      {t(`report.type.${rt.key}`, rt.key)}
                    </button>
                    {pending === rt.key && rt.value && (
                      <span className="report-input">
                        <input
                          autoFocus
                          type={rt.value === 'time' ? 'time' : 'number'}
                          inputMode={rt.value === 'time' ? undefined : 'decimal'}
                          placeholder={t(`report.ph.${rt.value}`)}
                          value={inputVal}
                          onChange={(e) => setInputVal(e.target.value)}
                        />
                        <button className="btn primary" disabled={sending} onClick={() => confirmValue(rt)}>{t('report.submit')}</button>
                      </span>
                    )}
                  </span>
                ))}
              </div>
              {thanks && <div className="report-thanks">✓ {t('report.thanks')}</div>}
            </div>
          </>
        )}

        {elements.length > 0 && (
          <>
            <h3 style={{ margin: '12px 0 6px' }}>{t('detail.howBuilt')}</h3>
            {hasTimeWindows(elements) && <TariffTimeline elements={elements} t={t} />}
            {elements.map((el, i) => (
              <div key={i} className="tariff-el">
                <div className="muted tariff-when">{whenLabel(el, hasTimeWindows(elements), t)}</div>
                <table className="matrix">
                  <tbody>
                    {uniqueComponents(el.price_components).map((c, j) => (
                      <tr key={j} className={(isIdle(c.type) || isCongestion(c.type)) && c.price > 0 ? 'warn' : ''}>
                        <td>{t(`comp.${c.type}`, c.type)}{c.after_minutes ? ` · ${t('restr.afterMin', { n: c.after_minutes })}` : ''}</td>
                        <td className="num">{valueText(c, t, tariffCurrency)}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            ))}
            {hasIdle && <p className="warn-note">⚠ {t('detail.idleWarning')}</p>}
            {hasCongestion && <p className="warn-note">⚠ {t('detail.congestionWarning')}</p>}
            <p className="caveat">{t('detail.combineNote')}</p>
          </>
        )}

        <h3 style={{ margin: '6px 0' }}>{t('detail.priceHistory')}</h3>
        {history == null ? (
          <div className="state"><div className="spinner" />{t('insights.loading')}</div>
        ) : chart.length < 2 ? (
          <div className="muted" style={{ fontSize: 13 }}>{t('detail.notEnoughHistory')}</div>
        ) : (
          <ErrorBoundary fallback={null}>
            <Suspense fallback={<div style={{ height: 180 }} />}>
              <PriceChart data={chart} x="t" y="price" height={180} type="stepAfter" yWidth={42} autoDomain format={eur} />
            </Suspense>
          </ErrorBoundary>
        )}

        {matrix.length > 0 && (
          <>
            <h3 style={{ margin: '12px 0 6px' }}>{t('detail.allSessions')}</h3>
            <table className="matrix">
              <tbody>
                {matrix.map(([k, v]) => (
                  <tr key={k}>
                    <td>{t(`session.label.${k}`, k)}</td>
                    <td className="num">{eur(v)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </>
        )}

        <p className="caveat">{t('detail.caveat')}</p>
        <div className="nav-block">
          <button className="btn primary" aria-expanded={navOpen} onClick={() => setNavOpen((o) => !o)}>
            {t('detail.navigate')} {navOpen ? '▾' : '▸'}
          </button>
          {navOpen && (
            <div className="nav-menu">
              {navOptions(charger.lat, charger.lon).map((o) => (
                <a key={o.key} className="nav-opt" href={o.href} target="_blank" rel="noreferrer">
                  {o.label}
                </a>
              ))}
            </div>
          )}
        </div>
      </div>
    </div>
  )
}
