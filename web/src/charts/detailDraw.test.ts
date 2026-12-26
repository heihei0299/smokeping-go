import { describe, expect, it, vi } from "vitest";
import type uPlot from "uplot";
import type { DetailRows } from "../lib/detail";
import { detailLossPalette, uptimePalette } from "../lib/colors";
import { normalizePresentation } from "../lib/presentation";
import { overlayAxes } from "./axes";
import { detailDrawPlugin, drawDetailChart, type DetailDrawState } from "./detailDraw";

interface DrawCall {
  op: string;
  fillStyle: string;
  strokeStyle: string;
  lineWidth: number;
}

function fakeContext(): { ctx: CanvasRenderingContext2D; calls: DrawCall[] } {
  let fillStyle = "#000000";
  let strokeStyle = "#000000";
  let lineWidth = 1;
  const calls: DrawCall[] = [];
  const record = (op: string) =>
    calls.push({ op, fillStyle, strokeStyle, lineWidth });
  return {
    ctx: {
      get fillStyle() {
        return fillStyle;
      },
      set fillStyle(value: string) {
        fillStyle = value;
      },
      get strokeStyle() {
        return strokeStyle;
      },
      set strokeStyle(value: string) {
        strokeStyle = value;
      },
      get lineWidth() {
        return lineWidth;
      },
      set lineWidth(value: number) {
        lineWidth = value;
      },
      save: () => record("save"),
      restore: () => record("restore"),
      beginPath: () => record("beginPath"),
      closePath: () => record("closePath"),
      rect: () => record("rect"),
      clip: () => record("clip"),
      moveTo: () => record("moveTo"),
      lineTo: () => record("lineTo"),
      fillRect: () => record("fillRect"),
      fill: () => record("fill"),
      stroke: () => record("stroke"),
    } as unknown as CanvasRenderingContext2D,
    calls,
  };
}

function fakePlot(ctx: CanvasRenderingContext2D): uPlot {
  return {
    ctx,
    bbox: { left: 0, top: 0, width: 400, height: 200 } as uPlot.BBox,
    width: 400,
    height: 200,
    valToPos: (value: number, scale: string) =>
      scale === "x" ? value * 10 : 200 - (value / 0.04) * 200,
  } as unknown as uPlot;
}

function makeRows(overrides: Partial<DetailRows> = {}): DetailRows {
  const ranks = [0.01, 0.015, 0.02, 0.025, 0.03];
  return {
    xs: [10, 20, 30, 40, 50],
    median: [0.02, 0.02, 0.02, 0.02, 0.02],
    loss: [0, 0, 20, 20, null],
    smoke: [ranks, ranks, ranks, ranks, ranks],
    uptime: [3600, 3600, 4000, 4000, 5000],
    min: [0.01, 0.01, 0.01, 0.01, 0.01],
    max: [0.03, 0.03, 0.03, 0.03, 0.03],
    samples: 5,
    interval: 60,
    step: 60,
    probeDesc: "ICMP Echo Pings",
    meta: {},
    stats: {} as DetailRows["stats"],
    ...overrides,
  };
}

function stateFor(rows: DetailRows, options: Partial<DetailDrawState> = {}): DetailDrawState {
  const presentation = normalizePresentation({
    detail: { loss_background: true, nodata_color: "aabbcc" },
  });
  return {
    rows,
    upper: 0.04,
    palette: detailLossPalette(rows, presentation),
    height: 200,
    logarithmic: false,
    lower: 0,
    lossBackground: true,
    uptimeBg: false,
    uptimePalette: uptimePalette(presentation),
    nodataColor: "#aabbcc",
    ...options,
  };
}

describe("detail chart drawing layers", () => {
  it("draws backgrounds, smoke, median line, loss bands and nodata in upstream order", () => {
    const rows = makeRows();
    const { ctx, calls } = fakeContext();
    drawDetailChart(fakePlot(ctx), stateFor(rows));

    const fills = calls.filter((c) => c.op === "fill").map((c) => c.fillStyle);
    expect(fills).toEqual([
      "#a4a4a4", // smoke layer 1
      "#585858", // smoke layer 2
      "#a9e7ff", // loss background redraw below smoke
      "#26ff00", // loss 0 band
      "#00b8ff", // loss 1 band
    ]);
    expect(calls.filter((c) => c.op === "fillRect").map((c) => c.fillStyle)).toEqual([
      "#a9e7ff",
      "#aabbcc",
    ]);
    expect(calls.filter((c) => c.op === "stroke").map((c) => [
      c.strokeStyle,
      c.lineWidth,
    ])).toEqual([["#202020", 1]]);
    expect(calls[0].op).toBe("save");
    expect(calls[calls.length - 1].op).toBe("restore");
  });

  it("draws uptime background bins and the legacy min/max fallback band", () => {
    const presentation = normalizePresentation({
      detail: {
        uptime_background: true,
        uptime_colors: [
          { threshold: 3600, color: "ffd3d3", label: "<1h" },
          { threshold: 7200, color: "ffe4c7", label: "<2h" },
          { threshold: 86400, color: "fff9ba", label: "<1d" },
        ],
      },
    });
    const rows = makeRows({
      smoke: [null, null, null, null, null],
      loss: [0, 0, 0, 0, 0],
      uptime: [0, 3600, 4000, 7000, 9000],
    });
    const { ctx, calls } = fakeContext();
    drawDetailChart(
      fakePlot(ctx),
      stateFor(rows, {
        lossBackground: false,
        uptimeBg: true,
        uptimePalette: uptimePalette(presentation),
        palette: detailLossPalette(rows, presentation),
        nodataColor: null,
      }),
    );

    expect(calls.filter((c) => c.op === "fillRect").map((c) => c.fillStyle)).toEqual([
      "#ffd3d3",
      "#ffe4c7",
      "#fff9ba",
    ]);
    expect(calls.filter((c) => c.op === "fill").map((c) => c.fillStyle)).toContain(
      "rgba(148,163,184,0.28)",
    );
  });

  it("invokes the plugin draw hook only when state is available", () => {
    const rows = makeRows();
    const state = stateFor(rows);
    let current: DetailDrawState | null = state;
    const plugin = detailDrawPlugin(() => current) as {
      hooks: { draw: ((u: uPlot) => void)[] };
    };

    const first = fakeContext();
    plugin.hooks.draw[0](fakePlot(first.ctx));
    expect(first.calls.length).toBeGreaterThan(0);

    current = null;
    const second = fakeContext();
    plugin.hooks.draw[0](fakePlot(second.ctx));
    expect(second.calls).toEqual([]);
  });
});

describe("overlay axes", () => {
  it("uses Seconds SI ticks on the y axis and compact sizing for mini graphs", () => {
    const axes = overlayAxes(3600, 200);
    expect(axes[1].label).toBe("Seconds");
    expect(axes[0].size).toBe(24);
    expect(axes[1].size).toBe(46);
    const values = axes[1].values as unknown as (u: unknown, vals: number[]) => string[];
    expect(values(null, [0.01, 1, 1500])).toEqual(["10 m", "1", "1.5 k"]);

    const compact = overlayAxes(3600, 50);
    expect(compact[0].size).toBe(16);
    expect(compact[1].size).toBe(34);
    expect(compact[0].font).toBe("8px system-ui, sans-serif");
    expect(compact[1].labelSize).toBe(10);
  });
});

describe("detail dark mode preference", () => {
  it("caches matchMedia and notifies chart listeners on theme changes", async () => {
    vi.resetModules();
    const original = window.matchMedia;
    let matches = false;
    let listener: ((event: MediaQueryListEvent) => void) | null = null;
    const mql = {
      get matches() {
        return matches;
      },
      addEventListener: (_type: string, cb: (event: MediaQueryListEvent) => void) => {
        listener = cb;
      },
      removeEventListener: vi.fn(),
    } as unknown as MediaQueryList;
    const matchMedia = vi.fn(() => mql);
    Object.defineProperty(window, "matchMedia", {
      value: matchMedia,
      configurable: true,
      writable: true,
    });
    try {
      const mod = await import("./detailDraw");
      expect(mod.prefersDark()).toBe(false);
      expect(mod.prefersDark()).toBe(false);
      expect(matchMedia).toHaveBeenCalledTimes(1);
      const changed = vi.fn();
      const unwatch = mod.watchDarkMode(changed);
      matches = true;
      (listener as ((event: MediaQueryListEvent) => void) | null)?.(
        { matches: true } as MediaQueryListEvent,
      );
      expect(changed).toHaveBeenCalledTimes(1);
      expect(mod.prefersDark()).toBe(true);
      unwatch();
      (listener as ((event: MediaQueryListEvent) => void) | null)?.(
        { matches: false } as MediaQueryListEvent,
      );
      expect(changed).toHaveBeenCalledTimes(1);
    } finally {
      Object.defineProperty(window, "matchMedia", {
        value: original,
        configurable: true,
        writable: true,
      });
      vi.resetModules();
    }
  });
});
