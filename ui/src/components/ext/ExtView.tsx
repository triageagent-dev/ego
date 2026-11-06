import React, { useEffect, useRef, useState } from 'react';
import { extContext, extIdFromHash, loadPanels, scriptUrl, type ExtMount } from '../../lib/ext';

// Draws one host panel: its script is loaded as a module and mounted into this element, and unmounted when the view
// is left or another panel is chosen. The panel owns everything inside the element.
export const ExtView: React.FC = () => {
  const host = useRef<HTMLDivElement>(null);
  const [id, setId] = useState(() => extIdFromHash(location.hash));
  const [error, setError] = useState('');

  useEffect(() => {
    const onHash = () => setId(extIdFromHash(location.hash));
    window.addEventListener('hashchange', onHash);
    return () => window.removeEventListener('hashchange', onHash);
  }, []);

  useEffect(() => {
    const el = host.current;
    if (!el || !id) return;
    let live = true;
    let dispose: void | (() => void);
    setError('');
    (async () => {
      const panel = (await loadPanels()).find((p) => p.id === id);
      if (!panel) throw new Error('This panel is not available to you.');
      const mod = (await import(/* @vite-ignore */ scriptUrl(panel))) as { default?: ExtMount };
      if (typeof mod.default !== 'function') throw new Error('The panel has nothing to show.');
      const cleanup = await mod.default(el, extContext());
      if (live) dispose = cleanup;
      else if (typeof cleanup === 'function') cleanup();
    })().catch((e: unknown) => live && setError(e instanceof Error ? e.message : String(e)));
    return () => {
      live = false;
      if (typeof dispose === 'function') dispose();
      el.replaceChildren();
    };
  }, [id]);

  return (
    <div style={{ padding: 24 }}>
      {error && <div role="alert" style={{ color: 'var(--text-secondary)' }}>{error}</div>}
      <div ref={host} />
    </div>
  );
};
