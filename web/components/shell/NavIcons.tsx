"use client";

// Inline SVG icon set lifted from the static prototype pages (public/*.html),
// plus the ones the React shell adds: "activity" for 监控中心, "globe" for the
// language switcher, and "help"/"close" for the documentation dialog. All are
// 24x24 strokes drawn at 1.6px to match the prototype's nav icons.

import type { CSSProperties, ReactNode } from "react";

export type IconName =
  | "brand"
  | "grid"
  | "activity"
  | "server"
  | "vm"
  | "code"
  | "spark"
  | "shield"
  | "users"
  | "org"
  | "folder"
  | "clock"
  | "chevron"
  | "menu"
  | "globe"
  | "help"
  | "close";

const ICONS: Record<IconName, ReactNode> = {
  brand: (
    <>
      <path d="M12 2.5 21 7.5v9l-9 5-9-5v-9l9-5Z" />
      <path d="M12 12 21 7.5M12 12v9.5M12 12 3 7.5" />
    </>
  ),
  grid: (
    <>
      <rect x="3.5" y="3.5" width="7" height="7" rx="1.5" />
      <rect x="13.5" y="3.5" width="7" height="7" rx="1.5" />
      <rect x="3.5" y="13.5" width="7" height="7" rx="1.5" />
      <rect x="13.5" y="13.5" width="7" height="7" rx="1.5" />
    </>
  ),
  activity: <path d="M3 12h4l2.5-7 4 14 2.5-7h5" />,
  server: (
    <>
      <rect x="3.5" y="4.5" width="17" height="6.5" rx="1.5" />
      <rect x="3.5" y="13" width="17" height="6.5" rx="1.5" />
      <path d="M7 7.75h.01M7 16.25h.01M11 7.75h3M11 16.25h3" />
    </>
  ),
  vm: (
    <>
      <rect x="3.5" y="4" width="17" height="12" rx="2" />
      <path d="M8 20h8M12 16v4M8 8h8M8 12h4" />
    </>
  ),
  code: (
    <>
      <rect x="3" y="4.5" width="18" height="15" rx="2" />
      <path d="m7 9 3 3-3 3M12.5 15H17" />
    </>
  ),
  spark: (
    <>
      <path d="M12 3l1.8 4.6L18.5 9l-4.7 1.4L12 15l-1.8-4.6L5.5 9l4.7-1.4L12 3Z" />
      <path d="M18.5 14.5l.9 2.3 2.1.7-2.1.7-.9 2.3-.9-2.3-2.1-.7 2.1-.7.9-2.3Z" />
    </>
  ),
  shield: (
    <>
      <path d="M12 2.5 20 6v5c0 5-3.4 8-8 10-4.6-2-8-5-8-10V6l8-3.5Z" />
      <path d="m9 12 2 2 4-4" />
    </>
  ),
  users: (
    <>
      <path d="M16 20v-1.5a4 4 0 0 0-4-4H7a4 4 0 0 0-4 4V20" />
      <circle cx="9.5" cy="7" r="4" />
      <path d="M17 4a4 4 0 0 1 0 7.8M21 20v-1.5a4 4 0 0 0-3-3.87" />
    </>
  ),
  org: (
    <>
      <rect x="3" y="7" width="18" height="14" rx="2" />
      <path d="M8 7V4h8v3M8 11v2m4-2v2m4-2v2M8 17v1m4-1v1m4-1v1" />
    </>
  ),
  folder: (
    <>
      <path d="M3 7a2 2 0 0 1 2-2h5l2 2h7a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V7Z" />
      <path d="M3 10h18" />
    </>
  ),
  clock: (
    <>
      <circle cx="12" cy="12" r="9" />
      <path d="M12 7v5l3 2" />
    </>
  ),
  chevron: <path d="m9 18 6-6-6-6" />,
  menu: <path d="M4 6.5h16M4 12h16M4 17.5h16" />,
  globe: (
    <>
      <circle cx="12" cy="12" r="9" />
      <path d="M3 12h18M12 3c2.5 2.6 3.8 5.7 3.8 9s-1.3 6.4-3.8 9c-2.5-2.6-3.8-5.7-3.8-9S9.5 5.6 12 3Z" />
    </>
  ),
  help: (
    <>
      <circle cx="12" cy="12" r="9" />
      <path d="M9.6 9a2.5 2.5 0 1 1 4 2c-.9.6-1.6 1.2-1.6 2.3" />
      <path d="M12 17h.01" />
    </>
  ),
  close: <path d="M6 6l12 12M18 6 6 18" />,
};

/** Render one of the shell's inline icons at the given pixel size. */
export function NavIcon({
  name,
  size = 15,
  style,
}: {
  name: IconName;
  size?: number;
  style?: CSSProperties;
}) {
  return (
    <svg
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.6"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
      style={{ width: size, height: size, flex: "none", ...style }}
    >
      {ICONS[name]}
    </svg>
  );
}
