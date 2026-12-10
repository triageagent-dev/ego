import React from 'react';
import { css } from '@emotion/react';
import type { LimitItem } from '../../lib/types';

// 1,234,567 -> 1.2M
function short(n: number): string {
  if (n >= 1e9) return `${(n / 1e9).toFixed(1)}B`;
  if (n >= 1e6) return `${(n / 1e6).toFixed(1)}M`;
  if (n >= 1e3) return `${(n / 1e3).toFixed(1)}k`;
  return String(n);
}

// 1073741824 -> 1.0 GiB
function size(n: number): string {
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let i = 0;
  let v = n;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${i === 0 ? v : v.toFixed(1)} ${units[i]}`;
}

const amount = (n: number, unit: LimitItem['unit']) => (unit === 'bytes' ? size(n) : short(n));
const used = (item: LimitItem) => amount(item.used ?? 0, item.unit);
const outOf = (item: LimitItem) => (item.limit === 0 ? 'no limit' : amount(item.limit, item.unit));
const share = (item: LimitItem) => (item.limit === 0 ? null : Math.min(100, ((item.used ?? 0) / item.limit) * 100));

// Red and amber are for what stops work when it is full: a budget, the disk. A full cache is normal.
function tone(item: LimitItem, pct: number): string {
  const stops = item.unit === 'tokens' || item.unit === 'calls' || item.key.startsWith('storage.');
  if (stops && pct >= 90) return 'var(--status-failure)';
  if (stops && pct >= 70) return 'var(--status-warning)';
  return 'var(--accent-primary)';
}

const Bar: React.FC<{ item: LimitItem }> = ({ item }) => {
  const pct = share(item);
  return pct === null ? null : (
    <div css={trackStyle}>
      <div css={fillStyle} style={{ width: `${pct}%`, background: tone(item, pct) }} />
    </div>
  );
};

/** A running total as a tile: what is used, of what, and how full. */
export const Stat: React.FC<{ item: LimitItem; note?: string }> = ({ item, note }) => (
  <div css={statStyle} title={item.note}>
    <div css={statNameStyle}>{item.label}</div>
    <div>
      <b>{used(item)}</b> <span css={mutedStyle}>of {outOf(item)}</span>
    </div>
    <Bar item={item} />
    {note && <div css={mutedStyle}>{note}</div>}
  </div>
);

/** A running total as a row. */
export const LimitMeter: React.FC<{ item: LimitItem }> = ({ item }) => (
  <div css={meterStyle} title={item.note}>
    <div css={meterRowStyle}>
      <span>{item.label}</span>
      <span>
        {used(item)} <span css={mutedStyle}>of {outOf(item)}</span>
      </span>
    </div>
    <Bar item={item} />
  </div>
);

/** The page's sections, side by side in its header. */
export const PageTabs = <K extends string>({ tabs, tab, onPick }: { tabs: [K, React.ReactNode][]; tab: K; onPick: (k: K) => void }) => (
  <div css={tabsStyle} role="tablist">
    {tabs.map(([k, name]) => (
      <button key={k} role="tab" aria-selected={tab === k} css={[tabStyle, tab === k && tabOnStyle]} onClick={() => onPick(k)}>
        {name}
      </button>
    ))}
  </div>
);

/** A figure with its name over it and what it counts under it. */
export const Figure: React.FC<{ name: string; value: string; note?: string; bad?: boolean }> = ({ name, value, note, bad }) => (
  <div css={statStyle}>
    <div css={statNameStyle}>{name}</div>
    <b style={bad ? { color: 'var(--status-failure)' } : undefined}>{value}</b>
    {note && <div css={mutedStyle}>{note}</div>}
  </div>
);

export const Card: React.FC<{ title: string; hint?: string; aside?: React.ReactNode; children: React.ReactNode }> = ({ title, hint, aside, children }) => (
  <section css={cardStyle}>
    <div css={cardHeadStyle}>
      <h2>{title}</h2>
      {aside}
    </div>
    {hint && <p css={cardHintStyle}>{hint}</p>}
    {children}
  </section>
);

const tabsStyle = css`
  display: flex;
  gap: 2px;
  margin-right: auto;
  padding: 2px;
  border: 1px solid var(--border-default);
  border-radius: var(--radius);
`;

const tabStyle = css`
  padding: 5px 14px;
  border: none;
  border-radius: var(--radius);
  background: transparent;
  color: var(--text-muted);
  font-size: 12.5px;
  cursor: pointer;

  &:hover {
    color: var(--text-primary);
  }
`;

const tabOnStyle = css`
  background: var(--bg-elevated);
  color: var(--text-primary);
`;

const statStyle = css`
  padding: 10px 14px;
  border: 1px solid var(--border-default);
  border-radius: var(--radius);
  background: var(--card-bg);
  font-size: 12px;

  b {
    color: var(--text-primary);
    font-size: 22px;
    font-weight: 600;
  }
`;

const statNameStyle = css`
  color: var(--text-secondary);
`;

const mutedStyle = css`
  color: var(--text-muted);
  font-size: 11.5px;
`;

const trackStyle = css`
  height: 4px;
  margin: 6px 0 4px;
  border-radius: var(--radius);
  background: var(--bg-elevated);
  overflow: hidden;
`;

const fillStyle = css`
  height: 100%;
  border-radius: var(--radius);
`;

const meterStyle = css`
  padding: 5px 0;
  font-size: 12.5px;
`;

const meterRowStyle = css`
  display: flex;
  justify-content: space-between;
  gap: 16px;
`;

const cardStyle = css`
  min-width: 0;
  padding: 14px 16px;
  border: 1px solid var(--border-default);
  border-radius: var(--radius);
  background: var(--card-bg);
`;

const cardHeadStyle = css`
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  margin-bottom: 8px;

  h2 {
    margin: 0;
    color: var(--text-primary);
    font-size: 13.5px;
    font-weight: 600;
  }
`;

const cardHintStyle = css`
  margin: -2px 0 10px;
  color: var(--text-muted);
  font-size: 12px;
`;
