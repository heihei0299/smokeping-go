import { describe, expect, it } from "vitest";
import {
  customLossPalette,
  lcback,
  lossBackgroundColor,
  lossBinAt,
  lossColorAt,
  lossLegendBins,
  lossPalette,
  normalizeHexColor,
  smokeColor,
  uptimeBinAt,
  type UptimePalette,
} from "./colors";
import {
  buildDetailRows,
  detailIntervalEnd,
  fitChartWidth,
  smokeFallbackRuns,
} from "./detail";
import { displayLossRange, formatSecondsSI } from "./format";
import { buildOverlayPlot } from "./overlay";
import {
  detailUpperLimits,
  logLowerLimit,
  navigatorUpper,
  popStddev,
} from "./stats";
import {
  formatTimeInput,
  parseRangeParams,
  parseTimeInput,
  rrdTickLabel,
} from "./time";
import type { GraphSeries } from "../api/types";

const close = (actual: number | null, expected: number, epsilon = 1e-9) => {
  expect(actual).not.toBeNull();
  expect(Math.abs((actual as number) - expected) <= epsilon).toBe(true);
};

const closeArray = (actual: (number | null)[], expected: number[]) => {
  expect(actual.length).toBe(expected.length);
  actual.forEach((value, index) => close(value, expected[index]));
};

const defaultUptimePalette: UptimePalette = {
  keys: [3600, 7200, 21600, 43200, 86400, 604800, 2592000, 1e100],
  colors: [
    "#ffd3d3", "#ffe4c7", "#fff9ba", "#f3ffc0",
    "#e1ffcc", "#bbffcb", "#bafff5", "#daecff",
  ],
  labels: ["<1h", "<2h", "<6h", "<12h", "<1d", "<1w", "<1m", ">1m"],
};

describe("loss palette", () => {
  it("lossPalette reproduces the upstream default table for p=20", () => {
    const palette = lossPalette(20);
    expect(palette.p).toBe(20);
    expect(palette.custom).toBe(false);
    expect(palette.keys).toEqual([0, 1, 2, 3, 5, 10, 19, 20]);
    expect(palette.colors).toEqual([
      "#26ff00", "#00b8ff", "#0059ff", "#7e00ff",
      "#ff00ff", "#ff5500", "#ff0000", "#a00000",
    ]);
    expect(palette.labels).toEqual([
      "0", "1", "2", "3", "4-5", "6-10", "11-19", "20/20",
    ]);
  });

  it("lossPalette applies duplicate-threshold overwrites for p=5", () => {
    const palette = lossPalette(5);
    expect(palette.p).toBe(5);
    expect(palette.keys).toEqual([0, 1, 2, 3, 4, 5]);
    expect(palette.colors).toEqual([
      "#26ff00", "#00b8ff", "#0059ff", "#7e00ff", "#ff0000", "#a00000",
    ]);
    expect(palette.labels).toEqual(["0", "1", "2", "3", "4", "5/5"]);
  });

  it("lossPalette keeps skipped thresholds in the table and clamps bad pings", () => {
    const palette = lossPalette(3);
    expect(palette.keys).toEqual([0, 1, 2, 3, 4, 5]);
    expect(palette.colors).toEqual([
      "#26ff00", "#00b8ff", "#ff0000", "#a00000", "#ff00ff", "#ff5500",
    ]);
    expect(palette.labels).toEqual(["0", "1", "2", "3/3", "4", "5"]);
    for (const bad of [0, -1, null, undefined, "x"]) {
      const fallback = lossPalette(bad);
      expect(fallback.p).toBe(5);
      expect(fallback.custom).toBe(false);
    }
  });

  it("lossPalette keeps upstream overwrite behaviour for p=1, 3 and 4", () => {
    const p1 = lossPalette(1);
    expect(p1.keys).toEqual([0, 1, 2, 3, 4, 5]);
    expect(p1.colors).toEqual([
      "#ff0000", "#a00000", "#0059ff", "#7e00ff", "#ff00ff", "#ff5500",
    ]);
    expect(p1.labels).toEqual(["0", "1/1", "2", "3", "4", "5"]);
    expect(lossLegendBins(p1).map((b) => b.threshold)).toEqual([0, 1]);

    const p3 = lossPalette(3);
    expect(p3.colors).toEqual([
      "#26ff00", "#00b8ff", "#ff0000", "#a00000", "#ff00ff", "#ff5500",
    ]);
    expect(lossLegendBins(p3).map((b) => b.threshold)).toEqual([0, 1, 2, 3]);

    const p4 = lossPalette(4);
    expect(p4.colors).toEqual([
      "#26ff00", "#00b8ff", "#0059ff", "#ff0000", "#a00000", "#ff5500",
    ]);
    expect(p4.labels).toEqual(["0", "1", "2", "3", "4/4", "5"]);
    expect(lossLegendBins(p4).map((b) => b.threshold)).toEqual([0, 1, 2, 3, 4]);
    expect(lossColorAt(3, p4)).toBe("#ff0000");
    expect(lossColorAt(4, p4)).toBe("#a00000");
  });

  it("customLossPalette keeps configured rows without adding a 0 bin", () => {
    const palette = customLossPalette([
      { threshold: 5, color: "aa0000", label: "5/5 again" },
      { threshold: 0, color: "26ff00", label: "0" },
      { threshold: 2, color: "aabbcc", label: "1-2" },
      { threshold: 5, color: "ff0000", label: "5/5" },
      { threshold: -1, color: "000000", label: "ignored" },
      { threshold: 3, color: "not-a-colour", label: "ignored" },
    ], 5);
    expect(palette.custom).toBe(true);
    expect(palette.p).toBe(5);
    expect(palette.keys).toEqual([0, 2, 5]);
    expect(palette.colors).toEqual(["#26ff00", "#aabbcc", "#ff0000"]);
    expect(palette.labels).toEqual(["0", "1-2", "5/5"]);

    const withoutZero = customLossPalette([
      { threshold: 2, color: "00ff00", label: "0-2" },
      { threshold: 4, color: "ff0000", label: "3-4" },
    ], 4);
    expect(withoutZero.keys).toEqual([2, 4]);
    expect(lossColorAt(0, withoutZero)).toBe("#00ff00");
  });

  it("lossBinAt uses (prev, threshold] and skips thresholds above samples", () => {
    const p20 = lossPalette(20);
    const expectedIndex = new Map<number, number>([
      [0, 0], [0.5, 1], [1, 1], [1.5, 2], [3, 3], [4, 4], [5, 4],
      [10, 5], [19, 6], [20, 7], [25, 7],
    ]);
    for (const [loss, index] of expectedIndex) {
      expect(lossBinAt(loss, p20)).toBe(index);
    }
    expect(lossBinAt(null, p20)).toBe(-1);
    expect(lossBinAt(1, { p: 5, keys: [], colors: [], labels: [], custom: false })).toBe(-1);

    const custom = customLossPalette([
      { threshold: 2, color: "00ff00", label: "0-2" },
      { threshold: 5, color: "ff0000", label: "3-5" },
    ], 5);
    expect(lossBinAt(0, custom)).toBe(0);
    expect(lossBinAt(2, custom)).toBe(0);
    expect(lossBinAt(2.5, custom)).toBe(1);
    expect(lossBinAt(5, custom)).toBe(1);
    expect(lossBinAt(5.5, custom)).toBe(-1);

    const shortened = customLossPalette([
      { threshold: 2, color: "00ff00", label: "0-2" },
      { threshold: 5, color: "ff0000", label: "3-5" },
    ], 4);
    expect(lossBinAt(2.5, shortened)).toBe(-1);
    expect(lossLegendBins(shortened).map((b) => b.threshold)).toEqual([2]);
  });

  it("lcback matches the upstream lcback table", () => {
    const expected: Record<string, string> = {
      "#26ff00": "#b6ffa9",
      "#00b8ff": "#a9e7ff",
      "#0059ff": "#a9c7ff",
      "#7e00ff": "#d3a9ff",
      "#ff00ff": "#ffa9fe",
      "#ff5500": "#ffc6a9",
      "#ff0000": "#ffa9a9",
      "#a00000": "#ff8a8a",
    };
    for (const [color, light] of Object.entries(expected)) {
      expect(lcback(color)).toBe(light);
    }
    expect(lcback("nope")).toBe("");
  });

  it("lossBackgroundColor leaves the 0-loss bin empty", () => {
    const p20 = lossPalette(20);
    expect(lossBackgroundColor(0, p20)).toBeNull();
    expect(lossBackgroundColor(1, p20)).toBe("#a9e7ff");
    expect(lossBackgroundColor(3, p20)).toBe("#d3a9ff");
    expect(lossBackgroundColor(20, p20)).toBe("#ff8a8a");

    const customWithZero = customLossPalette([
      { threshold: 0, color: "26ff00", label: "0" },
      { threshold: 2, color: "00b8ff", label: "1-2" },
    ], 3);
    expect(lossBackgroundColor(0, customWithZero)).toBeNull();

    const customWithoutZero = customLossPalette([
      { threshold: 2, color: "00b8ff", label: "0-2" },
    ], 3);
    expect(lossBackgroundColor(0, customWithoutZero)).toBe("#a9e7ff");
  });
});

describe("smoke, uptime and status helpers", () => {
  it("smokeColor reproduces the upstream grey layers", () => {
    const expected: Record<number, string[]> = {
      20: ["#dddddd", "#cacaca", "#b7b7b7", "#a4a4a4", "#919191",
        "#7e7e7e", "#6b6b6b", "#585858", "#454545", "#323232"],
      10: ["#cacaca", "#a4a4a4", "#7e7e7e", "#585858", "#323232"],
      5: ["#a4a4a4", "#585858"],
      4: ["#919191", "#323232"],
      3: ["#717171"],
    };
    for (const [pings, colors] of Object.entries(expected)) {
      const count = colors.length;
      const layers = Array.from({ length: count }, (_v, i) => smokeColor(Number(pings), i + 1));
      expect(layers).toEqual(colors);
      expect(count).toBe(Math.floor(Number(pings) / 2));
    }
  });

  it("smokeFallbackRuns spans legacy rows without rank smoke", () => {
    const rows = {
      xs: [1, 2, 3, 4],
      smoke: [null, null, null, null],
      min: [0.01, 0.02, 0.03, 0.04],
      max: [0.02, 0.03, 0.04, 0.05],
      samples: 5,
    };
    expect(smokeFallbackRuns(rows)).toEqual([[0, 1, 2, 3]]);
    expect(smokeFallbackRuns({ ...rows, samples: 0 })).toEqual([[0, 1, 2, 3]]);
    expect(smokeFallbackRuns({ ...rows, smoke: undefined })).toEqual([[0, 1, 2, 3]]);
  });

  it("smokeFallbackRuns only covers mixed rows that lack usable smoke", () => {
    const rows = {
      xs: [1, 2, 3, 4],
      smoke: [[0.01, 0.02], null, [null, null], [0.03, 0.04]],
      min: [0.01, 0.02, 0.03, 0.04],
      max: [0.02, 0.03, 0.04, 0.05],
      samples: 5,
    };
    expect(smokeFallbackRuns(rows)).toEqual([[1, 2]]);
  });

  it("smokeFallbackRuns keeps known samples below 3 out of the fallback", () => {
    const rows = {
      xs: [1, 2],
      smoke: [null, null],
      min: [0.01, 0.02],
      max: [0.02, 0.03],
    };
    for (const samples of [1, 2]) {
      expect(smokeFallbackRuns({ ...rows, samples })).toEqual([]);
    }
    expect(smokeFallbackRuns({ ...rows, samples: 3 })).toEqual([[0, 1]]);
  });

  it("smokeFallbackRuns skips missing, inverted and out-of-range ranges", () => {
    const rows = {
      xs: [1, 2, 3, 4, 5, 6],
      smoke: [null, null, null, null, null, null],
      min: [0.01, 0.02, null, 0.04, 0.06, 0.05],
      max: [0.02, 0.03, 0.04, 0.05, 0.05, 0.07],
      samples: 5,
    };
    expect(smokeFallbackRuns(rows)).toEqual([[0, 1]]);
    expect(smokeFallbackRuns({
      xs: [1, 2],
      smoke: [null, null],
      min: [0.02, null],
      max: [0.01, 0.02],
      samples: 5,
    })).toEqual([]);
    const bounded = {
      xs: [1, 2, 3],
      smoke: [null, null, null],
      min: [0.1, 0.2, 0.4],
      max: [0.2, 0.3, 0.5],
    };
    expect(smokeFallbackRuns(bounded, (v) => Number(v) > 0 && Number(v) <= 0.35)).toEqual([[0, 1]]);
  });

  it("uptimeBinAt uses the upstream default thresholds in seconds", () => {
    const cases: [number, number][] = [
      [0, 0], [1, 0], [3600, 0], [3601, 1], [7200, 1], [7201, 2],
      [21601, 3], [43201, 4], [86401, 5], [604801, 6],
      [2592000, 6], [2592001, 7], [1e99, 7],
    ];
    for (const [seconds, index] of cases) {
      expect(uptimeBinAt(seconds, defaultUptimePalette)).toBe(index);
    }
    expect(uptimeBinAt(1e101, defaultUptimePalette)).toBe(-1);
    expect(uptimeBinAt(-1, defaultUptimePalette)).toBe(-1);
    expect(uptimeBinAt(null, defaultUptimePalette)).toBe(-1);
    expect(uptimeBinAt(10, { keys: [], colors: [], labels: [] })).toBe(-1);
  });
});

describe("stats", () => {
  it("detailUpperLimits implements the unison group and max_rtt cap", () => {
    closeArray(detailUpperLimits([1, 1.5, 10], 2, null), [1.8, 1.8, 12]);
    closeArray(detailUpperLimits([1, 1.5, 10], null, null), [12, 12, 12]);
    closeArray(detailUpperLimits([1, 1.5, 10], 100, null), [12, 12, 12]);
    closeArray(detailUpperLimits([1, 2, 100, 101], 2, null), [2.4, 2.4, 120, 121.2]);
    closeArray(detailUpperLimits([1, 10], 2, null), [1.2, 12]);
    closeArray(detailUpperLimits([1, 10], null, 5), [5, 5]);
    closeArray(detailUpperLimits([1, 10], 2, 8), [1.2, 8]);
    closeArray(detailUpperLimits([1, 1.5, 10], 2, 20), [1.8, 1.8, 12]);
    expect(detailUpperLimits([], 2, null)).toEqual([]);
    for (const upper of detailUpperLimits([0, 0], null, null)) {
      close(upper, 1.2e-6);
    }
  });

  it("navigatorUpper uses the maximum median times 1.5", () => {
    expect(navigatorUpper({ median: [1, null, 3] })).toBe(4.5);
    expect(navigatorUpper({ median: [] })).toBe(1.5);
    expect(navigatorUpper({ median: [0, -1, null] })).toBe(1.5);
  });

  it("logLowerLimit follows the upstream 0.001 / 0.0001 split", () => {
    expect(logLowerLimit(0.02)).toBe(0.001);
    expect(logLowerLimit(0.0101)).toBe(0.001);
    expect(logLowerLimit(0.01)).toBe(0.0001);
    expect(logLowerLimit(0.005)).toBe(0.0001);
    expect(logLowerLimit(0.0005)).toBe(0.0001);
    close(logLowerLimit(0.00005), 0.000005);
  });

  it("popStddev matches the population standard deviation of the median", () => {
    close(popStddev([1, 2, 3, 4]), Math.sqrt(1.25));
    close(popStddev([1, null, 3]), 1);
    expect(popStddev([5])).toBe(0);
    expect(popStddev([null, undefined, "x"])).toBeNull();
    expect(popStddev([])).toBeNull();
  });
});

describe("time parsing and formatting", () => {
  it("parseTimeInput accepts epoch, local datetimes, dates and now", () => {
    const now = 1700005000;
    const localEpoch = (y: number, mo: number, d: number, h = 0, mi = 0, s = 0) =>
      Math.floor(new Date(y, mo - 1, d, h, mi, s, 0).getTime() / 1000);

    expect(parseTimeInput("1700000000", now)).toBe(1700000000);
    expect(parseTimeInput("0", now)).toBe(0);
    expect(parseTimeInput("now", now)).toBe(now);
    expect(parseTimeInput(" NOW ", now)).toBe(now);
    expect(parseTimeInput("2024-01-02 03:04", now)).toBe(localEpoch(2024, 1, 2, 3, 4));
    expect(parseTimeInput("2024-01-02 03:04:05", now)).toBe(localEpoch(2024, 1, 2, 3, 4, 5));
    expect(parseTimeInput("2024-01-02", now)).toBe(localEpoch(2024, 1, 2));
    expect(parseTimeInput("2024-1-2 3:04", now)).toBe(localEpoch(2024, 1, 2, 3, 4));
    expect(parseTimeInput(" 2024-01-02 03:04 ", now)).toBe(localEpoch(2024, 1, 2, 3, 4));
  });

  it("parseTimeInput rejects malformed values", () => {
    for (const value of [
      "", "   ", "not a date", "2024-13-02", "2024-02-30", "2024-01-02 24:00",
      "2024-01-02 03:04:60", "2024-01-02T03:04", "-5", "1.5",
      "99999999999999999999", 1700000000, null, undefined,
    ]) {
      expect(parseTimeInput(value, 1700005000)).toBeNull();
    }
  });

  it("parseRangeParams applies start/end defaults and validation", () => {
    const now = 1700005000;
    const qs = (params: Record<string, string>) => new URLSearchParams(params).toString();

    expect(parseRangeParams("", now)).toEqual({ active: false, hasStart: false, hasEnd: false });
    expect(parseRangeParams("start=&end=", now)).toEqual({ active: false, hasStart: false, hasEnd: false });
    expect(parseRangeParams(qs({ start: "1700000000", end: "1700003600" }), now)).toEqual({
      active: true, start: 1700000000, end: 1700003600, hasStart: true, hasEnd: true,
    });
    expect(parseRangeParams("start=1700000000", now)).toEqual({
      active: true, start: 1700000000, end: now, hasStart: true, hasEnd: false,
    });
    expect(parseRangeParams("end=1700003600", now)).toEqual({
      active: true, start: 1700000000, end: 1700003600, hasStart: false, hasEnd: true,
    });
    const start = Math.floor(new Date(2024, 0, 2, 3, 4, 0).getTime() / 1000);
    const parsed = parseRangeParams(qs({
      start: "2024-01-02 03:04",
      end: String(start + 3600),
    }), start + 7200);
    expect(parsed.active).toBe(true);
    expect(parsed.start).toBe(start);
    expect(parsed.end).toBe(start + 3600);

    const badStart = parseRangeParams(qs({ start: "nope", end: "1700003600" }), now);
    expect(badStart.active).toBe(false);
    expect(badStart.hasStart).toBe(true);
    expect(badStart.hasEnd).toBe(true);
    expect(badStart.error).toMatch(/开始时间/);

    const badEnd = parseRangeParams(qs({ start: "1700000000", end: "nope" }), now);
    expect(badEnd.active).toBe(false);
    expect(badEnd.error).toMatch(/结束时间/);

    for (const [a, b] of [["1700003600", "1700000000"], ["1700000000", "1700000000"]]) {
      const reversed = parseRangeParams(qs({ start: a, end: b }), now);
      expect(reversed.active).toBe(false);
      expect(reversed.error).toBe("结束时间必须晚于开始时间");
    }
  });

  it("parseRangeParams clamps a future end to now and revalidates", () => {
    const now = 1700005000;
    const qs = (params: Record<string, string>) => new URLSearchParams(params).toString();
    let parsed = parseRangeParams(qs({ start: "1700000000", end: String(now + 3600) }), now);
    expect(parsed).toEqual({
      active: true, start: 1700000000, end: now, hasStart: true, hasEnd: true,
    });
    parsed = parseRangeParams(qs({ end: String(now + 7200) }), now);
    expect(parsed).toEqual({
      active: true, start: now - 3600, end: now, hasStart: false, hasEnd: true,
    });
    const reversedCases: Record<string, string>[] = [
      { start: String(now + 60), end: String(now + 3600) },
      { start: String(now), end: String(now + 1) },
      { start: String(now + 60) },
    ];
    for (const params of reversedCases) {
      parsed = parseRangeParams(qs(params), now);
      expect(parsed.active).toBe(false);
      expect(parsed.error).toBe("结束时间必须晚于开始时间");
    }
  });

  it("rrdTickLabel follows span-dependent RRDtool-like tick formats", () => {
    const epoch = (y: number, mo: number, d: number, h = 0, mi = 0, s = 0) =>
      Math.floor(new Date(y, mo - 1, d, h, mi, s, 0).getTime() / 1000);

    expect(rrdTickLabel(epoch(2024, 1, 1, 12), 46 * 86400)).toBe("Week 1");
    expect(rrdTickLabel(epoch(2024, 1, 1, 12), 45 * 86400)).toBe("Mon 01");
    expect(rrdTickLabel(epoch(2024, 1, 1, 12), 3 * 86400)).toBe("Mon 01");
    expect(rrdTickLabel(epoch(2024, 1, 2, 0), 3 * 86400)).toBe("Tue 02");
    expect(rrdTickLabel(epoch(2024, 1, 2, 0), 3600)).toBe("00:00");
    expect(rrdTickLabel(epoch(2024, 1, 2, 3, 4, 5), 15 * 60 + 1)).toBe("03:04");
    expect(rrdTickLabel(epoch(2024, 1, 2, 3, 4, 5), 15 * 60)).toBe("03:04:05");
    expect(rrdTickLabel(epoch(2024, 1, 1, 23, 59, 59), 60)).toBe("23:59:59");
    expect(rrdTickLabel(epoch(2024, 1, 2, 0, 0, 0), 900)).toBe("00:00:00");
    expect(rrdTickLabel(null, 60)).toBe("");
  });

  it("formatTimeInput formats local epochs for navigator inputs", () => {
    const epoch = (y: number, mo: number, d: number, h: number, mi: number, s = 0) =>
      Math.floor(new Date(y, mo - 1, d, h, mi, s, 0).getTime() / 1000);
    expect(formatTimeInput(epoch(2024, 1, 2, 3, 4, 59))).toBe("2024-01-02 03:04");
    expect(formatTimeInput(epoch(2024, 11, 9, 8, 7, 5))).toBe("2024-11-09 08:07");
  });
});

describe("format helpers", () => {
  it("displayLossRange mirrors display_range", () => {
    expect(displayLossRange(1, 1)).toBe("1");
    expect(displayLossRange(1, 2)).toBe("1-2");
    expect(displayLossRange(6, 4)).toBe("4");
    expect(displayLossRange(0, 0)).toBe("0");
  });

  it("formatSecondsSI formats Seconds-axis ticks with SI prefixes", () => {
    expect(formatSecondsSI(0)).toBe("0");
    expect(formatSecondsSI(0.01)).toBe("10 m");
    expect(formatSecondsSI(0.0015)).toBe("1.5 m");
    expect(formatSecondsSI(0.0005)).toBe("500 µ");
    expect(formatSecondsSI(0.0000005)).toBe("500 n");
    expect(formatSecondsSI(1)).toBe("1");
    expect(formatSecondsSI(2.5)).toBe("2.5");
    expect(formatSecondsSI(120)).toBe("120");
    expect(formatSecondsSI(1500)).toBe("1.5 k");
    expect(formatSecondsSI(null)).toBe("");
    expect(formatSecondsSI(Number.NaN)).toBe("");
  });

  it("normalizeHexColor accepts bare and hashed six-digit colours", () => {
    expect(normalizeHexColor("#ABCDEF")).toBe("#abcdef");
    expect(normalizeHexColor("aabbcc")).toBe("#aabbcc");
    expect(normalizeHexColor(" #aabbcc ")).toBe("#aabbcc");
    expect(normalizeHexColor("#abc")).toBeNull();
    expect(normalizeHexColor("gggggg")).toBeNull();
    expect(normalizeHexColor(null)).toBeNull();
  });
});

describe("detail rows", () => {
  it("buildDetailRows inserts a null gap when one bucket is missing", () => {
    const payload = {
      step_seconds: 60,
      series: [{
        interval_seconds: 60,
        samples: 5,
        probe_desc: "ICMP Echo Pings",
        points: [
          {
            t: 0, has_data: true, rtt_median_ms: 100, loss_pct: 0,
            rtt_min_ms: 90, rtt_max_ms: 110, smoke_us: [90000, 100000], uptime_s: 10,
          },
          { t: 60, has_data: false },
          {
            t: 120, has_data: true, rtt_median_ms: 200, loss_pct: 20,
            rtt_min_ms: 190, rtt_max_ms: 210, smoke_us: [190000, 200000], uptime_s: 70,
          },
        ],
      }],
    };
    const rows = buildDetailRows(payload);
    expect(rows.xs).toEqual([0, 60, 120]);
    expect(rows.median).toEqual([0.1, null, 0.2]);
    expect(rows.loss).toEqual([0, null, 20]);
    expect(rows.smoke[1]).toBeNull();
    closeArray(rows.smoke[0] as (number | null)[], [0.09, 0.1]);
    closeArray(rows.smoke[2] as (number | null)[], [0.19, 0.2]);
    expect(rows.uptime).toEqual([10, null, 70]);
    expect(rows.min).toEqual([0.09, null, 0.19]);
    expect(rows.max).toEqual([0.11, null, 0.21]);
    expect(rows.step).toBe(60);
    expect(rows.interval).toBe(60);
    expect(rows.samples).toBe(5);
  });

  it("buildDetailRows does not create false gaps for normal step/interval combos", () => {
    const make = (step: number, interval: number, times: number[]) => ({
      step_seconds: step,
      series: [{
        interval_seconds: interval,
        points: times.map((t, i) => ({ t, has_data: true, rtt_median_ms: 100 + i, loss_pct: 0 })),
      }],
    });
    let rows = buildDetailRows(make(60, 60, [0, 60, 120]));
    expect(rows.xs).toEqual([0, 60, 120]);
    expect(rows.median.includes(null)).toBe(false);

    rows = buildDetailRows(make(60, 300, [0, 300, 600]));
    expect(rows.xs).toEqual([0, 300, 600]);
    expect(rows.median.includes(null)).toBe(false);

    rows = buildDetailRows(make(300, 60, [0, 300, 600]));
    expect(rows.xs).toEqual([0, 300, 600]);
    expect(rows.median.includes(null)).toBe(false);

    rows = buildDetailRows(make(60, 60, [0, 120]));
    expect(rows.xs).toEqual([0, 60, 120]);
    expect(rows.median[1]).toBeNull();

    rows = buildDetailRows(make(60, 300, [0, 600]));
    expect(rows.xs).toEqual([0, 60, 600]);
    expect(rows.median[1]).toBeNull();
  });

  it("buildDetailRows tolerates missing and malformed payloads", () => {
    for (const payload of [null, undefined, {}, { series: [] }, { series: [{}] }]) {
      const rows = buildDetailRows(payload as never);
      expect(rows.xs).toEqual([]);
      expect(rows.median).toEqual([]);
      expect(rows.samples).toBe(0);
      expect(rows.interval).toBe(0);
      expect(rows.step).toBe(1);
    }
    const rows = buildDetailRows({
      step_seconds: 60,
      series: [{
        points: [
          { t: "bad", has_data: true, rtt_median_ms: 100 },
          { t: 0, has_data: true, rtt_median_ms: Number.POSITIVE_INFINITY, loss_pct: -10 },
          { t: 60, has_data: true, smoke_us: [null, "bad"] },
        ],
      }],
    } as never);
    expect(rows.xs).toEqual([0, 60]);
    expect(rows.median).toEqual([null, null]);
    expect(rows.loss).toEqual([-10, null]);
    expect(rows.smoke[1]).toEqual([null, null]);
    expect(rows.samples).toBe(2);
  });

  it("smokeFallbackRuns only applies the range predicate to the lower endpoint", () => {
    const rows = {
      xs: [1, 2],
      smoke: [null, null],
      min: [0.1, 0.2],
      max: [0.2, 0.5],
      samples: 5,
    };
    expect(smokeFallbackRuns(rows, (v) => Number(v) > 0 && Number(v) <= 0.35)).toEqual([[0, 1]]);
    expect(smokeFallbackRuns({
      xs: [1, 2],
      smoke: [null, null],
      min: [0.4, 0.2],
      max: [0.5, 0.3],
      samples: 5,
    }, (v) => Number(v) > 0 && Number(v) <= 0.35)).toEqual([]);
  });

  it("detailIntervalEnd uses the next timestamp or step", () => {
    expect(detailIntervalEnd([0, 60], 0, 60)).toBe(60);
    expect(detailIntervalEnd([0, 60], 1, 60)).toBe(120);
    expect(detailIntervalEnd([0], 0, 0)).toBe(1);
  });

  it("fitChartWidth respects configured and available widths down to 1px", () => {
    expect(fitChartWidth(60, { clientWidth: 800 } as HTMLElement)).toBe(60);
    expect(fitChartWidth(600, { clientWidth: 80 } as HTMLElement)).toBe(80);
    expect(fitChartWidth(10, { clientWidth: 0 } as HTMLElement)).toBe(10);
    expect(fitChartWidth(60, {} as HTMLElement)).toBe(60);
    expect(fitChartWidth(600, { clientWidth: 1 } as HTMLElement)).toBe(1);
  });
});

describe("overlay", () => {
  it("buildOverlay uses fixed ranges and LIMIT nulls without touching stats", () => {
    const points = [
      { t: 0, has_data: true, rtt_median_ms: 100000, rtt_stddev_ms: 20000 },
      { t: 60, has_data: true, rtt_median_ms: 100, rtt_stddev_ms: 20 },
    ];
    const series = [{
      series_key: "k",
      points,
      stats: { av_md_ms: 50050.05, av_ls_pct: 0, av_sd_ms: 10000.01, median_sd_ms: 7056.36, am_as: 5 },
    }] as unknown as GraphSeries[];
    const base = {
      width: 600,
      height: 200,
      rangeSeconds: 60,
      colors: ["#004586"],
      from: "1970-01-01T00:00:00Z",
      to: "1970-01-01T00:01:00Z",
    };

    const linear = buildOverlayPlot(series, base);
    expect(linear.upper).toBeCloseTo(132, 9);
    expect(linear.data[1]).toEqual([100, 0.1]);
    closeArray(linear.data[2], [110, 0.11]);
    closeArray(linear.data[3], [90, 0.09]);
    expect(linear.range).toEqual([0, 60]);

    const capped = buildOverlayPlot(series, { ...base, maxRTT: 60 });
    expect(capped.upper).toBe(60);
    expect(capped.data[1]).toEqual([null, 0.1]);
    expect(capped.data[2]).toEqual([null, 0.11]);
    expect(capped.data[3][0]).toBeNull();
    close(capped.data[3][1], 0.09);

    const log = buildOverlayPlot(series, { ...base, maxRTT: 60, logarithmic: true });
    expect(log.upper).toBe(60);
    expect(log.data[1]).toEqual([null, 0.1]);
  });
});
