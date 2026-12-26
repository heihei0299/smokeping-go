import uPlot from "uplot";
import "uplot/dist/uPlot.min.css";
import type { GraphResponse, GraphSeries, PresentationConfig } from "../api/types";
import { detailLossPalette } from "../lib/colors";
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
}

const resizeEntries = new WeakMap<Element, ResizeEntry>();
const activeElements = new Set<Element>();
let sharedObserver: ResizeObserver | null = null;

// observeResize shares one ResizeObserver and one 120ms debounce across all
// charts on a page. It returns an unsubscribe function that clears timers
// and detaches the element.
export function observeResize(el: Element, cb: () => void): () => void {
  if (typeof ResizeObserver === "undefined") return () => {};
  const entry: ResizeEntry = { cb, timer: null };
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
          sharedObserver?.unobserve(e.target);
          continue;
        }
        if (state.timer !== null) clearTimeout(state.timer);
        state.timer = setTimeout(() => {
          state.timer = null;
          if (e.target.isConnected) state.cb();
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
    sharedObserver?.unobserve(el);
    if (!activeElements.size && sharedObserver) {
      sharedObserver.disconnect();
      sharedObserver = null;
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
  return {
    plot,
    bounds: build.range,
    build,
    resetZoom() {
      if (build.range) plot.setScale("x", { min: build.range[0], max: build.range[1] });
    },
    setWidth(width: number) {
      plot.setSize({ width, height });
    },
    destroy() {
      plot.destroy();
    },
  };
}

export interface DetailChartHandle {
  plot: uPlot;
  bounds: [number, number] | null;
  state: DetailDrawState;
  resetZoom(): void;
  setWidth(width: number): void;
  destroy(): void;
}

export function createDetailChart(
  plotEl: HTMLElement,
  payload: GraphResponse,
  rows: DetailRows,
  upper: number,
  rangeSeconds: number,
  presentation: PresentationConfig,
): DetailChartHandle {
  const palette = detailLossPalette(rows, presentation);
  const state = detailChartState({ rows, upper, palette, presentation });
  const fromSec = parseISO(payload.from);
  const toSec = parseISO(payload.to);
  const bounds: [number, number] | null =
    Number.isFinite(fromSec) && Number.isFinite(toSec) && (toSec as number) > (fromSec as number)
      ? [fromSec as number, toSec as number]
      : null;
  const spanSeconds = bounds ? bounds[1] - bounds[0] : Math.max(1, rangeSeconds);
  const logarithmic = state.logarithmic;
  const yScale: uPlot.Scale = logarithmic
    ? { distr: 3, range: () => [state.lower, upper] as [number, number] }
    : { range: () => [0, upper] as [number, number] };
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
  return {
    plot,
    bounds,
    state,
    resetZoom() {
      if (bounds) plot.setScale("x", { min: bounds[0], max: bounds[1] });
    },
    setWidth(width: number) {
      plot.setSize({ width, height: presentation.detail.height });
    },
    destroy() {
      plot.destroy();
    },
  };
}
