import type { GraphSeries, LegendKind } from "../api/types";
import { fmtMs, fmtPct, msToSeconds, num } from "./format";
import { detailIntervalEnd } from "./detail";
import { logLowerLimit } from "./stats";

const TRANSPARENT = "rgba(0,0,0,0)";

export interface OverlayOptions {
  width: number;
  height: number;
  rangeSeconds: number;
  colors: string[];
  from?: string;
  to?: string;
  interactive?: boolean;
  logarithmic?: boolean;
  maxRTT?: number | null;
}

export interface OverlayBand {
  series: [number, number];
  fill: string;
}

export interface OverlaySeriesConfig {
  label: string;
  stroke?: string;
  width?: number;
  spanGaps?: boolean;
}

export interface OverlayBuild {
  xs: number[];
  data: (number | null)[][];
  seriesConfigs: OverlaySeriesConfig[];
  bands: OverlayBand[];
  upper: number;
  range: [number, number] | null;
  colors: string[];
}

export function overlaySeriesConfigs(series: GraphSeries[], colors: string[]): OverlaySeriesConfig[] {
  const configs: OverlaySeriesConfig[] = [{ label: "时间" }];
  series.forEach((_s, i) => {
    const color = colors[i % colors.length];
    configs.push(
      { label: "中位", stroke: color, width: 1.4, spanGaps: false },
      { label: "sd+", stroke: TRANSPARENT, width: 0, spanGaps: false },
      { label: "sd-", stroke: TRANSPARENT, width: 0, spanGaps: false },
    );
  });
  return configs;
}

// buildOverlayPlot turns the /api/v1/graph series into the aligned uPlot
// data arrays (median, +sd/2, -sd/2), fixed y upper limit and bands.
export function buildOverlayPlot(series: GraphSeries[], opts: OverlayOptions): OverlayBuild {
  const palette = opts.colors && opts.colors.length ? opts.colors : [];
  const logarithmic = !!opts.logarithmic;
  const xs: number[] = [];
  const grid = new Map<string, { med: Map<number, number>; sd: Map<number, number> }>();
  for (const s of series) {
    const t0 = (s.points || []).map((p) => p.t);
    if (!xs.length) xs.push(...t0);
    const med = new Map<number, number>();
    const sd = new Map<number, number>();
    for (const p of s.points || []) {
      if (!p.has_data) continue;
      if (num(p.rtt_median_ms)) med.set(p.t, p.rtt_median_ms);
      if (num(p.rtt_stddev_ms)) sd.set(p.t, p.rtt_stddev_ms);
    }
    grid.set(s.series_key, { med, sd });
  }
  const prepared: {
    s: GraphSeries;
    med: (number | null)[];
    up: (number | null)[];
    low: (number | null)[];
  }[] = [];
  let maxValue = 0;
  for (const s of series) {
    const g = grid.get(s.series_key);
    const med: (number | null)[] = [];
    const up: (number | null)[] = [];
    const low: (number | null)[] = [];
    for (const t of xs) {
      const m = msToSeconds(g && g.med.has(t) ? (g.med.get(t) as number) : null);
      const d = msToSeconds(g && g.sd.has(t) ? (g.sd.get(t) as number) : null);
      const upValue = num(m) && num(d) ? m + d / 2 : null;
      const lowValue = num(m) && num(d) ? m - d / 2 : null;
      med.push(m);
      up.push(upValue);
      low.push(lowValue);
      for (const v of [m, upValue, lowValue]) {
        if (num(v) && v > maxValue) maxValue = v;
      }
    }
    prepared.push({ s, med, up, low });
  }
  let upper = maxValue > 0 ? maxValue * 1.2 : 0;
  if (num(opts.maxRTT) && opts.maxRTT > 0) {
    upper = upper > 0 ? Math.min(upper, opts.maxRTT) : opts.maxRTT;
  }
  if (!(upper > 0)) upper = 1;
  const limit = (v: number | null): number | null => {
    if (!num(v)) return null;
    if (logarithmic && !(v > 0)) return null;
    return v <= upper ? v : null;
  };
  const data: (number | null)[][] = [xs];
  const configs: OverlaySeriesConfig[] = [{ label: "时间" }];
  const bands: OverlayBand[] = [];
  prepared.forEach((entry, i) => {
    const color = palette.length ? palette[i % palette.length] : "";
    const med = entry.med.map(limit);
    const up = entry.up.map(limit);
    const low = entry.low.map(limit);
    const medIdx = data.length;
    data.push(med, up, low);
    configs.push(
      { label: "中位", stroke: color, width: 1.4, spanGaps: false },
      { label: "sd+", stroke: TRANSPARENT, width: 0, spanGaps: false },
      { label: "sd-", stroke: TRANSPARENT, width: 0, spanGaps: false },
    );
    bands.push({ series: [medIdx + 1, medIdx + 2], fill: color + "30" });
  });
  const fromSec = parseTimestamp(opts.from);
  const toSec = parseTimestamp(opts.to);
  const range: [number, number] | null =
    Number.isFinite(fromSec) && Number.isFinite(toSec) && (toSec as number) > (fromSec as number)
      ? [fromSec as number, toSec as number]
      : null;
  return { xs, data, seriesConfigs: configs, bands, upper, range, colors: palette };
}

function parseTimestamp(s: unknown): number {
  if (typeof s !== "string") return NaN;
  const t = Date.parse(s);
  return Number.isFinite(t) ? t / 1000 : NaN;
}

export function overlayLegendStats(
  stats: GraphSeries["stats"] | undefined,
  kind: LegendKind,
): string {
  const st = stats || {};
  const overview = kind === "overview";
  const sdValue = overview ? st.av_sd_ms : st.median_sd_ms;
  const sdName = overview ? "av sd" : "sd";
  return `${fmtMs(st.av_md_ms)} av md · ${fmtPct(st.av_ls_pct)} av ls · ${fmtMs(sdValue)} ${sdName} · ${num(st.am_as) ? st.am_as.toFixed(1) : "—"} am/as`;
}

export { detailIntervalEnd, logLowerLimit };
