import uPlot from "uplot";
import "uplot/dist/uPlot.min.css";
import type { GraphResponse, GraphSeries, PresentationConfig } from "../api/types";
import { detailLossPalette, type LossPalette } from "../lib/colors";
import {
  detailChartState,
  fitChartWidth,
  type DetailRows,
} from "../lib/detail";
import { num } from "../lib/format";
import { buildOverlayPlot, type OverlayBuild, type OverlayOptions } from "../lib/overlay";
import { logLowerLimit } from "../lib/stats";
import { parseISO } from "../lib/time";
import { overlayAxes } from "./axes";
import { detailDrawPlugin, type DetailDrawState } from "./detailDraw";

interface ResizeEntry {
  cb: () => void;
  timer: number | null;
  el: Element;
}

const resizeEntries = new WeakMap<Element, ResizeEntry>();
const activeElements = new Set<Element>();
const pendingResize = new Set<ResizeEntry>();
let sharedObserver: ResizeObserver | null = null;
let resizeFrame: number | null = null;

function flushResize() {
  resizeFrame = null;
  const batch = Array.from(pendingResize);
  pendingResize.clear();
  for (const entry of batch) {
    if (entry.el.isConnected && resizeEntries.get(entry.el) === entry) entry.cb();
  }
}

function scheduleResize(entry: ResizeEntry) {
  pendingResize.add(entry);
  if (resizeFrame !== null) return;
  if (typeof requestAnimationFrame === "function") {
    resizeFrame = requestAnimationFrame(flushResize);
  } else {
    resizeFrame = setTimeout(flushResize, 0) as unknown as number;
  }
}

// observeResize shares one ResizeObserver and one 120ms debounce across all
// charts on a page. It returns an unsubscribe function that clears timers
// and detaches the element.
export function observeResize(el: Element, cb: () => void): () => void {
  if (typeof ResizeObserver === "undefined") return () => {};
  const entry: ResizeEntry = { cb, timer: null, el };
  resizeEntries.set(el, entry);
  activeElements.add(el);
  if (!sharedObserver) {
    sharedObserver = new ResizeObserver((entries) => {
      for (const e of entries) {
        const state = resizeEntries.get(e.target);
        if (!state) continue;
        if (!e.target.isConnected) {
          if (state.timer !== null) clearTimeout(state.timer);
          resizeEntries.delete(e.target);
          activeElements.delete(e.target);
          pendingResize.delete(state);
          sharedObserver?.unobserve(e.target);
          continue;
        }
        if (state.timer !== null) clearTimeout(state.timer);
        state.timer = setTimeout(() => {
          state.timer = null;
          if (e.target.isConnected) scheduleResize(state);
        }, 120) as unknown as number;
      }
    });
  }
  sharedObserver.observe(el);
  return () => {
    const state = resizeEntries.get(el);
    if (state?.timer !== null && state?.timer !== undefined) clearTimeout(state.timer);
    resizeEntries.delete(el);
    activeElements.delete(el);
    if (state) pendingResize.delete(state);
    sharedObserver?.unobserve(el);
    if (!activeElements.size && sharedObserver) {
      sharedObserver.disconnect();
      sharedObserver = null;
    }
  };
}

interface VisibilityEntry {
  el: Element;
  cb: () => void;
}

const visibilityEntries = new WeakMap<Element, VisibilityEntry>();
const activeVisibility = new Set<VisibilityEntry>();
let sharedVisibilityObserver: IntersectionObserver | null = null;

// observeVisible shares one IntersectionObserver across all mini graphs. It
// keeps the original 300px rootMargin and only fires once per element.
export function observeVisible(el: Element, cb: () => void): () => void {
  if (typeof IntersectionObserver === "undefined") {
    cb();
    return () => {};
  }
  const entry: VisibilityEntry = { el, cb };
  visibilityEntries.set(el, entry);
  activeVisibility.add(entry);
  if (!sharedVisibilityObserver) {
    sharedVisibilityObserver = new IntersectionObserver(
      (entries) => {
        for (const e of entries) {
          if (!e.isIntersecting) continue;
          const state = visibilityEntries.get(e.target);
          if (!state) continue;
          visibilityEntries.delete(e.target);
          activeVisibility.delete(state);
          sharedVisibilityObserver?.unobserve(e.target);
          if (!activeVisibility.size && sharedVisibilityObserver) {
            sharedVisibilityObserver.disconnect();
            sharedVisibilityObserver = null;
          }
          state.cb();
        }
      },
      { rootMargin: "300px 0px" },
    );
  }
  sharedVisibilityObserver.observe(el);
  return () => {
    const state = visibilityEntries.get(el);
    if (!state) return;
    visibilityEntries.delete(el);
    activeVisibility.delete(state);
    sharedVisibilityObserver?.unobserve(el);
    if (!activeVisibility.size && sharedVisibilityObserver) {
      sharedVisibilityObserver.disconnect();
      sharedVisibilityObserver = null;
    }
  };
}

export interface OverlayChartHandle {
  plot: uPlot;
  bounds: [number, number] | null;
  build: OverlayBuild;
  resetZoom(): void;
  setWidth(width: number): void;
  destroy(): void;
}

const overlayStructures = new WeakMap<OverlayChartHandle, string>();

function overlayStructure(series: GraphSeries[], opts: OverlayOptions): string {
  return JSON.stringify({
    keys: series.map((s) => s.series_key),
    colors: opts.colors,
    height: opts.height,
    logarithmic: !!opts.logarithmic,
    interactive: !!opts.interactive,
    maxRTT: opts.maxRTT ?? null,
  });
}

export function createOverlayChart(
  plotEl: HTMLElement,
  series: GraphSeries[],
  opts: OverlayOptions,
): OverlayChartHandle {
  const build = buildOverlayPlot(series, opts);
  const logarithmic = !!opts.logarithmic;
  const height = opts.height;
  const yScale: uPlot.Scale = logarithmic
    ? { distr: 3, range: () => [logLowerLimit(build.upper), build.upper] as [number, number] }
    : { range: () => [0, build.upper] as [number, number] };
  const plot = new uPlot(
    {
      width: fitChartWidth(opts.width || 600, plotEl),
      height,
      padding: height < 100 ? [2, 8, 0, 0] : [6, 10, 0, 0],
      legend: { show: false },
      cursor: {
        points: { show: false },
        drag: { x: !!opts.interactive, y: false, setScale: !!opts.interactive },
      },
      scales: { x: { time: true }, y: yScale },
      axes: overlayAxes(opts.rangeSeconds, height),
      series: build.seriesConfigs,
      bands: build.bands,
    },
    build.data as unknown as uPlot.AlignedData,
    plotEl,
  );
  if (build.range) plot.setScale("x", { min: build.range[0], max: build.range[1] });
  const handle: OverlayChartHandle = {
    plot,
    bounds: build.range,
    build,
    resetZoom() {
      if (build.range) plot.setScale("x", { min: build.range[0], max: build.range[1] });
    },
    setWidth(width: number) {
      if (width === plot.width) return;
      plot.setSize({ width, height });
    },
    destroy() {
      plot.destroy();
    },
  };
  overlayStructures.set(handle, overlayStructure(series, opts));
  return handle;
}

export function updateOverlayChart(
  handle: OverlayChartHandle,
  series: GraphSeries[],
  opts: OverlayOptions,
): boolean {
  if (overlayStructures.get(handle) !== overlayStructure(series, opts)) return false;
  const next = buildOverlayPlot(series, opts);
  Object.assign(handle.build, next);
  handle.bounds = next.range;
  const axes = overlayAxes(opts.rangeSeconds, opts.height);
  (handle.plot.axes[0] as uPlot.Axis).values = axes[0].values;
  handle.plot.setData(next.data as unknown as uPlot.AlignedData);
  if (next.range) {
    handle.plot.setScale("x", { min: next.range[0], max: next.range[1] });
  }
  return true;
}

export interface DetailChartHandle {
  plot: uPlot;
  bounds: [number, number] | null;
  state: DetailDrawState;
  resetZoom(): void;
  setWidth(width: number): void;
  destroy(): void;
}

const detailStructures = new WeakMap<DetailChartHandle, string>();

export function createDetailChart(
  plotEl: HTMLElement,
  payload: GraphResponse,
  rows: DetailRows,
  upper: number,
  rangeSeconds: number,
  presentation: PresentationConfig,
  palette?: LossPalette | null,
): DetailChartHandle {
  const usedPalette = palette ?? detailLossPalette(rows, presentation);
  const state = detailChartState({ rows, upper, palette: usedPalette, presentation });
  const fromSec = parseISO(payload.from);
  const toSec = parseISO(payload.to);
  const bounds: [number, number] | null =
    Number.isFinite(fromSec) && Number.isFinite(toSec) && (toSec as number) > (fromSec as number)
      ? [fromSec as number, toSec as number]
      : null;
  const spanSeconds = bounds ? bounds[1] - bounds[0] : Math.max(1, rangeSeconds);
  const logarithmic = state.logarithmic;
  const yScale: uPlot.Scale = logarithmic
    ? { distr: 3, range: () => [state.lower, state.upper] as [number, number] }
    : { range: () => [0, state.upper] as [number, number] };
  const plotMedian = logarithmic
    ? rows.median.map((v) => (num(v) && v > 0 ? v : null))
    : rows.median;
  const plot = new uPlot(
    {
      width: fitChartWidth(presentation.detail.width, plotEl),
      height: presentation.detail.height,
      padding: [8, 12, 0, 0],
      legend: { show: false },
      cursor: { points: { show: false }, drag: { x: true, y: false, setScale: true } },
      scales: { x: { time: true }, y: yScale },
      axes: overlayAxes(spanSeconds, presentation.detail.height),
      series: [
        { label: "时间" },
        { label: "median", stroke: "rgba(0,0,0,0)", width: 0, spanGaps: false },
      ],
      plugins: [detailDrawPlugin(() => state)],
    },
    [rows.xs, plotMedian] as unknown as uPlot.AlignedData,
    plotEl,
  );
  if (bounds) plot.setScale("x", { min: bounds[0], max: bounds[1] });
  const handle: DetailChartHandle = {
    plot,
    bounds,
    state,
    resetZoom() {
      const current = handle.bounds;
      if (current) plot.setScale("x", { min: current[0], max: current[1] });
    },
    setWidth(width: number) {
      if (width === plot.width) return;
      plot.setSize({ width, height: presentation.detail.height });
    },
    destroy() {
      plot.destroy();
    },
  };
  detailStructures.set(
    handle,
    JSON.stringify({
      height: presentation.detail.height,
      logarithmic: presentation.detail.logarithmic === true,
    }),
  );
  return handle;
}

export function updateDetailChart(
  handle: DetailChartHandle,
  payload: GraphResponse,
  rows: DetailRows,
  upper: number,
  rangeSeconds: number,
  presentation: PresentationConfig,
  palette?: LossPalette | null,
): boolean {
  const structure = JSON.stringify({
    height: presentation.detail.height,
    logarithmic: presentation.detail.logarithmic === true,
  });
  if (detailStructures.get(handle) !== structure) return false;
  const usedPalette = palette ?? detailLossPalette(rows, presentation);
  const next = detailChartState({ rows, upper, palette: usedPalette, presentation });
  Object.assign(handle.state, next);
  const fromSec = parseISO(payload.from);
  const toSec = parseISO(payload.to);
  const bounds: [number, number] | null =
    Number.isFinite(fromSec) && Number.isFinite(toSec) && (toSec as number) > (fromSec as number)
      ? [fromSec as number, toSec as number]
      : null;
  const spanSeconds = bounds ? bounds[1] - bounds[0] : Math.max(1, rangeSeconds);
  handle.bounds = bounds;
  const plotMedian = handle.state.logarithmic
    ? rows.median.map((v) => (num(v) && v > 0 ? v : null))
    : rows.median;
  (handle.plot.axes[0] as uPlot.Axis).values = overlayAxes(
    spanSeconds,
    handle.state.height,
  )[0].values;
  handle.plot.setData([rows.xs, plotMedian] as unknown as uPlot.AlignedData);
  if (bounds) handle.plot.setScale("x", { min: bounds[0], max: bounds[1] });
  return true;
}
