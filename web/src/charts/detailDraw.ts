import type uPlot from "uplot";
import { lossBackgroundColor, lossColorAt, smokeColor, uptimeBinAt, type LossPalette, type UptimePalette } from "../lib/colors";
import { detailIntervalEnd, smokeFallbackRuns, type DetailRows } from "../lib/detail";
import { num } from "../lib/format";

export interface DetailDrawState {
  rows: DetailRows;
  upper: number;
  palette: LossPalette;
  height: number;
  logarithmic: boolean;
  lower: number;
  lossBackground: boolean;
  uptimeBg: boolean;
  uptimePalette: UptimePalette;
  nodataColor: string | null;
}

interface BBox {
  left: number;
  top: number;
  width: number;
  height: number;
}

// paintBackgroundRuns fills full-height strips between points. Each point's
// colour covers [t_i, t_{i+1}); the inserted gap marker therefore covers
// the rest of a large missing-data gap.
function paintBackgroundRuns(
  ctx: CanvasRenderingContext2D,
  bbox: BBox,
  rows: DetailRows,
  colorAt: (i: number) => string | null | undefined,
  xPos: number[],
  endPos: number[],
) {
  let runColor: string | null = null;
  let runStart = 0;
  let runEndX: number | null = null;
  const flush = () => {
    if (runColor !== null && runEndX !== null && runEndX > xPos[runStart]) {
      const x0 = xPos[runStart];
      const x1 = runEndX;
      if (x1 > x0) {
        ctx.fillStyle = runColor;
        ctx.fillRect(x0, bbox.top, x1 - x0, bbox.height);
      }
    }
    runColor = null;
    runEndX = null;
  };
  for (let i = 0; i < rows.xs.length; i++) {
    const color = colorAt(i);
    const endX = endPos[i];
    if (color && color === runColor) {
      runEndX = endX;
    } else {
      flush();
      if (color) {
        runColor = color;
        runStart = i;
        runEndX = endX;
      }
    }
  }
  flush();
}

// paintBackgroundRunsBelow approximates the upstream @upsmoke / @losssmoke
// redraw: the same bin colour is painted again from the bottom of the plot
// up to the second-lowest smoke sample.
function paintBackgroundRunsBelow(
  ctx: CanvasRenderingContext2D,
  u: uPlot,
  bbox: BBox,
  rows: DetailRows,
  colorAt: (i: number) => string | null | undefined,
  topAt: (i: number) => number | null | undefined,
  validTop: (v: unknown) => boolean,
  xPos: number[],
  endPos: number[],
) {
  const xs = rows.xs;
  const bottom = bbox.top + bbox.height;
  let runColor: string | null = null;
  let run: { x: number; y: number }[] = [];
  let runEndX: number | null = null;
  const flush = () => {
    if (runColor !== null && run.length) {
      const last = run[run.length - 1];
      ctx.beginPath();
      ctx.moveTo(run[0].x, run[0].y);
      for (let k = 1; k < run.length; k++) ctx.lineTo(run[k].x, run[k].y);
      ctx.lineTo(runEndX as number, last.y);
      ctx.lineTo(runEndX as number, bottom);
      ctx.lineTo(run[0].x, bottom);
      ctx.closePath();
      ctx.fillStyle = runColor;
      ctx.fill();
    }
    runColor = null;
    run = [];
    runEndX = null;
  };
  for (let i = 0; i < xs.length; i++) {
    const color = colorAt(i);
    const top = topAt(i);
    if (color && validTop(top)) {
      const point = { x: xPos[i], y: u.valToPos(top as number, "y", true) };
      const endX = endPos[i];
      if (color === runColor) {
        run.push(point);
        runEndX = endX;
      } else {
        flush();
        runColor = color;
        run = [point];
        runEndX = endX;
      }
    } else {
      flush();
    }
  }
  flush();
}

function detailFillPointsBand(
  ctx: CanvasRenderingContext2D,
  u: uPlot,
  run: number[],
  lo: number[],
  hi: number[],
  color: string,
  xPos: number[],
) {
  if (run.length < 2) return;
  ctx.beginPath();
  for (let k = 0; k < run.length; k++) {
    const x = xPos[run[k]];
    const y = u.valToPos(hi[k], "y", true);
    if (k === 0) ctx.moveTo(x, y);
    else ctx.lineTo(x, y);
  }
  for (let k = run.length - 1; k >= 0; k--) {
    ctx.lineTo(xPos[run[k]], u.valToPos(lo[k], "y", true));
  }
  ctx.closePath();
  ctx.fillStyle = color;
  ctx.fill();
}

// detailFillLossRun fills the loss-coloured band around the median. The
// upstream geometry is median +/- swidth with swidth = upper/height; the
// visible minimum thickness is kept at 2px.
function detailFillLossRun(
  ctx: CanvasRenderingContext2D,
  u: uPlot,
  run: number[],
  median: (number | null)[],
  swidth: number,
  color: string,
  xPos: number[],
) {
  if (run.length < 2) return;
  const top: number[] = [];
  const bottom: number[] = [];
  for (let k = 0; k < run.length; k++) {
    const m = median[run[k]] as number;
    const y = u.valToPos(m, "y", true);
    let half = 1;
    if (num(swidth) && swidth > 0) {
      const y2 = u.valToPos(m + swidth, "y", true);
      half = Math.max(1, Math.abs(y2 - y));
    }
    top.push(y - half);
    bottom.push(y + half);
  }
  ctx.beginPath();
  for (let k = 0; k < run.length; k++) {
    const x = xPos[run[k]];
    if (k === 0) ctx.moveTo(x, top[k]);
    else ctx.lineTo(x, top[k]);
  }
  for (let k = run.length - 1; k >= 0; k--) {
    ctx.lineTo(xPos[run[k]], bottom[k]);
  }
  ctx.closePath();
  ctx.fillStyle = color;
  ctx.fill();
}

let darkInitialized = false;
let darkMatches = false;
let darkQuery: MediaQueryList | null = null;
const darkListeners = new Set<() => void>();

function initDarkMode() {
  if (darkInitialized) return;
  darkInitialized = true;
  if (typeof window === "undefined" || typeof window.matchMedia !== "function") return;
  darkQuery = window.matchMedia("(prefers-color-scheme: dark)");
  darkMatches = darkQuery.matches;
  const onChange = (event: MediaQueryListEvent) => {
    darkMatches = event.matches;
    for (const listener of darkListeners) listener();
  };
  if (darkQuery.addEventListener) darkQuery.addEventListener("change", onChange);
  else if (typeof darkQuery.addListener === "function") darkQuery.addListener(onChange);
}

export function prefersDark(): boolean {
  initDarkMode();
  return darkMatches;
}

// watchDarkMode lets a mounted chart redraw when the OS theme changes; the
// matchMedia call itself is cached instead of running on every draw.
export function watchDarkMode(listener: () => void): () => void {
  initDarkMode();
  darkListeners.add(listener);
  return () => {
    darkListeners.delete(listener);
  };
}

// drawDetailChart follows SmokePing 2.9.0's layer order: optional full-height
// background, smoke grey bands, background redraw, median line, loss-coloured
// median band and finally the nodata area.
export function drawDetailChart(u: uPlot, st: DetailDrawState) {
  const rows = st.rows;
  if (!rows || !rows.xs.length || !u.ctx) return;
  const ctx = u.ctx;
  const bbox = (u.bbox || { left: 0, top: 0, width: u.width, height: u.height }) as BBox;
  const upper = st.upper;
  const log = !!st.logarithmic;
  // LIMIT semantics for the median line and its loss band: values above the
  // fixed upper limit become gaps.
  const valid = (v: number | null): v is number =>
    num(v) && v <= upper && (log ? v > 0 : v >= 0);
  // Band endpoints only require a valid lower endpoint on the axis domain.
  const axisValid = (v: unknown): v is number => num(v) && (log ? v > 0 : v >= 0);
  const bandValid = (lo: unknown, hi: unknown) => axisValid(lo) && num(hi) && hi >= (lo as number);
  const xs = rows.xs;
  const xPos = new Array<number>(xs.length);
  const endPos = new Array<number>(xs.length);
  for (let i = 0; i < xs.length; i++) {
    xPos[i] = u.valToPos(xs[i], "x", true);
    endPos[i] = u.valToPos(detailIntervalEnd(xs, i, rows.step), "x", true);
  }
  const palette = st.palette;
  ctx.save();
  ctx.beginPath();
  ctx.rect(bbox.left, bbox.top, bbox.width, bbox.height);
  ctx.clip();

  // 0. Optional full-height background: loss bins or uptime bins. They are
  // mutually exclusive upstream and are painted before the smoke layers.
  let bgColorAt: ((i: number) => string | null) | null = null;
  if (st.lossBackground) {
    bgColorAt = (i) => {
      const lossPct = rows.loss[i];
      if (!num(lossPct)) return null;
      return lossBackgroundColor((lossPct * palette.p) / 100, palette);
    };
  } else if (st.uptimeBg) {
    const up = st.uptimePalette;
    bgColorAt = (i) => {
      const seconds = rows.uptime[i];
      if (!num(seconds)) return null;
      const idx = uptimeBinAt(seconds, up);
      return idx >= 0 ? up.colors[idx] : null;
    };
  }
  if (bgColorAt) paintBackgroundRuns(ctx, bbox, rows, bgColorAt, xPos, endPos);

  // 1. Smoke layers: floor(p/2) opaque grey bands between rank pairs.
  if (rows.samples >= 3) {
    const layers = Math.floor(rows.samples / 2);
    for (let ibot = 1; ibot <= layers; ibot++) {
      const itop = rows.samples + 1 - ibot;
      const color = smokeColor(rows.samples, ibot);
      if (!color) continue;
      let run: number[] = [];
      let lo: number[] = [];
      let hi: number[] = [];
      const flush = () => {
        detailFillPointsBand(ctx, u, run, lo, hi, color, xPos);
        run = [];
        lo = [];
        hi = [];
      };
      for (let i = 0; i < xs.length; i++) {
        const ranks = rows.smoke[i];
        const bottom = ranks && ranks.length >= ibot ? ranks[ibot - 1] : null;
        const top = ranks && ranks.length >= itop ? ranks[itop - 1] : null;
        if (bandValid(bottom, top)) {
          run.push(i);
          lo.push(bottom as number);
          hi.push(top as number);
        } else {
          flush();
        }
      }
      flush();
    }
  }

  // 1b. Legacy buckets without rank smoke fall back to a translucent band.
  for (const run of smokeFallbackRuns(rows, axisValid)) {
    const lo = run.map((i) => rows.min[i] as number);
    const hi = run.map((i) => rows.max[i] as number);
    detailFillPointsBand(ctx, u, run, lo, hi, "rgba(148,163,184,0.28)", xPos);
  }

  // 2. Background redraw over the lower smoke region.
  if (bgColorAt) {
    const topAt = (i: number) => {
      const ranks = rows.smoke[i];
      return ranks && ranks.length >= 2 ? ranks[1] : null;
    };
    paintBackgroundRunsBelow(ctx, u, bbox, rows, bgColorAt, topAt, axisValid, xPos, endPos);
  }

  // 3. Median line LINE1 #202020 (dark theme uses the panel foreground).
  const lineColor = prefersDark() ? "#e5e7eb" : "#202020";
  ctx.beginPath();
  let started = false;
  for (let i = 0; i < xs.length; i++) {
    const v = rows.median[i];
    if (valid(v)) {
      const x = xPos[i];
      const y = u.valToPos(v, "y", true);
      if (!started) {
        ctx.moveTo(x, y);
        started = true;
      } else {
        ctx.lineTo(x, y);
      }
    } else {
      started = false;
    }
  }
  ctx.strokeStyle = lineColor;
  ctx.lineWidth = 1;
  ctx.stroke();

  // 4. Loss-bucketed median +/- swidth band, drawn on top of LINE1.
  const swidth = upper / Math.max(1, st.height);
  let run: number[] = [];
  let runColor: string | null = null;
  const flushLoss = () => {
    if (run.length && runColor) {
      detailFillLossRun(ctx, u, run, rows.median, swidth, runColor, xPos);
    }
    run = [];
    runColor = null;
  };
  for (let i = 0; i < xs.length; i++) {
    const med = rows.median[i];
    let color: string | null = null;
    if (valid(med) && num(rows.loss[i])) {
      color = lossColorAt(((rows.loss[i] as number) * palette.p) / 100, palette);
    }
    if (color && color === runColor) {
      run.push(i);
    } else {
      flushLoss();
      if (color) {
        run = [i];
        runColor = color;
      }
    }
  }
  flushLoss();

  // 5. Nodata area: loss UNKNOWN fills the full height.
  if (st.nodataColor) {
    paintBackgroundRuns(
      ctx,
      bbox,
      rows,
      (i) => (!num(rows.loss[i]) ? st.nodataColor : null),
      xPos,
      endPos,
    );
  }
  ctx.restore();
}

export function detailDrawPlugin(getState: () => DetailDrawState | null): uPlot.Plugin {
  return {
    hooks: {
      draw: [
        (u) => {
          const st = getState();
          if (st) drawDetailChart(u, st);
        },
      ],
    },
  };
}
