/**
 * ego arrives when the app opens: its mark draws itself from the middle out, then takes its place as the
 * e of the word, and the splash fades over the app, which has been loading beneath it. It plays once for
 * each session of the tab (a reload does not bring it back), a click skips it, and a device set to less
 * motion never shows it.
 */
import { useEffect, useState } from 'react';
import { css, keyframes } from '@emotion/react';

const KEY = 'ego.splash';

// Asked once, as the page loads: the answer must not change when React renders again.
const play = (() => {
  try {
    if (window.matchMedia('(prefers-reduced-motion: reduce)').matches) return false;
    if (window.sessionStorage.getItem(KEY)) return false;
    window.sessionStorage.setItem(KEY, '1');
  } catch {
    /* storage blocked: play it, it is short */
  }
  return true;
})();

// Seconds: the mark draws, moves to its place while the other letters come in, and the word holds.
const DRAW = 1.8;
const MOVE = { at: 2, for: 0.9 };
const HOLD_UNTIL = 3.8;
const FADE = 0.4;

// The centre line of the mark in /favicon.svg, as one stroke from the middle of the e outwards.
const MARK =
  'M102.7 112H135.45A22.31 22.31 0 1 0 128.92 127.78L137.21 136.07A34.04 34.04 0 1 1 147.18 112H159.47A46.33 46.33 0 1 0 145.9 144.76';

const draw = keyframes`from { stroke-dashoffset: 1; } to { stroke-dashoffset: 0; }`;
// In the units of the word below: alone in the middle and large, then the first letter.
const settle = keyframes`from { transform: translate(95px, -27px) scale(1.9); } to { transform: translate(30px, -27px) scale(1); }`;
const arrive = keyframes`from { opacity: 0; transform: translateX(26px); } to { opacity: 1; transform: translateX(0); }`;

const screen = css`
  position: fixed;
  inset: 0;
  z-index: 3000;
  display: flex;
  align-items: center;
  justify-content: center;
  background: var(--bg-primary);
  transition: opacity ${FADE}s ease;
`;
const word = css`
  width: min(440px, 72vw);
  overflow: visible;
`;
const mark = css`
  animation: ${settle} ${MOVE.for}s ease-in-out ${MOVE.at}s both;
`;
const line = css`
  stroke-dasharray: 1 2;
  animation: ${draw} ${DRAW}s ease-in-out both;
`;
const letters = css`
  font: 700 100px var(--font-display);
  fill: var(--accent-primary);
  animation: ${arrive} 0.6s ease-out ${MOVE.at + 0.55}s both;
`;

export function SplashGate() {
  const [phase, setPhase] = useState<'play' | 'fade' | 'gone'>(play ? 'play' : 'gone');

  useEffect(() => {
    if (phase === 'gone') return;
    const next = phase === 'play'
      ? setTimeout(() => setPhase('fade'), HOLD_UNTIL * 1000)
      : setTimeout(() => setPhase('gone'), FADE * 1000);
    return () => clearTimeout(next);
  }, [phase]);

  if (phase === 'gone') return null;
  return (
    <div
      role="presentation"
      css={screen}
      style={phase === 'fade' ? { opacity: 0, pointerEvents: 'none' } : undefined}
      onClick={() => setPhase('fade')}
    >
      <svg css={word} viewBox="-10 -100 210 150" role="img" aria-label="ego">
        <defs>
          <linearGradient id="splash-g" gradientUnits="userSpaceOnUse" x1="66.32" y1="65.18" x2="140.85" y2="139.71">
            <stop offset="0" stopColor="#4A1488" />
            <stop offset="1" stopColor="#FF6AC6" />
          </linearGradient>
        </defs>
        <g css={mark}>
          <path
            css={line}
            d={MARK}
            pathLength={1}
            transform="scale(0.602) translate(-113.14 -112)"
            fill="none"
            stroke="url(#splash-g)"
            strokeWidth={7}
            strokeLinecap="round"
            strokeLinejoin="round"
          />
        </g>
        <text css={letters} x={68} y={0} textLength={122} lengthAdjust="spacingAndGlyphs">go</text>
      </svg>
    </div>
  );
}
