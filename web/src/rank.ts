// Order of the result list. No runtime imports, so the tests can run it in Node.
//
// A price of exactly zero does not compete on price: operators also publish it
// when they have not filled in a price. Those chargers come after the others and
// are listed apart. Mirrors store.PriceTier (Go).
export interface Ranked {
  avoid?: boolean
  distance_m: number
  session_price_eur?: number | null
  _weighted: number | null // price + detour
}

export const isFree = (c: { session_price_eur?: number | null }): boolean => c.session_price_eur === 0

function compare(a: Ranked, b: Ranked): number {
  if (!!a.avoid !== !!b.avoid) return a.avoid ? 1 : -1
  const wa = a._weighted
  const wb = b._weighted
  if ((wa == null) !== (wb == null)) return wa == null ? 1 : -1
  if (wa != null && wb != null && wa !== wb) return wa - wb
  return a.distance_m - b.distance_m
}

/** The best `limit` chargers, then the nearest `freeLimit` published as free. */
export function rank<T extends Ranked>(list: T[], limit: number, freeLimit: number): T[] {
  const sorted = [...list].sort(compare)
  return [...sorted.filter((c) => !isFree(c)).slice(0, limit), ...sorted.filter(isFree).slice(0, freeLimit)]
}
