import { useEffect, useState } from 'react';
import { config } from '../config';

// A sidebar entry a host program added to ego (internal/api/extension.go). Its script is an ES module under /ext/
// whose default export draws the panel into the element it is handed.
export interface ExtPanel {
  id: string;
  label: string;
  script: string;
  group?: string;
  admin?: boolean;
  icon?: string;
}

export interface ExtContext {
  // Where the server is, for the panel's own fetches.
  baseUrl: string;
  // Opens another view or panel by its hash, e.g. "#ext/keys" or "#sessions".
  navigate: (hash: string) => void;
}

export type ExtMount = (el: HTMLElement, ctx: ExtContext) => void | (() => void) | Promise<void | (() => void)>;

const PANELS_URL = `${config.api.baseUrl}/api/ext/panels`;

export interface ExtLayout {
  panels: ExtPanel[];
  // The panel opened when the address names no view; empty when there is none, or the person may not see it.
  landing: string;
  // The host's entries lead the sidebar, above ego's own views.
  first: boolean;
  // Ego views (by tab label) listed with the host's entries.
  lift: string[];
}

const NONE: ExtLayout = { panels: [], landing: '', first: false, lift: [] };

let cached: Promise<ExtLayout> | null = null;

/** What the host added for the signed-in person; nothing when the server has no extension or the call fails. */
export function loadLayout(): Promise<ExtLayout> {
  cached ??= fetch(PANELS_URL, { credentials: 'same-origin' })
    .then((r) => (r.ok ? r.json() : NONE))
    .then((b: Partial<ExtLayout>) => ({ panels: b.panels ?? [], landing: b.landing ?? '', first: !!b.first, lift: b.lift ?? [] }))
    .catch(() => NONE);
  return cached;
}

export const loadPanels = (): Promise<ExtPanel[]> => loadLayout().then((l) => l.panels);

export function useExtLayout(): ExtLayout {
  const [layout, setLayout] = useState<ExtLayout>(NONE);
  useEffect(() => {
    let live = true;
    loadLayout().then((l) => live && setLayout(l));
    return () => {
      live = false;
    };
  }, []);
  return layout;
}

export const useExtPanels = (): ExtPanel[] => useExtLayout().panels;

/** "#ext/keys" -> "keys". */
export function extIdFromHash(hash: string): string | null {
  const m = /^#\/?ext\/([^?]+)/.exec(hash);
  return m ? decodeURIComponent(m[1]) : null;
}

export const extHash = (id: string): string => `#ext/${encodeURIComponent(id)}`;

export function scriptUrl(p: ExtPanel): string {
  return `${config.api.baseUrl}/ext/${p.script.replace(/^\//, '')}`;
}

export const extContext = (): ExtContext => ({
  baseUrl: config.api.baseUrl,
  navigate: (hash) => {
    location.hash = hash;
  },
});
