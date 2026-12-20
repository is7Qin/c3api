// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { describe, it } from 'node:test'
import { computeData } from 'recharts/lib/chart/Sankey.js'
import en from '../locales/en.ts'
import zh from '../locales/zh.ts'
import { buildFoldedFlowSankey, FLOW_LAYOUT } from './routing-sankey.ts'

type Graph = ReturnType<typeof buildFoldedFlowSankey>
type Edge = Parameters<typeof buildFoldedFlowSankey>[0][number]
const labels = {
  route: 'route',
  lane: (ordinal: number, lane: string) => `#${ordinal} ${lane}`,
  account: (id: number) => `A${id}`,
  foldedAccount: () => 'Other',
  outcome: (outcome: string) => `${outcome} · continuing`,
  terminal: (outcome: string) => `${outcome} · final`,
}

const edge = (account_id: number, chain_count = 1, changes: Partial<Edge> = {}): Edge => ({
  ordinal: 1, lane: 'primary', account_id, folded: false, outcome: 'success', is_terminal: true,
  chain_count, transition_reasons: [], previous_outcomes: [], previous_accounts: [], ...changes,
})
const retry = { ordinal: 2, transition_reasons: ['failover'], previous_outcomes: ['5xx'], previous_accounts: [10] }
// 34 distinct accounts over three lanes. Twenty continuing attempts become twenty retries.
const edges = [
  ...Array.from({ length: 20 }, (_, i) => edge(i + 1, i === 1 || i === 8 ? 12 : 1)),
  edge(10, 6, { outcome: '5xx' }),
  edge(10, 8, { outcome: '5xx', is_terminal: false }),
  edge(0, 1_000_000, { folded: true }),
  edge(0, 12, { folded: true, outcome: '5xx', is_terminal: false }),
  edge(10, 7, { lane: 'explore' }),
  ...Array.from({ length: 14 }, (_, i) => edge(i + 21, 1, retry)),
  edge(10, 4, { ...retry, previous_accounts: [9, 12] }),
  edge(10, 2, { ...retry, outcome: '429', previous_accounts: [2, 12] }),
]

function checkLayout(graph: Graph, attempts: number) {
  const { margin, ...settings } = FLOW_LAYOUT
  const layout = computeData({
    data: graph, width: 880 - margin.left - margin.right, height: graph.height - margin.top - margin.bottom,
    iterations: 32, verticalAlign: 'justify', align: 'justify', ...settings,
  })
  const totals = [0, 0]
  const bottom = new Map<number, number>()
  for (const node of layout.nodes) {
    assert.ok(Number.isFinite(node.dy) && node.dy > 0, `non-positive height for ${node.name}: ${node.dy}`)
    assert.ok(node.y >= (bottom.get(node.depth) ?? 0) - 1e-6, `overlap or reordering at ${node.name}`)
    bottom.set(node.depth, node.y + node.dy + settings.nodePadding)
  }
  for (const link of layout.links) {
    assert.ok(Number.isFinite(link.dy) && link.dy > 0, 'link width must be positive')
    const depth = layout.nodes[link.source].depth
    assert.equal(layout.nodes[link.target].depth, depth + 1)
    totals[depth] += link.value
  }
  assert.deepEqual(totals, [attempts, attempts])
}

function outgoing(graph: Graph, name: string) {
  const index = graph.nodes.findIndex(n => n.name === name)
  return graph.links.filter(l => l.source === index).map(l => [graph.nodes[l.target].name, l.value])
}

describe('routing dispatch flow', () => {
  const chart = readFileSync(new URL('../components/routing-flow-sankey.tsx', import.meta.url), 'utf8')

  it('shows only route → ordinal/lane → typed outcome, aggregating each adjacency', () => {
    const graph = buildFoldedFlowSankey(edges, labels)
    assert.ok(graph.nodes.every(node => node.kind !== 'account'), 'overview must omit individual accounts')
    assert.deepEqual(outgoing(graph, 'route'), [['#1 explore', 7], ['#1 primary', 1_000_068], ['#2 primary', 20]])
    assert.deepEqual(outgoing(graph, '#1 primary'), [['5xx · continuing', 20], ['5xx · final', 6], ['success · final', 1_000_042]])
    assert.deepEqual(buildFoldedFlowSankey(edges.toReversed(), labels), graph)
  })

  it('keeps real Recharts nodes and links positive, ordered and conserved even with extreme skew', () => {
    checkLayout(buildFoldedFlowSankey(edges, labels), 1_000_095)
    const detail = buildFoldedFlowSankey(edges, labels, 'lane:1:primary')
    checkLayout(detail, 1_000_068)
    assert.equal(detail.height, 596, '21 accounts including Other in the widest column')
    const outcomes = Array.from({ length: 18 }, (_, i) => edge(1, 1, { outcome: String(i % 9), is_terminal: i >= 9 }))
    checkLayout(buildFoldedFlowSankey(outcomes, labels), 18)
  })

  it('remeasures the responsive container before laying out a taller lane on drill-down', () => {
    // A Sankey-only key keeps the previous 320 px measurement for one frame: 320 − 16 − 20 × 20 = −96.
    const container = chart.match(/<ChartContainer\b[^>]*>/)?.[0] ?? ''
    assert.match(container, /key=\{[^\s]*data\.height/)
    assert.ok(container.includes('height: data.height') && chart.includes('{...FLOW_LAYOUT}'))
  })

  it('separates account IDs from counts for assistive readers, not just with SVG positioning', () => {
    assert.ok(chart.includes('aria-label={`${payload.name}: ${count}`}'))
  })

  it('keeps adjacent thin bands hoverable without an oversized invisible stroke', () => {
    // For 97/2/1 dispatches, a 12px hit stroke on A3 covers A2 just after the split.
    const link = chart.slice(chart.indexOf('function FlowLink('), chart.indexOf('function preview'))
    assert.deepEqual([...link.matchAll(/strokeWidth=\{([^}]+)\}/g)].map(m => m[1]), ['linkWidth'])
    assert.ok(link.includes('fill="none"'))
  })

  it('localizes cancellation and error outcomes instead of displaying wire names', () => {
    for (const { stats } of [en, zh]) {
      for (const key of ['client_cancel', 'error'] as const) {
        const label = stats.routing.outcome[key]
        assert.ok(label && label !== key, key)
      }
    }
  })

  it('ranks summed accounts, breaks ties numerically, keeps Other last and marks first arrivals', () => {
    const graph = buildFoldedFlowSankey(edges, labels, 'lane:1:primary')
    assert.equal(graph.nodes[0].name, '#1 primary')
    const accounts = outgoing(graph, '#1 primary')
    assert.equal(accounts.length, 21)
    assert.deepEqual(accounts.slice(0, 5), [['A10', 15], ['A2', 12], ['A9', 12], ['A1', 1], ['A3', 1]])
    assert.deepEqual(accounts.at(-1), ['Other', 1_000_012])
    assert.deepEqual(outgoing(graph, 'Other'), [['5xx · continuing', 12], ['success · final', 1_000_000]])
    assert.ok(graph.links.filter(l => l.source === 0).every(l => l.arrival?.hasFirstDispatch))
    assert.deepEqual(buildFoldedFlowSankey(edges.toReversed(), labels, 'lane:1:primary'), graph)
  })

  it('keeps the same account in another attempt separate and only carries actual arrival facts', () => {
    const graph = buildFoldedFlowSankey(edges, labels, 'lane:2:primary')
    assert.equal(graph.nodes[0].name, '#2 primary')
    checkLayout(graph, 20)
    assert.deepEqual(outgoing(graph, 'A10'), [['429 · final', 2], ['success · final', 4]])
    assert.deepEqual(graph.links.find(l => graph.nodes[l.target].name === 'A10')?.arrival, {
      reasons: ['failover'], prevOutcomes: ['5xx'], prevAccounts: [2, 9, 12], hasFirstDispatch: false,
    })
    assert.ok(graph.links.filter(l => l.source !== 0).every(l => !l.arrival))
    const folded = buildFoldedFlowSankey([
      edge(0, 1, retry), edge(42, 5, { ...retry, folded: true, previous_accounts: [] }),
    ], labels, 'lane:2:primary')
    assert.deepEqual(outgoing(folded, '#2 primary'), [['A0', 1], ['Other', 5]])
    assert.deepEqual(folded.links.find(l => folded.nodes[l.target].name === 'Other')?.arrival, {
      reasons: ['failover'], prevOutcomes: ['5xx'], prevAccounts: [], hasFirstDispatch: false,
    })
  })

  it('falls back to overview if a lane disappears; oversized overviews keep every lane available for drill-down', () => {
    const fewer = edges.filter(e => e.ordinal === 1)
    assert.equal(buildFoldedFlowSankey(fewer, labels, 'lane:2:primary').selectedId, null)
    assert.deepEqual(buildFoldedFlowSankey(fewer, labels, 'lane:2:primary'), buildFoldedFlowSankey(fewer, labels))
    assert.equal(buildFoldedFlowSankey([], labels, 'lane:1:primary').nodes.length, 0)
    const many = Array.from({ length: 21 }, (_, i) => edge(1, i + 1, { ordinal: i + 1 }))
    checkLayout(buildFoldedFlowSankey(many.slice(0, 20), labels), 210)
    const graph = buildFoldedFlowSankey(many, labels)
    assert.equal(graph.nodes.length, 0)
    assert.equal(graph.lanes.length, 21)
    assert.equal(graph.lanes[20].name, '#21 primary')
    assert.equal(graph.lanes[20].count, 21)
    checkLayout(buildFoldedFlowSankey(many, labels, graph.lanes[20].id), 21)
  })

  it('scopes selection to the route/window, not the table page, and keeps empty pages navigable', () => {
    const stats = readFileSync(new URL('../pages/stats.tsx', import.meta.url), 'utf8')
    const card = stats.slice(stats.indexOf('function FlowCard('), stats.indexOf('function FrontierCard('))
    assert.ok(/<FlowCard\s+key=\{JSON.stringify\(\[activeRouteId, from, to\]\)\}/.test(stats))
    assert.ok(/buildFoldedFlowSankey\(data\.sankey\.edges,/.test(card))
    assert.ok(!/lanes\.length === 0/.test(card), 'the current detail page is not the full-window graph')
    assert.ok(card.includes('data.total_edges > 0 || offset > 0') && card.includes('<Pagination'))
    const clear = card.match(/if \(([^()]+)\) setSelectedLane\(null\)/)?.[1] ?? ''
    assert.match(clear, /flowQ\.isSuccess && flowQ\.fetchStatus === 'idle'/, 'a cached page may omit the lane while refreshing')
    assert.ok(clear.includes('selectedLane && !sankeyData?.selectedId'), 'clear only a vanished selection')
  })
})
