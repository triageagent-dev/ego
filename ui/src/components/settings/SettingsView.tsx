import React, { useCallback, useState } from 'react';
import { css } from '@emotion/react';
import { getUsageLimits } from '../../api/client';
import { useLiveData } from '../../lib/connection';
import { useMe } from '../../lib/me';
import type { LimitItem } from '../../lib/types';
import { PageTitle } from '../shell/PageTitle';
import { errorStyle, pageStyle, subtitleStyle, titleStyle } from '../ui/page';
import { EvalLimitsPanel } from './EvalLimitsPanel';
import { EvalSettingsForm } from './EvalSettingsForm';
import { Card, LimitMeter, Stat } from './parts';
import { ScoringJobsPanel } from './ScoringJobsPanel';

type TabKey = 'scoring' | 'data' | 'evaluation';
const TABS: [TabKey, string][] = [['scoring', 'Scoring'], ['data', 'Data & storage'], ['evaluation', 'Evaluation']];
const TAB_KEY = 'ego.settings.tab';

function storedTab(): TabKey {
  try {
    const t = localStorage.getItem(TAB_KEY);
    return TABS.find(([k]) => k === t)?.[0] ?? 'scoring';
  } catch {
    return 'scoring';
  }
}

// What is kept and for how long, in the order a person asks: what agents send, then what ego makes of it.
const KEPT: [string, string][] = [
  ['sessions.retention', 'Sessions'],
  ['sessions.sampled_retention', 'Scored sessions'],
  ['runs.retention', 'Evaluation runs'],
  ['scores.retention', 'Scores and findings'],
  ['usage.retention', 'Token usage'],
];
const DISK = ['storage.database', 'storage.volume'];
const MEMORY = ['sessions.memory', 'sessions.memory_bytes', 'process.heap'];

export const SettingsView: React.FC = () => {
  const me = useMe();
  const admin = !me?.authenticated || me.role === 'admin';
  const [tab, setTab] = useState<TabKey>(storedTab);
  const [limits, setLimits] = useState<LimitItem[] | null>(null);
  const [error, setError] = useState<string | null>(null);

  const load = useCallback(async () => {
    try {
      setLimits(await getUsageLimits());
      setError(null);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  }, []);
  useLiveData('usage', load);

  const pick = (t: TabKey) => {
    setTab(t);
    try {
      localStorage.setItem(TAB_KEY, t);
    } catch {
      // storage unavailable: the tab still opens
    }
  };

  const all = limits ?? [];
  const byKey = (keys: string[]) => keys.flatMap((k) => all.filter((i) => i.key === k));
  const inGroup = (name: string) => all.filter((i) => i.group.toLowerCase() === name);
  const page = inGroup('evaluate page');

  return (
    <div css={pageStyle}>
      <header css={headerRowStyle}>
        <PageTitle>
          <h1 css={titleStyle}>settings</h1>
          <p css={subtitleStyle}>what ego scores, what it keeps and what an evaluation may use</p>
        </PageTitle>
        <div css={tabsStyle} role="tablist">
          {TABS.map(([k, name]) => (
            <button key={k} role="tab" aria-selected={tab === k} css={[tabStyle, tab === k && tabOnStyle]} onClick={() => pick(k)}>
              {name}
            </button>
          ))}
        </div>
      </header>

      {error && <div css={errorStyle}>{error}</div>}

      <div css={bodyStyle}>
        {tab === 'scoring' && (
          <>
            <div css={statsStyle}>
              {inGroup('live scoring').map((i) => <Stat key={i.key} item={i} note="resets 00:00 UTC" />)}
            </div>
            <ScoringJobsPanel canEdit={admin} />
          </>
        )}

        {tab === 'data' && (
          <>
            <Card title="How long data is kept" hint="Deleted once a day. Set where the server is installed.">
              <div css={keptStyle}>
                {KEPT.map(([key, name]) => {
                  const item = all.find((i) => i.key === key);
                  return item && (
                    <div key={key} css={keptTileStyle}>
                      <b>{item.limit === 0 ? 'forever' : item.limit}</b>
                      {item.limit !== 0 && <span css={unitStyle}> day{item.limit === 1 ? '' : 's'}</span>}
                      <div>{name}</div>
                    </div>
                  );
                })}
              </div>
            </Card>
            <div css={gridStyle}>
              {byKey(DISK).length > 0 && (
                <Card title="Disk">
                  {byKey(DISK).map((i) => <LimitMeter key={i.key} item={i} />)}
                </Card>
              )}
              <Card title="Memory" hint="A full cache is normal: the oldest sessions leave first.">
                {byKey(MEMORY).map((i) => <LimitMeter key={i.key} item={i} />)}
              </Card>
            </div>
          </>
        )}

        {tab === 'evaluation' && (
          <>
            <div css={statsStyle}>
              {page.filter((i) => i.used !== undefined).map((i) => <Stat key={i.key} item={i} />)}
            </div>
            <div css={gridStyle}>
              <div>
                <Card title="Your defaults" hint="Used by every evaluation you start; kept in this browser.">
                  <EvalSettingsForm showTrajectory />
                </Card>
                {page.some((i) => i.used === undefined) && (
                  <Card title="At most">
                    <div css={capsStyle}>
                      {page.filter((i) => i.used === undefined).map((i) => (
                        <div key={i.key} css={capStyle} title={i.note}>
                          <span>{i.label}</span>
                          <b>{i.limit === 0 ? 'no limit' : i.limit}</b>
                        </div>
                      ))}
                    </div>
                  </Card>
                )}
              </div>
              {admin && (
                <Card title="Member limits" hint="What one member may run, and each judge model's share of the day's budget.">
                  <EvalLimitsPanel />
                </Card>
              )}
            </div>
          </>
        )}
        {limits === null && !error && <div css={loadingStyle}>Loading…</div>}
      </div>
    </div>
  );
};

const statsStyle = css`
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(210px, 1fr));
  gap: 10px;
`;

const gridStyle = css`
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(420px, 1fr));
  gap: 14px;
  align-items: start;

  > div {
    display: flex;
    flex-direction: column;
    gap: 14px;
  }
`;

const headerRowStyle = css`
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin-bottom: 14px;
`;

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

const bodyStyle = css`
  display: flex;
  flex-direction: column;
  gap: 14px;
  max-width: 1100px;
`;

const keptStyle = css`
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(150px, 1fr));
  gap: 10px;
`;

const keptTileStyle = css`
  padding: 10px 12px;
  border: 1px solid var(--border-default);
  border-radius: var(--radius);
  color: var(--text-muted);
  font-size: 12px;

  b {
    color: var(--text-primary);
    font-size: 24px;
    font-weight: 600;
  }
`;

const unitStyle = css`
  color: var(--text-muted);
`;

const capsStyle = css`
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(210px, 1fr));
  gap: 0 20px;
`;

const capStyle = css`
  display: flex;
  justify-content: space-between;
  gap: 10px;
  padding: 5px 0;
  border-bottom: 1px solid var(--border);
  font-size: 12.5px;

  b {
    color: var(--text-primary);
    font-family: var(--font-mono);
    font-weight: 500;
  }
`;

const loadingStyle = css`
  color: var(--text-muted);
  font-size: 12px;
`;
