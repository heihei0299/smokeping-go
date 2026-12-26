"use strict";

// Node self-checks for the pure graph helpers in ../static/app.js.
// Run with: node --test internal/web/jstest/app.test.cjs
const test = require("node:test");
const assert = require("node:assert/strict");

const app = require("../static/app.js");

const close = (actual, expected, epsilon = 1e-9) => {
  assert.ok(
    Math.abs(actual - expected) <= epsilon,
    `expected ${actual} to be within ${epsilon} of ${expected}`
  );
};

const closeArray = (actual, expected) => {
  assert.equal(actual.length, expected.length);
  actual.forEach((value, index) => close(value, expected[index]));
};

test("lossPalette reproduces the upstream default table for p=20", () => {
  const palette = app.lossPalette(20);
  assert.equal(palette.p, 20);
  assert.equal(palette.custom, false);
  assert.deepEqual(palette.keys, [0, 1, 2, 3, 5, 10, 19, 20]);
  assert.deepEqual(palette.colors, [
    "#26ff00", "#00b8ff", "#0059ff", "#7e00ff",
    "#ff00ff", "#ff5500", "#ff0000", "#a00000",
  ]);
  assert.deepEqual(palette.labels, [
    "0", "1", "2", "3", "4-5", "6-10", "11-19", "20/20",
  ]);
});

test("lossPalette applies duplicate-threshold overwrites for p=5", () => {
  const palette = app.lossPalette(5);
  assert.equal(palette.p, 5);
  // per25 (4 -> #ff00ff) is overwritten by p-1, per50 (5 -> #ff5500) by p.
  assert.deepEqual(palette.keys, [0, 1, 2, 3, 4, 5]);
  assert.deepEqual(palette.colors, [
    "#26ff00", "#00b8ff", "#0059ff", "#7e00ff", "#ff0000", "#a00000",
  ]);
  assert.deepEqual(palette.labels, ["0", "1", "2", "3", "4", "5/5"]);
});

test("lossPalette keeps skipped thresholds in the table and clamps bad pings", () => {
  const palette = app.lossPalette(3);
  // The table itself still carries the 4/5 thresholds from per25/per50.
  assert.deepEqual(palette.keys, [0, 1, 2, 3, 4, 5]);
  assert.deepEqual(palette.colors, [
    "#26ff00", "#00b8ff", "#ff0000", "#a00000", "#ff00ff", "#ff5500",
  ]);
  assert.deepEqual(palette.labels, ["0", "1", "2", "3/3", "4", "5"]);

  for (const bad of [0, -1, null, undefined, "x"]) {
    const fallback = app.lossPalette(bad);
    assert.equal(fallback.p, 5);
    assert.equal(fallback.custom, false);
  }
});

test("customLossPalette keeps configured rows without adding a 0 bin", () => {
  const palette = app.customLossPalette([
    { threshold: 5, color: "aa0000", label: "5/5 again" },
    { threshold: 0, color: "26ff00", label: "0" },
    { threshold: 2, color: "aabbcc", label: "1-2" },
    { threshold: 5, color: "ff0000", label: "5/5" },
    { threshold: -1, color: "000000", label: "ignored" },
    { threshold: 3, color: "not-a-colour", label: "ignored" },
  ], 5);
  assert.equal(palette.custom, true);
  assert.equal(palette.p, 5);
  // Same threshold overwrites earlier rows; invalid rows are dropped.
  assert.deepEqual(palette.keys, [0, 2, 5]);
  assert.deepEqual(palette.colors, ["#26ff00", "#aabbcc", "#ff0000"]);
  assert.deepEqual(palette.labels, ["0", "1-2", "5/5"]);

  const withoutZero = app.customLossPalette([
    { threshold: 2, color: "00ff00", label: "0-2" },
    { threshold: 4, color: "ff0000", label: "3-4" },
  ], 4);
  assert.deepEqual(withoutZero.keys, [2, 4]);
  // Loss 0 matches the first configured interval (prev starts at -1).
  assert.equal(app.lossColorAt(0, withoutZero), "#00ff00");
});

test("lossBinAt uses (prev, threshold] and skips thresholds above samples", () => {
  const p20 = app.lossPalette(20);
  const expectedIndex = new Map([
    [0, 0], [0.5, 1], [1, 1], [1.5, 2], [3, 3], [4, 4], [5, 4],
    [10, 5], [19, 6], [20, 7], [25, 7],
  ]);
  for (const [loss, index] of expectedIndex) {
    assert.equal(app.lossBinAt(loss, p20), index, `loss ${loss}`);
  }
  assert.equal(app.lossBinAt(null, p20), -1);
  assert.equal(app.lossBinAt(1, { p: 5, keys: [], colors: [], labels: [], custom: false }), -1);

  const custom = app.customLossPalette([
    { threshold: 2, color: "00ff00", label: "0-2" },
    { threshold: 5, color: "ff0000", label: "3-5" },
  ], 5);
  assert.equal(app.lossBinAt(0, custom), 0);
  assert.equal(app.lossBinAt(2, custom), 0);
  assert.equal(app.lossBinAt(2.5, custom), 1);
  assert.equal(app.lossBinAt(5, custom), 1);
  assert.equal(app.lossBinAt(5.5, custom), -1);

  const shortened = app.customLossPalette([
    { threshold: 2, color: "00ff00", label: "0-2" },
    { threshold: 5, color: "ff0000", label: "3-5" },
  ], 4);
  // threshold 5 > samples 4 is not used, leaving 2.5-4 uncoloured.
  assert.equal(app.lossBinAt(2.5, shortened), -1);
  assert.deepEqual(app.lossLegendBins(shortened).map((b) => b.threshold), [2]);

  const p3 = app.lossPalette(3);
  assert.deepEqual(app.lossLegendBins(p3).map((b) => b.threshold), [0, 1, 2, 3]);
});

test("lcback matches the upstream lcback table", () => {
  const expected = {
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
    assert.equal(app.lcback(color), light, color);
  }
  assert.equal(app.lcback("nope"), "");
});

test("lossBackgroundColor leaves the 0-loss bin empty", () => {
  const p20 = app.lossPalette(20);
  assert.equal(app.lossBackgroundColor(0, p20), null);
  assert.equal(app.lossBackgroundColor(1, p20), "#a9e7ff");
  assert.equal(app.lossBackgroundColor(3, p20), "#d3a9ff");
  assert.equal(app.lossBackgroundColor(20, p20), "#ff8a8a");

  const customWithZero = app.customLossPalette([
    { threshold: 0, color: "26ff00", label: "0" },
    { threshold: 2, color: "00b8ff", label: "1-2" },
  ], 3);
  assert.equal(app.lossBackgroundColor(0, customWithZero), null);

  const customWithoutZero = app.customLossPalette([
    { threshold: 2, color: "00b8ff", label: "0-2" },
  ], 3);
  assert.equal(app.lossBackgroundColor(0, customWithoutZero), "#a9e7ff");
});

test("smokeColor reproduces the upstream grey layers", () => {
  const expected = {
    20: ["#dddddd", "#cacaca", "#b7b7b7", "#a4a4a4", "#919191",
      "#7e7e7e", "#6b6b6b", "#585858", "#454545", "#323232"],
    10: ["#cacaca", "#a4a4a4", "#7e7e7e", "#585858", "#323232"],
    5: ["#a4a4a4", "#585858"],
    4: ["#919191", "#323232"],
    3: ["#717171"],
  };
  for (const [pings, colors] of Object.entries(expected)) {
    const count = colors.length;
    const layers = Array.from({ length: count }, (_v, i) => app.smokeColor(Number(pings), i + 1));
    assert.deepEqual(layers, colors, `p=${pings}`);
    // The number of layers drawn by the detail graph is floor(pings/2).
    assert.equal(count, Math.floor(Number(pings) / 2), `p=${pings}`);
  }
});

test("smokeFallbackRuns spans legacy rows without rank smoke", () => {
  const rows = {
    xs: [1, 2, 3, 4],
    smoke: [null, null, null, null],
    min: [0.01, 0.02, 0.03, 0.04],
    max: [0.02, 0.03, 0.04, 0.05],
    samples: 5,
  };
  assert.deepEqual(app.smokeFallbackRuns(rows), [[0, 1, 2, 3]]);
  // Unknown samples (0) and a missing smoke array are legacy data too.
  assert.deepEqual(app.smokeFallbackRuns({ ...rows, samples: 0 }), [[0, 1, 2, 3]]);
  assert.deepEqual(app.smokeFallbackRuns({ ...rows, smoke: undefined }), [[0, 1, 2, 3]]);
});

test("smokeFallbackRuns only covers mixed rows that lack usable smoke", () => {
  const rows = {
    xs: [1, 2, 3, 4],
    smoke: [[0.01, 0.02], null, [null, null], [0.03, 0.04]],
    min: [0.01, 0.02, 0.03, 0.04],
    max: [0.02, 0.03, 0.04, 0.05],
    samples: 5,
  };
  assert.deepEqual(app.smokeFallbackRuns(rows), [[1, 2]]);
});

test("smokeFallbackRuns keeps known samples below 3 out of the fallback", () => {
  const rows = {
    xs: [1, 2],
    smoke: [null, null],
    min: [0.01, 0.02],
    max: [0.02, 0.03],
  };
  for (const samples of [1, 2]) {
    assert.deepEqual(app.smokeFallbackRuns({ ...rows, samples }), []);
  }
  assert.deepEqual(app.smokeFallbackRuns({ ...rows, samples: 3 }), [[0, 1]]);
});

test("smokeFallbackRuns skips missing, inverted and out-of-range ranges", () => {
  const rows = {
    xs: [1, 2, 3, 4, 5, 6],
    smoke: [null, null, null, null, null, null],
    min: [0.01, 0.02, null, 0.04, 0.06, 0.05],
    max: [0.02, 0.03, 0.04, 0.05, 0.05, 0.07],
    samples: 5,
  };
  // Row 4 has min > max; rows 3 and 5 are isolated after the breaks.
  assert.deepEqual(app.smokeFallbackRuns(rows), [[0, 1]]);
  assert.deepEqual(app.smokeFallbackRuns({
    xs: [1, 2],
    smoke: [null, null],
    min: [0.02, null],
    max: [0.01, 0.02],
    samples: 5,
  }), []);
  // The chart passes its y-range predicate, so a range above the axis is cut.
  const bounded = {
    xs: [1, 2, 3],
    smoke: [null, null, null],
    min: [0.1, 0.2, 0.4],
    max: [0.2, 0.3, 0.5],
  };
  assert.deepEqual(app.smokeFallbackRuns(bounded, (v) => v > 0 && v <= 0.35), [[0, 1]]);
});

const defaultUptimePalette = {
  keys: [3600, 7200, 21600, 43200, 86400, 604800, 2592000, 1e100],
  colors: [
    "#ffd3d3", "#ffe4c7", "#fff9ba", "#f3ffc0",
    "#e1ffcc", "#bbffcb", "#bafff5", "#daecff",
  ],
  labels: ["<1h", "<2h", "<6h", "<12h", "<1d", "<1w", "<1m", ">1m"],
};

test("uptimeBinAt uses the upstream default thresholds in seconds", () => {
  const palette = defaultUptimePalette;
  const cases = [
    [0, 0], [1, 0], [3600, 0], [3601, 1], [7200, 1], [7201, 2],
    [21601, 3], [43201, 4], [86401, 5], [604801, 6],
    [2592000, 6], [2592001, 7], [1e99, 7],
  ];
  for (const [seconds, index] of cases) {
    assert.equal(app.uptimeBinAt(seconds, palette), index, `${seconds}s`);
  }
  assert.equal(app.uptimeBinAt(1e101, palette), -1);
  assert.equal(app.uptimeBinAt(-1, palette), -1);
  assert.equal(app.uptimeBinAt(null, palette), -1);
  assert.equal(app.uptimeBinAt(10, { keys: [], colors: [], labels: [] }), -1);
});

test("detailUpperLimits implements the unison group and max_rtt cap", () => {
  closeArray(app.detailUpperLimits([1, 1.5, 10], 2, null), [1.8, 1.8, 12]);
  // No tolerance: every tier shares the overall maximum.
  closeArray(app.detailUpperLimits([1, 1.5, 10], null, null), [12, 12, 12]);
  closeArray(app.detailUpperLimits([1, 1.5, 10], 100, null), [12, 12, 12]);
  // Even tier count uses the lower median (index (n-1)/2).
  closeArray(app.detailUpperLimits([1, 2, 100, 101], 2, null), [2.4, 2.4, 120, 121.2]);
  // Out-of-tolerance tiers keep their own maximum.
  closeArray(app.detailUpperLimits([1, 10], 2, null), [1.2, 12]);
  // max_rtt caps the final upper limit.
  closeArray(app.detailUpperLimits([1, 10], null, 5), [5, 5]);
  closeArray(app.detailUpperLimits([1, 10], 2, 8), [1.2, 8]);
  closeArray(app.detailUpperLimits([1, 1.5, 10], 2, 20), [1.8, 1.8, 12]);
  assert.deepEqual(app.detailUpperLimits([], 2, null), []);
  // Empty tiers use the 1e-6 floor times 1.2.
  for (const upper of app.detailUpperLimits([0, 0], null, null)) {
    close(upper, 1.2e-6);
  }
});

test("navigatorUpper uses the maximum median times 1.5", () => {
  assert.equal(app.navigatorUpper({ median: [1, null, 3] }), 4.5);
  assert.equal(app.navigatorUpper({ median: [] }), 1.5);
  assert.equal(app.navigatorUpper({ median: [0, -1, null] }), 1.5);
});

test("logLowerLimit follows the upstream 0.001 / 0.0001 split", () => {
  assert.equal(app.logLowerLimit(0.02), 0.001);
  assert.equal(app.logLowerLimit(0.0101), 0.001);
  assert.equal(app.logLowerLimit(0.01), 0.0001);
  assert.equal(app.logLowerLimit(0.005), 0.0001);
  assert.equal(app.logLowerLimit(0.0005), 0.0001);
  close(app.logLowerLimit(0.00005), 0.000005);
});

test("parseTimeInput accepts epoch, local datetimes, dates and now", () => {
  const now = 1700005000;
  const localEpoch = (y, mo, d, h = 0, mi = 0, s = 0) =>
    Math.floor(new Date(y, mo - 1, d, h, mi, s, 0).getTime() / 1000);

  assert.equal(app.parseTimeInput("1700000000", now), 1700000000);
  assert.equal(app.parseTimeInput("0", now), 0);
  assert.equal(app.parseTimeInput("now", now), now);
  assert.equal(app.parseTimeInput(" NOW ", now), now);
  assert.equal(app.parseTimeInput("2024-01-02 03:04", now), localEpoch(2024, 1, 2, 3, 4));
  assert.equal(app.parseTimeInput("2024-01-02 03:04:05", now), localEpoch(2024, 1, 2, 3, 4, 5));
  assert.equal(app.parseTimeInput("2024-01-02", now), localEpoch(2024, 1, 2));
  assert.equal(app.parseTimeInput("2024-1-2 3:04", now), localEpoch(2024, 1, 2, 3, 4));
  assert.equal(app.parseTimeInput(" 2024-01-02 03:04 ", now), localEpoch(2024, 1, 2, 3, 4));
});

test("parseTimeInput rejects malformed values", () => {
  for (const value of [
    "", "   ", "not a date", "2024-13-02", "2024-02-30", "2024-01-02 24:00",
    "2024-01-02 03:04:60", "2024-01-02T03:04", "-5", "1.5",
    "99999999999999999999", 1700000000, null, undefined,
  ]) {
    assert.equal(app.parseTimeInput(value, 1700005000), null, String(value));
  }
});

test("parseRangeParams applies start/end defaults and validation", () => {
  const now = 1700005000;
  const qs = (params) => new URLSearchParams(params).toString();

  assert.deepEqual(app.parseRangeParams("", now), {
    active: false, hasStart: false, hasEnd: false,
  });
  assert.deepEqual(app.parseRangeParams("start=&end=", now), {
    active: false, hasStart: false, hasEnd: false,
  });
  assert.deepEqual(app.parseRangeParams(qs({ start: "1700000000", end: "1700003600" }), now), {
    active: true, start: 1700000000, end: 1700003600, hasStart: true, hasEnd: true,
  });
  // Only start: end defaults to now.
  assert.deepEqual(app.parseRangeParams("start=1700000000", now), {
    active: true, start: 1700000000, end: now, hasStart: true, hasEnd: false,
  });
  // Only end: start defaults to end - 3600s.
  assert.deepEqual(app.parseRangeParams("end=1700003600", now), {
    active: true, start: 1700000000, end: 1700003600, hasStart: false, hasEnd: true,
  });
  // Text values are parsed in the browser's local time zone.
  const start = Math.floor(new Date(2024, 0, 2, 3, 4, 0).getTime() / 1000);
  const parsed = app.parseRangeParams(qs({
    start: "2024-01-02 03:04",
    end: String(start + 3600),
  }), start + 7200);
  assert.equal(parsed.active, true);
  assert.equal(parsed.start, start);
  assert.equal(parsed.end, start + 3600);

  const badStart = app.parseRangeParams(qs({ start: "nope", end: "1700003600" }), now);
  assert.equal(badStart.active, false);
  assert.equal(badStart.hasStart, true);
  assert.equal(badStart.hasEnd, true);
  assert.match(badStart.error, /开始时间/);

  const badEnd = app.parseRangeParams(qs({ start: "1700000000", end: "nope" }), now);
  assert.equal(badEnd.active, false);
  assert.match(badEnd.error, /结束时间/);

  for (const [a, b] of [["1700003600", "1700000000"], ["1700000000", "1700000000"]]) {
    const reversed = app.parseRangeParams(qs({ start: a, end: b }), now);
    assert.equal(reversed.active, false);
    assert.equal(reversed.error, "结束时间必须晚于开始时间");
  }
});

test("displayLossRange mirrors display_range", () => {
  assert.equal(app.displayLossRange(1, 1), "1");
  assert.equal(app.displayLossRange(1, 2), "1-2");
  assert.equal(app.displayLossRange(6, 4), "4");
  assert.equal(app.displayLossRange(0, 0), "0");
});

test("formatSecondsSI formats Seconds-axis ticks with SI prefixes", () => {
  assert.equal(app.formatSecondsSI(0), "0");
  assert.equal(app.formatSecondsSI(0.01), "10 m");
  assert.equal(app.formatSecondsSI(0.0015), "1.5 m");
  assert.equal(app.formatSecondsSI(0.0005), "500 µ");
  assert.equal(app.formatSecondsSI(0.0000005), "500 n");
  assert.equal(app.formatSecondsSI(1), "1");
  assert.equal(app.formatSecondsSI(2.5), "2.5");
  assert.equal(app.formatSecondsSI(120), "120");
  assert.equal(app.formatSecondsSI(1500), "1.5 k");
  assert.equal(app.formatSecondsSI(null), "");
  assert.equal(app.formatSecondsSI(Number.NaN), "");
});

test("popStddev matches the population standard deviation of the median", () => {
  close(app.popStddev([1, 2, 3, 4]), Math.sqrt(1.25));
  close(app.popStddev([1, null, 3]), 1);
  assert.equal(app.popStddev([5]), 0);
  assert.equal(app.popStddev([null, undefined, "x"]), null);
  assert.equal(app.popStddev([]), null);
});

test("normalizeHexColor accepts bare and hashed six-digit colours", () => {
  assert.equal(app.normalizeHexColor("#ABCDEF"), "#abcdef");
  assert.equal(app.normalizeHexColor("aabbcc"), "#aabbcc");
  assert.equal(app.normalizeHexColor(" #aabbcc "), "#aabbcc");
  assert.equal(app.normalizeHexColor("#abc"), null);
  assert.equal(app.normalizeHexColor("gggggg"), null);
  assert.equal(app.normalizeHexColor(null), null);
});

test("rrdTickLabel follows span-dependent RRDtool-like tick formats", () => {
  const epoch = (y, mo, d, h = 0, mi = 0, s = 0) =>
    Math.floor(new Date(y, mo - 1, d, h, mi, s, 0).getTime() / 1000);

  // >45d uses ISO week numbers; exactly 45d remains in weekday+day form.
  assert.equal(app.rrdTickLabel(epoch(2024, 1, 1, 12), 46 * 86400), "Week 1");
  assert.equal(app.rrdTickLabel(epoch(2024, 1, 1, 12), 45 * 86400), "Mon 01");
  // >2d uses weekday + day, including the day boundary.
  assert.equal(app.rrdTickLabel(epoch(2024, 1, 1, 12), 3 * 86400), "Mon 01");
  assert.equal(app.rrdTickLabel(epoch(2024, 1, 2, 0), 3 * 86400), "Tue 02");
  // >15m uses HH:MM, including midnight.
  assert.equal(app.rrdTickLabel(epoch(2024, 1, 2, 0), 3600), "00:00");
  assert.equal(app.rrdTickLabel(epoch(2024, 1, 2, 3, 4, 5), 15 * 60 + 1), "03:04");
  // <=15m uses HH:MM:SS, including the day boundary.
  assert.equal(app.rrdTickLabel(epoch(2024, 1, 2, 3, 4, 5), 15 * 60), "03:04:05");
  assert.equal(app.rrdTickLabel(epoch(2024, 1, 1, 23, 59, 59), 60), "23:59:59");
  assert.equal(app.rrdTickLabel(epoch(2024, 1, 2, 0, 0, 0), 900), "00:00:00");
  assert.equal(app.rrdTickLabel(null, 60), "");
});

test("formatTimeInput formats local epochs for navigator inputs", () => {
  const epoch = (y, mo, d, h, mi, s = 0) =>
    Math.floor(new Date(y, mo - 1, d, h, mi, s, 0).getTime() / 1000);
  assert.equal(app.formatTimeInput(epoch(2024, 1, 2, 3, 4, 59)), "2024-01-02 03:04");
  assert.equal(app.formatTimeInput(epoch(2024, 11, 9, 8, 7, 5)), "2024-11-09 08:07");
});

test("buildDetailRows inserts a null gap when one bucket is missing", () => {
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
  const rows = app.buildDetailRows(payload);
  assert.deepEqual(rows.xs, [0, 60, 120]);
  assert.deepEqual(rows.median, [0.1, null, 0.2]);
  assert.deepEqual(rows.loss, [0, null, 20]);
  assert.equal(rows.smoke[1], null);
  closeArray(rows.smoke[0], [0.09, 0.1]);
  closeArray(rows.smoke[2], [0.19, 0.2]);
  assert.deepEqual(rows.uptime, [10, null, 70]);
  assert.deepEqual(rows.min, [0.09, null, 0.19]);
  assert.deepEqual(rows.max, [0.11, null, 0.21]);
  assert.equal(rows.step, 60);
  assert.equal(rows.interval, 60);
  assert.equal(rows.samples, 5);
});

test("buildDetailRows does not create false gaps for normal step/interval combos", () => {
  const make = (step, interval, times) => ({
    step_seconds: step,
    series: [{
      interval_seconds: interval,
      points: times.map((t, i) => ({ t, has_data: true, rtt_median_ms: 100 + i, loss_pct: 0 })),
    }],
  });

  // step == interval with adjacent buckets has no gap.
  let rows = app.buildDetailRows(make(60, 60, [0, 60, 120]));
  assert.deepEqual(rows.xs, [0, 60, 120]);
  assert.equal(rows.median.includes(null), false);

  // A sparser probe interval is normal at the query step: no false gap.
  rows = app.buildDetailRows(make(60, 300, [0, 300, 600]));
  assert.deepEqual(rows.xs, [0, 300, 600]);
  assert.equal(rows.median.includes(null), false);

  rows = app.buildDetailRows(make(300, 60, [0, 300, 600]));
  assert.deepEqual(rows.xs, [0, 300, 600]);
  assert.equal(rows.median.includes(null), false);

  // One missing dense bucket or one missing probe interval does break.
  rows = app.buildDetailRows(make(60, 60, [0, 120]));
  assert.deepEqual(rows.xs, [0, 60, 120]);
  assert.equal(rows.median[1], null);

  rows = app.buildDetailRows(make(60, 300, [0, 600]));
  assert.deepEqual(rows.xs, [0, 60, 600]);
  assert.equal(rows.median[1], null);
});

test("lossPalette keeps upstream overwrite behaviour for p=1, 3 and 4", () => {
  const p1 = app.lossPalette(1);
  assert.deepEqual(p1.keys, [0, 1, 2, 3, 4, 5]);
  assert.deepEqual(p1.colors, [
    "#ff0000", "#a00000", "#0059ff", "#7e00ff", "#ff00ff", "#ff5500",
  ]);
  assert.deepEqual(p1.labels, ["0", "1/1", "2", "3", "4", "5"]);
  assert.deepEqual(app.lossLegendBins(p1).map((b) => b.threshold), [0, 1]);

  const p3 = app.lossPalette(3);
  assert.deepEqual(p3.keys, [0, 1, 2, 3, 4, 5]);
  assert.deepEqual(p3.colors, [
    "#26ff00", "#00b8ff", "#ff0000", "#a00000", "#ff00ff", "#ff5500",
  ]);
  assert.deepEqual(p3.labels, ["0", "1", "2", "3/3", "4", "5"]);
  assert.deepEqual(app.lossLegendBins(p3).map((b) => b.threshold), [0, 1, 2, 3]);

  const p4 = app.lossPalette(4);
  assert.deepEqual(p4.keys, [0, 1, 2, 3, 4, 5]);
  assert.deepEqual(p4.colors, [
    "#26ff00", "#00b8ff", "#0059ff", "#ff0000", "#a00000", "#ff5500",
  ]);
  assert.deepEqual(p4.labels, ["0", "1", "2", "3", "4/4", "5"]);
  assert.deepEqual(app.lossLegendBins(p4).map((b) => b.threshold), [0, 1, 2, 3, 4]);
  assert.equal(app.lossColorAt(3, p4), "#ff0000");
  assert.equal(app.lossColorAt(4, p4), "#a00000");
});

test("parseRangeParams clamps a future end to now and revalidates", () => {
  const now = 1700005000;
  const qs = (params) => new URLSearchParams(params).toString();

  let parsed = app.parseRangeParams(qs({ start: "1700000000", end: String(now + 3600) }), now);
  assert.deepEqual(parsed, {
    active: true, start: 1700000000, end: now, hasStart: true, hasEnd: true,
  });

  // Only end: the default start is derived after clamping end to now.
  parsed = app.parseRangeParams(qs({ end: String(now + 7200) }), now);
  assert.deepEqual(parsed, {
    active: true, start: now - 3600, end: now, hasStart: false, hasEnd: true,
  });

  for (const params of [
    { start: String(now + 60), end: String(now + 3600) },
    { start: String(now), end: String(now + 1) },
    { start: String(now + 60) },
  ]) {
    parsed = app.parseRangeParams(qs(params), now);
    assert.equal(parsed.active, false);
    assert.equal(parsed.error, "结束时间必须晚于开始时间");
  }
});

test("smokeFallbackRuns only applies the range predicate to the lower endpoint", () => {
  const rows = {
    xs: [1, 2],
    smoke: [null, null],
    min: [0.1, 0.2],
    max: [0.2, 0.5],
    samples: 5,
  };
  // max 0.5 exceeds the 0.35 predicate but min 0.2 is in range: keep the run.
  assert.deepEqual(app.smokeFallbackRuns(rows, (v) => v > 0 && v <= 0.35), [[0, 1]]);
  // A lower endpoint outside the predicate still breaks the run.
  assert.deepEqual(app.smokeFallbackRuns({
    xs: [1, 2],
    smoke: [null, null],
    min: [0.4, 0.2],
    max: [0.5, 0.3],
    samples: 5,
  }, (v) => v > 0 && v <= 0.35), []);
});

test("fitChartWidth respects configured and available widths down to 1px", () => {
  assert.equal(app.fitChartWidth(60, { clientWidth: 800 }), 60);
  assert.equal(app.fitChartWidth(600, { clientWidth: 80 }), 80);
  assert.equal(app.fitChartWidth(10, { clientWidth: 0 }), 10);
  assert.equal(app.fitChartWidth(60, {}), 60);
  assert.equal(app.fitChartWidth(600, { clientWidth: 1 }), 1);
});

test("buildOverlay uses fixed ranges and LIMIT nulls without touching stats", () => {
  const originalWindow = global.window;
  const created = [];
  class FakeUPlot {
    constructor(options, data) {
      created.push({ options, data });
    }
    setScale() {}
    setSize() {}
    destroy() {}
  }
  global.window = { uPlot: FakeUPlot };
  try {
    const points = [
      { t: 0, has_data: true, rtt_median_ms: 100000, rtt_stddev_ms: 20000 },
      { t: 60, has_data: true, rtt_median_ms: 100, rtt_stddev_ms: 20 },
    ];
    const series = [{
      series_key: "k",
      points,
      stats: { av_md_ms: 50050.05, av_ls_pct: 0, av_sd_ms: 10000.01, median_sd_ms: 7056.36, am_as: 5 },
    }];
    const base = {
      width: 600,
      height: 200,
      colors: ["#004586"],
      from: "1970-01-01T00:00:00Z",
      to: "1970-01-01T00:01:00Z",
    };

    app.buildOverlay({ clientWidth: 0 }, series, base);
    const linear = created.pop();
    // max(median, median + sd/2) = 110s, fixed linear range starts at 0.
    assert.deepEqual(linear.options.scales.y.range(), [0, 132]);
    assert.deepEqual(linear.data[1], [100, 0.1]);
    closeArray(linear.data[2], [110, 0.11]);
    closeArray(linear.data[3], [90, 0.09]);

    // maxRTT caps the upper limit; values above it become null, not clipped.
    app.buildOverlay({ clientWidth: 0 }, series, { ...base, maxRTT: 60 });
    const capped = created.pop();
    assert.deepEqual(capped.options.scales.y.range(), [0, 60]);
    assert.deepEqual(capped.data[1], [null, 0.1]);
    assert.deepEqual(capped.data[2], [null, 0.11]);
    assert.equal(capped.data[3][0], null);
    close(capped.data[3][1], 0.09);

    app.buildOverlay({ clientWidth: 0 }, series, { ...base, maxRTT: 60, logarithmic: true });
    const log = created.pop();
    const logRange = log.options.scales.y.range();
    assert.ok(Math.abs(logRange[0] - 0.001) < 1e-12);
    assert.equal(logRange[1], 60);
    assert.deepEqual(log.data[1], [null, 0.1]);
  } finally {
    if (originalWindow === undefined) delete global.window;
    else global.window = originalWindow;
  }
});
