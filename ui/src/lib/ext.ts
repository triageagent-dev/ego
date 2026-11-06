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

let cached: Promise<ExtPanel[]> | null = null;

/** The panels the signed-in person may see; none when the server has no extension or the call fails. */
export function loadPanels(): Promise<ExtPanel[]> {
  cached ??= fetch(PANELS_URL, { credentials: 'same-origin' })
    .then((r) => (r.ok ? r.json() : { panels: [] }))
    .then((b: { panels?: ExtPanel[] }) => b.panels ?? [])
    .catch(() => []);
  return cached;
}

export function useExtPanels(): ExtPanel[] {
  const [panels, setPanels] = useState<ExtPanel[]>([]);
  useEffect(() => {
    let live = true;
    loadPanels().then((p) => live && setPanels(p));
    return () => {
      live = false;
    };
  }, []);
  return panels;
}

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
