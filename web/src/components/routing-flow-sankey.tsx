// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { useState, type ComponentProps } from 'react'
import { useTranslation } from 'react-i18next'
import { Sankey, type SankeyLinkProps, type SankeyNode, type SankeyNodeProps } from 'recharts'
import { truncate } from '@/components/fmt'
import { Button } from '@/components/ui/button'
import { ChartContainer, ChartTooltip, type ChartTooltipContent } from '@/components/ui/chart'
import { FLOW_LANE_PAGE_SIZE, FLOW_LAYOUT, type FlowSankeyData, type FlowSankeyLink, type FlowSankeyNode } from '@/lib/routing-sankey'

const dispatch = 'var(--flow-dispatch)'
const continuing = 'var(--chart-4)'
const nodeColor = (node: SankeyNode) => (node as SankeyNode & FlowSankeyNode).kind === 'outcome' ? continuing : dispatch

function FlowNode({ x, y, width, height, payload }: SankeyNodeProps) {
  const root = payload.depth === 0
  const clickable = !root && (payload as SankeyNode & FlowSankeyNode).kind === 'lane'
  const labelX = root ? x + width + 6 : x - 6
  const center = y + height / 2
  const count = Number(payload.value).toLocaleString()
  return (
    <g role="img" aria-label={`${payload.name}: ${count}`} className={clickable ? 'cursor-pointer hover:underline' : undefined}>
      <rect x={x} y={y} width={width} height={height} rx={2} style={{ fill: nodeColor(payload) }} />
      {/* Very small flows keep their true height; only the pointer target grows. */}
      <rect x={x - 6} y={center - 8} width={width + 12} height={16} fill="transparent" />
      <text
        x={labelX} y={root ? center - 8 : center}
        textAnchor={root ? 'start' : 'end'} dominantBaseline="central"
        className="fill-foreground text-xs tabular-nums"
        style={{ stroke: 'var(--background)', strokeWidth: 3, paintOrder: 'stroke' }}
      >
        {root ? (
          <>{truncate(payload.name, 18)}<tspan x={labelX} dy={16} className="font-medium">{count}</tspan></>
        ) : (
          <>{payload.name}<tspan dx={6} className="font-medium">{count}</tspan></>
        )}
      </text>
    </g>
  )
}

function FlowLink({ sourceX, sourceY, targetX, targetY, sourceControlX, targetControlX, linkWidth, payload }: SankeyLinkProps) {
  const d = `M${sourceX},${sourceY} C${sourceControlX},${sourceY} ${targetControlX},${targetY} ${targetX},${targetY}`
  return (
    <path
      className="recharts-sankey-link opacity-25 hover:opacity-50" d={d} fill="none"
      strokeWidth={linkWidth} style={{ stroke: nodeColor(payload.target) }}
    />
  )
}

function preview<T>(values: T[], format: (value: T) => string) {
  const shown = values.slice(0, 3).map(value => truncate(format(value), 24)).join(', ')
  return values.length > 3 ? `${shown} +${values.length - 3}` : shown
}

function FlowTooltip({ active, payload }: ComponentProps<typeof ChartTooltipContent>) {
  const { t } = useTranslation()
  const entry = payload?.[0]
  if (!active || !entry) return null
  // Recharts wraps the link once more and resolves its numeric endpoints to nodes.
  const item = (entry.payload?.payload ?? entry.payload) as {
    source?: SankeyNode; target?: SankeyNode; arrival?: FlowSankeyLink['arrival']
  }
  const arrival = item?.arrival
  const context = arrival ? [
    [t('stats.routing.sankey.reasons'), preview(arrival.reasons, reason => reason)],
    [t('stats.routing.sankey.prevOutcomes'), preview(arrival.prevOutcomes, o => t(`stats.routing.outcome.${o}`, { defaultValue: o }))],
    [t('stats.routing.sankey.prevAccounts'), preview(arrival.prevAccounts, id => `A${id}`)],
  ] : []
  return (
    <div className="grid min-w-40 max-w-72 gap-1 rounded-lg border bg-background px-2.5 py-2 text-xs wrap-anywhere shadow-lg">
      <div className="font-medium">{item?.source && item.target ? `${item.source.name} → ${item.target.name}` : entry.name}</div>
      <div className="flex justify-between gap-4">
        <span className="text-muted-foreground">{t('stats.routing.table.attempts')}</span>
        <span className="font-medium tabular-nums">{Number(entry.value).toLocaleString()}</span>
      </div>
      {arrival?.hasFirstDispatch && <span>{t('stats.routing.sankey.firstArrival')}</span>}
      {context.map(([label, value]) => value && (
        <div key={label} className="flex justify-between gap-3">
          <span className="shrink-0 text-muted-foreground">{label}</span>
          <span className="text-right">{value}</span>
        </div>
      ))}
    </div>
  )
}

export function RoutingFlowSankey({ data, onSelect }: {
  data: FlowSankeyData
  onSelect: (id: string | null) => void
}) {
  const { t } = useTranslation()
  const { lanes, selectedId } = data
  // After a detail-page fetch remounts the chart, keep the selected control in view.
  const [lanePage, setLanePage] = useState(() => selectedId
    ? Math.floor(lanes.findIndex(lane => lane.id === selectedId) / FLOW_LANE_PAGE_SIZE)
    : 0)
  const totalPages = Math.ceil(lanes.length / FLOW_LANE_PAGE_SIZE)
  const page = Math.min(lanePage, totalPages - 1)
  const start = page * FLOW_LANE_PAGE_SIZE
  return (
    <div className="space-y-3 [--flow-dispatch:var(--primary)] dark:[--flow-dispatch:var(--chart-1)]">
      <div role="group" aria-label={t('stats.routing.sankey.kind.lane')} className="flex flex-wrap items-center gap-2">
        <Button size="sm" variant={selectedId ? 'outline' : 'default'} aria-pressed={!selectedId} onClick={() => onSelect(null)}>
          {t('stats.routing.sankey.overview')}
        </Button>
        {lanes.slice(start, start + FLOW_LANE_PAGE_SIZE).map(lane => (
          <Button
            key={lane.id} size="sm" variant={lane.id === selectedId ? 'default' : 'outline'}
            aria-pressed={lane.id === selectedId} onClick={() => onSelect(lane.id)}
          >
            {lane.name} <span className="ml-1 font-normal tabular-nums">{lane.count.toLocaleString()}</span>
          </Button>
        ))}
      </div>
      {totalPages > 1 && (
        <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
          {t('list.pageInfo', { page: page + 1, totalPages, total: lanes.length })}
          <Button variant="outline" size="sm" disabled={page === 0} onClick={() => setLanePage(page - 1)}>{t('list.prev')}</Button>
          <Button variant="outline" size="sm" disabled={page + 1 >= totalPages} onClick={() => setLanePage(page + 1)}>{t('list.next')}</Button>
        </div>
      )}
      {data.nodes.length > 0 && (
        <>
          <div className="overflow-x-auto">
            {/* ResponsiveContainer must measure the new height before laying out the new columns. */}
            <ChartContainer
              key={`${selectedId}:${data.height}`} config={{}} style={{ height: data.height }}
              className="w-full min-w-[880px] focus-within:ring-2 focus-within:ring-inset focus-within:ring-ring"
            >
              <Sankey
                accessibilityLayer data={data} {...FLOW_LAYOUT}
                node={FlowNode} link={FlowLink}
                onClick={(item, type) => {
                  const node = data.nodes[item.index]
                  if (type === 'node' && !selectedId && node.kind === 'lane') onSelect(node.id)
                }}
                title={t('stats.routing.sankey.title')}
                desc={selectedId ? t('stats.routing.sankey.detailDesc') : t('stats.routing.sankey.desc')}
              >
                <ChartTooltip content={<FlowTooltip />} isAnimationActive={false} />
              </Sankey>
            </ChartContainer>
          </div>
          <div className="flex flex-wrap justify-center gap-x-4 gap-y-1 text-xs text-foreground">
            <span className="flex items-center gap-1.5"><span className="size-2 rounded-xs" style={{ backgroundColor: dispatch }} />{t('stats.routing.sankey.kind.dispatch')}</span>
            <span className="flex items-center gap-1.5"><span className="size-2 rounded-xs" style={{ backgroundColor: continuing }} />{t('stats.routing.sankey.kind.outcome')}</span>
          </div>
        </>
      )}
    </div>
  )
}
