// The tariff evaluator: what a charging session costs under a structured OCPI
// tariff. A port of internal/pricing/pricing.go, which is the reference;
// internal/pricing/testdata/vectors.json pins both (`npm test`). This module has
// no imports, so the tests can run it directly in Node.

export interface TariffComponent {
  type: string // ENERGY | FLAT | TIME | PARKING_TIME | CONGESTION_TIME (Tesla)
  price: number
  step_size: number
  after_minutes?: number // TIME: free until this far into the session
}
export interface TariffRestrictions {
  start_time?: string
  end_time?: string
  start_date?: string
  end_date?: string
  min_kwh?: number
  max_kwh?: number
  min_power?: number
  max_power?: number
  min_duration?: number // seconds
  max_duration?: number // seconds
  day_of_week?: string[]
  reservation?: string // prices reserving the charger, never a charging session
  // Tesla extensions (not OCPI 2.2.1) scoping its CONGESTION_TIME fee
  min_vehicle_soc?: number
  min_congestion_threshold?: number
}
export interface TariffElement {
  price_components: TariffComponent[]
  restrictions?: TariffRestrictions
}
export interface TariffStruct {
  ocpi_id?: string
  currency: string
  elements: TariffElement[]
  issue?: string // what is wrong with the published tariff (internal/pricing/issue.go)
}

/** Part of the price is missing or wrong, so no session can be priced. */
export function incomplete(t: TariffStruct | null | undefined): boolean {
  return t?.issue === 'no_energy_price' || t?.issue === 'energy_price_too_low'
}

export interface Session {
  kWh: number
  power: number // kW, for power restrictions
  avgPower: number // kW, for the duration; 0 = use power
  at: Date // start of the session, in local time
}

function duration(s: Session): number {
  const p = s.avgPower > 0 ? s.avgPower : s.power
  return p > 0 ? s.kWh / p : 0
}

function parseHM(s: string | undefined, def: number): number {
  const m = /^\s*(\d+)\s*:\s*(\d+)\s*$/.exec(s ?? '')
  return m && s!.length >= 4 ? Number(m[1]) * 60 + Number(m[2]) : def
}

function withinTimeOfDay(start: string | undefined, end: string | undefined, at: Date): boolean {
  if (!start && !end) return true
  const cur = at.getHours() * 60 + at.getMinutes()
  const s = parseHM(start, 0)
  const e = parseHM(end, 24 * 60)
  return e <= s ? cur >= s || cur < e : cur >= s && cur < e // overnight if e<=s
}

function localDay(d: Date): string {
  const p = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}`
}

// The YYYY-MM-DD part of a bound, or null when it is empty or not a real date.
function dateOnly(s: string | undefined): string | null {
  const day = (s ?? '').slice(0, 10)
  if (!/^\d{4}-\d{2}-\d{2}$/.test(day)) return null
  const d = new Date(day + 'T00:00:00Z')
  return !Number.isNaN(d.getTime()) && d.toISOString().slice(0, 10) === day ? day : null
}

// [start, end): OCPI's end_date is exclusive.
function withinDates(r: TariffRestrictions, day: string): boolean {
  const s = dateOnly(r.start_date)
  const e = dateOnly(r.end_date)
  return !(s && day < s) && !(e && day >= e)
}

const DAYS = ['SUNDAY', 'MONDAY', 'TUESDAY', 'WEDNESDAY', 'THURSDAY', 'FRIDAY', 'SATURDAY']

// Every restriction except the duration bounds, which depend on the dimension
// being priced. day '' ignores the date restrictions.
function matches(r: TariffRestrictions | undefined, s: Session, day: string): boolean {
  if (!r) return true
  if (r.reservation) return false
  if (day && !withinDates(r, day)) return false
  if (r.day_of_week?.length && !r.day_of_week.some((d) => d.trim().toUpperCase() === DAYS[s.at.getDay()])) return false
  if (!withinTimeOfDay(r.start_time, r.end_time, s.at)) return false
  if (r.min_kwh != null && s.kWh < r.min_kwh) return false
  if (r.max_kwh != null && s.kWh > r.max_kwh) return false
  if (r.min_power != null && s.power < r.min_power) return false
  if (r.max_power != null && s.power > r.max_power) return false
  return true
}

// First matching element carrying the dimension. [from, to] (seconds) must lie
// within the element's duration bounds; ENERGY and FLAT pass the session length
// for both.
function firstComponent(t: TariffStruct, s: Session, day: string, dim: string, from: number, to: number): TariffComponent | null {
  for (const el of t.elements ?? []) {
    const r = el.restrictions
    if (!matches(r, s, day)) continue
    if (r?.min_duration != null && from < r.min_duration) continue
    if (r?.max_duration != null && to > r.max_duration) continue
    for (const pc of el.price_components) if (pc.type === dim) return pc
  }
  return null
}

// TIME is billed piecewise: the session is split at every duration bound inside
// it, and each part takes the first element that applies there.
function timeCost(t: TariffStruct, s: Session, secs: number, day: string): number | null {
  const cuts = new Set([0, secs])
  for (const el of t.elements ?? []) {
    for (const d of [el.restrictions?.min_duration, el.restrictions?.max_duration]) {
      if (d != null && d > 0 && d < secs) cuts.add(d)
    }
  }
  const bounds = [...cuts].sort((a, b) => a - b)
  if (bounds.length === 1) return null // no duration known: the time price is unknown, not free
  let total: number | null = null
  for (let i = 1; i < bounds.length; i++) {
    const [from, to] = [bounds[i - 1], bounds[i]]
    const pc = firstComponent(t, s, day, 'TIME', from, to)
    if (!pc) continue
    const billable = to - Math.max(from, (pc.after_minutes ?? 0) * 60)
    total = (total ?? 0) + (billable > 0 ? (pc.price * billable) / 3600 : 0)
  }
  return total
}

function evaluateOn(t: TariffStruct, s: Session, day: string): number | null {
  const secs = duration(s) * 3600
  const energy = firstComponent(t, s, day, 'ENERGY', secs, secs)
  const flat = firstComponent(t, s, day, 'FLAT', secs, secs)
  const time = timeCost(t, s, secs, day)
  if (!energy && !flat && time == null) return null
  return (energy ? energy.price * s.kWh : 0) + (flat ? flat.price : 0) + (time ?? 0)
}

/** Cost of a session in the tariff's currency; null when nothing applies. */
export function evaluate(t: TariffStruct, s: Session): number | null {
  if (incomplete(t)) return null
  // Dates that leave nothing applicable are taken to be out of date: the
  // operator still publishes the tariff.
  return evaluateOn(t, s, localDay(s.at)) ?? evaluateOn(t, s, '')
}
