"use client";

// Platform theme, aligned with the static prototype pages in public/
// (overview.html and siblings). Dark/light there is driven by
// localStorage["cubestack-theme"] — falling back to prefers-color-scheme —
// stamped onto <html data-theme> by an inline head script; the toggle flips
// data-theme and re-persists. We mirror that mechanism here so the dashboard
// pages share the platform's saved theme and stay in sync with its toggle.
//
// The dark surface/border/muted values are the color-mix() expressions from
// overview.html approximated to fixed sRGB values: ECharts paints to a canvas,
// so it needs concrete colors, not CSS color functions.

import { PaletteMode, Theme, createTheme } from "@mui/material";
import {
  PersesChartsTheme,
  generateChartsTheme,
  getTheme,
} from "@perses-dev/components";
import { useEffect, useSyncExternalStore } from "react";

import {
  applyPlatformTheme,
  applyStoredTheme,
  PLATFORM_THEME_STORAGE_KEY,
  togglePlatformTheme,
} from "./theme-storage";

// Re-export so existing consumers (ThemeToggle, PersesProvider) keep importing
// from this module.
export { applyPlatformTheme, applyStoredTheme, togglePlatformTheme, PLATFORM_THEME_STORAGE_KEY };

// Platform font stack from the interactive-design prototype: the system stack
// with the Chinese faces called out so PingFang/YaHei win over Segoe.
export const PLATFORM_FONT_FAMILY =
  '-apple-system, BlinkMacSystemFont, "PingFang SC", "Microsoft YaHei", "Segoe UI", Arial, sans-serif';

export const PLATFORM_RADIUS = 10;

interface PlatformPalette {
  accent: string;
  /** Page canvas behind everything. */
  bg: string;
  /** Card / menu paper — white in light, deep navy in dark (prototype). */
  paper: string;
  /** Soft panel fill (hover rows, code chips). */
  surface: string;
  fg: string;
  muted: string;
  border: string;
}

export const platformPalette: Record<PaletteMode, PlatformPalette> = {
  light: {
    accent: "#215cd9",
    bg: "#f4f7fc",
    paper: "#ffffff",
    surface: "#f5f8fd",
    fg: "#1d3050",
    muted: "#60708b",
    border: "#e1e8f3",
  },
  dark: {
    accent: "#79b4ff",
    bg: "#0b1429",
    paper: "#11203b",
    surface: "#192944",
    fg: "#e4ecfb",
    muted: "#a2b2d0",
    border: "#293d60",
  },
};

// The interactive prototype paints primary buttons in --bright (a deeper blue
// than the dark-mode link accent) so white text keeps its contrast in both
// themes; the hover step is --bright-hover.
export const PLATFORM_BRIGHT: Record<PaletteMode, { main: string; hover: string }> = {
  light: { main: "#2668ee", hover: "#1958da" },
  dark: { main: "#2668ee", hover: "#1958da" },
};

// ECharts categorical palette. The hues are sampled from the reference
// dashboard the team pointed at: deep maroon / purple / burnt orange / ochre /
// navy, with a soft salmon fill between them. They are deliberately deeper and
// less saturated than the earlier near-neon set — on a white canvas that is
// what produces contrast, where bright tints washed out. Dark mode keeps the
// same hues at a lighter weight so they read against near-black.
//
// Note: a TimeSeriesChart only uses this list when its panel sets
// `visual.palette.mode: "categorical"`; the default `auto` mode derives a
// color per series name instead.
const PLATFORM_CHART_COLORS: Record<PaletteMode, string[]> = {
  light: [
    "#801429",
    "#9a559e",
    "#c4571e",
    "#bc8725",
    "#3f487e",
    "#2f6f6a",
    "#6b7280",
  ],
  dark: [
    "#e56b7d",
    "#c78fd0",
    "#ff8f5f",
    "#e0b45f",
    "#8b9ae8",
    "#57bfb2",
    "#9aa4b2",
  ],
};

/**
 * MUI theme for the dashboards: perses's own theme (with its component
 * overrides) merged with the platform tokens. createTheme deep-merges, so the
 * perses component overrides are kept while palette/typography/shape are ours.
 */
export function buildPlatformMuiTheme(mode: PaletteMode): Theme {
  const p = platformPalette[mode];
  return createTheme(getTheme(mode), {
    palette: {
      mode,
      primary: {
        // Primary actions use --bright from the prototype, not the link
        // accent: in dark mode the accent lifts to a light tone that would
        // wash out white button labels.
        main: PLATFORM_BRIGHT[mode].main,
        light: mode === "dark" ? "#5a9bff" : "#4d8efc",
        dark: PLATFORM_BRIGHT[mode].hover,
        contrastText: "#ffffff",
      },
      // Pages sit on the soft --bg canvas; cards and menus are the white
      // (light) / deep navy (dark) paper from the prototype.
      background: { default: p.bg, paper: p.paper },
      text: { primary: p.fg, secondary: p.muted },
      divider: p.border,
    },
    typography: { fontFamily: PLATFORM_FONT_FAMILY },
    shape: { borderRadius: PLATFORM_RADIUS },
  });
}

/**
 * The bits of the ECharts theme that don't follow from the MUI palette:
 * axis/split-line colors use the platform border, series colors are the
 * platform palette, and line/bar series get a slightly refined default look.
 * These act as defaults — any option a panel's spec sets explicitly still
 * wins. (categoryAxis/timeAxis/valueAxis are ECharts theme keys, not
 * EChartsOption keys, hence the cast.)
 */
export function platformChartsThemeOverride(
  mode: PaletteMode,
): Partial<PersesChartsTheme> {
  const p = platformPalette[mode];
  // Subtle splitline / axis grid; hidden ticks keep the canvas clean.
  const axis = {
    axisLine: { lineStyle: { color: p.border } },
    axisTick: { show: false },
    axisLabel: { color: p.muted },
    splitLine: { lineStyle: { color: p.border, opacity: 0.5, type: "dashed" as const } },
  };
  return {
    echartsTheme: {
      color: PLATFORM_CHART_COLORS[mode],
      textStyle: { color: p.fg, fontFamily: PLATFORM_FONT_FAMILY },
      // Legend follows the grid text color instead of echarts' dark default.
      legend: {
        textStyle: { color: p.muted, fontSize: 11 },
        pageTextStyle: { color: p.muted },
      },
      grid: { top: 20, right: 16, bottom: 0, left: 8, containLabel: true },
      timeAxis: axis,
      categoryAxis: axis,
      valueAxis: { splitLine: { lineStyle: { color: p.border, opacity: 0.35 } } },
      // Defaults for time-series panels (lines, area, bars). Panels reading
      // the theme pick these up; a series that sets its own option wins over
      // them. Wider rounded bars read better than hairline slivers.
      line: {
        showSymbol: true,
        symbol: "circle" as const,
        symbolSize: 4,
        lineStyle: { width: 2 },
        smooth: false,
        emphasis: { lineStyle: { width: 2.5 } },
      },
      bar: {
        barMaxWidth: 28,
        itemStyle: { borderRadius: [3, 3, 0, 0] },
      },
      tooltip: {
        textStyle: { color: p.fg },
        borderColor: p.border,
        backgroundColor: mode === "dark" ? "rgba(17,32,59,0.95)" : "rgba(255,255,255,0.96)",
      },
    },
    sparkline: { color: p.accent, width: 2 },
  } as unknown as Partial<PersesChartsTheme>;
}

/**
 * ECharts theme derived from the platform MUI theme plus the platform-specific
 * overrides above. Convenience used by the provider chain.
 */
export function buildPlatformChartsTheme(mode: PaletteMode): PersesChartsTheme {
  return generateChartsTheme(
    buildPlatformMuiTheme(mode),
    platformChartsThemeOverride(mode),
  );
}

const getThemeSnapshot = (): PaletteMode =>
  document.documentElement.dataset.theme === "dark" ? "dark" : "light";

// Server snapshot is always "light" so SSR and the first client render agree
// (no hydration mismatch); the head script stamps data-theme before hydration,
// so the client's first read is already the stored theme.
const getServerSnapshot = (): PaletteMode => "light";

function subscribeToPlatformTheme(onStoreChange: () => void): () => void {
  const html = document.documentElement;
  const observer = new MutationObserver(onStoreChange);
  observer.observe(html, { attributes: true, attributeFilter: ["data-theme"] });
  const onStorage = (event: StorageEvent) => {
    // key === null covers localStorage.clear(). Apply the persisted theme to
    // this document before notifying, so getThemeSnapshot re-reads the new
    // value instead of this tab's stale data-theme. The stored value wins here
    // even over a `?theme=` stamp: this tab's override belongs to this tab's URL,
    // and the other tab has just chosen something else.
    if (event.key === PLATFORM_THEME_STORAGE_KEY || event.key === null) {
      applyStoredTheme();
      onStoreChange();
    }
  };
  window.addEventListener("storage", onStorage);
  return () => {
    observer.disconnect();
    window.removeEventListener("storage", onStorage);
  };
}

/**
 * The current platform theme as an external store, observed via the
 * <html data-theme> attribute (MutationObserver) and cross-tab storage events.
 */
export function usePlatformTheme(): PaletteMode {
  // Belt and suspenders: the root layout's inline script stamps data-theme
  // before hydration, but re-apply on mount in case it was stripped. It is
  // re-applied only where the document carries no theme: the stamp that is
  // already painted may be a `?theme=` override, which this module has no other
  // way to learn about (it was never written to localStorage), and deriving the
  // theme from storage instead is what made the override invisible.
  useEffect(() => {
    applyPlatformTheme();
  }, []);

  return useSyncExternalStore(
    subscribeToPlatformTheme,
    getThemeSnapshot,
    getServerSnapshot,
  );
}
