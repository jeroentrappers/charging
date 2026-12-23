// Live availability applied to list rows. Co-located chargers are grouped by the
// server (internal/store/cluster.go); the same rules are used here to keep the
// group's counts right as its members change. No runtime imports, so the tests
// can run it directly in Node.
import type { Charger, ClusterMember } from './api'

export type LiveUpdate = Pick<Charger, 'id' | 'available_count' | 'status_updated_at' | 'availability_stale'>

export const isCluster = (c: Charger): boolean => (c.group_total ?? 0) > 1

function memberStatus(u: LiveUpdate): ClusterMember['status'] {
  if (u.availability_stale || u.status_updated_at == null) return 'unknown'
  return u.available_count > 0 ? 'free' : 'busy'
}

function patch(c: Charger, byId: Map<number, LiveUpdate>): Charger {
  const u = byId.get(c.id)
  if (!isCluster(c)) {
    if (
      !u ||
      (u.available_count === c.available_count &&
        u.availability_stale === c.availability_stale &&
        u.status_updated_at === c.status_updated_at)
    ) {
      return c
    }
    return { ...c, available_count: u.available_count, availability_stale: u.availability_stale, status_updated_at: u.status_updated_at }
  }
  let changed = false
  const members = (c.members ?? []).map((m) => {
    const mu = byId.get(m.id)
    const status = mu ? memberStatus(mu) : m.status
    if (status === m.status) return m
    changed = true
    return { ...m, status }
  })
  // The row's own freshness is that of its representative.
  const stale = u ? u.availability_stale : c.availability_stale
  const at = u ? u.status_updated_at : c.status_updated_at
  if (!changed && stale === c.availability_stale && at === c.status_updated_at) return c
  const free = members.filter((m) => m.status === 'free').length
  return {
    ...c,
    members,
    group_available: free,
    group_busy: members.filter((m) => m.status === 'busy').length,
    available_count: free,
    availability_stale: stale,
    status_updated_at: at,
  }
}

/** Patch rows with live updates; returns the same array if nothing changed. */
export function applyLive(list: Charger[], updates: LiveUpdate[]): Charger[] {
  const byId = new Map(updates.map((u) => [u.id, u]))
  let changed = false
  const next = list.map((c) => {
    const p = patch(c, byId)
    if (p !== c) changed = true
    return p
  })
  return changed ? next : list
}

/** Ids to watch for these rows: every row first, then members, up to max. */
export function watchIds(rows: Charger[], max: number): number[] {
  const ids = new Set(rows.map((c) => c.id))
  for (const c of rows) for (const m of c.members ?? []) ids.add(m.id)
  return [...ids].slice(0, max).sort((a, b) => a - b)
}

/** One charger of a cluster as a row of its own (shared location/power/price). */
export function memberView(rep: Charger, m: ClusterMember): Charger {
  return {
    ...rep,
    id: m.id,
    evse_uid: m.evse_uid,
    available_count: m.status === 'free' ? 1 : 0,
    availability_stale: m.status === 'unknown',
    status_updated_at: m.status === 'unknown' ? null : rep.status_updated_at,
    group_total: undefined,
    group_available: undefined,
    group_busy: undefined,
    members: undefined,
  }
}

/** Find a single charger by id, looking inside clusters. */
export function findCharger(rows: Charger[], id: number): Charger | null {
  for (const c of rows) {
    if (!isCluster(c)) {
      if (c.id === id) return c
      continue
    }
    const m = c.members?.find((x) => x.id === id)
    if (m) return memberView(c, m)
  }
  return null
}

/** A row without a live connection: its last known availability means nothing. */
export function asOffline(c: Charger): Charger {
  return {
    ...c,
    available_count: 0,
    availability_stale: true,
    ...(c.members && { group_available: 0, group_busy: 0, members: c.members.map((m) => ({ ...m, status: 'unknown' as const })) }),
  }
}
