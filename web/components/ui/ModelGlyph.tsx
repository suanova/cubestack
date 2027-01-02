"use client";

// Model-family marks from the interactive-design prototype: a compact
// geometric glyph keyed by the first letter of the model / runtime name, shown
// on service cards, environment covers and workload rows.

import type { CSSProperties } from "react";

const MARKS: Record<string, { color: string; svg: string }> = {
  D: {
    color: "#2866e7",
    svg: '<path fill="currentColor" d="M3 4h14c11 0 18 6 18 15S28 34 17 34H3l4-7h10c6 0 10-3 10-8s-4-8-10-8H7Z"/><path fill="currentColor" d="M8 15h9a4 4 0 0 1 0 8H8z" opacity=".64"/>',
  },
  Q: {
    color: "#6853d9",
    svg: '<path fill="currentColor" fill-rule="evenodd" d="M18 2 34 11v16l-16 9L2 27V11zm0 8-9 5v8l9 5 9-5v-8Z"/><path d="m18 19 15 15" stroke="currentColor" stroke-width="5"/>',
  },
  L: {
    color: "#2d4eaa",
    svg: '<path fill="currentColor" d="M9 3h7L9 25l22 .1-2.6 7.8H-1z"/><path fill="currentColor" d="M21 3h7l-4 11h12l-3 7H14z" opacity=".7"/>',
  },
  B: {
    color: "#427ec9",
    svg: '<path fill="currentColor" d="M2 28 20 4h8L10 28zm10 6L30 10h7L19 34Z"/><path fill="currentColor" opacity=".65" d="M3 19V4h11zm32 0v15H24z"/>',
  },
  G: {
    color: "#5e62e4",
    svg: '<circle cx="19" cy="19" r="13" stroke="currentColor" stroke-width="7" stroke-dasharray="62 22" transform="rotate(0 19 19)"/><path fill="currentColor" d="M19 16h16v7H19Z"/>',
  },
  J: {
    color: "#4663ca",
    svg: '<path fill="none" stroke="currentColor" stroke-width="4" d="M5 15C9 4 27 4 32 15M5 23c5 11 23 11 27 0"/><g fill="currentColor"><circle cx="7" cy="5" r="2.7"/><circle cx="30" cy="5" r="2"/><circle cx="9" cy="33" r="2.5"/></g>',
  },
  S: {
    color: "#305fca",
    svg: '<path stroke="currentColor" stroke-width="4" stroke-linejoin="round" stroke-linecap="round" d="m5 9 10 10L5 29m14 0h13"/>',
  },
};

export function ModelGlyph({ name, size = 32 }: { name: string; size?: number }) {
  const mark = MARKS[(name || "D").charAt(0).toUpperCase()] ?? MARKS.D;
  return (
    <span className="wl-glyph" style={{ "--ink": mark.color } as CSSProperties}>
      <svg
        viewBox="0 0 38 38"
        width={size}
        height={size}
        fill="none"
        aria-hidden="true"
        dangerouslySetInnerHTML={{ __html: mark.svg }}
      />
    </span>
  );
}
