// Client-side pricing — a faithful port of internal/pricing (Go). The server
// returns the nearest candidates with their structured tariff; we compute the
// per-car, time-of-day price + detour and rank here, so changing the car /
// charging profile / detour re-ranks instantly with no network round-trip.
//
// KEEP IN SYNC with internal/pricing/pricing.go + profiles.go (the canonical
// implementation): evaluate (tariff.ts)/customPrice/detour must match the server's
// /chargers/cheapest. (Two deliberate client-only refinements the server
// doesn't apply: membership/MSP pricing below, and the car's AC/DC max-power cap
// in customPrice — the server only gets usable_kWh + consumption, not max powers.)
import { fxRatesCached } from './api'
import type { Charger } from './api'
import type { Settings } from './settings'
import { evaluate, type TariffStruct } from './tariff'
import { MSPS, flatSessionPrice, markupSessionPrice } from './msps'

const EFF_AC = 0.89
const EFF_DC = 0.94
const DC_TAPER = 0.73

// customPrice mirrors pricing.CustomPriceAt: a user-defined session (energy +
// optional power cap). powerKW <= 0 means "as fast as the charger allows".
// carMaxKW (>0) caps the real power the car can draw for this current type —
// e.g. an ID. Buzz tops out ~185 kW DC / 11 kW AC, so a 350 kW charger doesn't
// make its session any faster (a client-only refinement; see the sync note).
function customPrice(t: TariffStruct, chargerPowerKW: number, current: string, batteryKWh: number, powerKW: number, carMaxKW: number, at: Date): number | null {
  if (batteryKWh <= 0 || chargerPowerKW <= 0) return null
  let power = chargerPowerKW
  if (powerKW > 0) {
    if (chargerPowerKW < powerKW - 0.5) return null // charger can't deliver the requested speed
    power = powerKW
  }
  if (carMaxKW > 0 && power > carMaxKW) power = carMaxKW // the car can't draw more than this
  const metered = batteryKWh / (current === 'DC' ? EFF_DC : EFF_AC)
  const avg = current === 'DC' ? power * DC_TAPER : power
  return evaluate(t, { kWh: metered, power, avgPower: avg, at })
}

function detourCost(distanceM: number, settings: Settings): number {
  if (!settings.detour.enabled) return 0
  const rtKm = (2 * distanceM) / 1000
  const energy = (settings.car.consumptionKWh100 * rtKm) / 100 * settings.detour.refPrice
  const time = (rtKm / 50) * settings.detour.eurPerHour
  return energy + time
}

// toEUR converts a price computed from a charger's own tariff into euros, so a
// zloty charger can be compared with a euro one. Rates are units per euro (the
// ECB's convention), so we divide. Returns null when the currency is unknown or
// rates have not loaded: the charger then ranks as unpriced rather than being
// compared at a made-up parity — the same rule the server applies to the stored
// comparable price.
function toEUR(price: number | null, currency: string | undefined): number | null {
  if (price == null) return null
  const code = (currency || 'EUR').toUpperCase()
  if (code === 'EUR') return price
  const rate = fxRatesCached()?.rates?.[code]
  return rate && rate > 0 ? price / rate : null
}

// rankChargers prices each candidate for the user's car + charging profile at
// `now`, adds the detour, and returns the cheapest `limit` by weighted cost
// (avoid-flagged sink to the bottom; unpriceable last). It writes the computed
// price into session_price_eur and detour_eur so the existing UI renders it.
export function rankChargers(chargers: Charger[], settings: Settings, now: Date, limit = 50): Charger[] {
  const memberships = (settings.memberships ?? []).map((id) => MSPS.find((m) => m.id === id)).filter(Boolean)
  const ranked = chargers.map((c) => {
    const carMaxKW = (c.current_type === 'DC' ? settings.car.maxDcKw : settings.car.maxAcKw) ?? 0
    const adhoc = c.price_components
      ? customPrice(c.price_components, c.power_kw, c.current_type, settings.charge.kWh, settings.charge.powerKW ?? 0, carMaxKW, now)
      : null
    // "Show my real card price": when the user has selected card(s), the price is
    // what THEY would pay with their cheapest selected card — a flat card's
    // blended rate, or a markup card's station-real ad-hoc price + its fee
    // (computed on the fly, not a guess). Bare ad-hoc is the fallback only when no
    // selected card prices this station. A card only prices a charger we actually
    // have a tariff for — we never fabricate a price for location-only chargers
    // (e.g. the DE/FR registries), which would flatten the ranking.
    let price = adhoc
    let via: string | undefined
    let estimated = false
    if (c.price_components && memberships.length > 0) {
      let best: number | null = null
      let bestVia: string | undefined
      let bestEst = false
      for (const mspOrNull of memberships) {
        const m = mspOrNull!
        let mp: number | null = null
        let est = false
        if (m.kind === 'markup') {
          if (adhoc == null) continue // a markup needs the station's real price
          mp = markupSessionPrice(m, adhoc, c.current_type, settings.charge.kWh)
        } else {
          mp = flatSessionPrice(m, c.current_type, settings.charge.kWh)
          est = true
        }
        if (mp != null && (best == null || mp < best)) {
          best = mp
          bestVia = m.name
          bestEst = est
        }
      }
      if (best != null) {
        price = best
        via = bestVia
        estimated = bestEst
      }
    }
    // Everything above is computed in the charger's OWN currency (its published
    // tariff); normalise to euros before the detour is added and the ranking
    // compares chargers with each other.
    price = toEUR(price, c.currency)
    const det = price != null ? detourCost(c.distance_m, settings) : 0
    const weighted = price == null ? null : price + det
    return {
      ...c,
      session_price_eur: price,
      price_via: via,
      price_estimated: estimated || undefined,
      detour_eur: det > 0 ? det : undefined,
      _weighted: weighted,
    }
  })
  ranked.sort((a, b) => {
    if (!!a.avoid !== !!b.avoid) return a.avoid ? 1 : -1
    const wa = a._weighted, wb = b._weighted
    if ((wa == null) !== (wb == null)) return wa == null ? 1 : -1
    if (wa != null && wb != null && wa !== wb) return wa - wb
    return a.distance_m - b.distance_m
  })
  return ranked.slice(0, limit).map(({ _weighted, ...c }) => c)
}
