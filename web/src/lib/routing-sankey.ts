// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import type { components } from './api/schema.d.ts'

type GraphEdge = components['schemas']['RoutingFlowGraphEdge']

export const FLOW_LANE_PAGE_SIZE = 20
export const FLOW_LAYOUT = {
  nodeWidth: 10,
  nodePadding: 20,
  margin: { top: 8, right: 8, bottom: 8, left: 8 },
  sort: false, // Recharts must preserve the order of each column.
}

export interface FlowSankeyNode {
  id: string
  name: string
  kind: 'route' | 'lane' | 'account' | 'outcome' | 'terminal'
}

export interface FlowSankeyLink {
  source: number
  target: number
  value: number
  /** Only the selected lane → account link describes arrival at an account. */
  arrival?: {
    reasons: string[]
    prevOutcomes: string[]
    prevAccounts: number[]
    hasFirstDispatch: boolean
  }
}

export interface FlowSankeyData {
  lanes: { id: string; name: string; count: number }[]
  selectedId: string | null
  nodes: FlowSankeyNode[]
  links: FlowSankeyLink[]
  height: number
}

interface FlowSankeyLabels {
  route: string
  lane: (ordinal: number, lane: string) => string
  account: (accountId: number) => string
  foldedAccount: () => string
  outcome: (outcome: string) => string
  terminal: (outcome: string) => string
}

function groupEdges(edges: readonly GraphEdge[], key: (edge: GraphEdge) => string) {
  const groups = new Map<string, { id: string; count: number; edges: GraphEdge[] }>()
  for (const edge of edges) {
    const id = key(edge)
    let group = groups.get(id)
    if (!group) {
      group = { id, count: 0, edges: [] }
      groups.set(id, group)
    }
    group.count += edge.chain_count
    group.edges.push(edge)
  }
  return [...groups.values()]
}

function arrival(edges: GraphEdge[]) {
  const first = edges[0]
  return {
    reasons: [...new Set(edges.flatMap(e => e.transition_reasons))].sort(),
    prevOutcomes: [...new Set(edges.flatMap(e => e.previous_outcomes))].sort(),
    prevAccounts: first.folded ? [] : [...new Set(edges.flatMap(e => e.previous_accounts))].sort((a, b) => a - b),
    hasFirstDispatch: first.ordinal === 1,
  }
}

const outcomeKey = (e: GraphEdge) => `${e.is_terminal ? 'term' : 'out'}:${e.outcome}`

/** Full window only. Each attempt contributes once to each of the two adjacent stages. */
export function buildFoldedFlowSankey(
  edges: readonly GraphEdge[], labels: FlowSankeyLabels, selectedId: string | null = null,
): FlowSankeyData {
  const byLane = groupEdges(edges, e => `lane:${e.ordinal}:${e.lane}`)
    .sort((a, b) => a.edges[0].ordinal - b.edges[0].ordinal || a.id.localeCompare(b.id))
  const lanes = byLane.map(({ id, count, edges: [e] }) => ({ id, count, name: labels.lane(e.ordinal, e.lane) }))
  const selected = byLane.find(g => g.id === selectedId)
  if (!lanes.length || (!selected && lanes.length > FLOW_LANE_PAGE_SIZE)) {
    return { lanes, selectedId: null, nodes: [], links: [], height: 0 }
  }

  // The server has already kept the winners. Only folded identifies the tail, even if it outweighs them.
  const middle = selected
    ? groupEdges(selected.edges, e => e.folded ? 'other' : `acct:${e.account_id}`)
        .sort((a, b) => Number(a.edges[0].folded) - Number(b.edges[0].folded)
          || b.count - a.count || a.edges[0].account_id - b.edges[0].account_id)
    : byLane
  const outcomes = groupEdges(selected?.edges ?? edges, outcomeKey).sort((a, b) => a.id.localeCompare(b.id))
  const targetIndex = new Map(outcomes.map((group, i) => [group.id, 1 + middle.length + i]))
  const nodes: FlowSankeyNode[] = [selected
    ? { id: selected.id, kind: 'lane', name: labels.lane(selected.edges[0].ordinal, selected.edges[0].lane) }
    : { id: 'route', kind: 'route', name: labels.route }]
  const links: FlowSankeyLink[] = []
  for (const [i, group] of middle.entries()) {
    const e = group.edges[0]
    nodes.push(selected
      ? { id: group.id, kind: 'account', name: e.folded ? labels.foldedAccount() : labels.account(e.account_id) }
      : { ...lanes[i], kind: 'lane' })
    links.push({ source: 0, target: i + 1, value: group.count, arrival: selected ? arrival(group.edges) : undefined })
    for (const result of groupEdges(group.edges, outcomeKey)) {
      links.push({ source: i + 1, target: targetIndex.get(result.id)!, value: result.count })
    }
  }
  for (const { id, edges: [e] } of outcomes) {
    nodes.push(e.is_terminal
      ? { id, kind: 'terminal', name: labels.terminal(e.outcome) }
      : { id, kind: 'outcome', name: labels.outcome(e.outcome) })
  }
  links.sort((a, b) => a.source - b.source || a.target - b.target)
  const { margin, nodePadding } = FLOW_LAYOUT
  const gaps = Math.max(middle.length, outcomes.length) - 1
  const height = Math.max(320, margin.top + margin.bottom + gaps * nodePadding + 180)
  return { lanes, selectedId: selected?.id ?? null, nodes, links, height }
}
