import { lazy, Suspense, useEffect, useState } from 'react'
import { fetchAnalytics, fetchAnomalies, fetchNginxReport, type AnalyticsSummary, type AnomalyReport } from './api'

const PriceChart = lazy(() => import('./PriceChart'))

const TOKEN_KEY = 'charging.admin'

// The token lives in sessionStorage, so it goes away with the tab. Earlier
// versions kept it in localStorage: take it over once and remove it there.
function storedToken(): string {
  const old = localStorage.getItem(TOKEN_KEY)
  if (old) {
    sessionStorage.setItem(TOKEN_KEY, old)
    localStorage.removeItem(TOKEN_KEY)
  }
  return sessionStorage.getItem(TOKEN_KEY) || ''
}
const WINDOWS = [1, 7, 30, 90]

// AdminAnalyticsPage renders the first-party analytics rollup. Admin-only: it
// prompts for the ADMIN_TOKEN (kept for the tab's session) and calls /admin/analytics
// with it. Not linked from the nav — reached directly at /admin.
export function AdminAnalyticsPage() {
  const [token, setToken] = useState(storedToken)
  const [input, setInput] = useState('')
  const [view, setView] = useState<'overview' | 'traffic' | 'data'>('overview')
  const [days, setDays] = useState(7)
  const [data, setData] = useState<AnalyticsSummary | null>(null)
  const [report, setReport] = useState<string | null>(null)
  const [anomalies, setAnomalies] = useState<AnomalyReport | null>(null)
  const [err, setErr] = useState<string | null>(null)
  const [loading, setLoading] = useState(false)

  function onAuthError(e: Error, what: string) {
    if (String(e.message).includes('401')) {
      sessionStorage.removeItem(TOKEN_KEY)
      setToken('')
      setErr('Invalid or expired admin token.')
    } else {
      setErr(`Could not load ${what}.`)
    }
  }

  useEffect(() => {
    if (!token || view !== 'overview') return
    setLoading(true)
    setErr(null)
    fetchAnalytics(token, days)
      .then((d) => setData(d))
      .catch((e: Error) => onAuthError(e, 'analytics'))
      .finally(() => setLoading(false))
  }, [token, days, view])

  useEffect(() => {
    if (!token || view !== 'traffic' || report !== null) return
    setLoading(true)
    setErr(null)
    fetchNginxReport(token)
      .then((html) => setReport(html))
      .catch((e: Error) => onAuthError(e, 'traffic report'))
      .finally(() => setLoading(false))
  }, [token, view, report])

  useEffect(() => {
    if (!token || view !== 'data') return
    setLoading(true)
    setErr(null)
    fetchAnomalies(token)
      .then((r) => setAnomalies(r))
      .catch((e: Error) => onAuthError(e, 'data check'))
      .finally(() => setLoading(false))
  }, [token, view])

  function saveToken(e: React.FormEvent) {
    e.preventDefault()
    const t = input.trim()
    if (!t) return
    sessionStorage.setItem(TOKEN_KEY, t)
    setToken(t)
    setInput('')
  }

  if (!token) {
    return (
      <div className="admin-page">
        <h1>Analytics</h1>
        <form onSubmit={saveToken} className="admin-login">
          <label>Admin token</label>
          <input type="password" value={input} onChange={(e) => setInput(e.target.value)} placeholder="ADMIN_TOKEN" autoFocus />
          <button type="submit">Open</button>
        </form>
        {err && <p className="warn-note">{err}</p>}
      </div>
    )
  }

  const chart = (data?.events_per_day ?? []).map((d) => ({ day: d.day.slice(5), count: d.count }))

  return (
    <div className="admin-page">
      <div className="admin-head">
        <div className="admin-controls">
          <button className={view === 'overview' ? 'active' : ''} onClick={() => setView('overview')}>Overview</button>
          <button className={view === 'traffic' ? 'active' : ''} onClick={() => setView('traffic')}>Traffic</button>
          <button className={view === 'data' ? 'active' : ''} onClick={() => setView('data')}>Data check</button>
        </div>
        <div className="admin-controls">
          {view === 'overview' &&
            WINDOWS.map((w) => (
              <button key={w} className={w === days ? 'active' : ''} onClick={() => setDays(w)}>{w}d</button>
            ))}
          <button
            className="link"
            onClick={() => {
              sessionStorage.removeItem(TOKEN_KEY)
              setToken('')
            }}
          >
            sign out
          </button>
        </div>
      </div>

      {err && <p className="warn-note">{err}</p>}
      {loading && ((view === 'overview' && !data) || (view === 'traffic' && report === null) || (view === 'data' && !anomalies)) && (
        <div className="state"><div className="spinner" />loading…</div>
      )}

      {/* The report is built from request logs, which anyone can write to. No
          allow-same-origin: its scripts must not reach this page or the token. */}
      {view === 'traffic' && report !== null && (
        <iframe title="nginx traffic" className="admin-traffic" srcDoc={report} sandbox="allow-scripts" />
      )}

      {view === 'data' && anomalies && <DataCheck report={anomalies} />}

      {view === 'overview' && data && (
        <>
          <div className="stat-tiles">
            <Tile label="Events" value={data.events} />
            <Tile label="Unique visitors" value={data.unique_visitors} />
            <Tile label="Feed consumers" value={data.feed_consumers} />
          </div>

          {chart.length > 0 && (
            <div className="admin-chart">
              <Suspense fallback={null}>
                <PriceChart data={chart} x="day" y="count" height={200} allowDecimals={false} />
              </Suspense>
            </div>
          )}

          <div className="admin-tables">
            <CountTable title="Top events" rows={data.top_events} />
            <CountTable title="Top endpoints" rows={data.top_endpoints} />
            <CountTable title="Feed downloads by format" rows={data.downloads_by_format} />
          </div>
        </>
      )}
    </div>
  )
}

const KINDS: Record<string, string> = {
  no_energy_price: 'kWh price missing (not ranked)',
  energy_price_too_low: 'kWh price under 2 cents (not ranked)',
  copied_time_fee: 'Price copied into per-minute fee (fee ignored)',
  session_over_100: 'Session over €100, above 4 kW',
  free: 'Listed as free',
  wrong_power_or_type: 'AC with 50 kW or more, or a DC plug',
  shared_position: 'One position, 3 or more cities',
  price_flapping: '20 or more price changes in 7 days',
}

// DataCheck shows what the daily check found. New means first seen in the last 7
// days; problems from before the first check are never new.
function DataCheck({ report }: { report: AnomalyReport }) {
  if (!report.checked_at) return <p className="muted">The data check has not run yet.</p>
  return (
    <>
      <p className="muted">Last checked {new Date(report.checked_at).toLocaleString()}. New: first seen in the last 7 days.</p>
      <div className="admin-table">
        <table className="matrix">
          <thead><tr><th>Problem</th><th className="num">Chargers</th><th className="num">New</th></tr></thead>
          <tbody>
            {report.kinds.map((k) => (
              <tr key={k.kind}>
                <td>{KINDS[k.kind] ?? k.kind}</td>
                <td className="num">{k.total.toLocaleString()}</td>
                <td className="num">{k.new.toLocaleString()}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <div className="admin-table">
        <h3>By operator</h3>
        <table className="matrix">
          <thead><tr><th>Problem</th><th>Source</th><th>Operator</th><th>Example</th><th className="num">Chargers</th><th className="num">New</th></tr></thead>
          <tbody>
            {report.groups.map((g) => (
              <tr key={`${g.kind}/${g.cpo_id}/${g.operator}`}>
                <td>{KINDS[g.kind] ?? g.kind}</td>
                <td>{g.cpo_id}</td>
                <td>{g.operator}</td>
                <td>{g.example}</td>
                <td className="num">{g.total.toLocaleString()}</td>
                <td className="num">{g.new.toLocaleString()}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </>
  )
}

function Tile({ label, value }: { label: string; value: number }) {
  return (
    <div className="stat-tile">
      <div className="stat-value">{value.toLocaleString()}</div>
      <div className="stat-label">{label}</div>
    </div>
  )
}

function CountTable({ title, rows }: { title: string; rows: { key: string; count: number }[] }) {
  return (
    <div className="admin-table">
      <h3>{title}</h3>
      {rows.length === 0 ? (
        <p className="muted">no data</p>
      ) : (
        <table className="matrix">
          <tbody>
            {rows.map((r) => (
              <tr key={r.key}>
                <td>{r.key}</td>
                <td className="num">{r.count.toLocaleString()}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </div>
  )
}
