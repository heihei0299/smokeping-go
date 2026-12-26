import { afterEach, describe, expect, it, vi } from "vitest";
import normalFixture from "../../testdata/fixtures/graph-normal.json";
import type { GraphResponse } from "../api/types";
import { detailLossPalette } from "../lib/colors";
import { buildDetailRows } from "../lib/detail";
import { normalizePresentation } from "../lib/presentation";

const fake = vi.hoisted(() => ({ instances: [] as FakePlot[] }));

interface FakePlot {
  width: number;
  height: number;
  axes: { values?: unknown }[];
  opts: {
    scales: { y: { range: () => [number, number]; distr?: number } };
  };
  data: unknown;
  setDataCalls: number;
  setSizeCalls: number;
  scales: [string, unknown][];
  destroyed: boolean;
  setData(data: unknown): void;
  setScale(name: string, range: unknown): void;
  setSize(size: { width: number; height: number }): void;
  destroy(): void;
}

vi.mock("uplot", () => {
  class FakeUPlot implements FakePlot {
    width: number;
    height: number;
    axes: { values?: unknown }[];
    opts: FakePlot["opts"];
    data: unknown;
    setDataCalls = 0;
    setSizeCalls = 0;
    scales: [string, unknown][] = [];
    destroyed = false;
    constructor(opts: FakePlot["opts"] & { width: number; height: number; axes: { values?: unknown }[] }, data: unknown) {
      this.width = opts.width;
      this.height = opts.height;
      this.axes = opts.axes;
      this.opts = opts;
      this.data = data;
      fake.instances.push(this);
    }
    setData(data: unknown) {
      this.data = data;
      this.setDataCalls += 1;
    }
    setScale(name: string, range: unknown) {
      this.scales.push([name, range]);
    }
    setSize(size: { width: number; height: number }) {
      this.width = size.width;
      this.height = size.height;
      this.setSizeCalls += 1;
    }
    destroy() {
      this.destroyed = true;
    }
  }
  return { default: FakeUPlot };
});

import {
  createDetailChart,
  createOverlayChart,
  observeResize,
  observeVisible,
  updateDetailChart,
  updateOverlayChart,
} from "./createChart";

const graph = normalFixture as GraphResponse;
const presentation = normalizePresentation({});
const series = graph.series.map((s) => ({ ...s, _from: graph.from, _to: graph.to }));
const overlayOpts = {
  width: 600,
  height: 50,
  rangeSeconds: 10800,
  colors: ["#004586", "#ff420e"],
  from: graph.from,
  to: graph.to,
  interactive: false,
};

afterEach(() => {
  fake.instances.length = 0;
  document.body.innerHTML = "";
  vi.unstubAllGlobals();
});

describe("chart update helpers", () => {
  it("updates overlay data, bounds and axis labels without creating a new plot", () => {
    const el = document.createElement("div");
    document.body.appendChild(el);
    const handle = createOverlayChart(el, series, overlayOpts);
    const plot = fake.instances[0];
    expect(fake.instances).toHaveLength(1);
    const oldValues = plot.axes[0].values;

    handle.setWidth(600);
    expect(plot.setSizeCalls).toBe(0);
    handle.setWidth(500);
    expect(plot.setSizeCalls).toBe(1);

    expect(
      updateOverlayChart(handle, series, { ...overlayOpts, rangeSeconds: 3600 }),
    ).toBe(true);
    expect(fake.instances).toHaveLength(1);
    expect(plot.setDataCalls).toBe(1);
    expect(plot.axes[0].values).not.toBe(oldValues);
    expect(plot.scales).toContainEqual(["x", { min: Date.parse(graph.from) / 1000, max: Date.parse(graph.to) / 1000 }]);
    expect(
      updateOverlayChart(handle, [{ ...series[0], series_key: "other" }], overlayOpts),
    ).toBe(false);
    handle.destroy();
    expect(plot.destroyed).toBe(true);
  });

  it("updates detail state in place and uses the passed palette", () => {
    const el = document.createElement("div");
    document.body.appendChild(el);
    const rows = buildDetailRows(graph);
    const palette = detailLossPalette(rows, presentation);
    const handle = createDetailChart(el, graph, rows, 3.6, 10800, presentation, palette);
    const plot = fake.instances[0];
    const stateRef = handle.state;
    expect(updateDetailChart(handle, graph, rows, 4.5, 3600, presentation, palette)).toBe(true);
    expect(handle.state).toBe(stateRef);
    expect(handle.state.upper).toBe(4.5);
    expect(handle.state.palette).toBe(palette);
    expect(plot.opts.scales.y.range()).toEqual([0, 4.5]);
    expect(plot.setDataCalls).toBe(1);

    const log = normalizePresentation({ detail: { logarithmic: true } });
    expect(updateDetailChart(handle, graph, rows, 4.5, 3600, log, palette)).toBe(false);
    handle.destroy();
  });
});

describe("shared visibility observer", () => {
  it("uses one IntersectionObserver for multiple mini graphs", () => {
    const instances: { cb: IntersectionObserverCallback; observed: Element[] }[] = [];
    class FakeIntersectionObserver {
      root = null;
      rootMargin = "";
      thresholds = [];
      constructor(cb: IntersectionObserverCallback) {
        instances.push({ cb, observed: [] });
      }
      observe(el: Element) {
        instances[instances.length - 1].observed.push(el);
      }
      unobserve() {}
      disconnect() {}
      takeRecords(): IntersectionObserverEntry[] {
        return [];
      }
    }
    vi.stubGlobal("IntersectionObserver", FakeIntersectionObserver);
    const a = document.createElement("div");
    const b = document.createElement("div");
    const cbA = vi.fn();
    const cbB = vi.fn();
    const unA = observeVisible(a, cbA);
    const unB = observeVisible(b, cbB);
    expect(instances).toHaveLength(1);
    expect(instances[0].observed).toEqual([a, b]);
    instances[0].cb(
      [
        { isIntersecting: true, target: a } as unknown as IntersectionObserverEntry,
        { isIntersecting: false, target: b } as unknown as IntersectionObserverEntry,
      ] as IntersectionObserverEntry[],
      {} as IntersectionObserver,
    );
    expect(cbA).toHaveBeenCalledTimes(1);
    expect(cbB).not.toHaveBeenCalled();
    unA();
    unB();
  });
});

describe("shared resize observer", () => {
  it("coalesces resize callbacks across elements after the debounce", () => {
    vi.useFakeTimers();
    const observers: { cb: ResizeObserverCallback }[] = [];
    class FakeResizeObserver {
      constructor(cb: ResizeObserverCallback) {
        observers.push({ cb });
      }
      observe() {}
      unobserve() {}
      disconnect() {}
    }
    vi.stubGlobal("ResizeObserver", FakeResizeObserver);
    vi.stubGlobal("requestAnimationFrame", undefined);
    const a = document.createElement("div");
    const b = document.createElement("div");
    document.body.append(a, b);
    const cbA = vi.fn();
    const cbB = vi.fn();
    const unA = observeResize(a, cbA);
    const unB = observeResize(b, cbB);
    expect(observers).toHaveLength(1);
    observers[0].cb(
      [
        { target: a } as unknown as ResizeObserverEntry,
        { target: b } as unknown as ResizeObserverEntry,
        { target: a } as unknown as ResizeObserverEntry,
      ] as ResizeObserverEntry[],
      {} as ResizeObserver,
    );
    vi.runAllTimers();
    expect(cbA).toHaveBeenCalledTimes(1);
    expect(cbB).toHaveBeenCalledTimes(1);
    unA();
    unB();
    vi.useRealTimers();
  });
});
