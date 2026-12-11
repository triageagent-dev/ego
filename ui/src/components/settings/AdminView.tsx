import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { css } from '@emotion/react';
import { Button, Checkbox, Input, Modal, Popconfirm, Select, Table } from 'antd';
import { Check, Copy } from 'lucide-react';
import { createSender, deleteSender, getAdminOverview, listApiTokens, mintApiToken, mintSenderToken, revokeApiToken, revokeSenderToken } from '../../api/client';
import type { AdminOverview, AdminSender, AdminTenant, ListedApiToken } from '../../lib/types';
import { store, stored } from '../../lib/stored';
import { PageTitle } from '../shell/PageTitle';
import { Card, Figure, PageTabs } from './parts';
import { RANGES, storedHours, storeHours, TenantTrends } from './TenantTrends';
import { pageStyle, subtitleStyle, titleStyle } from '../ui/page';

// 1,234,567 -> 1.2M
function short(n: number): string {
  if (n >= 1e9) return `${(n / 1e9).toFixed(1)}B`;
  if (n >= 1e6) return `${(n / 1e6).toFixed(1)}M`;
  if (n >= 1e3) return `${(n / 1e3).toFixed(1)}k`;
  return String(n);
}

function ago(ms?: number): string {
  if (!ms) return '-';
  const s = Math.max(0, Math.round((Date.now() - ms) / 1000));
  if (s < 90) return `${s}s ago`;
  if (s < 5400) return `${Math.round(s / 60)}m ago`;
  if (s < 129600) return `${Math.round(s / 3600)}h ago`;
  return `${Math.round(s / 86400)}d ago`;
}

const day = (iso: string) => iso.slice(0, 10);

type AdminTab = 'tenants' | 'keys' | 'tokens';
const ADMIN_TABS: AdminTab[] = ['tenants', 'keys', 'tokens'];
const TAB_KEY = 'ego.admin.tab';
const PAGE_SIZES = [15, 30, 100];
const PAGE_SIZE_KEY = 'ego.admin.pageSize';

/** What a mint leaves on screen: an ingest token (a sender) or an API token (a name, a role and its tenants). */
type Minted =
  | { kind: 'ingest'; sender: string; tenant?: string; token: string }
  | { kind: 'api'; id: string; name: string; role: string; tenants: string[]; expiresAt: string; token: string };

/** The token is on screen once; ego keeps only its hash (an API token it does not keep at all). */
const MintedToken: React.FC<{ minted: Minted | null; onClose: () => void }> = ({ minted, onClose }) => {
  const [copied, setCopied] = useState(false);
  return (
    <Modal open={minted !== null} title={minted?.kind === 'api' ? 'API token' : 'ingest token'} onCancel={onClose} footer={<Button onClick={onClose}>Done</Button>} destroyOnClose>
      {minted && (
        <>
          {minted.kind === 'api' ? (
            <>
              <p css={hintStyle}>
                <b>{minted.name}</b>: {minted.role}, reads {minted.tenants.join(', ')} over the REST API as a bearer token, until {day(minted.expiresAt)}.
              </p>
              <p css={hintStyle}>
                Its id is <code css={monoStyle}>{minted.id}</code>: it is listed under API tokens below, where it can be revoked.
              </p>
              <p css={errorStyle}>It cannot be shown again. Copy it into a secret store now, never into a chat or a log. Closing this window removes it from the screen.</p>
            </>
          ) : (
            <p css={hintStyle}>
              For sender <b>{minted.sender}</b>
              {minted.tenant ? <> and tenant <b>{minted.tenant}</b></> : null}. It is shown once and cannot be read again: put it in a secret store now.
            </p>
          )}
          <div css={tokenBoxStyle}>
            <code css={tokenStyle}>{minted.token}</code>
            <Button
              size="small"
              icon={copied ? <Check size={14} /> : <Copy size={14} />}
              onClick={() => {
                void navigator.clipboard.writeText(minted.token);
                setCopied(true);
              }}
            >
              {copied ? 'Copied' : 'Copy'}
            </Button>
          </div>
        </>
      )}
    </Modal>
  );
};

/** A new key: for a sender that exists, or for a new one, which is registered first. */
const NewKey: React.FC<{ senders: string[]; initialSender?: string; onDone: (m: Minted) => void; onCancel: () => void }> = ({ senders, initialSender, onDone, onCancel }) => {
  const [sender, setSender] = useState(initialSender ?? '');
  const [tenant, setTenant] = useState('');
  const [tenantName, setTenantName] = useState('');
  const [label, setLabel] = useState('');
  const [mcp, setMcp] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  const submit = async () => {
    setBusy(true);
    setError('');
    try {
      const id = sender.trim();
      if (!senders.includes(id)) await createSender(id);
      const out = await mintSenderToken(id, {
        label: label.trim() || undefined,
        tenant: tenant.trim() || undefined,
        tenantName: tenantName.trim() || undefined,
        mcp,
      });
      onDone({ kind: 'ingest', sender: id, tenant: tenant.trim() || undefined, token: out.token });
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal open title="new key" onCancel={onCancel} onOk={submit} okText="Mint" okButtonProps={{ disabled: !sender.trim() || (tenantName.trim() !== '' && tenant.trim() === ''), loading: busy }} destroyOnClose>
      <div css={formStyle}>
        <label>
          <span css={fieldLabelStyle}>Sender</span>
          <Input value={sender} onChange={(e) => setSender(e.target.value)} placeholder="lowercase letters, digits and dashes" list="ego-senders" />
          <datalist id="ego-senders">{senders.map((s) => <option key={s} value={s} />)}</datalist>
          <span css={noteStyle}>{sender.trim() && !senders.includes(sender.trim()) ? 'A new sender: it is registered with this key.' : 'The source of the traces.'}</span>
        </label>
        <label>
          <span css={fieldLabelStyle}>Tenant</span>
          <Input value={tenant} onChange={(e) => setTenant(e.target.value)} placeholder="optional: every trace this key sends belongs to it" />
        </label>
        <label>
          <span css={fieldLabelStyle}>Tenant name</span>
          <Input value={tenantName} onChange={(e) => setTenantName(e.target.value)} placeholder="optional display name, needs a tenant" />
        </label>
        <label>
          <span css={fieldLabelStyle}>Label</span>
          <Input value={label} onChange={(e) => setLabel(e.target.value)} placeholder="what the key is for" />
        </label>
        <Checkbox checked={mcp} onChange={(e) => setMcp(e.target.checked)}>
          May also read back over /mcp
        </Checkbox>
        {error && <div css={errorStyle}>{error}</div>}
      </div>
    </Modal>
  );
};

const tenantCellStyle = css`
  display: flex;
  align-items: flex-start;
  gap: 10px;
`;

const swatchStyle = css`
  flex: none;
  width: 11px;
  height: 11px;
  margin-top: 5px;
  border-radius: 2px;
`;

const pickableRowsStyle = css`
  tbody tr {
    cursor: pointer;
  }
  tbody tr.picked > td {
    background: var(--bg-selected);
  }
`;

const byNumber =(pick: (t: AdminTenant) => number) => (a: AdminTenant, b: AdminTenant) => pick(a) - pick(b);
const nameOf = (t: AdminTenant) => (t.name || t.label).toLowerCase();

const TenantsTab: React.FC<{ data: AdminOverview; hours: number; onHours: (hours: number) => void }> = ({ data, hours, onHours }) => {
  const [query, setQuery] = useState('');
  const [sender, setSender] = useState<string | undefined>();
  const [withTraffic, setWithTraffic] = useState(false);
  // Each tenant's line colour in the trend chart, so the rows below it are its legend.
  const [colors, setColors] = useState<Map<string, string>>(new Map());

  const senders = useMemo(() => [...new Set(data.tenants.map((t) => t.sender).filter((x): x is string => !!x))].sort(), [data.tenants]);
  const rows = useMemo(() => {
    const q = query.trim().toLowerCase();
    return data.tenants.filter(
      (t) =>
        (!q || t.key.toLowerCase().includes(q) || (t.name ?? '').toLowerCase().includes(q)) &&
        (!sender || t.sender === sender) &&
        (!withTraffic || t.calls > 0),
    );
  }, [data.tenants, query, sender, withTraffic]);
  // The row picked as the chart's highlighted line; a filter that hides the row drops the pick.
  const [picked, setPicked] = useState<string | null>(null);
  const selected = rows.some((t) => t.key === picked) ? picked : null;

  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(() => PAGE_SIZES.find((n) => n === Number(stored(PAGE_SIZE_KEY))) ?? PAGE_SIZES[0]);
  // A narrowed list starts at its first page again.
  const narrow = <T,>(set: (v: T) => void) => (v: T) => {
    set(v);
    setPage(1);
  };

  const sum = (pick: (t: AdminTenant) => number) => data.tenants.reduce((n, t) => n + pick(t), 0);
  const window = `last ${RANGES.find((r) => r.hours === hours)?.label ?? `${hours}h`}`;
  const calls = sum((t) => t.calls);
  const errors = sum((t) => t.errors);

  return (
    <>
      <div css={figuresStyle}>
        <Figure name="Tenants" value={String(data.tenants.length)} note={`${data.tenants.filter((t) => t.calls > 0).length} with calls in the ${window}`} />
        <Figure name="Calls" value={short(calls)} note={window} />
        <Figure name="Tokens" value={short(sum((t) => t.inputTokens + t.outputTokens))} note={`${short(sum((t) => t.inputTokens))} in · ${short(sum((t) => t.outputTokens))} out`} />
        <Figure name="Failed calls" value={short(errors)} note={calls ? `${((errors / calls) * 100).toFixed(1)}% of calls` : window} bad={errors > 0} />
      </div>
      <TenantTrends tenants={rows} hours={hours} onHours={onHours} onColors={setColors} selected={selected} />
      <Card
        title={rows.length === data.tenants.length ? `Tenants (${rows.length})` : `Tenants (${rows.length} of ${data.tenants.length})`}
        hint="Click a column to sort, a row to pick its line in the chart."
        aside={
          <div css={filtersStyle}>
            <Input.Search allowClear placeholder="search name, sender or tenant" value={query} onChange={(e) => narrow(setQuery)(e.target.value)} style={{ width: 260 }} />
            <Select allowClear placeholder="all senders" value={sender} onChange={narrow(setSender)} style={{ minWidth: 150 }} options={senders.map((x) => ({ value: x, label: x }))} />
            <Checkbox checked={withTraffic} onChange={(e) => narrow(setWithTraffic)(e.target.checked)}>
              with calls
            </Checkbox>
          </div>
        }
      >
        <Table<AdminTenant>
          size="small"
          rowKey="key"
          scroll={{ x: 'max-content' }}
          pagination={{
            current: page,
            pageSize,
            pageSizeOptions: PAGE_SIZES,
            showSizeChanger: rows.length > PAGE_SIZES[0],
            hideOnSinglePage: rows.length <= PAGE_SIZES[0],
            showTotal: (total, [from, to]) => `${from}–${to} of ${total}`,
            onChange: (next, size) => {
              setPage(size === pageSize ? next : 1);
              setPageSize(size);
              store(PAGE_SIZE_KEY, String(size));
            },
          }}
          dataSource={rows}
          showSorterTooltip={false}
          css={pickableRowsStyle}
          rowClassName={(t) => (t.key === selected ? 'picked' : '')}
          onRow={(t) => ({ onClick: () => setPicked(t.key === selected ? null : t.key), title: colors.has(t.key) ? 'click to pick its line in the chart' : undefined })}
        columns={[
          {
            title: 'tenant',
            sorter: (a, b) => nameOf(a).localeCompare(nameOf(b)),
            render: (_, t) => (
              <div css={tenantCellStyle}>
                <span css={swatchStyle} style={{ background: colors.get(t.key) ?? 'transparent' }} title={colors.has(t.key) ? 'its line in the chart' : 'no data in the chart'} />
                <div>
                  <div>{t.name || t.label}</div>
                  <div css={monoStyle}>{t.key}</div>
                </div>
              </div>
            ),
          },
          { title: 'sessions', dataIndex: 'sessions', align: 'right', sorter: byNumber((t) => t.sessions) },
          { title: 'calls', dataIndex: 'calls', align: 'right', sorter: byNumber((t) => t.calls), defaultSortOrder: 'descend', render: (n: number) => short(n) },
          { title: 'errors', dataIndex: 'errors', align: 'right', sorter: byNumber((t) => t.errors), render: (n: number) => (n ? <span css={badStyle}>{short(n)}</span> : '-') },
          { title: 'tokens in', dataIndex: 'inputTokens', align: 'right', sorter: byNumber((t) => t.inputTokens), render: (n: number) => short(n) },
          { title: 'tokens out', dataIndex: 'outputTokens', align: 'right', sorter: byNumber((t) => t.outputTokens), render: (n: number) => short(n) },
          { title: 'last call', dataIndex: 'lastCall', align: 'right', sorter: byNumber((t) => t.lastCall ?? 0), render: (n?: number) => ago(n) },
          { title: 'keys', dataIndex: 'tokens', align: 'right', sorter: byNumber((t) => t.tokens), render: (n: number) => n || '-' },
        ]}
        />
      </Card>
    </>
  );
};

/** A new API token for a service that reads ego's REST API: viewer or member, limited to the tenants named. */
const NewApiToken: React.FC<{ onDone: (m: Minted) => void; onCancel: () => void }> = ({ onDone, onCancel }) => {
  const [name, setName] = useState('');
  const [role, setRole] = useState<'viewer' | 'member'>('viewer');
  const [tenants, setTenants] = useState('');
  const [days, setDays] = useState('90');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  const list = tenants.split(',').map((t) => t.trim()).filter(Boolean);
  const ttlDays = Number(days);
  const valid = name.trim() !== '' && list.length > 0 && !list.includes('*') && Number.isInteger(ttlDays) && ttlDays >= 1 && ttlDays <= 365;

  const submit = async () => {
    setBusy(true);
    setError('');
    try {
      const out = await mintApiToken({ name: name.trim(), role, tenants: list, ttlDays });
      onDone({ kind: 'api', id: out.id, name: out.name, role: out.role, tenants: out.tenants, expiresAt: out.expiresAt, token: out.token });
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal open title="Mint API token" onCancel={onCancel} onOk={submit} okText="Mint" okButtonProps={{ disabled: !valid, loading: busy }} destroyOnClose>
      <div css={formStyle}>
        <p css={noteStyle}>For a service that reads ego's REST API. It is never an admin token, and it reads only the tenants named here.</p>
        <label>
          <span css={fieldLabelStyle}>Name</span>
          <Input value={name} onChange={(e) => setName(e.target.value)} placeholder="what the token is for, e.g. reporting-service" />
        </label>
        <label>
          <span css={fieldLabelStyle}>Role</span>
          <Select
            value={role}
            onChange={setRole}
            style={{ width: '100%' }}
            options={[
              { value: 'viewer', label: 'viewer: reads only' },
              { value: 'member', label: 'member: reads and writes' },
            ]}
          />
        </label>
        <label>
          <span css={fieldLabelStyle}>Tenants</span>
          <Input value={tenants} onChange={(e) => setTenants(e.target.value)} placeholder="comma-separated: sender/tenant or sender/*" />
          <span css={noteStyle}>Required. "*" (every tenant) is refused.</span>
        </label>
        <label>
          <span css={fieldLabelStyle}>Days</span>
          <Input value={days} onChange={(e) => setDays(e.target.value)} inputMode="numeric" placeholder="1 to 365" />
        </label>
        {error && <div css={errorStyle}>{error}</div>}
      </div>
    </Modal>
  );
};

/** The API tokens admins minted: who minted each, what it reads, and Revoke. A token minted on the command line is not here. */
const ApiTokens: React.FC<{ onError: (e: string) => void; onMint: () => void }> = ({ onError, onMint }) => {
  const [rows, setRows] = useState<ListedApiToken[] | null>(null);
  const load = useCallback(async () => {
    try {
      setRows(await listApiTokens());
    } catch (e) {
      onError(e instanceof Error ? e.message : String(e));
    }
  }, [onError]);
  useEffect(() => {
    void load();
  }, [load]);
  const date = (s: number) => new Date(s * 1000).toISOString().slice(0, 10);
  return (
    <Card
      title="API tokens"
      hint="For services that read the REST API. Revoking a person also revokes the tokens they minted."
      aside={<Button type="primary" size="small" onClick={onMint}>Mint API token</Button>}
    >
      {rows === null ? null : rows.length === 0 ? (
        <div css={noteStyle}>No API token.</div>
      ) : (
        <Table
          size="small"
          rowKey="id"
          pagination={false}
          showHeader={false}
          dataSource={rows}
          columns={[
            { render: (_, t) => <span>{t.name}</span> },
            { render: (_, t) => <span css={monoStyle}>{t.id}</span> },
            { render: (_, t) => <span css={monoStyle}>{`${t.role}: ${t.tenants.join(', ')}`}</span> },
            { render: (_, t) => <span css={noteStyle}>{`by ${t.minter || 'unknown'}, ${date(t.issuedAt)} to ${date(t.expiresAt)}`}</span> },
            {
              align: 'right',
              render: (_, t) =>
                t.revoked ? (
                  <span css={noteStyle}>revoked</span>
                ) : (
                  <Popconfirm
                    title="Revoke this API token?"
                    description="What uses it is refused at once."
                    okText="Revoke"
                    okButtonProps={{ danger: true }}
                    onConfirm={async () => {
                      try {
                        await revokeApiToken(t.id, t.expiresAt);
                        await load();
                      } catch (e) {
                        onError(e instanceof Error ? e.message : String(e));
                      }
                    }}
                  >
                    <Button size="small" type="link" danger>
                      Revoke
                    </Button>
                  </Popconfirm>
                ),
            },
          ]}
        />
      )}
    </Card>
  );
};

/** The API tokens tab: the list, and the dialogs that mint one and show it once. */
const ApiTokensTab: React.FC = () => {
  const [minting, setMinting] = useState(false);
  const [minted, setMinted] = useState<Minted | null>(null);
  const [error, setError] = useState('');
  const [version, setVersion] = useState(0);
  return (
    <>
      {error && <div css={errorStyle}>{error}</div>}
      <ApiTokens key={version} onError={setError} onMint={() => setMinting(true)} />
      {minting && (
        <NewApiToken
          onCancel={() => setMinting(false)}
          onDone={(m) => {
            setMinting(false);
            setMinted(m);
            setVersion((n) => n + 1);
          }}
        />
      )}
      <MintedToken key={minted?.token} minted={minted} onClose={() => setMinted(null)} />
    </>
  );
};

const KeysTab: React.FC<{ data: AdminOverview; reload: () => void }> = ({ data, reload }) => {
  const [newKeyFor, setNewKeyFor] = useState<string | null>(null);
  const [minted, setMinted] = useState<Minted | null>(null);
  const [error, setError] = useState('');
  const [query, setQuery] = useState('');

  const run = async (action: () => Promise<void>) => {
    setError('');
    try {
      await action();
      reload();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  };

  const ids = data.senders.map((s) => s.id);
  // A sender shows when its id matches, or with only the keys whose label or tenant match.
  const q = query.trim().toLowerCase();
  const shown = data.senders
    .map((s) => (!q || s.id.toLowerCase().includes(q) ? s : { ...s, tokens: s.tokens.filter((t) => `${t.label ?? ''} ${t.tenant ?? ''}`.toLowerCase().includes(q)) }))
    .filter((s) => !q || s.id.toLowerCase().includes(q) || s.tokens.length > 0);
  return (
    <>
      <div css={filterBarStyle}>
        <Input.Search allowClear placeholder="search sender, label or tenant" value={query} onChange={(e) => setQuery(e.target.value)} style={{ maxWidth: 320 }} />
        <span css={noteStyle}>{shown.length === data.senders.length ? `${shown.length} senders` : `${shown.length} of ${data.senders.length}`}</span>
        <span css={{ flex: 1 }} />
        <Button type="primary" size="small" onClick={() => setNewKeyFor('')}>New key</Button>
      </div>
      <p css={hintStyle}>A key lets a sender's traces in. A key bound to a tenant puts everything it sends in that tenant.</p>
      {error && <div css={errorStyle}>{error}</div>}
      {data.senders.length === 0 && <div css={noteStyle}>No sender yet.</div>}
      {shown.map((s: AdminSender) => (
        <section key={s.id} css={senderStyle}>
          <header css={senderHeadStyle}>
            <span css={monoStyle}>{s.id}</span>
            <span css={noteStyle}>since {day(s.createdAt)}</span>
            <span css={{ flex: 1 }} />
            <Button size="small" onClick={() => setNewKeyFor(s.id)}>New key</Button>
            <Popconfirm title={`Delete sender ${s.id}?`} description="Its keys stop working. Its sessions stay." okText="Delete" okButtonProps={{ danger: true }} onConfirm={() => run(() => deleteSender(s.id))}>
              <Button size="small" danger>Delete</Button>
            </Popconfirm>
          </header>
          {s.tokens.length === 0 ? (
            <div css={noteStyle}>No key.</div>
          ) : (
            <Table
              size="small"
              rowKey="id"
              pagination={false}
              showHeader={false}
              dataSource={s.tokens}
              columns={[
                { render: (_, t) => <span>{t.label || <span css={noteStyle}>no label</span>}</span> },
                { render: (_, t) => <span css={monoStyle}>{t.tenant ? `tenant ${t.tenant}` : 'any tenant'}</span> },
                { render: (_, t) => (t.mcp ? 'send and read' : 'send only') },
                { render: (_, t) => <span css={noteStyle}>{day(t.createdAt)}</span> },
                {
                  align: 'right',
                  render: (_, t) => (
                    <Popconfirm title="Revoke this key?" description="What uses it is refused at once." okText="Revoke" okButtonProps={{ danger: true }} onConfirm={() => run(() => revokeSenderToken(s.id, t.id))}>
                      <Button size="small" type="link" danger>Revoke</Button>
                    </Popconfirm>
                  ),
                },
              ]}
            />
          )}
        </section>
      ))}
      {newKeyFor !== null && (
        <NewKey
          senders={ids}
          initialSender={newKeyFor || undefined}
          onCancel={() => setNewKeyFor(null)}
          onDone={(m) => {
            setNewKeyFor(null);
            setMinted(m);
            reload();
          }}
        />
      )}
      <MintedToken key={minted?.token} minted={minted} onClose={() => setMinted(null)} />
    </>
  );
};

/** The admin page: every tenant with its figures, and every sender with its keys. */
export const AdminView: React.FC = () => {
  const [data, setData] = useState<AdminOverview | null>(null);
  const [error, setError] = useState('');

  // One range for the chart and the table's figures; the old rows stay on screen while the new ones load.
  const [hours, setHoursState] = useState(storedHours);
  const setHours = (h: number) => {
    setHoursState(h);
    storeHours(h);
  };
  // Only the newest request lands, so a quick change of range cannot be overwritten by a slower, older answer.
  const latest = useRef(0);
  const load = useCallback(async () => {
    const mine = ++latest.current;
    try {
      const next = await getAdminOverview(hours);
      if (mine === latest.current) {
        setData(next);
        setError('');
      }
    } catch (e) {
      if (mine === latest.current) setError(e instanceof Error ? e.message : String(e));
    }
  }, [hours]);
  useEffect(() => {
    void load();
  }, [load]);

  const [tab, setTabState] = useState<AdminTab>(() => ADMIN_TABS.find((k) => k === stored(TAB_KEY)) ?? 'tenants');
  const setTab = (t: AdminTab) => {
    setTabState(t);
    store(TAB_KEY, t);
  };
  const keys = data?.senders.reduce((n, s) => n + s.tokens.length, 0);

  return (
    <div css={pageStyle}>
      <header css={headerRowStyle}>
        <PageTitle>
          <h1 css={titleStyle}>admin</h1>
          <p css={subtitleStyle}>every tenant with its figures, and the keys that let a sender's traces in</p>
        </PageTitle>
        <PageTabs<AdminTab>
          tab={tab}
          onPick={setTab}
          tabs={[
            ['tenants', data ? `Tenants ${data.tenants.length}` : 'Tenants'],
            ['keys', keys === undefined ? 'Keys' : `Keys ${keys}`],
            ['tokens', 'API tokens'],
          ]}
        />
      </header>
      <div css={bodyStyle}>
        {error && <div css={errorStyle}>{error}</div>}
        {data === null && !error && <div css={noteStyle}>Loading…</div>}
        {data && tab === 'tenants' && <TenantsTab data={data} hours={hours} onHours={setHours} />}
        {data && tab === 'keys' && <KeysTab data={data} reload={() => void load()} />}
        {data && tab === 'tokens' && <ApiTokensTab />}
      </div>
    </div>
  );
};

const bodyStyle = css`
  display: flex;
  flex-direction: column;
  gap: 14px;
  max-width: 1100px;
`;

const headerRowStyle = css`
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin-bottom: 14px;
`;

const figuresStyle = css`
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(180px, 1fr));
  gap: 10px;
`;

const filtersStyle = css`
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px;
`;

const badStyle = css`
  color: var(--status-failure);
`;

const hintStyle = css`
  margin: 0 0 12px;
  color: var(--text-muted);
  font-size: 12px;
`;

const noteStyle = css`
  color: var(--text-muted);
  font-size: 11.5px;
`;

const errorStyle = css`
  margin: 0 0 10px;
  color: var(--status-failure);
  font-size: 12px;
`;

const monoStyle = css`
  color: var(--text-secondary);
  font-family: var(--font-mono);
  font-size: 12px;
`;

const filterBarStyle = css`
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 12px;
  margin-bottom: 12px;
`;

const senderStyle = css`
  margin: 0 0 14px;
  padding: 10px 12px;
  border: 1px solid var(--border-default);
  border-radius: var(--radius);
`;

const senderHeadStyle = css`
  display: flex;
  align-items: center;
  gap: 10px;
  margin-bottom: 8px;
`;

const formStyle = css`
  display: flex;
  flex-direction: column;
  gap: 12px;
`;

const fieldLabelStyle = css`
  display: block;
  margin-bottom: 3px;
  color: var(--text-secondary);
  font-size: 12px;
`;

const tokenBoxStyle = css`
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 8px 10px;
  border: 1px solid var(--border-default);
  border-radius: var(--radius);
  background: var(--bg-elevated);
`;

const tokenStyle = css`
  flex: 1;
  min-width: 0;
  overflow-wrap: anywhere;
  font-family: var(--font-mono);
  font-size: 12px;
`;
