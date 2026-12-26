import type {
  GraphPoint,
  GraphResponse,
  GraphSeries,
  GraphStats,
  PresentationConfig,
  SeriesMeta,
} from "../api/types";
import {
  detailLossPalette,
  lastUptimeSeconds,
  lossLegendBins,
  type LossPalette,
  uptimePalette,
} from "./colors";
import { detailSI, num } from "./format";
import { detailMaxMedian, popStddev, statsOf } from "./stats";
import { footerDate } from "./time";

export type SmokeRanks = (number | null)[] | null;

export interface DetailRows {
  xs: number[];
  median: (number | null)[];
  loss: (number | null)[];
  smoke: SmokeRanks[];
  uptime: (number | null)[];
  min: (number | null)[];
  max: (number | null)[];
  samples: number;
  interval: number;
  step: number;
  probeDesc: string;
  meta: SeriesMeta | Record<string, never>;
  stats: GraphStats;
}

function pointNumber(v: unknown): number | null {
  return num(v) ? v : null;
}

// buildDetailRows restructures one /api/v1/graph response series into
// seconds-based arrays. Smoke values are converted from microseconds and
// missing buckets become null gaps so lines and bands break across them.
export function buildDetailRows(payload: unknown): DetailRows {
  const payloadSafe = (payload && typeof payload === "object" ? payload : {}) as Partial<GraphResponse>;
  const rawSeries = (payloadSafe.series || [])[0];
  const series: Partial<GraphSeries> = (rawSeries || {}) as Partial<GraphSeries>;
  const step = Math.max(1, Number(payloadSafe.step_seconds) || 1);
  const interval = Math.max(0, series.interval_seconds || 0);
  let samples = Math.max(
    0,
    Math.round(Number(series.samples != null ? series.samples : 0) || 0),
  );
  const gapThreshold = step + (interval > 0 ? interval : step);
  const xs: number[] = [];
  const median: (number | null)[] = [];
  const loss: (number | null)[] = [];
  const smoke: SmokeRanks[] = [];
  const uptime: (number | null)[] = [];
  const min: (number | null)[] = [];
  const max: (number | null)[] = [];
  let maxSmoke = 0;
  let prevT: number | null = null;
  const pushGap = () => {
    xs.push((prevT as number) + step);
    median.push(null);
    loss.push(null);
    smoke.push(null);
    uptime.push(null);
    min.push(null);
    max.push(null);
  };
  for (const p of (series.points || []) as Partial<GraphPoint>[]) {
    if (!p.has_data || !num(p.t)) continue;
    if (prevT !== null && p.t - prevT >= gapThreshold) pushGap();
    xs.push(p.t);
    median.push(pointNumber(p.rtt_median_ms) !== null ? (p.rtt_median_ms as number) / 1000 : null);
    loss.push(pointNumber(p.loss_pct));
    let ranks: SmokeRanks = null;
    if (Array.isArray(p.smoke_us)) {
      ranks = p.smoke_us.map((v) => (num(v) ? v / 1e6 : null));
      if (ranks.length > maxSmoke) maxSmoke = ranks.length;
    }
    smoke.push(ranks);
    uptime.push(pointNumber(p.uptime_s));
    min.push(pointNumber(p.rtt_min_ms) !== null ? (p.rtt_min_ms as number) / 1000 : null);
    max.push(pointNumber(p.rtt_max_ms) !== null ? (p.rtt_max_ms as number) / 1000 : null);
    prevT = p.t;
  }
  if (samples <= 0) samples = maxSmoke;
  return {
    xs,
    median,
    loss,
    smoke,
    uptime,
    min,
    max,
    samples,
    interval,
    step,
    probeDesc: typeof series.probe_desc === "string" ? series.probe_desc : "",
    meta: series.meta || {},
    stats: series.stats || {},
  };
}

// detailSource mirrors the upstream "display_name || hostname" source name.
export function detailSource(meta: Partial<SeriesMeta> | Record<string, never> | null | undefined): string {
  const m = meta || {};
  return m.agent_id || m.probe_name || m.host || m.target_title || m.series_key || "unknown";
}

// smokeFallbackRuns finds consecutive detail rows that have no usable rank
// smoke and can fall back to the bucket's [min,max] range.
export function smokeFallbackRuns(
  rows: {
    xs?: (number | null)[];
    smoke?: SmokeRanks[];
    min?: (number | null)[];
    max?: (number | null)[];
    samples?: number;
  } | null | undefined,
  inRange?: (v: unknown) => boolean,
): number[][] {
  if (!rows || !Array.isArray(rows.xs)) return [];
  const samples = Math.max(0, Math.round(Number(rows.samples) || 0));
  if (samples > 0 && samples < 3) return [];
  const smoke = Array.isArray(rows.smoke) ? rows.smoke : [];
  const min = Array.isArray(rows.min) ? rows.min : [];
  const max = Array.isArray(rows.max) ? rows.max : [];
  const accept = typeof inRange === "function" ? inRange : (v: unknown) => num(v) && v >= 0;
  const runs: number[][] = [];
  let run: number[] = [];
  const flush = () => {
    if (run.length >= 2) runs.push(run);
    run = [];
  };
  for (let i = 0; i < rows.xs.length; i++) {
    const ranks = smoke[i];
    const hasSmoke = Array.isArray(ranks) && ranks.some((v) => num(v));
    const lo = min[i];
    const hi = max[i];
    if (!hasSmoke && num(lo) && num(hi) && lo <= hi && accept(lo)) {
      run.push(i);
    } else {
      flush();
    }
  }
  flush();
  return runs;
}

export function detailIntervalEnd(xs: number[], i: number, step: number): number {
  if (i + 1 < xs.length) return xs[i + 1];
  return xs[i] + (num(step) && step > 0 ? step : 1);
}

export function fitChartWidth(preferred: unknown, el: HTMLElement | null): number {
  const wanted = Math.max(1, Math.floor(num(preferred) ? preferred : 1));
  const available = Math.floor(el?.clientWidth || el?.parentElement?.clientWidth || 0);
  if (!available) return wanted;
  return Math.max(1, Math.min(wanted, available));
}

export function probeSummary(series: { probe_desc?: string }[]): string {
  const descriptions = new Set<string>();
  for (const s of series) {
    if (typeof s.probe_desc === "string" && s.probe_desc) descriptions.add(s.probe_desc);
  }
  if (!descriptions.size) return "";
  return descriptions.size === 1 ? Array.from(descriptions)[0] : "various probes";
}

// Overview labels follow the original graph: a single series is "med RTT",
// otherwise each row is "median RTT from <source>".
export function overviewLabels(series: GraphSeries[], multi: boolean): string[] {
  if (!multi) return series.map(() => "med RTT");
  const uniqueField = (field: "agent_id" | "probe_name"): string[] | null => {
    const values = series.map((s) => {
      const meta = s.meta || ({} as SeriesMeta);
      return meta[field] || "";
    });
    if (values.some((v) => !v) || new Set(values).size !== values.length) return null;
    return values;
  };
  const agents = uniqueField("agent_id");
  const probes = uniqueField("probe_name");
  const sources = series.map((s, i) => {
    if (agents) return agents[i];
    if (probes) return probes[i];
    const meta = s.meta || ({} as SeriesMeta);
    if (meta.probe_name && meta.agent_id) return `${meta.probe_name} @ ${meta.agent_id}`;
    return meta.probe_name || meta.agent_id || meta.target_title || s.series_key || `series ${i + 1}`;
  });
  if (new Set(sources).size !== sources.length) {
    return series.map((s, i) => `median RTT from ${s.series_key || `series ${i + 1}`}`);
  }
  return sources.map((source) => `median RTT from ${source}`);
}

export function seriesLabel(s: GraphSeries): string {
  const meta = s.meta || ({} as SeriesMeta);
  const parts: string[] = [];
  if (meta.group) parts.push(meta.group);
  if (meta.target_title) parts.push(meta.target_title);
  if (meta.probe_name) parts.push(meta.probe_name);
  let label = parts.join(" / ") || s.series_key;
  if (meta.agent_id) label += ` @ ${meta.agent_id}`;
  return label;
}

export interface DetailLegendModel {
  linkUp?: {
    prefix: string;
    items: { color: string; label: string }[];
    suffix: string;
  };
  stats: {
    median: string;
    loss: string;
    window: string;
  };
  bins: { threshold: number; color: string; label: string }[];
  note?: string;
  probeLine: string;
  date: string;
}

export function detailLegendModel(
  rows: DetailRows,
  payload: Partial<GraphResponse> | null | undefined,
  palette: LossPalette,
  presentation: PresentationConfig,
): DetailLegendModel {
  let linkUp: DetailLegendModel["linkUp"];
  if (
    presentation.detail.uptime_background === true &&
    !presentation.detail.loss_background &&
    rows.uptime.some(num)
  ) {
    const up = uptimePalette(presentation);
    const lastUp = lastUptimeSeconds(rows);
    if (lastUp !== null && up.keys.length) {
      linkUp = {
        prefix: `Link Up:     ${(lastUp / 86400).toFixed(1)} days  (`,
        items: up.keys.map((_key, i) => ({ color: up.colors[i], label: up.labels[i] })),
        suffix: ")",
      };
    }
  }
  const md = statsOf(rows.median);
  const sd = popStddev(rows.median);
  const ls = statsOf(rows.loss);
  const amas = md && num(sd) && sd > 0 ? md.avg / sd : null;
  const medianParts = md
    ? [
        `${detailSI(md.avg)} avg`,
        `${detailSI(md.max)} max`,
        `${detailSI(md.min)} min`,
        `${detailSI(md.now)} now`,
        `${num(sd) ? (sd * 1000).toFixed(1) : "—"} ms sd`,
        `${num(amas) ? amas.toFixed(1) : "—"} am/s`,
      ]
    : ["— avg", "— max", "— min", "— now", "— ms sd", "— am/s"];
  const lossParts = ls
    ? [
        `${ls.avg.toFixed(2)} % avg`,
        `${ls.max.toFixed(2)} % max`,
        `${ls.min.toFixed(2)} % min`,
        `${ls.now.toFixed(2)} % now`,
      ]
    : ["— % avg", "— % max", "— % min", "— % now"];
  const total = (rows.stats || {}) as GraphStats;
  const totalSent = Number(total.total_sent) || 0;
  const totalReceived = Number(total.total_received) || 0;
  const totalParts =
    totalSent > 0
      ? [
          `${num(total.total_loss_pct) ? (total.total_loss_pct as number).toFixed(2) : "—"} % total`,
          `${totalReceived}/${totalSent} recv/sent`,
        ]
      : ["— % total", "no packets"];
  const probeDesc = rows.probeDesc || (rows.meta as Partial<SeriesMeta>).probe_name || "probe";
  const interval = rows.interval > 0 ? `${rows.interval}s` : "?s";
  const model: DetailLegendModel = {
    linkUp,
    stats: {
      median: `median rtt:  ${medianParts.join("  ")}`,
      loss: `packet loss:  ${lossParts.join("  ")}`,
      window: `packet loss window:  ${totalParts.join("  ")}`,
    },
    bins: lossLegendBins(palette),
    probeLine: `probe:  ${palette.p} ${probeDesc} every ${interval}`,
    date: footerDate(payload && payload.to ? payload.to : new Date()),
  };
  if (rows.samples < 3) model.note = "(Not enough pings to draw any smoke.)";
  return model;
}

export interface DetailTableModel {
  rows: string[][];
  note: string;
}

export function detailTableModel(
  points: GraphPoint[],
  scopeLabel?: string,
  scopePrefix?: string,
): DetailTableModel {
  const nonEmpty = (points || []).filter((p) => p && p.has_data);
  let shown = nonEmpty;
  let omitted = 0;
  if (nonEmpty.length > 500) {
    const stride = Math.ceil(nonEmpty.length / 500);
    shown = nonEmpty.filter((_p, i) => i % stride === 0 || i === nonEmpty.length - 1);
    omitted = nonEmpty.length - shown.length;
  }
  const rows = shown.map((p) => [
    new Date(p.t * 1000).toLocaleString("zh-CN", { hour12: false }),
    p.rtt_median_ms != null ? p.rtt_median_ms.toFixed(2) : "—",
    p.rtt_avg_ms != null ? p.rtt_avg_ms.toFixed(2) : "—",
    p.rtt_min_ms != null ? p.rtt_min_ms.toFixed(2) : "—",
    p.rtt_max_ms != null ? p.rtt_max_ms.toFixed(2) : "—",
    p.rtt_stddev_ms != null ? p.rtt_stddev_ms.toFixed(2) : "—",
    p.loss_pct != null ? p.loss_pct.toFixed(1) : "—",
  ]);
  const scope = scopePrefix || (scopeLabel ? `数据表对应第一个时间档「${scopeLabel}」；` : "");
  let note: string;
  if (!nonEmpty.length) {
    note = `${scope}所选范围内没有数据。`;
  } else if (omitted > 0) {
    note = `${scope}共 ${nonEmpty.length} 个有数据的区间，表格抽样显示 ${shown.length} 行。`;
  } else {
    note = `${scope}共 ${nonEmpty.length} 个有数据的区间，时间按浏览器本地时区显示。`;
  }
  return { rows, note };
}

export interface DetailChartModelInput {
  rows: DetailRows;
  upper: number;
  palette: LossPalette;
  presentation: PresentationConfig;
}

export function detailChartState(input: DetailChartModelInput) {
  const { rows, upper, palette, presentation } = input;
  const logarithmic = presentation.detail.logarithmic === true;
  const lower = logarithmic ? logLowerLimit(upper) : 0;
  const upPalette = uptimePalette(presentation);
  return {
    rows,
    upper,
    palette,
    height: presentation.detail.height,
    logarithmic,
    lower,
    lossBackground: presentation.detail.loss_background === true,
    uptimeBg:
      presentation.detail.uptime_background === true &&
      !presentation.detail.loss_background &&
      upPalette.keys.length > 0 &&
      rows.uptime.some(num),
    uptimePalette: upPalette,
    nodataColor: presentation.detail.nodata_color,
  };
}

function logLowerLimit(upper: number): number {
  const u = num(upper) && upper > 0 ? upper : 1e-6;
  const base = u > 0.01 ? 0.001 : 0.0001;
  return base < u ? base : u / 10;
}

export { detailLossPalette, detailMaxMedian };
