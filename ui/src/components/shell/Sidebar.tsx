import React, { useEffect, useState } from 'react';
import { css } from '@emotion/react';
import { Radio, Gauge, Play, FileJson, History, Coins, PanelLeftClose, PanelLeftOpen, ChevronDown, ChevronRight, Puzzle, Users, KeyRound, Server, Building2, CreditCard, Shield, Activity, Settings, Layers, Wallet } from 'lucide-react';
import { useTraceContext } from '../../context/TraceContext';
import type { ViewType } from '../../lib/types';
import { SidebarFailed } from './SidebarFailed';
import { SidebarFlags } from './SidebarFlags';
import { SidebarReview } from './SidebarReview';
import { SidebarUsage } from './SidebarUsage';
import { TABS, tabForView } from './routes';
import { extHash, extIdFromHash, useExtLayout, type ExtPanel } from '../../lib/ext';

const ICONS: Partial<Record<ViewType, React.ReactNode>> = {
  streaming: <Radio size={18} />,
  quality: <Gauge size={18} />,
  upload: <Play size={18} />,
  runs: <History size={18} />,
  usage: <Coins size={18} />,
  builder: <FileJson size={18} />,
};

// The icons a panel can name; any other name gets the puzzle piece.
const PANEL_ICONS: Record<string, React.ReactNode> = {
  users: <Users size={18} />,
  key: <KeyRound size={18} />,
  server: <Server size={18} />,
  building: <Building2 size={18} />,
  card: <CreditCard size={18} />,
  shield: <Shield size={18} />,
  activity: <Activity size={18} />,
  settings: <Settings size={18} />,
  layers: <Layers size={18} />,
  wallet: <Wallet size={18} />,
};
const panelIcon = (p: ExtPanel): React.ReactNode => PANEL_ICONS[p.icon ?? ''] ?? <Puzzle size={18} />;

const COLLAPSED_KEY = 'ego.sidebar.collapsed';
const ADMIN_OPEN_KEY = 'ego.sidebar.admin';

const readAdminOpen = (): boolean => {
  try {
    return localStorage.getItem(ADMIN_OPEN_KEY) === '1';
  } catch {
    return false;
  }
};

// The id of the panel the address names, kept current as the hash changes.
function useOpenPanel(): string | null {
  const [id, setId] = useState(() => extIdFromHash(location.hash));
  useEffect(() => {
    const onHash = () => setId(extIdFromHash(location.hash));
    window.addEventListener('hashchange', onHash);
    return () => window.removeEventListener('hashchange', onHash);
  }, []);
  return id;
}

const readCollapsed = (): boolean => {
  try {
    // Collapsed until the user opens it: only an explicit '0' keeps it open.
    return localStorage.getItem(COLLAPSED_KEY) !== '0';
  } catch {
    return true;
  }
};

// The views in a left sidebar, with the flags and the day's usage under them.
export const Sidebar: React.FC = () => {
  const { actions, state } = useTraceContext();
  const active = tabForView(state.currentView);
  const [collapsed, setCollapsed] = useState(readCollapsed);
  const { panels, first, landing, lift } = useExtLayout();
  const openPanel = useOpenPanel();
  const [adminOpen, setAdminOpen] = useState(readAdminOpen);
  const viewPanels = panels.filter((p) => !p.group);
  const adminPanels = panels.filter((p) => p.group === 'admin');
  const panelOnShow = state.currentView === 'ext' ? openPanel : null;
  // A panel under the toggle that is on show keeps it open, so the page never has an unlisted entry.
  const adminShown = adminOpen || adminPanels.some((p) => p.id === panelOnShow);
  const toggleAdmin = () => {
    setAdminOpen(!adminShown);
    try {
      localStorage.setItem(ADMIN_OPEN_KEY, adminShown ? '0' : '1');
    } catch {
      // the choice just does not survive a reload
    }
  };
  const panelButton = (p: ExtPanel) => (
    <button
      key={p.id}
      css={[navItemStyle, collapsed && collapsedItemStyle, panelOnShow === p.id && activeItemStyle]}
      onClick={() => {
        location.hash = extHash(p.id);
      }}
      title={collapsed ? p.label : undefined}
    >
      {panelIcon(p)}
      {!collapsed && p.label}
    </button>
  );
  const toggle = () => {
    setCollapsed((c) => {
      try {
        localStorage.setItem(COLLAPSED_KEY, c ? '0' : '1');
      } catch {
        // the choice just does not survive a reload
      }
      return !c;
    });
  };

  const tabButton = (t: (typeof TABS)[number]) => (
    <button
      key={t.view}
      css={[navItemStyle, collapsed && collapsedItemStyle, active?.view === t.view && activeItemStyle]}
      onClick={() => actions.setCurrentView(t.view)}
      title={collapsed ? t.label : undefined}
    >
      {ICONS[t.view]}
      {!collapsed && t.label}
    </button>
  );
  // The ego page is the logo's, unless the host has a landing panel: then the logo goes there and ego has its own entry.
  const shownTabs = TABS.filter((t) => t.view !== 'quality' || landing);
  const liftedTabs = lift.map((l) => shownTabs.find((t) => t.label === l)).filter((t): t is (typeof TABS)[number] => !!t);
  const views = (
    <div css={[navListStyle, first && panelsStyle]}>{shownTabs.filter((t) => !liftedTabs.includes(t)).map(tabButton)}</div>
  );
  // The host's entries, the lifted ego views among them: the admin-only entries come last.
  const hostEntries = [
    ...viewPanels.filter((p) => !p.admin).map(panelButton),
    ...liftedTabs.map(tabButton),
    ...viewPanels.filter((p) => p.admin).map(panelButton),
  ];
  const hostBlocks = (
    <>
      {hostEntries.length > 0 && <div css={first ? navListStyle : [navListStyle, panelsStyle]}>{hostEntries}</div>}

      {adminPanels.length > 0 && (
        <div css={[navListStyle, panelsStyle]}>
          <button
            css={[navItemStyle, collapsed && collapsedItemStyle, groupStyle]}
            onClick={toggleAdmin}
            aria-expanded={adminShown}
            title={collapsed ? 'Admin' : undefined}
          >
            {adminShown ? <ChevronDown size={18} /> : <ChevronRight size={18} />}
            {!collapsed && 'Admin'}
          </button>
          {adminShown && adminPanels.map(panelButton)}
        </div>
      )}
    </>
  );

  return (
    <nav css={[sidebarStyle, collapsed && collapsedStyle]}>
      <div css={[brandStyle, collapsed && collapsedBrandStyle]}>
        <div
          css={brandLinkStyle}
          onClick={() => (landing ? (location.hash = extHash(landing)) : actions.setCurrentView('quality'))}
          title={landing ? 'Home' : 'ego: scores, findings, corrections'}
        >
          <img src="/favicon.svg" alt="" css={brandMarkStyle} />
          {!collapsed && <span css={[brandNameStyle, (landing ? panelOnShow === landing : active?.view === 'quality') && brandActiveStyle]}>ego</span>}
        </div>
      </div>

      {first ? <>{hostBlocks}{views}</> : <>{views}{hostBlocks}</>}

      <div css={flagsStyle}>
        <SidebarFlags collapsed={collapsed} />
        <SidebarFailed collapsed={collapsed} />
        <SidebarReview collapsed={collapsed} />
      </div>

      <SidebarUsage collapsed={collapsed} />

      <div css={[bottomStyle, collapsed && collapsedBottomStyle]}>
        <button css={toggleStyle} onClick={toggle} title={collapsed ? 'Show menu' : 'Hide menu'} aria-label={collapsed ? 'Show menu' : 'Hide menu'}>
          {collapsed ? <PanelLeftOpen size={16} /> : <PanelLeftClose size={16} />}
        </button>
      </div>
    </nav>
  );
};

const sidebarStyle = css`
  width: 150px;
  flex-shrink: 0;
  height: 100%;
  background: var(--bg-surface);
  border-right: 1px solid var(--border-default);
  display: flex;
  flex-direction: column;
  padding: 20px 0 0;
  overflow: hidden;
`;

const brandStyle = css`
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  padding: 0 16px 14px;
  border-bottom: 1px solid var(--border-default);
  margin-bottom: 12px;
`;

const brandLinkStyle = css`
  display: flex;
  align-items: center;
  gap: 8px;
  cursor: pointer;
`;

const toggleStyle = css`
  display: inline-flex;
  padding: 6px;
  border: none;
  border-radius: var(--radius);
  background: transparent;
  color: var(--text-tertiary);
  cursor: pointer;

  &:hover {
    color: var(--text-primary);
    background: var(--bg-elevated);
  }
`;

// Icon rail: the views stay one click away, the labels and the footer are hidden.
const collapsedStyle = css`
  width: 56px;
`;

const collapsedBrandStyle = css`
  justify-content: center;
  padding: 0 0 12px;
`;

const collapsedItemStyle = css`
  justify-content: center;
  padding: 10px 0;
`;
const brandMarkStyle = css`
  display: block;
  width: 20px;
  height: 20px;
`;

const brandActiveStyle = css`
  color: var(--accent-primary);
`;

const brandNameStyle = css`
  font-family: var(--font-mono);
  font-size: 0.9rem;
  font-weight: 500;
  color: var(--text-primary);
`;

// The flags, set apart from the views by a rule; it goes with them when there are none.
const flagsStyle = css`
  display: flex;
  flex-direction: column;
  gap: 2px;
  margin: 10px 8px 0;
  padding-top: 8px;
  border-top: 1px solid var(--border-default);

  &:empty {
    display: none;
  }
`;

// The host's entries, set apart from the views by a rule.
const panelsStyle = css`
  margin-top: 10px;
  padding-top: 8px;
  border-top: 1px solid var(--border-default);
`;

const groupStyle = css`
  color: var(--text-tertiary);
  font-size: 0.75rem;
  letter-spacing: 0.04em;
`;

const navListStyle = css`
  display: flex;
  flex-direction: column;
  gap: 2px;
  padding: 0 8px;
`;

const navItemStyle = css`
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 10px 12px;
  border-radius: var(--radius);
  border: none;
  border-left: 3px solid transparent;
  background: transparent;
  color: var(--text-secondary);
  font-size: 0.875rem;
  font-weight: 500;
  font-family: var(--font-display);
  text-transform: capitalize;
  cursor: pointer;
  width: 100%;
  text-align: left;
  transition: all 0.15s ease;

  &:hover {
    color: var(--text-primary);
    background: var(--bg-elevated);
  }
`;

const activeItemStyle = css`
  color: var(--accent-primary);
  background: var(--bg-selected);
  border-left-color: var(--accent-primary);
  font-weight: 600;

  &:hover {
    color: var(--accent-primary);
  }
`;

// The show/hide toggle sits at the bottom, away from the logo.
const bottomStyle = css`
  padding: 10px 8px;
  border-top: 1px solid var(--border-default);
  display: flex;
`;

const collapsedBottomStyle = css`
  justify-content: center;
`;
