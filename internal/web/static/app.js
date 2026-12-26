(() => {
  "use strict";

  const RANGES = {
    "1h": 3600,
    "3h": 3 * 3600,
    "6h": 6 * 3600,
    "24h": 24 * 3600,
    "7d": 7 * 86400,
    "1w": 7 * 86400,
    "30d": 30 * 86400,
    "1y": 365 * 86400,
  };
  const RANGE_LABELS = {
    "1h": "1 小时",
    "3h": "3 小时",
    "6h": "6 小时",
    "24h": "24 小时",
    "7d": "7 天",
    "1w": "1 周",
    "30d": "30 天",
    "1y": "1 年",
  };
  const RANGE_TITLES = {
    "1h": "Last 1 Hour",
    "3h": "Last 3 Hours",
    "6h": "Last 6 Hours",
    "24h": "Last 24 Hours",
    "7d": "Last 7 Days",
    "1w": "Last 7 Days",
    "30d": "Last 30 Days",
    "1y": "Last 1 Year",
  };
  // Fallback copy of Presentation.multihost.colors; normally supplied by the
  // server in the page's data-presentation attribute.
  const DEFAULT_PALETTE = [
    "#004586", "#ff420e", "#ffde20", "#579d1c", "#7e0021", "#83caff",
    "#314004", "#aecf00", "#4b1f6f", "#ff950e", "#c5000b", "#0084d1",
  ];
  const DARK = !!(typeof window !== "undefined" && window.matchMedia &&
    window.matchMedia("(prefers-color-scheme: dark)").matches);
  const TRANSPARENT = "rgba(0,0,0,0)";

  function num(v) {
    return typeof v === "number" && Number.isFinite(v);
  }

  function fmtMs(v) {
    return num(v) ? `${v.toFixed(2)} ms` : "—";
  }

  function fmtPct(v) {
    return num(v) ? `${v.toFixed(2)} %` : "—";
  }

  function parseISO(s) {
    const t = Date.parse(s || "");
    return Number.isFinite(t) ? t / 1000 : null;
  }

  // Presentation configuration is rendered by html/template as an escaped
  // data attribute; the CSP forbids inline scripts, so the page script reads
  // it here. Missing sizing, range and unison_tolerance fields use defaults;
  // absent detail colour tables stay unset (no synthetic loss/uptime palettes).
  function loadPresentation() {
    const host = typeof document !== "undefined" ? document.querySelector("[data-presentation]") : null;
    let data = {};
    if (host) {
      try {
        data = JSON.parse(host.dataset.presentation || "{}") || {};
      } catch (_err) {
        data = {};
      }
    }
    const ov = data.overview || {};
    const dt = data.detail || {};
    const mh = data.multihost || {};
    const rawColors = Array.isArray(mh.colors)
      ? mh.colors.filter((c) => typeof c === "string" && /^#?[0-9a-fA-F]{6}$/.test(c))
      : [];
    const colors = (rawColors.length ? rawColors : DEFAULT_PALETTE)
      .map((c) => (c.startsWith("#") ? c : `#${c}`));
    // Detail options are normalized from the payload as delivered; an absent
    // loss_colors stays null and an absent uptime_colors stays empty instead
    // of fabricating colour tables.
    const defaultRanges = [
      { description: "Last 3 Hours", range_seconds: 3 * 3600 },
      { description: "Last 30 Hours", range_seconds: 30 * 3600 },
      { description: "Last 10 Days", range_seconds: 10 * 86400 },
      { description: "Last 360 Days", range_seconds: 360 * 86400 },
    ];
    let ranges = Array.isArray(dt.ranges)
      ? dt.ranges
          .filter((r) => r && typeof r.description === "string" && num(r.range_seconds) && r.range_seconds > 0)
          .map((r) => ({ description: r.description, range_seconds: Math.round(r.range_seconds) }))
      : [];
    if (!ranges.length) ranges = defaultRanges;
    const detail = {
      ...dt,
      width: num(dt.width) && dt.width >= 10 ? Math.round(dt.width) : 600,
      height: num(dt.height) && dt.height >= 10 ? Math.round(dt.height) : 200,
      ranges,
      logarithmic: dt.logarithmic === true,
      loss_background: dt.loss_background === true,
      uptime_background: dt.uptime_background === true,
      nodata_color: typeof dt.nodata_color === "string" && dt.nodata_color ? dt.nodata_color : null,
      loss_colors: Array.isArray(dt.loss_colors) ? dt.loss_colors : null,
      uptime_colors: Array.isArray(dt.uptime_colors) ? dt.uptime_colors : [],
      // Configuration validates unison_tolerance > 1 and defaults it to 2; a
      // missing/invalid payload value falls back to that default as well.
      unison_tolerance: num(dt.unison_tolerance) && dt.unison_tolerance > 1 ? dt.unison_tolerance : 2,
      max_rtt_seconds: num(dt.max_rtt_seconds) && dt.max_rtt_seconds > 0 ? dt.max_rtt_seconds : null,
    };
    return {
      raw: data,
      overview: {
        ...ov,
        width: num(ov.width) && ov.width >= 10 ? Math.round(ov.width) : 600,
        height: num(ov.height) && ov.height >= 10 ? Math.round(ov.height) : 50,
        rangeSeconds: num(ov.range_seconds) && ov.range_seconds > 0 ? ov.range_seconds : 10 * 3600,
      },
      detail,
      multihost: { ...mh, colors },
      colors,
    };
  }

  const PRESENTATION = loadPresentation();

  const SI_PREFIXES = [
    { factor: 1e24, symbol: "Y" },
    { factor: 1e21, symbol: "Z" },
    { factor: 1e18, symbol: "E" },
    { factor: 1e15, symbol: "P" },
    { factor: 1e12, symbol: "T" },
    { factor: 1e9, symbol: "G" },
    { factor: 1e6, symbol: "M" },
    { factor: 1e3, symbol: "k" },
    { factor: 1, symbol: "" },
    { factor: 1e-3, symbol: "m" },
    { factor: 1e-6, symbol: "µ" },
    { factor: 1e-9, symbol: "n" },
    { factor: 1e-12, symbol: "p" },
    { factor: 1e-15, symbol: "f" },
    { factor: 1e-18, symbol: "a" },
    { factor: 1e-21, symbol: "z" },
    { factor: 1e-24, symbol: "y" },
  ];

  // formatSecondsSI formats a value in seconds with the SI prefix RRDtool
  // uses for the Seconds axis (for example 0.01 -> "10 m", 0.0005 -> "500 µ").
  function formatSecondsSI(seconds) {
    if (!num(seconds)) return "";
    if (seconds === 0) return "0";
    const abs = Math.abs(seconds);
    let prefix = SI_PREFIXES[SI_PREFIXES.length - 1];
    for (const p of SI_PREFIXES) {
      if (abs >= p.factor) {
        prefix = p;
        break;
      }
    }
    const scaled = seconds / prefix.factor;
    const magnitude = Math.abs(scaled);
    let text;
    if (magnitude >= 100) text = scaled.toFixed(0);
    else if (magnitude >= 10) text = scaled.toFixed(1);
    else text = scaled.toFixed(2);
    text = text.replace(/(\.\d*?[1-9])0+$/, "$1").replace(/\.0+$/, "");
    return prefix.symbol ? `${text} ${prefix.symbol}` : text;
  }

  function msToSeconds(ms) {
    return num(ms) ? ms / 1000 : null;
  }

  const WEEKDAYS = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];
  const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

  function pad2(value) {
    return String(value).padStart(2, "0");
  }

  function isoWeekNumber(date) {
    const d = new Date(Date.UTC(date.getFullYear(), date.getMonth(), date.getDate()));
    const day = d.getUTCDay() || 7;
    d.setUTCDate(d.getUTCDate() + 4 - day);
    const yearStart = new Date(Date.UTC(d.getUTCFullYear(), 0, 1));
    return Math.ceil(((d - yearStart) / 86400000 + 1) / 7);
  }

  // Approximate RRDtool's automatic x-grid labels: HH:MM for intraday spans,
  // weekday + day for multi-day spans and ISO weeks for long spans. The
  // browser locale is deliberately not used.
  function rrdTickLabel(value, spanSeconds) {
    if (!num(value)) return "";
    const date = new Date(value * 1000);
    if (spanSeconds > 45 * 86400) return `Week ${isoWeekNumber(date)}`;
    if (spanSeconds > 2 * 86400) return `${WEEKDAYS[date.getDay()]} ${pad2(date.getDate())}`;
    if (spanSeconds <= 15 * 60) {
      return `${pad2(date.getHours())}:${pad2(date.getMinutes())}:${pad2(date.getSeconds())}`;
    }
    return `${pad2(date.getHours())}:${pad2(date.getMinutes())}`;
  }

  function rrdAxisValues(spanSeconds) {
    return (_u, vals) => vals.map((v) => rrdTickLabel(v, spanSeconds));
  }

  // Footer dates use the browser's local time in the C-locale style of Perl
  // localtime, e.g. "Fri Dec 26 12:44:03 2026".
  function footerDate(value) {
    let date = null;
    if (value instanceof Date) date = value;
    else if (num(value)) date = new Date(value * 1000);
    else {
      const t = Date.parse(value || "");
      if (!Number.isFinite(t)) return "";
      date = new Date(t);
    }
    if (Number.isNaN(date.getTime())) return "";
    return `${WEEKDAYS[date.getDay()]} ${MONTHS[date.getMonth()]} ${pad2(date.getDate())} ${pad2(date.getHours())}:${pad2(date.getMinutes())}:${pad2(date.getSeconds())} ${date.getFullYear()}`;
  }

  function probeSummary(series) {
    const descriptions = new Set();
    for (const s of series) {
      if (typeof s.probe_desc === "string" && s.probe_desc) descriptions.add(s.probe_desc);
    }
    if (!descriptions.size) return "";
    return descriptions.size === 1 ? Array.from(descriptions)[0] : "various probes";
  }

  function buildFooter(series, dateValue) {
    const footer = document.createElement("div");
    footer.className = "graph-footer";
    const probe = probeSummary(series);
    if (probe) {
      const probeEl = document.createElement("span");
      probeEl.className = "graph-footer-probe";
      probeEl.textContent = probe;
      footer.appendChild(probeEl);
    }
    const date = footerDate(dateValue);
    if (date) {
      const dateEl = document.createElement("span");
      dateEl.className = "graph-footer-date";
      dateEl.textContent = date;
      footer.appendChild(dateEl);
    }
    return footer;
  }

  function fillFooter(container, series, dateValue) {
    if (!container) return;
    container.replaceChildren(...buildFooter(series, dateValue).childNodes);
  }

  function fitChartWidth(preferred, el) {
    const wanted = Math.max(1, Math.floor(num(preferred) ? preferred : 1));
    const available = Math.floor(el.clientWidth || el.parentElement?.clientWidth || 0);
    if (!available) return wanted;
    return Math.max(1, Math.min(wanted, available));
  }

  // Overlay graphs (overview and multihost) use Seconds on the y axis with SI
  // prefixes, and an RRDtool-like automatic x-axis label style.
  function overlayAxes(spanSeconds, height) {
    const compact = height < 100;
    const font = compact ? "8px system-ui, sans-serif" : "10px system-ui, sans-serif";
    return [
      {
        stroke: "#94a3b8",
        grid: { stroke: "rgba(148, 163, 184, 0.16)", width: 1 },
        ticks: { stroke: "rgba(148, 163, 184, 0.28)", width: 1, size: compact ? 3 : 5 },
        size: compact ? 16 : 24,
        font,
        values: rrdAxisValues(spanSeconds),
      },
      {
        stroke: "#94a3b8",
        grid: { stroke: "rgba(148, 163, 184, 0.16)", width: 1 },
        ticks: { stroke: "rgba(148, 163, 184, 0.28)", width: 1, size: compact ? 3 : 5 },
        size: compact ? 34 : 46,
        font,
        label: "Seconds",
        labelSize: compact ? 10 : 14,
        labelFont: font,
        values: (_u, vals) => vals.map((v) => formatSecondsSI(v)),
      },
    ];
  }

  // displayLossRange reproduces the upstream display_range(lower, upper)
  // helper used for the default loss-colour labels ("4-5", "20/20", ...).
  function displayLossRange(lower, upper) {
    if (upper < lower) return String(upper);
    if (upper > lower) return `${lower}-${upper}`;
    return String(lower);
  }

  // Loss colours follow the original SmokePing detail-graph defaults. The
  // thresholds are loss counts per round derived from the probe's sample
  // count; duplicate keys overwrite earlier entries exactly like the original
  // Perl hash (e.g. samples=5 maps 4 losses to #ff0000 and 5 to #a00000).
  // The labels are generated by the same display_range() rules.
  function lossPalette(pings) {
    let p = Math.round(Number(pings));
    if (!Number.isFinite(p) || p < 1) p = 5;
    const per01 = Math.max(Math.floor(0.01 * p), 1);
    const per05 = Math.max(Math.floor(0.05 * p), 2);
    const per10 = Math.max(Math.floor(0.10 * p), 3);
    const per25 = Math.max(Math.floor(0.25 * p), 4);
    const per50 = Math.max(Math.floor(0.50 * p), 5);
    const entries = new Map();
    const put = (threshold, color, label) => entries.set(threshold, { color, label });
    put(0, "#26ff00", "0");
    put(per01, "#00b8ff", displayLossRange(1, per01));
    put(per05, "#0059ff", displayLossRange(per01 + 1, per05));
    put(per10, "#7e00ff", displayLossRange(per05 + 1, per10));
    put(per25, "#ff00ff", displayLossRange(per10 + 1, per25));
    put(per50, "#ff5500", displayLossRange(per25 + 1, per50));
    put(p - 1, "#ff0000", displayLossRange(per50 + 1, p - 1));
    put(p, "#a00000", `${p}/${p}`);
    const keys = Array.from(entries.keys()).sort((a, b) => a - b);
    const colors = keys.map((k) => entries.get(k).color);
    const labels = keys.map((k) => entries.get(k).label);
    return { p, keys, colors, labels, custom: false };
  }

  // Smoke layer colours. Upstream smokecol() builds floor(p/2) opaque grey
  // layers: ibot=1 is the lightest outer band, the last layer is the darkest
  // (see SmokePing.pm smokecol). p=5 gives #a4a4a4 and #585858.
  function smokeColor(pings, ibot) {
    const half = pings / 2;
    if (!(half > 0)) return null;
    const value = Math.floor((190 / half) * (half - ibot)) + 50;
    const clamped = Math.max(0, Math.min(255, value));
    const hex = clamped.toString(16).padStart(2, "0");
    return `#${hex}${hex}${hex}`;
  }

  function normalizeHexColor(value) {
    if (typeof value !== "string") return null;
    const m = /^#?([0-9a-fA-F]{6})$/.exec(value.trim());
    return m ? `#${m[1].toLowerCase()}` : null;
  }

  // customLossPalette maps the configured detail.loss_colors table onto the
  // same structure as lossPalette(). Unlike the built-in table there is no
  // implicit 0-loss bin: every configured row is used as given.
  function customLossPalette(entries, samples) {
    const rounded = Math.round(Number(samples));
    const p = Number.isFinite(rounded) && rounded > 0 ? rounded : 5;
    const map = new Map();
    for (const row of Array.isArray(entries) ? entries : []) {
      if (!row || !num(row.threshold) || row.threshold < 0) continue;
      const color = normalizeHexColor(row.color);
      if (!color) continue;
      map.set(row.threshold, { color, label: typeof row.label === "string" ? row.label : "" });
    }
    const keys = Array.from(map.keys()).sort((a, b) => a - b);
    return {
      p,
      keys,
      colors: keys.map((k) => map.get(k).color),
      labels: keys.map((k) => map.get(k).label),
      custom: true,
    };
  }

  function detailLossPalette(rows) {
    const custom = PRESENTATION.detail.loss_colors;
    if (Array.isArray(custom) && custom.length) return customLossPalette(custom, rows.samples);
    return lossPalette(rows.samples);
  }

  // lossBinAt returns the bin index for the upstream (prev, threshold]
  // interval test. The default palette keeps the T2 clamping behaviour; the
  // configured table skips thresholds above the probe's sample count and
  // leaves values beyond the last threshold uncoloured.
  function lossBinAt(lossCount, palette) {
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

  // lossCount is the average number of lost ping samples per round in a
  // bucket; the original graph bins the RRD average loss value the same way.
  function lossColorAt(lossCount, palette) {
    const i = lossBinAt(lossCount, palette);
    return i >= 0 ? palette.colors[i] : null;
  }

  function lossLegendBins(palette) {
    const out = [];
    for (let i = 0; i < palette.keys.length; i++) {
      if (palette.keys[i] > palette.p) continue;
      out.push({ threshold: palette.keys[i], color: palette.colors[i], label: palette.labels[i] });
    }
    return out;
  }

  // lossBackgroundColor applies the upstream lcback pastel transform. The
  // 0-loss bin is never drawn as a background (its lcback string is empty).
  function lossBackgroundColor(lossCount, palette) {
    const i = lossBinAt(lossCount, palette);
    if (i < 0) return null;
    if (palette.keys[i] === 0) return null;
    return lcback(palette.colors[i]);
  }

  // ---------------------------------------------------------------------
  // lcback: Colorspace.pm RGB -> HSL -> lighten -> RGB, matching the RGB
  // and HSL formulas (including truncation) used for loss_background.
  // ---------------------------------------------------------------------
  function rgbToHsl(rgb) {
    let minIdx = 0, min = rgb[0], maxIdx = 0, max = rgb[0];
    for (let i = 1; i < 3; i++) {
      if (rgb[i] < min) { min = rgb[i]; minIdx = i; }
      if (rgb[i] > max) { max = rgb[i]; maxIdx = i; }
    }
    const l = (max + min) / 2;
    const delta = max - min;
    if (delta === 0) return [0, 0, l];
    const s = l < 0.5 ? delta / (max + min) : delta / (2 - max - min);
    const dr = (((max - rgb[0]) / 6) + (max / 2)) / delta;
    const dg = (((max - rgb[1]) / 6) + (max / 2)) / delta;
    const db = (((max - rgb[2]) / 6) + (max / 2)) / delta;
    let h;
    if (maxIdx === 0) h = db - dg;
    else if (maxIdx === 1) h = (1 / 3) + dr - db;
    else h = (2 / 3) + dg - dr;
    if (h < 0) h += 1;
    else if (h > 1) h -= 1;
    return [h, s, l];
  }

  function hueToRgb(v1, v2, vh) {
    if (vh < 0) vh += 1;
    else if (vh > 1) vh -= 1;
    if (vh * 6 < 1) return v1 + (v2 - v1) * 6 * vh;
    if (vh * 2 < 1) return v2;
    if (vh * 3 < 2) return v1 + (v2 - v1) * ((2 / 3) - vh) * 6;
    return v1;
  }

  function hslToRgb(h, s, l) {
    if (s === 0) return [l, l, l];
    const ls = l < 0.5 ? l * (1 + s) : (l + s) - (s * l);
    const l2 = 2 * l - ls;
    return [hueToRgb(l2, ls, h + 1 / 3), hueToRgb(l2, ls, h), hueToRgb(l2, ls, h - 1 / 3)];
  }

  function rgbToHex(rgb) {
    const channel = (value) => {
      const n = Math.max(0, Math.min(255, Math.floor(255 * value)));
      return n.toString(16).padStart(2, "0");
    };
    return `#${channel(rgb[0])}${channel(rgb[1])}${channel(rgb[2])}`;
  }

  const LCBACK_CACHE = new Map();
  function lcback(color) {
    const hex = normalizeHexColor(color);
    if (!hex) return "";
    if (LCBACK_CACHE.has(hex)) return LCBACK_CACHE.get(hex);
    const rgb = [0, 2, 4].map((i) => parseInt(hex.slice(1 + i, 3 + i), 16) / 255);
    const hsl = rgbToHsl(rgb);
    hsl[2] = (1 - hsl[2]) * (2 / 3) + hsl[2];
    const out = rgbToHex(hslToRgb(hsl[0], hsl[1], hsl[2]));
    LCBACK_CACHE.set(hex, out);
    return out;
  }

  // Uptime colour table and bin lookup. Thresholds are compared against the
  // uptime seconds (not days), using the same (prev, threshold] interval.
  function uptimePalette() {
    const map = new Map();
    for (const row of PRESENTATION.detail.uptime_colors || []) {
      if (!row || !num(row.threshold) || row.threshold < 0) continue;
      const color = normalizeHexColor(row.color);
      if (!color) continue;
      map.set(row.threshold, { color, label: typeof row.label === "string" ? row.label : "" });
    }
    const keys = Array.from(map.keys()).sort((a, b) => a - b);
    return { keys, colors: keys.map((k) => map.get(k).color), labels: keys.map((k) => map.get(k).label) };
  }

  function uptimeBinAt(seconds, palette) {
    if (!num(seconds) || !palette || !palette.keys.length) return -1;
    let prev = -1;
    for (let i = 0; i < palette.keys.length; i++) {
      const key = palette.keys[i];
      if (seconds > prev && seconds <= key) return i;
      prev = key;
    }
    return -1;
  }

  function lastUptimeSeconds(rows) {
    for (let i = rows.uptime.length - 1; i >= 0; i--) {
      if (num(rows.uptime[i])) return rows.uptime[i];
    }
    return null;
  }

  // ---------------------------------------------------------------------
  // Navigator / CGI start & end time parsing. Values are interpreted in the
  // browser's local time zone, matching the %Y-%m-%d %H:%M form fields.
  // ---------------------------------------------------------------------
  function parseTimeInput(value, nowSec) {
    if (typeof value !== "string") return null;
    const v = value.trim();
    if (!v) return null;
    if (/^\d+$/.test(v)) {
      const n = Number(v);
      return Number.isSafeInteger(n) && n >= 0 ? n : null;
    }
    if (v.toLowerCase() === "now") {
      return Math.floor(num(nowSec) ? nowSec : Date.now() / 1000);
    }
    const m = /^(\d{4})-(\d{1,2})-(\d{1,2})(?:\s+(\d{1,2}):(\d{2})(?::(\d{2}))?)?$/.exec(v);
    if (!m) return null;
    const year = Number(m[1]), month = Number(m[2]), day = Number(m[3]);
    const hour = m[4] === undefined ? 0 : Number(m[4]);
    const minute = m[5] === undefined ? 0 : Number(m[5]);
    const second = m[6] === undefined ? 0 : Number(m[6]);
    if (month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || minute > 59 || second > 59) {
      return null;
    }
    const date = new Date(year, month - 1, day, hour, minute, second, 0);
    if (
      date.getFullYear() !== year || date.getMonth() !== month - 1 || date.getDate() !== day ||
      date.getHours() !== hour || date.getMinutes() !== minute || date.getSeconds() !== second
    ) {
      return null;
    }
    return Math.floor(date.getTime() / 1000);
  }

  function parseRangeParams(search, nowSec) {
    const q = new URLSearchParams(search || "");
    const now = Math.floor(num(nowSec) ? nowSec : Date.now() / 1000);
    const rawStart = q.get("start");
    const rawEnd = q.get("end");
    const hasStart = rawStart !== null && rawStart.trim() !== "";
    const hasEnd = rawEnd !== null && rawEnd.trim() !== "";
    if (!hasStart && !hasEnd) return { active: false, hasStart, hasEnd };
    let start = hasStart ? parseTimeInput(rawStart, now) : null;
    let end = hasEnd ? parseTimeInput(rawEnd, now) : null;
    const problems = [];
    if (hasStart && start === null) problems.push(`无法解析开始时间「${rawStart}」`);
    if (hasEnd && end === null) problems.push(`无法解析结束时间「${rawEnd}」`);
    if (problems.length) return { active: false, hasStart, hasEnd, error: problems.join("；") };
    if (!hasEnd) end = now;
    if (end > now) end = now;
    if (!hasStart) start = end - 3600;
    if (!(end > start)) {
      return { active: false, hasStart, hasEnd, error: "结束时间必须晚于开始时间" };
    }
    return { active: true, start, end, hasStart, hasEnd };
  }

  function formatTimeInput(sec) {
    const date = new Date((num(sec) ? sec : Math.floor(Date.now() / 1000)) * 1000);
    if (Number.isNaN(date.getTime())) return "";
    return `${date.getFullYear()}-${pad2(date.getMonth() + 1)}-${pad2(date.getDate())} ${pad2(date.getHours())}:${pad2(date.getMinutes())}`;
  }

  // Fixed logarithmic lower bound from SmokePing.pm:1449-1451 (upper > 0.01
  // uses 0.001, otherwise 0.0001). Keep the bound strictly below a tiny
  // upper limit so uPlot's log scale stays valid.
  function logLowerLimit(upper) {
    const u = num(upper) && upper > 0 ? upper : 1e-6;
    const base = u > 0.01 ? 0.001 : 0.0001;
    return base < u ? base : u / 10;
  }

  // Population standard deviation, matching Smokeping::RRDhelpers::get_stddev
  // (the original legend's "sd" is the standard deviation of the median).
  function popStddev(values) {
    const vals = values.filter(num);
    if (!vals.length) return null;
    let sum = 0, sq = 0;
    for (const v of vals) {
      sum += v;
      sq += v * v;
    }
    const n = vals.length;
    const variance = (sq - (sum * sum) / n) / n;
    return variance > 0 ? Math.sqrt(variance) : 0;
  }

  function statsOf(values) {
    const vals = values.filter(num);
    if (!vals.length) return null;
    let sum = 0, min = vals[0], max = vals[0];
    for (const v of vals) {
      sum += v;
      if (v < min) min = v;
      if (v > max) max = v;
    }
    return { avg: sum / vals.length, min, max, now: vals[vals.length - 1] };
  }

  // ---------------------------------------------------------------------
  // Detail graph (single series), following SmokePing 2.9.0's layer order:
  // smoke grey bands, median line, loss-coloured median band, then the
  // per-tier legend and a fixed 0..upper Seconds axis.
  // ---------------------------------------------------------------------

  // detailSource mirrors the upstream
  // "General.display_name || hostname" source name. The Go API identifies
  // the collector by agent_id first, then the probe, then target/host data.
  function detailSource(meta) {
    const m = meta || {};
    return m.agent_id || m.probe_name || m.host || m.target_title || m.series_key || "unknown";
  }

  // buildDetailRows restructures one /api/v1/graph response series into
  // seconds-based arrays. Smoke values are converted from microseconds and
  // missing buckets become null gaps so lines and bands break across them.
  function buildDetailRows(payload) {
    const series = (payload.series || [])[0] || {};
    const step = Math.max(1, payload.step_seconds || 1);
    const interval = Math.max(0, series.interval_seconds || payload.interval_seconds || 0);
    let samples = Math.max(0, Math.round(Number(series.samples != null ? series.samples : payload.samples) || 0));
    const gapThreshold = step + (interval > 0 ? interval : step);
    const xs = [], median = [], loss = [], smoke = [], uptime = [], min = [], max = [];
    let maxSmoke = 0;
    let prevT = null;
    const pushGap = () => {
      xs.push(prevT + step);
      median.push(null);
      loss.push(null);
      smoke.push(null);
      uptime.push(null);
      min.push(null);
      max.push(null);
    };
    for (const p of series.points || []) {
      if (!p.has_data) continue;
      if (prevT !== null && p.t - prevT >= gapThreshold) pushGap();
      xs.push(p.t);
      median.push(num(p.rtt_median_ms) ? p.rtt_median_ms / 1000 : null);
      loss.push(num(p.loss_pct) ? p.loss_pct : null);
      let ranks = null;
      if (Array.isArray(p.smoke_us)) {
        ranks = p.smoke_us.map((v) => (num(v) ? v / 1e6 : null));
        if (ranks.length > maxSmoke) maxSmoke = ranks.length;
      }
      smoke.push(ranks);
      uptime.push(num(p.uptime_s) ? p.uptime_s : null);
      min.push(num(p.rtt_min_ms) ? p.rtt_min_ms / 1000 : null);
      max.push(num(p.rtt_max_ms) ? p.rtt_max_ms / 1000 : null);
      prevT = p.t;
    }
    if (samples <= 0) samples = maxSmoke;
    return {
      xs, median, loss, smoke, uptime, min, max, samples, interval, step,
      probeDesc: typeof series.probe_desc === "string" ? series.probe_desc : "",
      meta: series.meta || {},
      stats: series.stats || {},
    };
  }

  function detailMaxMedian(rows) {
    let max = 0;
    for (const v of rows.median) {
      if (num(v) && v > max) max = v;
    }
    return max;
  }

  // detailUpperLimits approximates the upstream findmax()/unison_tolerance
  // logic: the sorted lower median of the per-tier maxima decides the unison
  // group; the group shares its largest tier maximum, out-of-tolerance tiers
  // keep their own maximum, all multiplied by 1.2. max_rtt caps the result.
  // With no tolerance every tier shares the overall maximum.
  function detailUpperLimits(maxMedians, tolerance, maxRTT) {
    const n = maxMedians.length;
    if (!n) return [];
    const values = maxMedians.map((v) => (num(v) && v > 0 ? v : 0));
    const sorted = values.slice().sort((a, b) => a - b);
    const med = sorted[Math.floor((n - 1) / 2)];
    const tol = num(tolerance) && tolerance > 1 ? tolerance : null;
    const unified = new Array(n).fill(false);
    let groupMax = 1e-6;
    for (let i = 0; i < n; i++) {
      const m = values[i];
      if (!tol || (m <= tol * med && m >= med / tol)) {
        unified[i] = true;
        if (m > groupMax) groupMax = m;
      }
    }
    return values.map((m, i) => {
      let upper = (unified[i] ? groupMax : m) * 1.2;
      if (num(maxRTT) && maxRTT > 0 && upper > maxRTT) upper = maxRTT;
      if (!(upper > 0)) upper = 1e-6;
      return upper;
    });
  }

  // Navigator graphs (start/end mode) do not use findmax in the original:
  // the upper limit is the maximum median over the requested range * 1.5
  // (or 1 * 1.5 when no usable value exists).
  function navigatorUpper(rows) {
    const max = detailMaxMedian(rows);
    return (max > 0 ? max : 1) * 1.5;
  }

  function detailIntervalEnd(xs, i, step) {
    if (i + 1 < xs.length) return xs[i + 1];
    return xs[i] + (num(step) && step > 0 ? step : 1);
  }

  // paintBackgroundRuns fills full-height strips between points. Each point's
  // colour covers [t_i, t_{i+1}); the inserted gap marker therefore covers
  // the rest of a large missing-data gap.
  function paintBackgroundRuns(ctx, u, bbox, rows, colorAt) {
    const xs = rows.xs;
    let runColor = null;
    let runStart = 0;
    let runEnd = null;
    const flush = () => {
      if (runColor !== null && runEnd !== null && runEnd > xs[runStart]) {
        const x0 = u.valToPos(xs[runStart], "x", true);
        const x1 = u.valToPos(runEnd, "x", true);
        if (x1 > x0) {
          ctx.fillStyle = runColor;
          ctx.fillRect(x0, bbox.top, x1 - x0, bbox.height);
        }
      }
      runColor = null;
      runEnd = null;
    };
    for (let i = 0; i < xs.length; i++) {
      const color = colorAt(i);
      const end = detailIntervalEnd(xs, i, rows.step);
      if (color && color === runColor) {
        runEnd = end;
      } else {
        flush();
        if (color) {
          runColor = color;
          runStart = i;
          runEnd = end;
        }
      }
    }
    flush();
  }

  // paintBackgroundRunsBelow approximates the upstream @upsmoke /
  // @losssmoke redraw: the same bin colour is painted again from the bottom
  // of the plot up to the second-lowest smoke sample (cp2).
  function paintBackgroundRunsBelow(ctx, u, bbox, rows, colorAt, topAt, validTop) {
    const xs = rows.xs;
    const bottom = bbox.top + bbox.height;
    let runColor = null;
    let run = [];
    let runEndX = null;
    const flush = () => {
      if (runColor !== null && run.length) {
        const last = run[run.length - 1];
        ctx.beginPath();
        ctx.moveTo(run[0].x, run[0].y);
        for (let k = 1; k < run.length; k++) ctx.lineTo(run[k].x, run[k].y);
        ctx.lineTo(runEndX, last.y);
        ctx.lineTo(runEndX, bottom);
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
        const point = { x: u.valToPos(xs[i], "x", true), y: u.valToPos(top, "y", true) };
        const endX = u.valToPos(detailIntervalEnd(xs, i, rows.step), "x", true);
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

  function detailFillPointsBand(ctx, u, xs, run, lo, hi, color) {
    if (run.length < 2) return;
    ctx.beginPath();
    for (let k = 0; k < run.length; k++) {
      const x = u.valToPos(xs[run[k]], "x", true);
      const y = u.valToPos(hi[k], "y", true);
      if (k === 0) ctx.moveTo(x, y);
      else ctx.lineTo(x, y);
    }
    for (let k = run.length - 1; k >= 0; k--) {
      ctx.lineTo(u.valToPos(xs[run[k]], "x", true), u.valToPos(lo[k], "y", true));
    }
    ctx.closePath();
    ctx.fillStyle = color;
    ctx.fill();
  }

  // smokeFallbackRuns finds consecutive detail rows that have no usable rank
  // smoke and can fall back to the bucket's [min,max] range. The range check
  // only applies to the lower endpoint; an upper endpoint above the y-axis
  // limit is kept (and clipped by the canvas) as long as max >= min. Known
  // samples of 1 or 2 deliberately keep the upstream "no smoke" behaviour;
  // unknown samples (0) are legacy data and are allowed to use the fallback.
  function smokeFallbackRuns(rows, inRange) {
    if (!rows || !Array.isArray(rows.xs)) return [];
    const samples = Math.max(0, Math.round(Number(rows.samples) || 0));
    if (samples > 0 && samples < 3) return [];
    const smoke = Array.isArray(rows.smoke) ? rows.smoke : [];
    const min = Array.isArray(rows.min) ? rows.min : [];
    const max = Array.isArray(rows.max) ? rows.max : [];
    const accept = typeof inRange === "function" ? inRange : (v) => num(v) && v >= 0;
    const runs = [];
    let run = [];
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

  // detailFillLossRun fills the loss-coloured band around the median. The
  // upstream geometry is median +/- swidth with swidth = upper/height; the
  // visible minimum thickness is kept at 2px. Mapping both edges through the
  // scale keeps the band proportional on a logarithmic y axis too.
  function detailFillLossRun(ctx, u, xs, run, median, swidth, color) {
    if (run.length < 2) return;
    const top = [], bottom = [];
    for (let k = 0; k < run.length; k++) {
      const m = median[run[k]];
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
      const x = u.valToPos(xs[run[k]], "x", true);
      if (k === 0) ctx.moveTo(x, top[k]);
      else ctx.lineTo(x, top[k]);
    }
    for (let k = run.length - 1; k >= 0; k--) {
      ctx.lineTo(u.valToPos(xs[run[k]], "x", true), bottom[k]);
    }
    ctx.closePath();
    ctx.fillStyle = color;
    ctx.fill();
  }

  function drawDetailChart(u, st) {
    const rows = st.rows;
    if (!rows || !rows.xs.length || !u.ctx) return;
    const ctx = u.ctx;
    const bbox = u.bbox || { left: 0, top: 0, width: u.width, height: u.height };
    const upper = st.upper;
    const log = !!st.logarithmic;
    // LIMIT semantics for the median line and its loss band: values above
    // the fixed upper limit become gaps.
    const valid = (v) => num(v) && v <= upper && (log ? v > 0 : v >= 0);
    // Band endpoints only require a valid lower endpoint on the axis domain
    // (positive for log). An upper endpoint beyond the y-axis limit is kept
    // and clipped by the canvas.
    const axisValid = (v) => num(v) && (log ? v > 0 : v >= 0);
    const bandValid = (lo, hi) => axisValid(lo) && num(hi) && hi >= lo;
    const xs = rows.xs;
    const palette = st.palette;
    ctx.save();
    ctx.beginPath();
    ctx.rect(bbox.left, bbox.top, bbox.width, bbox.height);
    ctx.clip();

    // 0. Optional full-height background: loss bins (loss_background) or
    // uptime bins (when loss_background is off and uptime_background is
    // explicitly enabled). They are mutually exclusive upstream and are
    // painted before the smoke layers.
    let bgColorAt = null;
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
    if (bgColorAt) paintBackgroundRuns(ctx, u, bbox, rows, bgColorAt);

    // 1. Smoke layers: floor(p/2) opaque grey bands between rank pairs.
    if (rows.samples >= 3) {
      const layers = Math.floor(rows.samples / 2);
      for (let ibot = 1; ibot <= layers; ibot++) {
        const itop = rows.samples + 1 - ibot;
        const color = smokeColor(rows.samples, ibot);
        if (!color) continue;
        let run = [], lo = [], hi = [];
        const flush = () => {
          detailFillPointsBand(ctx, u, xs, run, lo, hi, color);
          run = []; lo = []; hi = [];
        };
        for (let i = 0; i < xs.length; i++) {
          const ranks = rows.smoke[i];
          const bottom = ranks && ranks.length >= ibot ? ranks[ibot - 1] : null;
          const top = ranks && ranks.length >= itop ? ranks[itop - 1] : null;
          if (bandValid(bottom, top)) {
            run.push(i);
            lo.push(bottom);
            hi.push(top);
          } else {
            flush();
          }
        }
        flush();
      }
    }

    // 1b. Legacy buckets without rank smoke fall back to a translucent
    // [min,max] band so old data still has a range approximation.
    for (const run of smokeFallbackRuns(rows, axisValid)) {
      const lo = run.map((i) => rows.min[i]);
      const hi = run.map((i) => rows.max[i]);
      detailFillPointsBand(ctx, u, xs, run, lo, hi, "rgba(148,163,184,0.28)");
    }

    // 2. Background redraw over the lower smoke region (upstream uses cp2 as
    // the area height in @upsmoke / @losssmoke).
    if (bgColorAt) {
      const topAt = (i) => {
        const ranks = rows.smoke[i];
        return ranks && ranks.length >= 2 ? ranks[1] : null;
      };
      paintBackgroundRunsBelow(ctx, u, bbox, rows, bgColorAt, topAt, axisValid);
    }

    // 3. Median line LINE1 #202020 (dark theme uses the panel foreground).
    const lineColor = DARK ? "#e5e7eb" : "#202020";
    ctx.beginPath();
    let started = false;
    for (let i = 0; i < xs.length; i++) {
      const v = rows.median[i];
      if (valid(v)) {
        const x = u.valToPos(xs[i], "x", true);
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
    let run = [], runColor = null;
    const flushLoss = () => {
      if (run.length && runColor) {
        detailFillLossRun(ctx, u, xs, run, rows.median, swidth, runColor);
      }
      run = [];
      runColor = null;
    };
    for (let i = 0; i < xs.length; i++) {
      const med = rows.median[i];
      let color = null;
      if (valid(med) && num(rows.loss[i])) {
        color = lossColorAt((rows.loss[i] * palette.p) / 100, palette);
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

    // 5. Nodata area (AREA:nodata#color): loss UNKNOWN fills the full height.
    // In our sparse point rows, null loss values and the inserted gap markers
    // stand in for the upstream UNKNOWN buckets.
    if (st.nodataColor) {
      paintBackgroundRuns(ctx, u, bbox, rows, (i) => (!num(rows.loss[i]) ? st.nodataColor : null));
    }
    ctx.restore();
  }

  function detailDrawPlugin(getState) {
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

  function detailLegendLine(text, className) {
    const div = document.createElement("div");
    div.className = className ? `legend-line ${className}` : "legend-line";
    div.textContent = text;
    return div;
  }

  function detailSI(seconds) {
    return num(seconds) ? `${formatSecondsSI(seconds)}s` : "—";
  }

  function renderDetailLegend(el, rows, payload, palette) {
    if (!el) return;
    el.replaceChildren();
    // Optional Link Up row. Upstream emits @upargs (COMMENT:Link Up... plus
    // the uptime AREA labels) before @median, so this is the first legend
    // line. It only appears when uptime data exists, loss_background is off,
    // and uptime_background is explicitly enabled.
    if (PRESENTATION.detail.uptime_background === true &&
        !PRESENTATION.detail.loss_background && rows.uptime.some(num)) {
      const up = uptimePalette();
      const lastUp = lastUptimeSeconds(rows);
      if (lastUp !== null && up.keys.length) {
        const line = document.createElement("div");
        line.className = "legend-line link-up";
        const prefix = document.createElement("span");
        prefix.className = "link-up-prefix";
        prefix.textContent = `Link Up:     ${(lastUp / 86400).toFixed(1)} days  (`;
        line.appendChild(prefix);
        for (let i = 0; i < up.keys.length; i++) {
          const item = document.createElement("span");
          item.className = "link-up-item";
          const swatch = document.createElement("span");
          swatch.className = "link-up-swatch";
          swatch.style.background = up.colors[i];
          const label = document.createElement("span");
          label.textContent = up.labels[i];
          item.appendChild(swatch);
          item.appendChild(label);
          line.appendChild(item);
        }
        const suffix = document.createElement("span");
        suffix.className = "link-up-suffix";
        suffix.textContent = ")";
        line.appendChild(suffix);
        el.appendChild(line);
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
    el.appendChild(detailLegendLine(`median rtt:  ${medianParts.join("  ")}`));
    const lossParts = ls
      ? [
          `${ls.avg.toFixed(2)} % avg`,
          `${ls.max.toFixed(2)} % max`,
          `${ls.min.toFixed(2)} % min`,
          `${ls.now.toFixed(2)} % now`,
        ]
      : ["— % avg", "— % max", "— % min", "— % now"];
    el.appendChild(detailLegendLine(`packet loss:  ${lossParts.join("  ")}`));
    const total = rows.stats || {};
    const totalSent = Number(total.total_sent) || 0;
    const totalReceived = Number(total.total_received) || 0;
    const totalParts = totalSent > 0
      ? [
          `${num(total.total_loss_pct) ? total.total_loss_pct.toFixed(2) : "—"} % total`,
          `${totalReceived}/${totalSent} recv/sent`,
        ]
      : ["— % total", "no packets"];
    el.appendChild(detailLegendLine(`packet loss window:  ${totalParts.join("  ")}`));

    // "loss color:" swatches, ordered by threshold. The palette is either the
    // built-in default table or the configured detail.loss_colors table.
    const colorLine = document.createElement("div");
    colorLine.className = "legend-line loss-color";
    const prefix = document.createElement("span");
    prefix.className = "loss-color-prefix";
    prefix.textContent = "loss color:";
    colorLine.appendChild(prefix);
    for (const bin of lossLegendBins(palette)) {
      const item = document.createElement("span");
      item.className = "loss-color-item";
      const swatch = document.createElement("span");
      swatch.className = "loss-color-swatch";
      swatch.style.background = bin.color;
      const label = document.createElement("span");
      label.textContent = bin.label;
      item.appendChild(swatch);
      item.appendChild(label);
      colorLine.appendChild(item);
    }
    el.appendChild(colorLine);
    if (rows.samples < 3) {
      el.appendChild(detailLegendLine("(Not enough pings to draw any smoke.)", "legend-note"));
    }
    const probeDesc = rows.probeDesc || (rows.meta && rows.meta.probe_name) || "probe";
    const interval = rows.interval > 0 ? `${rows.interval}s` : "?s";
    el.appendChild(detailLegendLine(`probe:  ${palette.p} ${probeDesc} every ${interval}`));
    const dateText = footerDate(payload && payload.to ? payload.to : new Date());
    if (dateText) el.appendChild(detailLegendLine(dateText, "date"));
  }

  function renderDetailChart(rangeEl, payload, rows, upper) {
    const titleEl = rangeEl.querySelector(".detail-title");
    const messageEl = rangeEl.querySelector(".detail-message");
    const plotEl = rangeEl.querySelector(".detail-plot");
    const legendEl = rangeEl.querySelector(".detail-legend");
    const description = rangeEl.dataset.description || "";
    const meta = rows.meta || {};
    if (titleEl) titleEl.textContent = description ? `${description} from ${detailSource(meta)}` : detailSource(meta);
    const palette = detailLossPalette(rows);
    if (messageEl) messageEl.textContent = "";
    renderDetailLegend(legendEl, rows, payload, palette);
    if (plotEl) plotEl.replaceChildren();
    if (!rows.xs.length) {
      if (messageEl) messageEl.textContent = "该时间档没有数据，或数据已过保留期。";
      return null;
    }
    if (!window.uPlot) {
      if (messageEl) messageEl.textContent = "图表组件未能加载，仍可查看图例与数据表。";
      return null;
    }
    const fromSec = parseISO(payload.from);
    const toSec = parseISO(payload.to);
    const bounds = Number.isFinite(fromSec) && Number.isFinite(toSec) && toSec > fromSec ? [fromSec, toSec] : null;
    const rangeSeconds = Math.max(1, Number(rangeEl.dataset.rangeSeconds) || 3600);
    const spanSeconds = bounds ? bounds[1] - bounds[0] : rangeSeconds;
    const logarithmic = PRESENTATION.detail.logarithmic === true;
    const lower = logarithmic ? logLowerLimit(upper) : 0;
    const upPalette = uptimePalette();
    const state = {
      rows,
      upper,
      palette,
      height: PRESENTATION.detail.height,
      logarithmic,
      lower,
      lossBackground: PRESENTATION.detail.loss_background === true,
      uptimeBg: PRESENTATION.detail.uptime_background === true &&
        !PRESENTATION.detail.loss_background && upPalette.keys.length > 0 && rows.uptime.some(num),
      uptimePalette: upPalette,
      nodataColor: normalizeHexColor(PRESENTATION.detail.nodata_color),
    };
    const yScale = logarithmic
      ? { distr: 3, range: () => [lower, upper] }
      : { range: () => [0, upper] };
    const plotMedian = logarithmic
      ? rows.median.map((v) => (num(v) && v > 0 ? v : null))
      : rows.median;
    const plot = new window.uPlot(
      {
        width: fitChartWidth(PRESENTATION.detail.width, plotEl),
        height: PRESENTATION.detail.height,
        ms: false,
        padding: [8, 12, 0, 0],
        legend: { show: false },
        cursor: { points: { show: false }, drag: { x: true, y: false, setScale: true } },
        // The y scale is rigid: [0, upper] from findmax, or the upstream
        // logarithmic lower bound (0.001 / 0.0001). x is set explicitly after
        // construction so drag-zoom keeps working.
        scales: { x: { time: true }, y: yScale },
        axes: overlayAxes(spanSeconds, PRESENTATION.detail.height),
        series: [
          { label: "时间" },
          { label: "median", stroke: TRANSPARENT, width: 0, spanGaps: false },
        ],
        plugins: [detailDrawPlugin(() => state)],
      },
      [rows.xs, plotMedian],
      plotEl
    );
    if (bounds) plot.setScale("x", { min: bounds[0], max: bounds[1] });
    plotEl.ondblclick = () => {
      if (bounds) plot.setScale("x", { min: bounds[0], max: bounds[1] });
    };
    return { plot, plotEl, bounds, state };
  }

  function renderDetailTable(tableBody, tableNote, points, scopeLabel, scopePrefix) {
    if (!tableBody) return;
    const nonEmpty = points.filter((p) => p.has_data);
    tableBody.replaceChildren();
    let shown = nonEmpty;
    let omitted = 0;
    if (nonEmpty.length > 500) {
      const stride = Math.ceil(nonEmpty.length / 500);
      shown = nonEmpty.filter((_p, i) => i % stride === 0 || i === nonEmpty.length - 1);
      omitted = nonEmpty.length - shown.length;
    }
    const fragment = document.createDocumentFragment();
    for (const p of shown) {
      const tr = document.createElement("tr");
      const values = [
        new Date(p.t * 1000).toLocaleString("zh-CN", { hour12: false }),
        p.rtt_median_ms != null ? p.rtt_median_ms.toFixed(2) : "—",
        p.rtt_avg_ms != null ? p.rtt_avg_ms.toFixed(2) : "—",
        p.rtt_min_ms != null ? p.rtt_min_ms.toFixed(2) : "—",
        p.rtt_max_ms != null ? p.rtt_max_ms.toFixed(2) : "—",
        p.rtt_stddev_ms != null ? p.rtt_stddev_ms.toFixed(2) : "—",
        p.loss_pct != null ? p.loss_pct.toFixed(1) : "—",
      ];
      for (const value of values) {
        const td = document.createElement("td");
        td.textContent = value;
        tr.appendChild(td);
      }
      fragment.appendChild(tr);
    }
    tableBody.appendChild(fragment);
    if (!tableNote) return;
    const scope = scopePrefix || (scopeLabel ? `数据表对应第一个时间档「${scopeLabel}」；` : "");
    if (!nonEmpty.length) {
      tableNote.textContent = `${scope}所选范围内没有数据。`;
    } else if (omitted > 0) {
      tableNote.textContent = `${scope}共 ${nonEmpty.length} 个有数据的区间，表格抽样显示 ${shown.length} 行。`;
    } else {
      tableNote.textContent = `${scope}共 ${nonEmpty.length} 个有数据的区间，时间按浏览器本地时区显示。`;
    }
  }

  function prefillNavigatorForm(form, nav) {
    if (!form) return;
    const startInput = form.querySelector('input[name="start"]');
    const endInput = form.querySelector('input[name="end"]');
    const params = new URLSearchParams(window.location.search);
    const rawStart = (params.get("start") || "").trim();
    const rawEnd = (params.get("end") || "").trim();
    if (nav && nav.active) {
      if (startInput) startInput.value = formatTimeInput(nav.start);
      if (endInput) endInput.value = formatTimeInput(nav.end);
    } else {
      if (startInput && rawStart) startInput.value = rawStart;
      if (endInput && rawEnd) endInput.value = rawEnd;
    }
  }

  function initDetail(panel) {
    const seriesKey = panel.dataset.seriesKey;
    const message = document.getElementById("chart-message");
    const tableBody = document.querySelector("#series-table tbody");
    const tableNote = document.getElementById("table-note");
    const tableSummary = document.getElementById("data-table-summary");
    const rangesEl = document.getElementById("detail-ranges");
    const quickEl = document.getElementById("detail-quick");
    const navigatorEl = document.getElementById("detail-navigator");
    const navigatorForm = document.getElementById("navigator-form");
    const navigatorError = document.getElementById("navigator-error");
    const rangeButtons = panel.querySelectorAll("#detail-range-buttons button");
    const nav = parseRangeParams(window.location.search);
    prefillNavigatorForm(navigatorForm, nav);
    if (nav.active && navigatorForm) {
      const details = navigatorForm.closest("details");
      if (details) details.open = true;
    }
    if (nav.error && navigatorError) {
      navigatorError.textContent = `时间范围无效：${nav.error}。已显示默认时间档。`;
      const details = navigatorError.closest("details");
      if (details) details.open = true;
    }

    let rangeEls = Array.from(panel.querySelectorAll("#detail-ranges .detail-range"));
    if (!rangeEls.length && rangesEl) {
      // Fallback when the template has no server-rendered tiers: build them
      // from the Presentation detail table supplied with the page.
      for (const row of PRESENTATION.detail.ranges) {
        const el = document.createElement("article");
        el.className = "detail-range";
        el.dataset.rangeSeconds = String(row.range_seconds);
        el.dataset.description = row.description;
        const title = document.createElement("h3");
        title.className = "detail-title";
        title.textContent = row.description;
        const msg = document.createElement("div");
        msg.className = "detail-message";
        const plot = document.createElement("div");
        plot.className = "detail-plot";
        const legend = document.createElement("div");
        legend.className = "detail-legend";
        el.appendChild(title);
        el.appendChild(msg);
        el.appendChild(plot);
        el.appendChild(legend);
        rangesEl.appendChild(el);
        rangeEls.push(el);
      }
    }
    if (!rangeEls.length && !navigatorEl) return;

    const ranges = rangeEls.map((el) => ({
      el,
      description: el.dataset.description || "",
      rangeSeconds: Math.max(1, Number(el.dataset.rangeSeconds) || 0),
    }));
    const states = [];
    // The quick range buttons show a single window (3h/6h/24h/1w/30d) using
    // the same from/to graph API as the navigator. An empty activeRange keeps
    // the classic presentation.detail.ranges stack.
    let activeRange = "";
    let quickRequest = 0;

    function setActiveRange(range) {
      activeRange = range || "";
      for (const button of rangeButtons) {
        button.classList.toggle("active", button.dataset.range === activeRange);
      }
    }

    function resetStates() {
      for (const st of states) {
        if (st && st.plot && typeof st.plot.destroy === "function") {
          try { st.plot.destroy(); } catch (_err) { /* already detached */ }
        }
      }
      states.length = 0;
    }

    function loadStack() {
      setActiveRange("");
      quickRequest++;
      resetStates();
      const stackRequest = quickRequest;
      if (quickEl) quickEl.hidden = true;
      if (navigatorEl) navigatorEl.hidden = true;
      if (rangesEl) rangesEl.hidden = false;
      if (tableSummary) tableSummary.textContent = "查看数据表（第一个时间档）";
      if (!ranges.length) return;
      // Every tier is fetched independently with from/to computed from its
      // configured range_seconds; the classic range enumeration is not used.
      const toSec = Math.floor(Date.now() / 1000);
      const toIso = new Date(toSec * 1000).toISOString();
      const fromIso = (seconds) => new Date((toSec - seconds) * 1000).toISOString();
      if (message) message.textContent = `正在加载 ${ranges.length} 个时间档…`;

      const loading = ranges.map(async (range) => {
        try {
          const data = await fetchGraph([seriesKey], {
            from: fromIso(range.rangeSeconds),
            to: toIso,
          });
          return { range, data, rows: buildDetailRows(data) };
        } catch (err) {
          return { range, error: err };
        }
      });

      const showTierError = (el, description, prefix, err) => {
        if (!el) return;
        const titleEl = el.querySelector(".detail-title");
        const msgEl = el.querySelector(".detail-message");
        const plotEl = el.querySelector(".detail-plot");
        if (titleEl) titleEl.textContent = description || "";
        if (plotEl) plotEl.replaceChildren();
        if (msgEl) msgEl.textContent = `${prefix}：${err && err.message ? err.message : "未知错误"}`;
      };

      Promise.all(loading).then((results) => {
        if (stackRequest !== quickRequest) return;
        // Only tiers that loaded successfully and contain points take part
        // in the unison upper-limit calculation; failed/empty tiers must not
        // contribute a zero maximum to the median/grouping.
        const limitIndices = [];
        const maxMedians = [];
        results.forEach((res, i) => {
          if (!res.error && res.rows && res.rows.xs.length) {
            limitIndices.push(i);
            maxMedians.push(detailMaxMedian(res.rows));
          }
        });
        const computedUppers = detailUpperLimits(
          maxMedians,
          PRESENTATION.detail.unison_tolerance,
          PRESENTATION.detail.max_rtt_seconds
        );
        const uppers = results.map(() => null);
        limitIndices.forEach((idx, j) => {
          uppers[idx] = computedUppers[j];
        });
        let loaded = 0;
        results.forEach((res, i) => {
          const el = res.range.el;
          if (res.error) {
            showTierError(el, res.range.description, "加载失败", res.error);
            return;
          }
          try {
            const chart = renderDetailChart(el, res.data, res.rows, uppers[i]);
            loaded++;
            if (chart) states.push(chart);
          } catch (err) {
            showTierError(el, res.range.description, "渲染失败", err);
          }
        });
        // The data table is bound to the first configured time tier only.
        const first = results[0] && results[0].data ? results[0] : null;
        if (first) {
          const series = first.data.series && first.data.series[0];
          renderDetailTable(tableBody, tableNote, (series && series.points) || [], first.range.description);
        } else if (tableNote) {
          const label = results[0] ? results[0].range.description : "";
          tableNote.textContent = label
            ? `第一个时间档「${label}」没有可用数据。`
            : "没有可用的时间档数据。";
        }
        if (message) {
          message.textContent = loaded
            ? `已加载 ${loaded}/${ranges.length} 个时间档，每档独立取数与纵轴缩放；可框选放大，双击重置。`
            : "所有时间档均加载失败。";
        }
      }).catch((err) => {
        if (message) {
          message.textContent = `加载时间档失败：${err && err.message ? err.message : "未知错误"}`;
        }
      });
    }

    function loadQuickRange(range, updateURL) {
      const seconds = RANGES[range];
      if (!quickEl || !seconds) return;
      setActiveRange(range);
      quickRequest++;
      resetStates();
      if (rangesEl) rangesEl.hidden = true;
      if (navigatorEl) navigatorEl.hidden = true;
      quickEl.hidden = false;
      const title = RANGE_TITLES[range] || RANGE_LABELS[range] || range;
      quickEl.dataset.description = title;
      quickEl.dataset.rangeSeconds = String(seconds);
      if (tableSummary) tableSummary.textContent = `查看数据表（${RANGE_LABELS[range] || title}）`;
      if (updateURL !== false) {
        const url = new URL(window.location.href);
        url.searchParams.set("range", range);
        url.searchParams.delete("start");
        url.searchParams.delete("end");
        window.history.replaceState(null, "", url);
      }
      const toSec = Math.floor(Date.now() / 1000);
      const fromIso = new Date((toSec - seconds) * 1000).toISOString();
      const toIso = new Date(toSec * 1000).toISOString();
      if (message) message.textContent = `正在加载 ${title}…`;
      const request = quickRequest;
      fetchGraph([seriesKey], { from: fromIso, to: toIso }).then((data) => {
        if (request !== quickRequest) return;
        const rows = buildDetailRows(data);
        const upper = detailUpperLimits(
          [detailMaxMedian(rows)],
          PRESENTATION.detail.unison_tolerance,
          PRESENTATION.detail.max_rtt_seconds
        )[0];
        const chart = renderDetailChart(quickEl, data, rows, upper);
        if (chart) states.push(chart);
        const series = data.series && data.series[0];
        renderDetailTable(tableBody, tableNote, (series && series.points) || [], title);
        if (message) {
          message.textContent = chart
            ? `${title}：可框选放大，双击重置。`
            : `${title}：该时间范围没有数据。`;
        }
      }).catch((err) => {
        if (request !== quickRequest) return;
        const msgEl = quickEl.querySelector(".detail-message");
        const plotEl = quickEl.querySelector(".detail-plot");
        if (plotEl) plotEl.replaceChildren();
        if (msgEl) msgEl.textContent = `加载失败：${err && err.message ? err.message : "未知错误"}`;
        if (message) message.textContent = `${title} 加载失败。`;
      });
    }

    function loadNavigator() {
      setActiveRange("");
      quickRequest++;
      resetStates();
      const navigatorRequest = quickRequest;
      if (quickEl) quickEl.hidden = true;
      if (rangesEl) rangesEl.hidden = true;
      if (navigatorEl) navigatorEl.hidden = false;
      if (tableSummary) tableSummary.textContent = "查看数据表（当前 Navigator Graph）";
      const fromIso = new Date(nav.start * 1000).toISOString();
      const toIso = new Date(nav.end * 1000).toISOString();
      const span = Math.max(1, nav.end - nav.start);
      const label = `${formatTimeInput(nav.start)} — ${formatTimeInput(nav.end)}`;
      if (navigatorEl) {
        navigatorEl.dataset.description = "Navigator Graph";
        navigatorEl.dataset.rangeSeconds = String(span);
      }
      if (message) message.textContent = `正在加载 Navigator Graph（${label}）…`;
      fetchGraph([seriesKey], { from: fromIso, to: toIso }).then((data) => {
        if (navigatorRequest !== quickRequest) return;
        const rows = buildDetailRows(data);
        // Navigator mode uses the maximum median * 1.5 instead of findmax.
        const chart = navigatorEl ? renderDetailChart(navigatorEl, data, rows, navigatorUpper(rows)) : null;
        if (chart) states.push(chart);
        const series = data.series && data.series[0];
        renderDetailTable(
          tableBody,
          tableNote,
          (series && series.points) || [],
          "Navigator Graph",
          "数据表对应当前 Navigator Graph；"
        );
        if (message) message.textContent = `Navigator Graph：${label}，可框选放大，双击重置。`;
      }).catch((err) => {
        if (navigatorRequest !== quickRequest) return;
        if (navigatorEl) navigatorEl.hidden = true;
        if (rangesEl) rangesEl.hidden = false;
        if (navigatorError) {
          navigatorError.textContent = `Navigator Graph 加载失败：${err && err.message ? err.message : "未知错误"}；已显示默认时间档。`;
          const details = navigatorError.closest("details");
          if (details) details.open = true;
        }
        loadStack();
      });
    }

    for (const button of rangeButtons) {
      button.addEventListener("click", () => {
        const range = button.dataset.range;
        if (!range || !RANGES[range]) return;
        if (range === activeRange) {
          // Clicking the active range returns to the configured tier stack.
          const url = new URL(window.location.href);
          url.searchParams.delete("range");
          url.searchParams.delete("start");
          url.searchParams.delete("end");
          window.history.replaceState(null, "", url);
          loadStack();
        } else {
          loadQuickRange(range);
        }
      });
    }

    const requestedRange = new URLSearchParams(window.location.search).get("range") || "";
    if (nav.active && navigatorEl) {
      loadNavigator();
    } else if (quickEl && Object.prototype.hasOwnProperty.call(RANGES, requestedRange)) {
      loadQuickRange(requestedRange, false);
    } else {
      loadStack();
    }

    if (typeof ResizeObserver !== "undefined") {
      let resizeTimer = null;
      const observer = new ResizeObserver(() => {
        clearTimeout(resizeTimer);
        resizeTimer = setTimeout(() => {
          for (const st of states) {
            if (!st.plot || !st.plotEl.isConnected) continue;
            st.plot.setSize({
              width: fitChartWidth(PRESENTATION.detail.width, st.plotEl),
              height: PRESENTATION.detail.height,
            });
          }
        }, 120);
      });
      observer.observe(panel);
    }
  }

  // ---------------------------------------------------------------------
  // Overlay graphs (overview mini graphs and multihost compare): median
  // line + +/-stddev/2 band per series plus original-style legend stats.
  // ---------------------------------------------------------------------

  function seriesLabel(s) {
    const meta = s.meta || {};
    const parts = [];
    if (meta.group) parts.push(meta.group);
    if (meta.target_title) parts.push(meta.target_title);
    if (meta.probe_name) parts.push(meta.probe_name);
    let label = parts.join(" / ") || s.series_key;
    if (meta.agent_id) label += ` @ ${meta.agent_id}`;
    return label;
  }

  function legendItem(label, color, stats, kind) {
    const item = document.createElement("div");
    item.className = "legend-item";
    const swatch = document.createElement("span");
    swatch.className = "swatch";
    swatch.style.background = color;
    const name = document.createElement("span");
    name.className = "legend-name";
    name.textContent = label;
    const body = document.createElement("span");
    body.className = "legend-stats";
    const st = stats || {};
    // Overview's third column is av sd (the time average of each round's
    // sample stddev); multihost's sd is the population stddev of the median
    // series. Both use am_as = av md / av sd from the API unchanged.
    const overview = kind === "overview";
    const sdValue = overview ? st.av_sd_ms : st.median_sd_ms;
    const sdName = overview ? "av sd" : "sd";
    body.textContent = `${fmtMs(st.av_md_ms)} av md · ${fmtPct(st.av_ls_pct)} av ls · ${fmtMs(sdValue)} ${sdName} · ${num(st.am_as) ? st.am_as.toFixed(1) : "—"} am/as`;
    item.appendChild(swatch);
    item.appendChild(name);
    item.appendChild(body);
    return item;
  }

  // buildPlot adds one series (median + stddev band) to a shared overlay plot.
  function buildOverlay(plotEl, series, opts) {
    const palette = Array.isArray(opts.colors) && opts.colors.length ? opts.colors : DEFAULT_PALETTE;
    const logarithmic = !!opts.logarithmic;
    const xs = [];
    const grid = new Map();
    for (const s of series) {
      const t0 = (s.points || []).map((p) => p.t);
      if (!xs.length) xs.push(...t0);
      const med = new Map(), sd = new Map();
      for (const p of s.points || []) {
        if (!p.has_data) continue;
        if (num(p.rtt_median_ms)) med.set(p.t, p.rtt_median_ms);
        if (num(p.rtt_stddev_ms)) sd.set(p.t, p.rtt_stddev_ms);
      }
      grid.set(s.series_key, { med, sd });
    }
    // First collect the median and +/-sd/2 values so the fixed y-axis upper
    // limit can be derived before applying LIMIT semantics to the plotted
    // arrays.
    const prepared = [];
    let maxValue = 0;
    for (const s of series) {
      const g = grid.get(s.series_key);
      const med = [], up = [], low = [];
      for (const t of xs) {
        // The API reports milliseconds; the original graphs use seconds with
        // SI-prefixed y-axis ticks.
        const m = msToSeconds(g.med.has(t) ? g.med.get(t) : null);
        const d = msToSeconds(g.sd.has(t) ? g.sd.get(t) : null);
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
    // Overview/compare use a fixed y range. Linear starts at 0; logarithmic
    // keeps the upstream lower bound rule. detail.max_rtt caps the upper
    // limit when supplied.
    let upper = maxValue > 0 ? maxValue * 1.2 : 0;
    if (num(opts.maxRTT) && opts.maxRTT > 0) {
      upper = upper > 0 ? Math.min(upper, opts.maxRTT) : opts.maxRTT;
    }
    if (!(upper > 0)) upper = 1;
    // Values above the fixed upper limit become gaps (LIMIT semantics)
    // instead of only being clipped by the view. Log axes also reject
    // non-positive values. Legend stats are unchanged because they come from
    // the API response.
    const limit = (v) => {
      if (!num(v)) return null;
      if (logarithmic && !(v > 0)) return null;
      return v <= upper ? v : null;
    };
    const data = [xs];
    const configs = [{ label: "时间" }];
    const bands = [];
    prepared.forEach((entry, i) => {
      const s = entry.s;
      const color = palette[i % palette.length];
      const med = entry.med.map(limit);
      const up = entry.up.map(limit);
      const low = entry.low.map(limit);
      const medIdx = data.length;
      data.push(med, up, low);
      configs.push(
        { label: "中位", stroke: color, width: 1.4, spanGaps: false },
        { label: "sd+", stroke: TRANSPARENT, width: 0, spanGaps: false },
        { label: "sd-", stroke: TRANSPARENT, width: 0, spanGaps: false }
      );
      bands.push({ series: [medIdx + 1, medIdx + 2], fill: color + "30" });
    });
    const fromSec = parseISO(opts.from);
    const toSec = parseISO(opts.to);
    const range = Number.isFinite(fromSec) && Number.isFinite(toSec) && toSec > fromSec ? [fromSec, toSec] : null;
    const height = opts.height || 200;
    const yScale = logarithmic
      ? { distr: 3, range: () => [logLowerLimit(upper), upper] }
      : { range: () => [0, upper] };
    const plot = new window.uPlot(
      {
        width: fitChartWidth(opts.width || 600, plotEl),
        height,
        ms: false,
        padding: height < 100 ? [2, 8, 0, 0] : [6, 10, 0, 0],
        legend: { show: false },
        cursor: { points: { show: false }, drag: { x: !!opts.interactive, y: false, setScale: !!opts.interactive } },
        scales: { x: { time: true }, y: yScale },
        axes: overlayAxes(opts.rangeSeconds, height),
        series: configs,
        bands,
      },
      data,
      plotEl
    );
    if (range) plot.setScale("x", { min: range[0], max: range[1] });
    return plot;
  }

  async function fetchGraph(keys, opts) {
    const q = new URLSearchParams();
    for (const k of keys) q.append("series_key", k);
    if (opts.range) q.set("range", opts.range);
    if (opts.from && opts.to) {
      q.set("from", opts.from);
      q.set("to", opts.to);
    }
    if (opts.step) q.set("step", opts.step);
    if (opts.uptime === false) q.set("uptime", "0");
    if (opts.smoke === false) q.set("smoke", "0");
    const response = await fetch(`/api/v1/graph?${q.toString()}`, {
      headers: { Accept: "application/json" },
      cache: "no-store",
    });
    const data = await response.json().catch(() => ({}));
    if (!response.ok) throw new Error(data.error || `HTTP ${response.status}`);
    return data;
  }

  // Overview labels follow the original graph: a single series is "med RTT",
  // otherwise each row is "median RTT from <source>". The source prefers an
  // agent id when it distinguishes the series, then the probe name, and
  // guarantees unique labels within the graph.
  function overviewLabels(series, multi) {
    if (!multi) return series.map(() => "med RTT");
    const uniqueField = (field) => {
      const values = series.map((s) => (s.meta || {})[field] || "");
      if (values.some((v) => !v) || new Set(values).size !== values.length) return null;
      return values;
    };
    const agents = uniqueField("agent_id");
    const probes = uniqueField("probe_name");
    const sources = series.map((s, i) => {
      if (agents) return agents[i];
      if (probes) return probes[i];
      const meta = s.meta || {};
      if (meta.probe_name && meta.agent_id) return `${meta.probe_name} @ ${meta.agent_id}`;
      return meta.probe_name || meta.agent_id || meta.target_title || s.series_key || `series ${i + 1}`;
    });
    if (new Set(sources).size !== sources.length) {
      return series.map((s, i) => `median RTT from ${s.series_key || `series ${i + 1}`}`);
    }
    return sources.map((source) => `median RTT from ${source}`);
  }

  function initMinis(minis) {
    const params = new URLSearchParams(window.location.search);
    const rawRange = params.get("range") || "";
    const overviewRange = Object.prototype.hasOwnProperty.call(RANGES, rawRange) ? rawRange : "";
    for (const button of document.querySelectorAll("#overview-range-buttons button")) {
      button.classList.toggle("active", button.dataset.range === overviewRange);
      button.addEventListener("click", () => {
        const url = new URL(window.location.href);
        url.searchParams.set("range", button.dataset.range);
        url.searchParams.delete("start");
        url.searchParams.delete("end");
        window.location.assign(url);
      });
    }
    const keys = [];
    for (const el of minis) {
      for (const k of (el.dataset.seriesKeys || "").split(",")) {
        if (k && !keys.includes(k)) keys.push(k);
      }
    }
    if (!keys.length) return;
    const chunks = [];
    for (let i = 0; i < keys.length; i += 24) chunks.push(keys.slice(i, i + 24));
    // Overview graphs honour a valid start/end pair from the URL (navigator
    // style); otherwise they use the configured overview.range.
    const nav = parseRangeParams(window.location.search);
    const nowSec = Math.floor(Date.now() / 1000);
    const toSec = nav.active ? nav.end : nowSec;
    const spanSeconds = overviewRange ? RANGES[overviewRange] : PRESENTATION.overview.rangeSeconds;
    const fromSec = nav.active ? nav.start : toSec - spanSeconds;
    const query = {
      from: new Date(fromSec * 1000).toISOString(),
      to: new Date(toSec * 1000).toISOString(),
      uptime: false,
      smoke: false,
    };
    Promise.all(
      // Use from/to because the configured overview range (10h by default) is
      // not one of the range names accepted by /api/v1/graph.
      chunks.map((chunk) => fetchGraph(chunk, query))
    )
      .then((results) => {
        const byKey = new Map();
        for (const res of results) {
          for (const s of res.series || []) {
            byKey.set(s.series_key, { ...s, _from: res.from, _to: res.to });
          }
        }
        renderMinisLazily(minis, byKey);
      })
      .catch((err) => {
        for (const el of minis) el.textContent = `趋势图加载失败：${err && err.message ? err.message : "未知错误"}`;
      });
  }

  function renderMinisLazily(minis, byKey) {
    if (typeof IntersectionObserver === "undefined") {
      for (const el of minis) renderMini(el, byKey);
      return;
    }
    const pending = new WeakMap();
    const observer = new IntersectionObserver((entries) => {
      for (const entry of entries) {
        if (!entry.isIntersecting) continue;
        const render = pending.get(entry.target);
        observer.unobserve(entry.target);
        pending.delete(entry.target);
        if (render) render();
      }
    }, { rootMargin: "300px 0px" });
    for (const el of minis) {
      pending.set(el, () => renderMini(el, byKey));
      observer.observe(el);
    }
  }

  const miniPlotState = new WeakMap();
  let miniResizeObserver = null;

  function watchMiniResize(el, plotEl, plot) {
    if (typeof ResizeObserver === "undefined") return;
    if (!miniResizeObserver) {
      miniResizeObserver = new ResizeObserver((entries) => {
        for (const entry of entries) {
          const state = miniPlotState.get(entry.target);
          if (!state) continue;
          if (!entry.target.isConnected) {
            clearTimeout(state.timer);
            miniPlotState.delete(entry.target);
            miniResizeObserver.unobserve(entry.target);
            continue;
          }
          clearTimeout(state.timer);
          state.timer = setTimeout(() => {
            if (!state.plotEl.isConnected) return;
            const width = fitChartWidth(PRESENTATION.overview.width, state.plotEl);
            state.plot.setSize({ width, height: PRESENTATION.overview.height });
          }, 120);
        }
      });
    }
    miniPlotState.set(el, { plotEl, plot, timer: null });
    miniResizeObserver.observe(el);
  }

  function renderMini(el, byKey) {
    const keys = (el.dataset.seriesKeys || "").split(",").filter(Boolean);
    const present = keys.map((k) => byKey.get(k)).filter(Boolean);
    el.replaceChildren();
    if (!present.length) {
      el.textContent = "暂无数据";
      return;
    }
    if (!window.uPlot) {
      el.textContent = "图表组件未能加载。";
      return;
    }
    const plotEl = document.createElement("div");
    plotEl.className = "mini-plot";
    const legend = document.createElement("div");
    legend.className = "graph-legend";
    el.appendChild(plotEl);
    el.appendChild(legend);
    let plot;
    try {
      const fromSec = parseISO(present[0]._from);
      const toSec = parseISO(present[0]._to);
      const spanSeconds = Number.isFinite(fromSec) && Number.isFinite(toSec) && toSec > fromSec
        ? toSec - fromSec
        : PRESENTATION.overview.rangeSeconds;
      plot = buildOverlay(plotEl, present, {
        width: PRESENTATION.overview.width,
        height: PRESENTATION.overview.height,
        rangeSeconds: spanSeconds,
        colors: PRESENTATION.colors,
        from: present[0]._from,
        to: present[0]._to,
        interactive: false,
      });
    } catch (_err) {
      el.textContent = "趋势图渲染失败。";
      return;
    }
    const labels = overviewLabels(present, present.length > 1);
    present.forEach((s, i) => legend.appendChild(
      legendItem(labels[i], PRESENTATION.colors[i % PRESENTATION.colors.length], s.stats, "overview")
    ));
    el.appendChild(buildFooter(present, present[0]._to));
    if (plot) watchMiniResize(el, plotEl, plot);
  }

  function initCompare(panel) {
    const keys = (panel.dataset.seriesKeys || "").split(",").filter(Boolean);
    const buttons = Array.from(panel.querySelectorAll(".range-buttons button"));
    const message = document.getElementById("compare-message");
    const legendEl = document.getElementById("compare-legend");
    const chartEl = document.getElementById("multihost-chart");
    const footerEl = document.getElementById("compare-footer");
    const titleRangeEl = document.getElementById("compare-title-range");
    const navigatorForm = document.getElementById("navigator-form");
    const navigatorError = document.getElementById("navigator-error");
    const nav = parseRangeParams(window.location.search);
    prefillNavigatorForm(navigatorForm, nav);
    if (nav.active && navigatorForm) {
      const details = navigatorForm.closest("details");
      if (details) details.open = true;
    }
    if (nav.error && navigatorError) {
      navigatorError.textContent = `时间范围无效：${nav.error}。已使用默认时间范围。`;
      const details = navigatorError.closest("details");
      if (details) details.open = true;
    }
    const params = new URLSearchParams(window.location.search);
    let currentRange = params.get("range");
    if (!Object.prototype.hasOwnProperty.call(RANGES, currentRange)) currentRange = "24h";
    let uplot = null;
    let controller = null;
    let bounds = null;

    function chartWidth() {
      return fitChartWidth(PRESENTATION.detail.width, chartEl);
    }

    function render(data, spanSeconds, label) {
      const series = data.series || [];
      if (uplot) {
        uplot.destroy();
        uplot = null;
      }
      if (legendEl) legendEl.replaceChildren();
      if (!series.length) {
        fillFooter(footerEl, [], data.to);
        message.textContent = "没有可绘制的数据系列。";
        return;
      }
      if (legendEl) {
        series.forEach((s, i) => legendEl.appendChild(
          legendItem(seriesLabel(s), PRESENTATION.colors[i % PRESENTATION.colors.length], s.stats, "multihost")
        ));
      }
      if (!window.uPlot) {
        message.textContent = "图表组件未能加载。";
        return;
      }
      try {
        uplot = buildOverlay(chartEl, series, {
          width: PRESENTATION.detail.width,
          height: PRESENTATION.detail.height,
          rangeSeconds: spanSeconds,
          colors: PRESENTATION.colors,
          from: data.from,
          to: data.to,
          interactive: true,
          logarithmic: PRESENTATION.detail.logarithmic,
          maxRTT: PRESENTATION.detail.max_rtt_seconds,
        });
      } catch (_err) {
        message.textContent = "对比图渲染失败。";
        return;
      }
      fillFooter(footerEl, series, data.to);
      const fromSec = parseISO(data.from);
      const toSec = parseISO(data.to);
      bounds = Number.isFinite(fromSec) && Number.isFinite(toSec) && toSec > fromSec ? [fromSec, toSec] : null;
      const hasData = series.some((s) => (s.stats && s.stats.samples > 0) || (s.points || []).some((p) => p.has_data));
      message.textContent = hasData
        ? `${label}，步长 ${data.step_seconds} 秒；可框选放大，双击重置。`
        : `${label}内没有数据，或数据已过保留期。`;
    }

    chartEl.addEventListener("dblclick", () => {
      if (uplot && bounds) uplot.setScale("x", { min: bounds[0], max: bounds[1] });
    });

    async function loadWindow(fromSec, toSec, opts) {
      if (controller) controller.abort();
      controller = new AbortController();
      buttons.forEach((b) => b.classList.toggle("active", !!opts.range && b.dataset.range === opts.range));
      if (titleRangeEl) titleRangeEl.textContent = opts.title || "";
      const q = new URLSearchParams();
      for (const k of keys) q.append("series_key", k);
      q.set("from", new Date(fromSec * 1000).toISOString());
      q.set("to", new Date(toSec * 1000).toISOString());
      // Compare charts use only median/stddev; skip the heavier smoke ranks
      // and uptime-change lookup on the server.
      q.set("uptime", "0");
      q.set("smoke", "0");
      message.textContent = `正在加载${opts.label}数据…`;
      try {
        const response = await fetch(`/api/v1/graph?${q.toString()}`, {
          headers: { Accept: "application/json" },
          signal: controller.signal,
          cache: "no-store",
        });
        const data = await response.json().catch(() => ({}));
        if (!response.ok) throw new Error(data.error || `HTTP ${response.status}`);
        render(data, Math.max(1, toSec - fromSec), opts.label);
      } catch (err) {
        if (err && err.name === "AbortError") return;
        message.textContent = `加载失败：${err && err.message ? err.message : "未知错误"}`;
      }
    }

    async function loadRange(range) {
      currentRange = range;
      const url = new URL(window.location.href);
      url.searchParams.set("range", range);
      url.searchParams.delete("start");
      url.searchParams.delete("end");
      window.history.replaceState(null, "", url);
      const toSec = Math.floor(Date.now() / 1000);
      const fromSec = toSec - RANGES[range];
      await loadWindow(fromSec, toSec, {
        label: RANGE_LABELS[range],
        title: RANGE_TITLES[range] || "",
        range,
      });
    }

    buttons.forEach((b) => b.addEventListener("click", () => loadRange(b.dataset.range)));
    if (typeof ResizeObserver !== "undefined") {
      let resizeTimer = null;
      const observer = new ResizeObserver(() => {
        clearTimeout(resizeTimer);
        resizeTimer = setTimeout(() => {
          if (uplot) uplot.setSize({ width: chartWidth(), height: PRESENTATION.detail.height });
        }, 120);
      });
      observer.observe(panel);
    }
    if (nav.active) {
      const label = `Navigator Graph（${formatTimeInput(nav.start)} — ${formatTimeInput(nav.end)}）`;
      loadWindow(nav.start, nav.end, { label, title: "Navigator Graph", range: null });
    } else {
      loadRange(currentRange);
    }
  }

  if (typeof document !== "undefined") {
    const detailPanel = document.getElementById("chart-panel");
    if (detailPanel) initDetail(detailPanel);
    const comparePanel = document.getElementById("compare-panel");
    if (comparePanel) initCompare(comparePanel);
    const miniGraphs = Array.from(document.querySelectorAll(".mini-graph[data-series-keys]"));
    if (miniGraphs.length) initMinis(miniGraphs);
    else if (document.getElementById("overview-range-buttons")) initMinis([]);
  }

  // Pure helpers are exported when this file is loaded by Node (used by the
  // front-end self-checks); browsers never define module.exports.
  if (typeof module !== "undefined" && module && module.exports) {
    module.exports = {
      parseTimeInput,
      parseRangeParams,
      formatTimeInput,
      rrdTickLabel,
      formatSecondsSI,
      popStddev,
      lcback,
      normalizeHexColor,
      logLowerLimit,
      lossPalette,
      customLossPalette,
      lossBinAt,
      lossColorAt,
      lossLegendBins,
      lossBackgroundColor,
      uptimePalette,
      uptimeBinAt,
      detailLossPalette,
      detailUpperLimits,
      navigatorUpper,
      buildDetailRows,
      buildOverlay,
      fitChartWidth,
      smokeColor,
      smokeFallbackRuns,
      displayLossRange,
    };
  }
})();
