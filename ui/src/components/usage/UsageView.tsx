import { Pager, clampPage } from '../ui/Pager';
import React, { useCallback, useMemo, useState } from 'react';
import { css } from '@emotion/react';
import { ChartBox } from '../ui/ChartBox';
import { sessionLink } from '../shell/routes';
import { pageStyle, headerStyle, titleStyle, subtitleStyle, filterRowStyle, segmentStyle, segLabelStyle, segBtnStyle, segActiveStyle, errorStyle, tilesStyle, tileStyle, tileLabelStyle, tileValueStyle, tileSubStyle, cardStyle, cardTitleStyle } from '../ui/page';
import { Bar } from 'react-chartjs-2';
import {
  Chart as ChartJS,
  CategoryScale,
  LinearScale,
  BarElement,
  Tooltip,
  Legend,
} from 'chart.js';
import { useLiveData } from '../../lib/connection';
import { getUsage, getUsageSessions, StorageUnavailableError } from '../../api/client';
import { tenantName, tenantNames, tenantNamesVersion, useSelectedTenant, useTenantNames } from '../../lib/tenant';
import { estimateCostUsd, formatCostUsd, usePricing } from '../../lib/pricing';
import type { UsageBucket, UsageSeries, UsageSession } from '../../lib/types';
import { PageTitle } from '../shell/PageTitle';
import { isBurst } from '../../lib/usageAlerts';
import { store, stored } from '../../lib/stored';

ChartJS.register(CategoryScale, LinearScale, BarElement, Tooltip, Legend);

// Token Usage view.
// Reads the LLM call ledger (GET /api/usage, /api/usage/calls?group=session).

type Dimension = 'kind' | 'tenant' | 'model' | 'service';

const RANGES: { label: string; hours: number }[] = [
  { label: '24h', hours: 24 },
  { label: '7d', hours: 24 * 7 },
  { label: '30d', hours: 24 * 30 },
  { label: '90d', hours: 24 * 90 },
];

const DIMENSIONS: { key: Dimension; label: string }[] = [
  { key: 'kind', label: 'Call kind' },
  { key: 'tenant', label: 'Tenant' },
  { key: 'model', label: 'Model' },
  { key: 'service', label: 'Service' },
];

// Categorical slots for the dark surface, in fixed order (validated against
// --card-bg #252a36: CVD ΔE 8.4, normal-vision ΔE 19.3; green sits under
// 3:1, which the breakdown table relieves). An eighth group and beyond fold
// into "Other", which names its members in the legend and tooltip.
const SLOTS = ['#3987e5', '#d95926', '#199e70', '#c98500', '#d55181', '#008300', '#9085e9'];
// Call kinds never fold: every kind is drawn under its own name. Seven more
// slots (red, olive, purple, lime, cyan, indigo, brown) are appended in an
// order that keeps the same checks on adjacent pairs (worst CVD ΔE still 8.4,
// normal-vision 19.3; all seven clear 3:1). The last four sit at least ΔE 9.1
// from every other slot, above the existing worst pair (7.1). Past fourteen
// kinds the slots repeat, and the legend, tooltip and table still name each.
export const KIND_SLOTS = [...SLOTS, '#e66767', '#887800', '#a858b8', '#80a010', '#20a0b8', '#7060e0', '#a86048'];
export const OTHER_COLOR = '#6b7586';
const OTHER = 'Other';
// The part of the input the prompt cache served, drawn under every group's own colour; a light grey-blue that no
// group slot uses.
const CACHED = 'Cached';
const CACHED_COLOR = '#b8c4d6';
const OTHER_NAMED = 3;
const NONE = '(none)';

const SURFACE = '#252a36';

interface Totals {
  calls: number;
  errors: number;
  input: number;
  // The part of input read from the prompt cache.
  cached: number;
  output: number;
  durationMs: number;
  cost: number;
  unpricedTokens: number;
}

function emptyTotals(): Totals {
  return { calls: 0, errors: 0, input: 0, cached: 0, output: 0, durationMs: 0, cost: 0, unpricedTokens: 0 };
}

function addBucket(t: Totals, b: UsageBucket) {
  t.calls += b.calls;
  t.errors += b.errors;
  t.input += b.inputTokens;
  t.cached += b.cacheReadTokens ?? 0;
  t.output += b.outputTokens;
  t.durationMs += b.durationMs;
  const cost = estimateCostUsd(b.model, b.inputTokens, b.outputTokens, b.cacheReadTokens, b.cacheWriteTokens);
  if (cost == null) t.unpricedTokens += b.inputTokens + b.outputTokens;
  else t.cost += cost;
}

// Legacy decision-model kinds. The core used to tag these calls with several
// kinds and now records them all as `decision` (ADR-063); spans still in the
// window carry the old names, so fold them into one row. Plain `announce` and
// `decide_event` (the MCP dry-run kind) stay as they are.
const LEGACY_DECISION_KIND = /^(decide_event[.+]|announce\+)/;

function groupName(b: UsageBucket, dim: Dimension): string {
  const name = b[dim] || NONE;
  if (dim === 'kind' && LEGACY_DECISION_KIND.test(name)) return 'decision';
  return name;
}

function formatTokens(n: number): string {
  if (n >= 1e9) return `${(n / 1e9).toFixed(2)}B`;
  if (n >= 1e6) return `${(n / 1e6).toFixed(2)}M`;
  if (n >= 1e3) return `${(n / 1e3).toFixed(1)}k`;
  return String(n);
}

// "voice, batch, chat +2": the first few folded members, largest first.
function memberList(members: string[]): string {
  const more = members.length - OTHER_NAMED;
  return members.slice(0, OTHER_NAMED).join(', ') + (more > 0 ? ` +${more}` : '');
}

function formatMs(ms: number): string {
  return ms >= 1000 ? `${(ms / 1000).toFixed(1)}s` : `${Math.round(ms)}ms`;
}

function formatSpan(ms: number): string {
  const s = Math.max(1, Math.round(ms / 1000));
  return s >= 60 ? `${Math.floor(s / 60)}m ${s % 60}s` : `${s}s`;
}

function bucketLabel(start: number, bucketMs: number): string {
  const d = new Date(start);
  if (bucketMs >= 24 * 3600 * 1000) {
    return d.toLocaleDateString(undefined, { month: 'short', day: 'numeric' });
  }
  const hh = d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit', hour12: false });
  return d.getHours() === 0 ? `${d.toLocaleDateString(undefined, { month: 'short', day: 'numeric' })} ${hh}` : hh;
}

// Rows of a table's page, and how many of the largest sessions are read to page through.
const ROWS = 15;
const SESSIONS = 100;

export const UsageView: React.FC = () => {
  // The range and the grouping are remembered per browser; the range starts at 24h.
  const [hours, setHoursState] = useState(() => {
    const saved = Number(stored('ego.usage.hours'));
    return RANGES.find((r) => r.hours === saved)?.hours ?? 24;
  });
  const [dim, setDimState] = useState<Dimension>(() => {
    const saved = stored('ego.usage.dim');
    return DIMENSIONS.find((d) => d.key === saved)?.key ?? 'kind';
  });
  // Each table's page, from 0; another range or grouping starts at the first one.
  const [rowPage, setRowPage] = useState(0);
  const [sessionPage, setSessionPage] = useState(0);
  const setHours = (h: number) => {
    setHoursState(h);
    setRowPage(0);
    setSessionPage(0);
    store('ego.usage.hours', String(h));
  };
  const [picked, setPicked] = useState<string | null>(null);
  const setDim = (d: Dimension) => {
    setDimState(d);
    setPicked(null);
    setRowPage(0);
    store('ego.usage.dim', d);
  };
  const [series, setSeries] = useState<UsageSeries | null>(null);
  const [sessions, setSessions] = useState<UsageSession[]>([]);
  const [error, setError] = useState<string | null>(null);
  const tenant = useSelectedTenant();
  useTenantNames();
  const pricing = usePricing();
  const namesVersion = tenantNamesVersion();

  const load = useCallback(async (current: () => boolean) => {
    try {
      const [s, c] = await Promise.all([getUsage(hours), getUsageSessions(hours, SESSIONS)]);
      if (!current()) return;
      setSeries(s);
      setSessions(c);
      setError(null);
    } catch (err) {
      if (!current()) return;
      setError(
        err instanceof StorageUnavailableError
          ? 'Token usage needs the session database (start the server with --session-db).'
          : err instanceof Error ? err.message : String(err),
      );
    }
  }, [hours, tenant]);

  useLiveData('usage', load);

  const view = useMemo(() => {
    if (!series) return null;
    const totals = emptyTotals();
    const byGroup = new Map<string, Totals>();
    for (const b of series.buckets) {
      addBucket(totals, b);
      const g = groupName(b, dim);
      if (!byGroup.has(g)) byGroup.set(g, emptyTotals());
      addBucket(byGroup.get(g)!, b);
    }

    // The seven largest groups keep a colour; the rest fold into Other.
    // Call kinds never fold. Colours follow the group, not its rank: kept
    // groups are coloured alphabetically.
    const ranked = [...byGroup.entries()].sort((a, b) => (b[1].input + b[1].output) - (a[1].input + a[1].output));
    const slots = dim === 'kind' ? KIND_SLOTS : SLOTS;
    const kept = new Set((dim === 'kind' ? ranked : ranked.slice(0, slots.length)).map(([g]) => g));
    const colourOrder = [...kept].sort((a, b) => a.localeCompare(b));
    const colour = new Map<string, string>();
    colourOrder.forEach((g, i) => colour.set(g, slots[i % slots.length]));
    const folded = (g: string) => (kept.has(g) ? g : OTHER);
    // What a group is called where it is drawn. A tenant shows its admin-given name; two tenants of one name (the same
    // workspace under two senders) keep their sender, so the legend never lists the same words twice.
    const names = new Map<string, number>();
    if (dim === 'tenant') for (const [g] of ranked) names.set(tenantName(g), (names.get(tenantName(g)) ?? 0) + 1);
    const display = (g: string) => {
      if (dim !== 'tenant') return g;
      const n = tenantName(g);
      return (names.get(n) ?? 0) > 1 && g.includes('/') ? `${n} (${g.slice(0, g.indexOf('/'))})` : n;
    };
    const otherMembers = ranked.slice(kept.size).map(([g]) => g);

    // Time axis: every bucket in the window, empty ones included, so gaps read as gaps.
    const startAligned = Math.floor(series.from / series.bucketMs) * series.bucketMs;
    const starts: number[] = [];
    for (let t = startAligned; t < series.to; t += series.bucketMs) starts.push(t);
    const index = new Map(starts.map((t, i) => [t, i]));

    const stacks = new Map<string, number[]>();
    for (const g of [...colourOrder, ...(otherMembers.length ? [OTHER] : [])]) {
      stacks.set(g, new Array(starts.length).fill(0));
    }
    // Per time bucket, what Other is made of, so its tooltip can name it.
    const otherParts = starts.map(() => new Map<string, number>());
    // The cached part of each bucket is drawn as its own segment, so a group's segment is what it paid in full.
    const cached = new Array(starts.length).fill(0);
    for (const b of series.buckets) {
      const i = index.get(b.start);
      if (i == null) continue;
      const g = groupName(b, dim);
      const cachedHere = Math.min(b.cacheReadTokens ?? 0, b.inputTokens);
      const tokens = b.inputTokens + b.outputTokens - cachedHere;
      cached[i] += cachedHere;
      stacks.get(folded(g))![i] += tokens;
      if (!kept.has(g)) otherParts[i].set(display(g), (otherParts[i].get(display(g)) ?? 0) + tokens);
    }

    const layers: Array<{ group: string; label: string; data: number[]; color: string }> = [];
    if (cached.some(n => n > 0)) layers.push({ group: CACHED, label: CACHED, data: cached, color: CACHED_COLOR });
    for (const g of stacks.keys()) {
      layers.push({
        group: g,
        label: g === OTHER ? `${OTHER} (${memberList(otherMembers.map(display))})` : display(g),
        data: stacks.get(g)!,
        color: colour.get(g) ?? OTHER_COLOR,
      });
    }
    const datasets = layers.map((l, di) => ({
      label: l.label,
      data: l.data,
      backgroundColor: l.color,
      borderColor: SURFACE,
      borderWidth: { top: di === layers.length - 1 ? 0 : 2 },
      borderSkipped: 'bottom' as const,
      borderRadius: di === layers.length - 1 ? { topLeft: 4, topRight: 4 } : 0,
      maxBarThickness: 28,
    }));

    const rows = ranked.map(([g, t]) => ({ group: g, label: display(g), colour: colour.get(g) ?? OTHER_COLOR, ...t }));
    // Index of the Other dataset (always last), or -1 when nothing folds.
    const otherIndex = otherMembers.length ? datasets.length - 1 : -1;
    // Which dataset draws each group: the groups folded into Other all sit on its layer.
    const layerOf = new Map<string, number>();
    layers.forEach((l, i) => {
      if (l.group !== CACHED && l.group !== OTHER) layerOf.set(l.group, i);
    });
    otherMembers.forEach(g => layerOf.set(g, otherIndex));
    return { totals, rows, labels: starts.map(t => bucketLabel(t, series.bucketMs)), datasets, otherIndex, otherParts, layerOf };
  }, [series, dim, namesVersion, pricing]);

  // A group picked in the breakdown table stands out in the chart: its bars keep their colour, the others fade.
  const selected = picked && view?.layerOf.has(picked) ? picked : null;
  const chartDatasets = useMemo(() => {
    if (!view) return [];
    const layer = selected ? view.layerOf.get(selected) : undefined;
    if (layer === undefined) return view.datasets;
    return view.datasets.map((d, i) => (i === layer ? d : { ...d, backgroundColor: `${d.backgroundColor}33` }));
  }, [view, selected]);

  const total = view ? view.totals.input + view.totals.output : 0;
  const bursts = useMemo(() => sessions.filter(isBurst), [sessions]);

  return (
    <div css={pageStyle}>
      <header css={headerStyle}>
        <PageTitle>
          <h1 css={titleStyle}>usage</h1>
          <p css={subtitleStyle}>
            from LLM spans · cost is computed from token counts and list prices: an approximation that will differ somewhat from the provider's bill
          </p>
        </PageTitle>
      </header>

      <div css={filterRowStyle}>
        <div css={segmentStyle} role="group" aria-label="Time range">
          {RANGES.map(r => (
            <button key={r.hours} css={[segBtnStyle, hours === r.hours && segActiveStyle]} onClick={() => setHours(r.hours)}>
              {r.label}
            </button>
          ))}
        </div>
        <div css={segmentStyle} role="group" aria-label="Group by">
          <span css={segLabelStyle}>Group by</span>
          {DIMENSIONS.map(d => (
            <button key={d.key} css={[segBtnStyle, dim === d.key && segActiveStyle]} onClick={() => setDim(d.key)}>
              {d.label}
            </button>
          ))}
        </div>
      </div>

      {error && <div css={errorStyle}>{error}</div>}

      {view && bursts.length > 0 && (
        <div css={burstBannerStyle} role="alert">
          <strong>
            {bursts.length === 1 ? 'One session ran away' : `${bursts.length} sessions ran away`}
          </strong>
          {bursts.slice(0, 3).map(r => (
            <div key={`${r.sessionId}|${r.model}`} css={burstLineStyle}>
              {r.calls.toLocaleString()} calls in {formatSpan(r.end - r.start)}, {formatTokens(r.inputTokens + r.outputTokens)} tokens
              {' · '}{r.kinds || NONE}{' · '}{r.tenants ? tenantNames(r.tenants) : NONE}{' · '}{r.model}{' · '}
              <a css={[monoStyle, sessionLinkStyle]} href={sessionLink(r.sessionId)} title="Open this session">{r.sessionId}</a>
            </div>
          ))}
        </div>
      )}

      {view && (
        <>
          <div css={tilesStyle}>
            <Tile label="Total tokens" value={formatTokens(total)}
              sub={`${formatTokens(view.totals.input)} in · ${formatTokens(view.totals.output)} out`} />
            <Tile label="Estimated cost" value={view.totals.cost === 0 && view.totals.unpricedTokens > 0 ? '–' : formatCostUsd(view.totals.cost)}
              sub={view.totals.unpricedTokens > 0 ? `${formatTokens(view.totals.unpricedTokens)} tokens unpriced` : 'all models priced'} />
            <Tile label="LLM calls" value={view.totals.calls.toLocaleString()}
              sub={view.totals.calls ? `${formatTokens(Math.round(total / view.totals.calls))} tokens per call` : '–'} />
            <Tile label="Avg latency" value={view.totals.calls ? formatMs(view.totals.durationMs / view.totals.calls) : '–'}
              sub="per LLM call" />
            <Tile label="Failed calls" value={view.totals.errors.toLocaleString()}
              sub={view.totals.calls ? `${((view.totals.errors / view.totals.calls) * 100).toFixed(1)}% of calls` : '–'} />
          </div>

          <section css={cardStyle}>
            <h2 css={cardTitleStyle}>Tokens per {series!.bucketMs >= 24 * 3600 * 1000 ? 'day' : 'hour'}, by {DIMENSIONS.find(d => d.key === dim)!.label.toLowerCase()}</h2>
            {chartDatasets.some(d => d.label === CACHED) && (
              <p css={cachedKeyStyle}><span css={swatchStyle} style={{ background: CACHED_COLOR }} />{CACHED}: input read from the provider's cache, shown as its own segment</p>
            )}
            {view.totals.calls === 0 ? (
              <p css={emptyStyle}>No LLM calls with token counts in this window.</p>
            ) : (
              <ChartBox css={chartBoxStyle}>
                <Bar
                  data={{ labels: view.labels, datasets: chartDatasets }}
                  options={{
                    responsive: true,
                    maintainAspectRatio: false,
                    animation: false,
                    interaction: { mode: 'index', intersect: false },
                    plugins: {
                      // The breakdown table below is the key: each row carries its segment's colour.
                      legend: { display: false },
                      tooltip: {
                        filter: item => (item.raw as number) > 0,
                        itemSort: (a, b) => (b.raw as number) - (a.raw as number),
                        callbacks: {
                          label: item => {
                            if (item.datasetIndex !== view.otherIndex) {
                              return ` ${item.dataset.label}: ${formatTokens(item.raw as number)}`;
                            }
                            const parts = [...view.otherParts[item.dataIndex].entries()].sort((a, b) => b[1] - a[1]);
                            const named = memberList(parts.map(([g, n]) => `${g} ${formatTokens(n)}`));
                            return ` ${OTHER}: ${formatTokens(item.raw as number)} — ${named}`;
                          },
                          footer: items => `Total: ${formatTokens(items.reduce((s, i) => s + (i.raw as number), 0))}`,
                        },
                      },
                    },
                    scales: {
                      x: {
                        stacked: true,
                        grid: { display: false },
                        ticks: { color: '#6b7586', maxRotation: 0, autoSkipPadding: 16 },
                        border: { color: '#3a4052' },
                      },
                      y: {
                        stacked: true,
                        beginAtZero: true,
                        grid: { color: 'rgba(58, 64, 82, 0.5)' },
                        border: { display: false },
                        ticks: { color: '#6b7586', callback: v => formatTokens(Number(v)) },
                      },
                    },
                  }}
                />
              </ChartBox>
            )}
          </section>

          <section css={cardStyle}>
            <h2 css={cardTitleStyle}>Breakdown by {DIMENSIONS.find(d => d.key === dim)!.label.toLowerCase()}</h2>
            <div css={tableWrapStyle}>
              <table css={tableStyle}>
                <thead>
                  <tr>
                    <th>{DIMENSIONS.find(d => d.key === dim)!.label}</th>
                    <th css={numStyle}>Calls</th>
                    <th css={numStyle}>Input</th>
                    <th css={numStyle}>Cached</th>
                    <th css={numStyle}>Output</th>
                    <th css={numStyle}>Total</th>
                    <th>Share</th>
                    <th css={numStyle}>Est. cost</th>
                    <th css={numStyle}>Tokens / call</th>
                    <th css={numStyle}>Avg latency</th>
                    <th css={numStyle}>Failed</th>
                  </tr>
                </thead>
                <tbody>
                  {view.rows.slice(clampPage(rowPage, view.rows.length, ROWS) * ROWS).slice(0, ROWS).map(r => {
                    const t = r.input + r.output;
                    const share = total ? t / total : 0;
                    return (
                      <tr
                        key={r.group}
                        className={r.group === selected ? 'picked' : undefined}
                        onClick={() => setPicked(r.group === selected ? null : r.group)}
                        title="click to pick it in the chart"
                      >
                        <td title={r.label === r.group ? undefined : r.group}><span css={swatchStyle} style={{ background: r.colour }} />{r.label}</td>
                        <td css={numStyle}>{r.calls.toLocaleString()}</td>
                        <td css={numStyle}>{formatTokens(r.input)}</td>
                        <td css={numStyle}>{r.cached ? formatTokens(r.cached) : '–'}</td>
                        <td css={numStyle}>{formatTokens(r.output)}</td>
                        <td css={numStyle}>{formatTokens(t)}</td>
                        <td>
                          <div css={shareStyle}>
                            <div css={shareTrackStyle}><div css={shareFillStyle} style={{ width: `${share * 100}%`, background: r.colour }} /></div>
                            <span>{(share * 100).toFixed(1)}%</span>
                          </div>
                        </td>
                        <td css={numStyle}>{r.unpricedTokens === t ? '–' : formatCostUsd(r.cost)}</td>
                        <td css={numStyle}>{r.calls ? formatTokens(Math.round(t / r.calls)) : '–'}</td>
                        <td css={numStyle}>{r.calls ? formatMs(r.durationMs / r.calls) : '–'}</td>
                        <td css={numStyle}>{r.errors || '–'}</td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
            <Pager total={view.rows.length} page={clampPage(rowPage, view.rows.length, ROWS)} onChange={setRowPage} pageSize={ROWS} />
          </section>

          <section css={cardStyle}>
            <h2 css={cardTitleStyle}>Largest sessions by tokens</h2>
            {sessions.length === 0 ? (
              <p css={emptyStyle}>No calls in this window.</p>
            ) : (
              <div css={tableWrapStyle}>
                <table css={tableStyle}>
                  <thead>
                    <tr>
                      <th>Last call</th>
                      <th>Kind</th>
                      <th>Tenant</th>
                      <th>Model</th>
                      <th css={numStyle}>Calls</th>
                      <th css={numStyle}>Input</th>
                      <th css={numStyle}>Output</th>
                      <th css={numStyle}>Largest call</th>
                      <th css={numStyle}>Est. cost</th>
                      <th>Session</th>
                    </tr>
                  </thead>
                  <tbody>
                    {sessions.slice(clampPage(sessionPage, sessions.length, ROWS) * ROWS).slice(0, ROWS).map(r => {
                      const cost = estimateCostUsd(r.model, r.inputTokens, r.outputTokens, r.cacheReadTokens, r.cacheWriteTokens);
                      return (
                        <tr key={`${r.sessionId}|${r.model}`}>
                          <td css={monoStyle}>{new Date(r.end).toLocaleString(undefined, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit', hour12: false })}</td>
                          <td>{r.kinds || NONE}{r.errors > 0 && <span css={failTagStyle}>{r.errors} failed</span>}</td>
                          <td title={r.tenants}>{r.tenants ? tenantNames(r.tenants) : NONE}</td>
                          <td css={monoStyle}>{r.model}</td>
                          <td css={numStyle}>{isBurst(r) && <span css={failTagStyle} title={`${r.calls} calls in ${formatSpan(r.end - r.start)}`}>burst</span>}{r.calls.toLocaleString()}</td>
                          <td css={numStyle}>{formatTokens(r.inputTokens)}</td>
                          <td css={numStyle}>{formatTokens(r.outputTokens)}</td>
                          <td css={numStyle}>{formatTokens(r.peakTokens)}</td>
                          <td css={numStyle}>{cost == null ? '–' : formatCostUsd(cost)}</td>
                          <td css={monoStyle}>
                            <a css={sessionLinkStyle} href={sessionLink(r.sessionId)} title="Open this session">{r.sessionId}</a>
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            )}
            <Pager total={sessions.length} page={clampPage(sessionPage, sessions.length, ROWS)} onChange={setSessionPage} pageSize={ROWS} />
          </section>
        </>
      )}
    </div>
  );
};

const Tile: React.FC<{ label: string; value: string; sub: string }> = ({ label, value, sub }) => (
  <div css={tileStyle}>
    <div css={tileLabelStyle}>{label}</div>
    <div css={tileValueStyle}>{value}</div>
    <div css={tileSubStyle}>{sub}</div>
  </div>
);

const burstBannerStyle = css`
  padding: 12px 16px;
  border: 1px solid var(--status-failure);
  border-radius: var(--radius);
  color: var(--text-primary);
  margin-bottom: 20px;
`;

const burstLineStyle = css`
  margin-top: 4px;
  font-size: 0.85rem;
  color: var(--text-secondary);
`;

const chartBoxStyle = css`
  height: 240px;
  position: relative;
`;

const emptyStyle = css`
  color: var(--text-tertiary);
  font-size: 0.875rem;
  margin: 8px 0;
`;

const tableWrapStyle = css`
  overflow-x: auto;
`;

const tableStyle = css`
  width: 100%;
  border-collapse: collapse;
  font-size: 0.82rem;
  th {
    text-align: left;
    font-weight: 600;
    font-size: 0.72rem;
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.03em;
    padding: 8px 10px;
    border-bottom: 1px solid var(--border-default);
    white-space: nowrap;
  }
  td {
    padding: 8px 10px;
    border-bottom: 1px solid rgba(58, 64, 82, 0.5);
    white-space: nowrap;
  }
  tbody tr:hover { background: var(--bg-elevated); }
  tbody tr:last-child td { border-bottom: none; }
  tbody tr[title] { cursor: pointer; }
  tbody tr.picked, tbody tr.picked:hover { background: var(--bg-selected); }
`;

const numStyle = css`
  text-align: right !important;
  font-family: var(--font-mono);
  font-variant-numeric: tabular-nums;
`;

const monoStyle = css`
  font-family: var(--font-mono);
  font-size: 0.78rem;
  color: var(--text-secondary);
  max-width: 260px;
  overflow: hidden;
  text-overflow: ellipsis;
`;

const cachedKeyStyle = css`
  margin: 0 0 8px;
  font-size: 12px;
  color: var(--text-tertiary);
`;

const swatchStyle = css`
  display: inline-block;
  width: 10px;
  height: 10px;
  border-radius: var(--radius);
  margin-right: 8px;
  vertical-align: baseline;
`;

const shareStyle = css`
  display: flex;
  align-items: center;
  gap: 8px;
  font-family: var(--font-mono);
  font-size: 0.75rem;
  color: var(--text-secondary);
`;

const shareTrackStyle = css`
  width: 120px;
  height: 6px;
  border-radius: var(--radius);
  background: var(--bg-elevated);
  overflow: hidden;
`;

const shareFillStyle = css`
  height: 100%;
  border-radius: var(--radius);
`;

const failTagStyle = css`
  margin-left: 6px;
  font-size: 0.7rem;
  padding: 1px 6px;
  border-radius: var(--radius);
  border: 1px solid var(--status-failure);
  color: var(--text-primary);
`;

const sessionLinkStyle = css`
  color: var(--accent-primary);
  text-decoration: none;

  &:hover {
    text-decoration: underline;
  }
`;
