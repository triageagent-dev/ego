import React, { useCallback, useEffect, useMemo, useState } from 'react';
import { css } from '@emotion/react';
import { Button, Input, InputNumber, Select } from 'antd';
import { Plus, X } from 'lucide-react';
import { getOnlineJobs, listMetrics, listRubricSets, resetOnlineJobs, saveOnlineJobs } from '../../api/client';
import { RUBRIC_KIND_OF } from '../../lib/eval-config';
import type { MetricMetadata, OnlineJob, OnlineJobs, RubricSet } from '../../lib/types';
import { AVAILABLE_METRICS } from '../../lib/types';
import { Card } from './parts';

const DEFAULT_TURNS = 3;

// What a live session can be scored with: no golden conversation and not Vertex's managed service, whose cost the
// server's budget cannot see.
function usable(m: MetricMetadata): boolean {
  return !m.requiresEvalSet && !m.requiresGCP && m.working !== false;
}

const sameRubrics = (a: string[] = [], b: string[] = []) => a.length === b.length && a.every((r, i) => r === b[i]);

/** The online loop's jobs: which kinds of session are scored, with which metrics, how many an hour. */
export const ScoringJobsPanel: React.FC<{ canEdit: boolean }> = ({ canEdit }) => {
  const [loaded, setLoaded] = useState<OnlineJobs | null>(null);
  const [rate, setRate] = useState(6);
  const [jobs, setJobs] = useState<OnlineJob[]>([]);
  const [open, setOpen] = useState<number | null>(null);
  const [metrics, setMetrics] = useState<MetricMetadata[]>(AVAILABLE_METRICS.filter(usable));
  const [rubricSets, setRubricSets] = useState<RubricSet[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [unavailable, setUnavailable] = useState(false);

  const adopt = useCallback((j: OnlineJobs) => {
    setLoaded(j);
    setRate(j.perKindPerHour);
    setJobs(j.profiles);
    setOpen(null);
  }, []);

  useEffect(() => {
    getOnlineJobs().then(adopt).catch(() => setUnavailable(true));
    listMetrics().then((ms) => setMetrics(ms.filter(usable))).catch(() => undefined);
    listRubricSets().then(setRubricSets).catch(() => undefined);
  }, [adopt]);

  const dirty = useMemo(
    () => loaded !== null && JSON.stringify({ rate, jobs }) !== JSON.stringify({ rate: loaded.perKindPerHour, jobs: loaded.profiles }),
    [loaded, rate, jobs],
  );

  if (unavailable) return <div css={noteStyle}>Not available: online scoring is off on this server, or this account may not see it.</div>;
  if (loaded === null) return <div css={noteStyle}>Loading…</div>;

  const update = (i: number, patch: Partial<OnlineJob>) => setJobs(jobs.map((j, k) => (k === i ? { ...j, ...patch } : j)));
  const add = (kind: string) => {
    setJobs([...jobs, { kind, evaluators: [] }]);
    setOpen(jobs.length);
  };
  const setMetricNames = (i: number, names: string[]) =>
    update(i, { evaluators: names.map((name) => jobs[i].evaluators.find((e) => e.name === name) ?? { name }) });
  const setRubrics = (i: number, metric: string, rubrics: string[]) =>
    update(i, { evaluators: jobs[i].evaluators.map((e) => (e.name === metric ? { ...e, rubrics } : e)) });

  const run = async (action: () => Promise<OnlineJobs>) => {
    setBusy(true);
    setError('');
    try {
      adopt(await action());
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const missing = jobs.some((j) => !j.kind.trim() || j.evaluators.length === 0);
  const unscored = loaded.unscored.filter((u) => !jobs.some((j) => j.kind === u.kind));

  const name = (metric: string) => metric.replace(/_v\d+$/, '');
  const turns = (j: OnlineJob) => j.maxInvocations ?? DEFAULT_TURNS;

  return (
    <div css={panelStyle}>
      <Card
        title={`Scoring jobs (${jobs.length})`}
        hint="Each job scores a sample of finished sessions; the scores feed quality, alerts and findings."
        aside={canEdit && <Button size="small" icon={<Plus size={12} />} onClick={() => add('')}>Add a job</Button>}
      >
        {jobs.length === 0 && <div css={noteStyle}>No jobs: nothing is being scored.</div>}
        {jobs.length > 0 && (
          <div css={headStyle}>
            <span>Kind</span>
            <span>Workspace</span>
            <span>Scored with</span>
            <span>How often</span>
            <span />
          </div>
        )}
        {jobs.map((job, i) => (
          <div key={i} css={[jobStyle, open === i && jobOpenStyle]}>
            <div css={rowStyle} role="button" tabIndex={0} aria-expanded={open === i} onClick={() => setOpen(open === i ? null : i)} onKeyDown={(e) => {
              // Keys on the row itself only: Enter on its remove button must not open the row too.
              if (e.target !== e.currentTarget || (e.key !== 'Enter' && e.key !== ' ')) return;
              e.preventDefault();
              setOpen(open === i ? null : i);
            }}>
              <span css={kindStyle}>{job.kind || 'new job'}</span>
              <span css={job.tenant ? tenantStyle : metaStyle}>{job.tenant || 'every'}{job.service ? ` · ${job.service}` : ''}</span>
              <span css={chipsStyle}>
                {job.evaluators.length === 0 && <span css={warnStyle}>no metric yet</span>}
                {job.evaluators.map((e) => <span key={e.name} css={metricStyle}>{name(e.name)}</span>)}
              </span>
              <span css={rateStyle}>
                {job.perHour ?? rate} an hour{job.perDay ? `, ${job.perDay} a day` : ''}
                <span css={metaStyle}>last {turns(job)} turn{turns(job) === 1 ? '' : 's'}</span>
              </span>
              {canEdit ? (
                <button
                  css={removeStyle}
                  onClick={(e) => {
                    e.stopPropagation();
                    setJobs(jobs.filter((_, k) => k !== i));
                    setOpen(null);
                  }}
                  title="Remove this job"
                  aria-label="Remove this job"
                >
                  <X size={14} />
                </button>
              ) : <span />}
            </div>
          {open === i && (
            <fieldset css={editorStyle} disabled={!canEdit}>
              <label css={labelStyle}>Kind of session</label>
              <Input size="small" value={job.kind} onChange={(e) => update(i, { kind: e.target.value })} placeholder="chat, or a pattern like *-spot" />
              <label css={labelStyle}>Workspace (empty: every one)</label>
              <Input size="small" value={job.tenant ?? ''} onChange={(e) => update(i, { tenant: e.target.value || undefined })} placeholder="every workspace" />
              <label css={labelStyle}>Scored with</label>
              <Select
                size="small"
                mode="multiple"
                value={job.evaluators.map((e) => e.name)}
                onChange={(names) => setMetricNames(i, names)}
                options={metrics.map((m) => ({ value: m.name, label: m.name, title: m.description }))}
                placeholder="one or more metrics"
              />
              {job.evaluators.filter((e) => RUBRIC_KIND_OF[e.name]).map((e) => {
                const options = rubricSets.filter((s) => s.kind === RUBRIC_KIND_OF[e.name]);
                const chosen = options.find((s) => sameRubrics(s.rubrics, e.rubrics));
                return (
                  <React.Fragment key={e.name}>
                    <label css={labelStyle}>Rubrics for {e.name.replace(/_v\d+$/, '')}</label>
                    <Select
                      size="small"
                      value={chosen?.rubricSetId}
                      onChange={(id) => setRubrics(i, e.name, options.find((s) => s.rubricSetId === id)?.rubrics ?? [])}
                      options={options.map((s) => ({ value: s.rubricSetId, label: `${s.name} (${s.rubrics.length})` }))}
                      placeholder={e.rubrics?.length ? `${e.rubrics.length} written in the server's configuration` : 'pick a rubric set'}
                      notFoundContent="No rubric sets of this kind; write one on the evaluate page."
                    />
                    {!e.rubrics?.length && <div css={warnStyle}>This metric needs rubrics.</div>}
                  </React.Fragment>
                );
              })}
              <div css={pairStyle}>
                <div>
                  <label css={labelStyle}>Sessions an hour</label>
                  <InputNumber size="small" min={0.1} step={1} value={job.perHour} placeholder={String(rate)} onChange={(v) => update(i, { perHour: v ?? undefined })} />
                </div>
                <div>
                  <label css={labelStyle}>Last turns scored</label>
                  <InputNumber size="small" min={1} max={20} step={1} value={job.maxInvocations} placeholder={String(DEFAULT_TURNS)} onChange={(v) => update(i, { maxInvocations: v ?? undefined })} />
                </div>
              </div>
            </fieldset>
          )}
          </div>
        ))}
        {canEdit && (
          <div css={defaultStyle}>
            <span css={labelStyle}>Default sessions an hour, per kind and workspace</span>
            <InputNumber size="small" min={0.1} step={1} value={rate} onChange={(v) => setRate(v ?? 6)} />
            {loaded.source === 'stored' && !dirty && (
              <Button size="small" loading={busy} onClick={() => run(resetOnlineJobs)} title="Drop what was saved here and score as the server's configuration says">
                Use the server's configuration
              </Button>
            )}
          </div>
        )}
      </Card>

      {unscored.length > 0 && (
        <Card title="Not scored" hint={canEdit ? 'Sessions arrive that no job covers. Click a kind to add one.' : 'Sessions arrive that no job covers.'}>
          <div css={unscoredStyle}>
            {unscored.map((u) => (
              <button key={u.kind} css={chipStyle} disabled={!canEdit} onClick={() => add(u.kind)}>
                {canEdit && <Plus size={11} />} {u.kind} <span css={metaStyle}>{u.sessions} session{u.sessions === 1 ? '' : 's'}</span>
              </button>
            ))}
          </div>
        </Card>
      )}

      {canEdit && dirty && (
        <div css={saveBarStyle}>
          <span>{missing ? 'Every job needs a kind and at least one metric.' : 'Unsaved changes'}</span>
          <Button size="small" onClick={() => adopt(loaded)}>Discard</Button>
          <Button size="small" type="primary" loading={busy} disabled={missing} onClick={() => run(() => saveOnlineJobs({ perKindPerHour: rate, profiles: jobs }))}>
            Save
          </Button>
        </div>
      )}
      {error && <div css={errorStyle}>{error}</div>}
    </div>
  );
};

const panelStyle = css`
  display: flex;
  flex-direction: column;
  gap: 14px;
`;

const noteStyle = css`
  padding: 6px 0;
  color: var(--text-secondary);
  font-size: 12px;
`;

const columns = 'minmax(90px, 1fr) minmax(90px, 1.2fr) minmax(0, 2.6fr) minmax(120px, 1.2fr) 24px';

const headStyle = css`
  display: grid;
  grid-template-columns: ${columns};
  gap: 12px;
  padding: 0 10px 6px;
  border-bottom: 1px solid var(--border-default);
  color: var(--text-muted);
  font-size: 11px;
  text-transform: uppercase;
  letter-spacing: 0.04em;
`;

const jobStyle = css`
  border-bottom: 1px solid var(--border);
  font-size: 12.5px;
`;

const jobOpenStyle = css`
  background: var(--bg-elevated);
`;

const rowStyle = css`
  display: grid;
  grid-template-columns: ${columns};
  align-items: center;
  gap: 12px;
  padding: 9px 10px;
  cursor: pointer;

  &:hover {
    background: var(--bg-elevated);
  }
`;

const kindStyle = css`
  color: var(--text-primary);
  font-family: var(--font-mono);
  overflow-wrap: anywhere;
`;

const tenantStyle = css`
  color: var(--text-primary);
  overflow-wrap: anywhere;
`;

const metaStyle = css`
  color: var(--text-muted);
  font-size: 11px;
`;

const chipsStyle = css`
  display: flex;
  flex-wrap: wrap;
  gap: 4px;
  min-width: 0;
`;

const metricStyle = css`
  padding: 1px 7px;
  border: 1px solid var(--border-default);
  border-radius: var(--radius);
  font-family: var(--font-mono);
  font-size: 11px;
  overflow-wrap: anywhere;
`;

const rateStyle = css`
  display: flex;
  flex-direction: column;
`;

const removeStyle = css`
  display: inline-flex;
  justify-content: center;
  padding: 4px;
  border: none;
  background: transparent;
  color: var(--text-tertiary);
  cursor: pointer;

  &:hover {
    color: var(--status-failure);
  }
`;

const defaultStyle = css`
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px;
  padding-top: 12px;
`;

const saveBarStyle = css`
  position: sticky;
  bottom: 10px;
  display: flex;
  align-items: center;
  justify-content: flex-end;
  gap: 8px;
  padding: 10px 14px;
  border: 1px solid var(--accent-primary);
  border-radius: var(--radius);
  background: var(--card-bg);
  font-size: 12.5px;

  > span {
    margin-right: auto;
  }
`;

const editorStyle = css`
  display: flex;
  flex-direction: column;
  gap: 6px;
  min-width: 0;
  margin: 0;
  padding: 8px 10px 10px;
  border: none;
  border-top: 1px solid var(--border-default);
`;

const pairStyle = css`
  display: flex;
  flex-wrap: wrap;
  align-items: flex-end;
  gap: 16px;

  > div {
    display: flex;
    flex-direction: column;
    gap: 6px;
  }
`;

const unscoredStyle = css`
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
`;

const chipStyle = css`
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 4px 10px;
  border: 1px dashed var(--border-default);
  border-radius: var(--radius);
  background: transparent;
  color: var(--text-primary);
  font-family: var(--font-mono);
  font-size: 12px;
  cursor: pointer;

  &:hover:not(:disabled) {
    border-color: var(--accent-cyan);
  }
`;

const labelStyle = css`
  color: var(--text-muted);
  font-size: 11.5px;
`;

const warnStyle = css`
  color: var(--status-warning);
  font-size: 12px;
`;

const errorStyle = css`
  color: var(--status-failure);
  font-size: 12px;
`;
