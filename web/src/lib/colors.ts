import type { ColorThreshold, PresentationConfig } from "../api/types";
import { num } from "./format";

export interface LossPalette {
  p: number;
  keys: number[];
  colors: string[];
  labels: string[];
  custom: boolean;
}

export interface UptimePalette {
  keys: number[];
  colors: string[];
  labels: string[];
}

export const DEFAULT_PALETTE = [
  "#004586", "#ff420e", "#ffde20", "#579d1c", "#7e0021", "#83caff",
  "#314004", "#aecf00", "#4b1f6f", "#ff950e", "#c5000b", "#0084d1",
];

export function normalizeHexColor(value: unknown): string | null {
  if (typeof value !== "string") return null;
  const m = /^#?([0-9a-fA-F]{6})$/.exec(value.trim());
  return m ? `#${m[1].toLowerCase()}` : null;
}

// Loss colours follow the original SmokePing detail-graph defaults. The
// thresholds are loss counts per round derived from the probe's sample
// count; duplicate keys overwrite earlier entries exactly like upstream.
export function lossPalette(pings: unknown): LossPalette {
  let p = Math.round(Number(pings));
  if (!Number.isFinite(p) || p < 1) p = 5;
  const per01 = Math.max(Math.floor(0.01 * p), 1);
  const per05 = Math.max(Math.floor(0.05 * p), 2);
  const per10 = Math.max(Math.floor(0.1 * p), 3);
  const per25 = Math.max(Math.floor(0.25 * p), 4);
  const per50 = Math.max(Math.floor(0.5 * p), 5);
  const entries = new Map<number, { color: string; label: string }>();
  const put = (threshold: number, color: string, label: string) =>
    entries.set(threshold, { color, label });
  put(0, "#26ff00", "0");
  put(per01, "#00b8ff", displayLossRange(1, per01));
  put(per05, "#0059ff", displayLossRange(per01 + 1, per05));
  put(per10, "#7e00ff", displayLossRange(per05 + 1, per10));
  put(per25, "#ff00ff", displayLossRange(per10 + 1, per25));
  put(per50, "#ff5500", displayLossRange(per25 + 1, per50));
  put(p - 1, "#ff0000", displayLossRange(per50 + 1, p - 1));
  put(p, "#a00000", `${p}/${p}`);
  const keys = Array.from(entries.keys()).sort((a, b) => a - b);
  return {
    p,
    keys,
    colors: keys.map((k) => entries.get(k)!.color),
    labels: keys.map((k) => entries.get(k)!.label),
    custom: false,
  };
}

function displayLossRange(lower: number, upper: number): string {
  if (upper < lower) return String(upper);
  if (upper > lower) return `${lower}-${upper}`;
  return String(lower);
}

// customLossPalette maps the configured detail.loss_colors table onto the
// same structure as lossPalette(). Unlike the built-in table there is no
// implicit 0-loss bin: every configured row is used as given.
export function customLossPalette(entries: unknown, samples: unknown): LossPalette {
  const rounded = Math.round(Number(samples));
  const p = Number.isFinite(rounded) && rounded > 0 ? rounded : 5;
  const map = new Map<number, { color: string; label: string }>();
  const rows = Array.isArray(entries) ? (entries as Partial<ColorThreshold>[]) : [];
  for (const row of rows) {
    if (!row || !num(row.threshold) || row.threshold < 0) continue;
    const color = normalizeHexColor(row.color);
    if (!color) continue;
    map.set(row.threshold, { color, label: typeof row.label === "string" ? row.label : "" });
  }
  const keys = Array.from(map.keys()).sort((a, b) => a - b);
  return {
    p,
    keys,
    colors: keys.map((k) => map.get(k)!.color),
    labels: keys.map((k) => map.get(k)!.label),
    custom: true,
  };
}

export function detailLossPalette(
  rows: { samples: number },
  presentation: PresentationConfig,
): LossPalette {
  const custom = presentation.detail.loss_colors;
  if (Array.isArray(custom) && custom.length) return customLossPalette(custom, rows.samples);
  return lossPalette(rows.samples);
}

// lossBinAt returns the bin index for the upstream (prev, threshold]
// interval test. The default palette keeps the T2 clamping behaviour; the
// configured table skips thresholds above the probe's sample count.
export function lossBinAt(lossCount: unknown, palette: LossPalette | null | undefined): number {
  if (!num(lossCount) || !palette || !palette.keys.length) return -1;
  if (!palette.custom) {
    const x = Math.min(Math.max(lossCount, 0), palette.p);
    let i = 0;
    while (i < palette.keys.length - 1 && x > palette.keys[i]) i++;
    return i;
  }
  let prev = -1;
  for (let i = 0; i < palette.keys.length; i++) {
    const key = palette.keys[i];
    if (key > palette.p) continue;
    if (lossCount > prev && lossCount <= key) return i;
    prev = key;
  }
  return -1;
}

export function lossColorAt(
  lossCount: unknown,
  palette: LossPalette | null | undefined,
): string | null {
  const i = lossBinAt(lossCount, palette);
  return i >= 0 && palette ? palette.colors[i] : null;
}

export function lossLegendBins(palette: LossPalette): { threshold: number; color: string; label: string }[] {
  const out: { threshold: number; color: string; label: string }[] = [];
  for (let i = 0; i < palette.keys.length; i++) {
    if (palette.keys[i] > palette.p) continue;
    out.push({ threshold: palette.keys[i], color: palette.colors[i], label: palette.labels[i] });
  }
  return out;
}

// lcback: Colorspace.pm RGB -> HSL -> lighten -> RGB, matching the RGB and
// HSL formulas (including truncation) used for loss_background.
function rgbToHsl(rgb: number[]): number[] {
  let min = rgb[0];
  let maxIdx = 0;
  let max = rgb[0];
  for (let i = 1; i < 3; i++) {
    if (rgb[i] < min) min = rgb[i];
    if (rgb[i] > max) {
      max = rgb[i];
      maxIdx = i;
    }
  }
  const l = (max + min) / 2;
  const delta = max - min;
  if (delta === 0) return [0, 0, l];
  const s = l < 0.5 ? delta / (max + min) : delta / (2 - max - min);
  const dr = ((max - rgb[0]) / 6 + max / 2) / delta;
  const dg = ((max - rgb[1]) / 6 + max / 2) / delta;
  const db = ((max - rgb[2]) / 6 + max / 2) / delta;
  let h: number;
  if (maxIdx === 0) h = db - dg;
  else if (maxIdx === 1) h = 1 / 3 + dr - db;
  else h = 2 / 3 + dg - dr;
  if (h < 0) h += 1;
  else if (h > 1) h -= 1;
  return [h, s, l];
}

function hueToRgb(v1: number, v2: number, vh: number): number {
  if (vh < 0) vh += 1;
  else if (vh > 1) vh -= 1;
  if (vh * 6 < 1) return v1 + (v2 - v1) * 6 * vh;
  if (vh * 2 < 1) return v2;
  if (vh * 3 < 2) return v1 + (v2 - v1) * (2 / 3 - vh) * 6;
  return v1;
}

function hslToRgb(h: number, s: number, l: number): number[] {
  if (s === 0) return [l, l, l];
  const ls = l < 0.5 ? l * (1 + s) : l + s - s * l;
  const l2 = 2 * l - ls;
  return [hueToRgb(l2, ls, h + 1 / 3), hueToRgb(l2, ls, h), hueToRgb(l2, ls, h - 1 / 3)];
}

function rgbToHex(rgb: number[]): string {
  const channel = (value: number) => {
    const n = Math.max(0, Math.min(255, Math.floor(255 * value)));
    return n.toString(16).padStart(2, "0");
  };
  return `#${channel(rgb[0])}${channel(rgb[1])}${channel(rgb[2])}`;
}

const LCBACK_CACHE = new Map<string, string>();

export function lcback(color: unknown): string {
  const hex = normalizeHexColor(color);
  if (!hex) return "";
  if (LCBACK_CACHE.has(hex)) return LCBACK_CACHE.get(hex)!;
  const rgb = [0, 2, 4].map((i) => parseInt(hex.slice(1 + i, 3 + i), 16) / 255);
  const hsl = rgbToHsl(rgb);
  hsl[2] = (1 - hsl[2]) * (2 / 3) + hsl[2];
  const out = rgbToHex(hslToRgb(hsl[0], hsl[1], hsl[2]));
  LCBACK_CACHE.set(hex, out);
  return out;
}

// lossBackgroundColor applies the upstream lcback pastel transform. The
// 0-loss bin is never drawn as a background.
export function lossBackgroundColor(
  lossCount: unknown,
  palette: LossPalette | null | undefined,
): string | null {
  const i = lossBinAt(lossCount, palette);
  if (i < 0 || !palette) return null;
  if (palette.keys[i] === 0) return null;
  return lcback(palette.colors[i]);
}

// Uptime colour table and bin lookup. Thresholds are compared against the
// uptime seconds (not days), using the same (prev, threshold] interval.
const uptimePaletteCache = new WeakMap<PresentationConfig, UptimePalette>();

export function uptimePalette(presentation: PresentationConfig): UptimePalette {
  const cached = uptimePaletteCache.get(presentation);
  if (cached) return cached;
  const map = new Map<number, { color: string; label: string }>();
  for (const row of presentation.detail.uptime_colors || []) {
    if (!row || !num(row.threshold) || row.threshold < 0) continue;
    const color = normalizeHexColor(row.color);
    if (!color) continue;
    map.set(row.threshold, { color, label: typeof row.label === "string" ? row.label : "" });
  }
  const keys = Array.from(map.keys()).sort((a, b) => a - b);
  const palette = {
    keys,
    colors: keys.map((k) => map.get(k)!.color),
    labels: keys.map((k) => map.get(k)!.label),
  };
  uptimePaletteCache.set(presentation, palette);
  return palette;
}

export function uptimeBinAt(seconds: unknown, palette: UptimePalette): number {
  if (!num(seconds) || !palette || !palette.keys.length) return -1;
  let prev = -1;
  for (let i = 0; i < palette.keys.length; i++) {
    const key = palette.keys[i];
    if (seconds > prev && seconds <= key) return i;
    prev = key;
  }
  return -1;
}

export function lastUptimeSeconds(rows: { uptime: (number | null)[] }): number | null {
  for (let i = rows.uptime.length - 1; i >= 0; i--) {
    const v = rows.uptime[i];
    if (num(v)) return v;
  }
  return null;
}

// Smoke layer colours. Upstream smokecol() builds floor(p/2) opaque grey
// layers: ibot=1 is the lightest outer band, the last layer is the darkest.
export function smokeColor(pings: number, ibot: number): string | null {
  const half = pings / 2;
  if (!(half > 0)) return null;
  const value = Math.floor((190 / half) * (half - ibot)) + 50;
  const clamped = Math.max(0, Math.min(255, value));
  const hex = clamped.toString(16).padStart(2, "0");
  return `#${hex}${hex}${hex}`;
}
