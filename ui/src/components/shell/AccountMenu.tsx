import React, { useEffect, useRef, useState } from 'react';
import { css } from '@emotion/react';
import { ChevronDown, LogIn, LogOut, Settings, Shield, User } from 'lucide-react';
import { clearFlags } from '../../lib/flagged';
import { useMe } from '../../lib/me';
import { setSelection, useSelectedService, useSelectedTenant, useTenantOptions } from '../../lib/tenant';
import { TenantPicker } from './TenantPicker';

// The header's account menu: the tenant picker, the settings and the way out. It is there without a sign-in too (a
// local server has none), as the home of the tenant picker and the settings.
export const AccountMenu: React.FC = () => {
  const me = useMe();
  const options = useTenantOptions();
  const picked = useSelectedTenant();
  const pickedService = useSelectedService();
  const [open, setOpen] = useState(false);
  const rootRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    if (!open) return;
    const onDown = (e: MouseEvent) => {
      if (rootRef.current && !rootRef.current.contains(e.target as Node)) setOpen(false);
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== 'Escape') return;
      // Marks the key as taken, so the panel behind this popup stays open.
      e.preventDefault();
      setOpen(false);
    };
    document.addEventListener('mousedown', onDown);
    document.addEventListener('keydown', onKey);
    return () => {
      document.removeEventListener('mousedown', onDown);
      document.removeEventListener('keydown', onKey);
    };
  }, [open]);

  // What the views are limited to, shown on the button so a picked tenant is never forgotten.
  const pickedLabel = !picked
    ? ''
    : picked.endsWith('/*')
      ? `${picked.slice(0, -2)} · all`
      : (() => {
          const o = options?.find((x) => x.key === picked);
          const name = o ? o.name || o.label : picked;
          return pickedService ? `${name} › ${pickedService}` : name;
        })();

  const signedIn = !!me?.authenticated;
  const canSignIn = me?.authEnabled !== false && me !== null && !me.authenticated;

  return (
    <div css={rootStyle} ref={rootRef}>
      <button css={triggerStyle} onClick={() => setOpen((o) => !o)} aria-haspopup="menu" aria-expanded={open}>
        <User size={14} />
        {signedIn && <span css={nameStyle}>{me?.name ?? me?.username}</span>}
        {pickedLabel && <span css={tenantBadgeStyle} title={`Showing tenant ${pickedLabel}`}>{pickedLabel}</span>}
        <ChevronDown size={13} />
      </button>

      {open && (
        <div css={panelStyle} role="menu">
          {options && options.length > 0 && (
            <>
              <TenantPicker
                options={options}
                picked={picked}
                pickedService={pickedService}
                onPick={(key, service) => {
                  setSelection(key, service);
                  setOpen(false);
                }}
              />
              <div css={dividerStyle} />
            </>
          )}
          {signedIn && me?.role === 'none' && (
            <div css={rowStyle}>
              <span css={noAccessStyle} title="No role binding covers you: ask an admin to add your GitHub team">no access</span>
            </div>
          )}
          <div css={dividerStyle} />
          <button
            css={itemStyle}
            onClick={() => {
              location.hash = '#settings';
              setOpen(false);
            }}
          >
            <Settings size={14} />
            settings
          </button>
          {(!me?.authenticated || me.role === 'admin') && (
            <button
              css={itemStyle}
              onClick={() => {
                location.hash = '#admin';
                setOpen(false);
              }}
            >
              <Shield size={14} />
              admin
            </button>
          )}
          {(signedIn || canSignIn) && <div css={dividerStyle} />}
          {signedIn && (
            // A form post, not a link: logout changes state, and the server accepts it only as POST.
            <form method="post" action="/auth/logout" css={formStyle} onSubmit={clearFlags}>
              <button type="submit" css={itemStyle}>
                <LogOut size={14} />
                log out
              </button>
            </form>
          )}
          {canSignIn && (
            <a href="/auth/login" css={itemStyle}>
              <LogIn size={14} />
              log in
            </a>
          )}
        </div>
      )}
    </div>
  );
};

const rootStyle = css`
  position: relative;
`;

const triggerStyle = css`
  display: flex;
  align-items: center;
  gap: 8px;
  height: 30px;
  padding: 0 10px;
  border: 1px solid var(--border-default);
  border-radius: var(--radius);
  background: transparent;
  color: var(--text-secondary);
  font-family: var(--font-display);
  font-size: 0.8rem;
  cursor: pointer;

  &:hover {
    color: var(--text-primary);
    background: var(--bg-elevated);
  }
`;

const nameStyle = css`
  max-width: 160px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
`;

const panelStyle = css`
  position: absolute;
  right: 0;
  top: calc(100% + 6px);
  z-index: 50;
  width: 240px;
  max-height: calc(100vh - 70px);
  overflow-y: auto;
  padding: 6px;
  border: 1px solid var(--border-default);
  border-radius: var(--radius);
  background: var(--bg-surface);
  box-shadow: 0 6px 24px rgba(0, 0, 0, 0.35);
  font-family: var(--font-display);
  font-size: 0.76rem;
  color: var(--text-primary);
`;

const rowStyle = css`
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 5px 6px;
`;

const noAccessStyle = css`
  color: var(--status-failure);
`;

const dividerStyle = css`
  height: 1px;
  margin: 4px 0;
  background: var(--border-default);
`;

const formStyle = css`
  margin: 0;
`;

const itemStyle = css`
  display: flex;
  align-items: center;
  gap: 8px;
  width: 100%;
  padding: 5px 6px;
  border: none;
  border-radius: var(--radius);
  background: transparent;
  color: var(--text-secondary);
  font: inherit;
  text-decoration: none;
  text-align: left;
  cursor: pointer;

  &:hover {
    color: var(--text-primary);
    background: var(--bg-elevated);
  }
`;

const tenantBadgeStyle = css`
  max-width: 130px;
  padding: 0 6px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  border-radius: var(--radius);
  background: rgba(255, 106, 198, 0.1);
  color: var(--accent-magenta);
  font-size: 0.72rem;
  line-height: 18px;
`;
