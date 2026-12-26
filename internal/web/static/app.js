(() => {
  "use strict";

  const RANGES = {
    "1h": 3600,
    "3h": 3 * 3600,
    "24h": 24 * 3600,
    "7d": 7 * 86400,
    "30d": 30 * 86400,
    "1y": 365 * 86400,
  };
  const RANGE_LABELS = {
    "1h": "1 小时",
    "3h": "3 小时",
    "24h": "24 小时",
    "7d": "7 天",
    "30d": "30 天",
    "1y": "1 年",
  };
  // Palette used for overlay graphs (overview cards, multihost compare).
  const COLORS = ["#2563eb", "#16a34a", "#dc2626", "#9333ea", "#ea580c", "#0891b2", "#ca8a04", "#db2777"];
  const DARK = !!(window.matchMedia && window.matchMedia("(prefers-color-scheme: dark)").matches);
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

  function axisValues(rangeSeconds) {
    return (_u, vals) => vals.map((v) => {
      if (v == null) return "";
      const date = new Date(v * 1000);
      if (rangeSeconds > 2 * 86400) {
        return date.toLocaleDateString("zh-CN", { month: "2-digit", day: "2-digit" });
      }
      if (rangeSeconds <= 6 * 3600) {
        return date.toLocaleTimeString("zh-CN", { hour12: false, hour: "2-digit", minute: "2-digit", second: "2-digit" });
      }
      return date.toLocaleTimeString("zh-CN", { hour12: false, hour: "2-digit", minute: "2-digit" });
    });
  }

  function makeAxes(rangeSeconds, yLabel) {
    return [
      {
        stroke: "#94a3b8",
        grid: { stroke: "rgba(148, 163, 184, 0.16)", width: 1 },
        ticks: { stroke: "rgba(148, 163, 184, 0.28)", width: 1, size: 5 },
        values: axisValues(rangeSeconds),
      },
      {
        stroke: "#94a3b8",
        grid: { stroke: "rgba(148, 163, 184, 0.16)", width: 1 },
        ticks: { stroke: "rgba(148, 163, 184, 0.28)", width: 1, size: 5 },
        size: 52,
        label: yLabel,
        labelSize: 20,
        labelFont: "11px system-ui, sans-serif",
      },
    ];
  }

  // Loss colours follow the original SmokePing detail-graph defaults. The
  // thresholds are loss counts per round derived from the probe's sample
  // count; duplicate keys overwrite earlier entries exactly like the original
  // Perl hash (e.g. samples=5 maps 4 losses to #ff0000 and 5 to #a00000).
  function lossPalette(pings) {
    let p = Math.round(Number(pings));
    if (!Number.isFinite(p) || p < 1) p = 5;
    const per01 = Math.max(Math.floor(0.01 * p), 1);
    const per05 = Math.max(Math.floor(0.05 * p), 2);
    const per10 = Math.max(Math.floor(0.10 * p), 3);
    const per25 = Math.max(Math.floor(0.25 * p), 4);
    const per50 = Math.max(Math.floor(0.50 * p), 5);
    const entries = new Map();
    entries.set(0, "#26ff00");
    entries.set(per01, "#00b8ff");
    entries.set(per05, "#0059ff");
    entries.set(per10, "#7e00ff");
    entries.set(per25, "#ff00ff");
    entries.set(per50, "#ff5500");
    entries.set(p - 1, "#ff0000");
    entries.set(p, "#a00000");
    const keys = Array.from(entries.keys()).sort((a, b) => a - b);
    return { p, keys, colors: keys.map((k) => entries.get(k)) };
  }

  // lossCount is the average number of lost ping samples per round in a
  // bucket; the original graph bins the RRD average loss value the same way.
  function lossColorAt(lossCount, palette) {
    if (!num(lossCount)) return null;
    const x = Math.min(Math.max(lossCount, 0), palette.p);
    let i = 0;
    while (i < palette.keys.length - 1 && x > palette.keys[i]) i++;
    return palette.colors[i];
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

  // median +/- stddev/2: the dark band drawn around the median line by the
  // original overview and multihost graphs.
  function sdBand(median, sd) {
    const up = [], low = [];
    for (let i = 0; i < median.length; i++) {
      const m = median[i], s = sd[i];
      if (num(m) && num(s)) {
        up.push(m + s / 2);
        low.push(m - s / 2);
      } else {
        up.push(null);
        low.push(null);
      }
    }
    return { up, low };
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
  // Detail graph (single series): median line, sample-range band, stddev
  // band, loss-coloured median trace, and the original-style stats legend.
  // ---------------------------------------------------------------------

  // medianSmokePlugin draws the median trace coloured by the per-round loss
  // bucket (0 loss is green), matching the coloured AREA/STACK band that the
  // original detail graph stacks on top of the black median line.
  function medianSmokePlugin(getRows) {
    return {
      hooks: {
        draw: [
          (u) => {
            const rows = getRows();
            if (!rows || !u.ctx || !rows.xs.length) return;
            const ctx = u.ctx;
            const box = u.bbox || { left: 0, top: 0, width: u.width, height: u.height };
            const palette = lossPalette(rows.samples);
            const pts = [];
            for (let i = 0; i < rows.xs.length; i++) {
              const med = rows.median[i];
              if (!num(med)) {
                pts.push(null);
                continue;
              }
              const x = u.valToPos(rows.xs[i], "x", true);
              const y = u.valToPos(med, "y", true);
              if (!Number.isFinite(x) || !Number.isFinite(y)) {
                pts.push(null);
                continue;
              }
              const loss = rows.loss[i];
              const color = num(loss) ? lossColorAt((loss * palette.p) / 100, palette) : null;
              pts.push({ x, y, color });
            }
            ctx.save();
            ctx.beginPath();
            ctx.rect(box.left, box.top, box.width, box.height);
            ctx.clip();
            ctx.lineWidth = 3;
            ctx.lineCap = "round";
            const baseStroke = DARK ? "#e5e7eb" : "#202020";
            for (let i = 0; i < pts.length; i++) {
              const p = pts[i];
              if (!p) continue;
              ctx.strokeStyle = p.color || baseStroke;
              const prev = i > 0 ? pts[i - 1] : null;
              const next = i < pts.length - 1 ? pts[i + 1] : null;
              if (prev && next) {
                ctx.beginPath();
                ctx.moveTo((prev.x + p.x) / 2, (prev.y + p.y) / 2);
                ctx.lineTo((p.x + next.x) / 2, (p.y + next.y) / 2);
                ctx.stroke();
              } else if (prev) {
                ctx.beginPath();
                ctx.moveTo((prev.x + p.x) / 2, (prev.y + p.y) / 2);
                ctx.lineTo(p.x, p.y);
                ctx.stroke();
              } else if (next) {
                ctx.beginPath();
                ctx.moveTo(p.x, p.y);
                ctx.lineTo((p.x + next.x) / 2, (p.y + next.y) / 2);
                ctx.stroke();
              } else {
                ctx.beginPath();
                ctx.moveTo(p.x - 1.5, p.y);
                ctx.lineTo(p.x + 1.5, p.y);
                ctx.stroke();
              }
            }
            ctx.restore();
          },
        ],
      },
    };
  }

  function buildRows(payload) {
    const step = Math.max(1, payload.step_seconds || 1);
    const interval = Math.max(0, payload.interval_seconds || 0);
    const samples = Math.max(0, Math.round(Number(payload.samples) || 0));
    // A raw series can have fewer stored rounds than output buckets because
    // the display step is not a multiple of the probe interval. Connect
    // those sparse normal samples, but break the line across a real gap.
    const gapThreshold = step + (interval > 0 ? interval : step);
    const xs = [], median = [], avg = [], min = [], max = [], sd = [], loss = [];
    let prevT = null;
    const pushGap = () => {
      if (prevT === null) return;
      xs.push(prevT + step);
      median.push(null);
      avg.push(null);
      min.push(null);
      max.push(null);
      sd.push(null);
      loss.push(null);
    };
    for (const p of payload.points || []) {
      if (!p.has_data) continue;
      if (prevT !== null && p.t - prevT > gapThreshold) pushGap();
      xs.push(p.t);
      median.push(num(p.rtt_median_ms) ? p.rtt_median_ms : null);
      avg.push(num(p.rtt_avg_ms) ? p.rtt_avg_ms : null);
      min.push(num(p.rtt_min_ms) ? p.rtt_min_ms : null);
      max.push(num(p.rtt_max_ms) ? p.rtt_max_ms : null);
      sd.push(num(p.rtt_stddev_ms) ? p.rtt_stddev_ms : null);
      loss.push(num(p.loss_pct) ? p.loss_pct : null);
      prevT = p.t;
    }
    return { xs, median, avg, min, max, sd, loss, samples };
  }

  function statSpan(label, text) {
    const wrap = document.createElement("div");
    wrap.className = "stat-row";
    const name = document.createElement("span");
    name.className = "stat-label";
    name.textContent = label;
    const body = document.createElement("span");
    body.textContent = text;
    wrap.appendChild(name);
    wrap.appendChild(body);
    return wrap;
  }

  function renderDetailStats(el, rows) {
    if (!el) return;
    el.replaceChildren();
    const md = statsOf(rows.median);
    const sd = popStddev(rows.median);
    const ls = statsOf(rows.loss);
    const amas = md && num(sd) && sd > 0 ? md.avg / sd : null;
    const mdText = md
      ? `平均 ${fmtMs(md.avg)} · 最大 ${fmtMs(md.max)} · 最小 ${fmtMs(md.min)} · 当前 ${fmtMs(md.now)} · sd ${fmtMs(sd)} · am/s ${num(amas) ? amas.toFixed(1) : "—"}`
      : "所选范围内没有延迟数据。";
    const lsText = ls
      ? `平均 ${fmtPct(ls.avg)} · 最大 ${fmtPct(ls.max)} · 最小 ${fmtPct(ls.min)} · 当前 ${fmtPct(ls.now)}`
      : "所选范围内没有丢包数据。";
    el.appendChild(statSpan("中位 RTT", mdText));
    el.appendChild(statSpan("丢包", lsText));
  }

  function renderDetailTable(tableBody, tableNote, points) {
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
    if (!nonEmpty.length) {
      tableNote.textContent = "所选范围内没有数据。";
    } else if (omitted > 0) {
      tableNote.textContent = `共 ${nonEmpty.length} 个有数据的区间，表格抽样显示 ${shown.length} 行。`;
    } else {
      tableNote.textContent = `共 ${nonEmpty.length} 个有数据的区间，时间按浏览器本地时区显示。`;
    }
  }

  function initDetail(panel) {
    const seriesKey = panel.dataset.seriesKey;
    const buttons = Array.from(panel.querySelectorAll(".range-buttons button"));
    const message = document.getElementById("chart-message");
    const statsEl = document.getElementById("chart-stats");
    const chartEl = document.getElementById("chart");
    const tableBody = document.querySelector("#series-table tbody");
    const tableNote = document.getElementById("table-note");

    let uplot = null;
    let controller = null;
    let rows = null;
    let bounds = null;

    const params = new URLSearchParams(window.location.search);
    let currentRange = params.get("range");
    if (!Object.prototype.hasOwnProperty.call(RANGES, currentRange)) currentRange = "24h";

    function chartWidth() {
      const width = chartEl.clientWidth || panel.clientWidth - 24;
      return Math.max(280, Math.floor(width));
    }

    function renderCharts() {
      if (!window.uPlot) {
        message.textContent += " 图表组件未能加载，可使用下方数据表。";
        return;
      }
      if (uplot) {
        uplot.destroy();
        uplot = null;
      }
      if (!rows.xs.length) return;
      const band = sdBand(rows.median, rows.sd);
      const plotData = [rows.xs, rows.median, band.up, band.low, rows.max, rows.min];
      uplot = new window.uPlot(
        {
          width: chartWidth(),
          height: 360,
          ms: false,
          padding: [12, 14, 0, 0],
          legend: { show: false },
          cursor: { points: { show: true, size: 6 }, drag: { x: true, y: false, setScale: true } },
          // Do not pass a fixed array `range`: uPlot turns it into a constant
          // function that overrides setScale on every draw and breaks
          // drag-zoom. Setting the scale after construction keeps the requested
          // window while still letting the user zoom and reset.
          scales: { x: { time: true } },
          axes: makeAxes(RANGES[currentRange] || 86400, "ms"),
          series: [
            { label: "时间" },
            { label: "中位", stroke: DARK ? "#e5e7eb" : "#202020", width: 1.5, spanGaps: false, value: (_u, v) => fmtMs(v) },
            { label: "sd+", stroke: TRANSPARENT, width: 0, spanGaps: false },
            { label: "sd-", stroke: TRANSPARENT, width: 0, spanGaps: false },
            { label: "max", stroke: TRANSPARENT, width: 0, spanGaps: false },
            { label: "min", stroke: TRANSPARENT, width: 0, spanGaps: false },
          ],
          bands: [
            { series: [4, 5], fill: DARK ? "rgba(148, 163, 184, 0.20)" : "rgba(110, 110, 110, 0.20)" },
            { series: [2, 3], fill: DARK ? "rgba(226, 232, 240, 0.30)" : "rgba(60, 60, 60, 0.35)" },
          ],
          plugins: [medianSmokePlugin(() => rows)],
        },
        plotData,
        chartEl
      );
      if (bounds) uplot.setScale("x", { min: bounds[0], max: bounds[1] });
    }

    chartEl.addEventListener("dblclick", () => {
      if (uplot && bounds) uplot.setScale("x", { min: bounds[0], max: bounds[1] });
    });

    async function load(range) {
      currentRange = range;
      if (controller) controller.abort();
      controller = new AbortController();
      buttons.forEach((b) => b.classList.toggle("active", b.dataset.range === range));
      const url = new URL(window.location.href);
      url.searchParams.set("range", range);
      window.history.replaceState(null, "", url);

      const to = new Date();
      const from = new Date(to.getTime() - RANGES[range] * 1000);
      const query = new URLSearchParams({
        series_key: seriesKey,
        from: from.toISOString(),
        to: to.toISOString(),
      });
      message.textContent = `正在加载${RANGE_LABELS[range]}数据…`;
      try {
        const response = await fetch(`/api/v1/series?${query.toString()}`, {
          headers: { Accept: "application/json" },
          signal: controller.signal,
          cache: "no-store",
        });
        const data = await response.json().catch(() => ({}));
        if (!response.ok) {
          throw new Error(data.error || `HTTP ${response.status}`);
        }
        rows = buildRows(data);
        const fromSec = parseISO(data.from);
        const toSec = parseISO(data.to);
        bounds = Number.isFinite(fromSec) && Number.isFinite(toSec) && toSec > fromSec ? [fromSec, toSec] : null;
        const hasData = (data.points || []).some((p) => p.has_data);
        message.textContent = hasData
          ? `${RANGE_LABELS[range]}，步长 ${data.step_seconds} 秒；时间按本地时区显示。`
          : `${RANGE_LABELS[range]}内没有数据，或数据已过保留期。`;
        renderDetailStats(statsEl, rows);
        renderCharts();
        renderDetailTable(tableBody, tableNote, data.points || []);
      } catch (err) {
        if (err && err.name === "AbortError") return;
        message.textContent = `加载失败：${err && err.message ? err.message : "未知错误"}`;
      }
    }

    buttons.forEach((button) => {
      button.addEventListener("click", () => load(button.dataset.range));
    });

    let resizeTimer = null;
    const observer = new ResizeObserver(() => {
      clearTimeout(resizeTimer);
      resizeTimer = setTimeout(() => {
        if (!uplot || !rows) return;
        uplot.setSize({ width: chartWidth(), height: 360 });
      }, 120);
    });
    observer.observe(panel);

    load(currentRange);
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

  function legendItem(label, color, stats) {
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
    body.textContent = `av md ${fmtMs(st.av_md_ms)} · av ls ${fmtPct(st.av_ls_pct)} · sd ${fmtMs(st.median_sd_ms)} · am/as ${num(st.am_as) ? st.am_as.toFixed(1) : "—"}`;
    item.appendChild(swatch);
    item.appendChild(name);
    item.appendChild(body);
    return item;
  }

  // buildPlot adds one series (median + stddev band) to a shared overlay plot.
  function buildOverlay(plotEl, series, opts) {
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
    const data = [xs];
    const configs = [{ label: "时间" }];
    const bands = [];
    series.forEach((s, i) => {
      const color = COLORS[i % COLORS.length];
      const g = grid.get(s.series_key);
      const med = [], up = [], low = [];
      for (const t of xs) {
        const m = g.med.has(t) ? g.med.get(t) : null;
        const d = g.sd.has(t) ? g.sd.get(t) : null;
        med.push(m);
        up.push(num(m) && num(d) ? m + d / 2 : null);
        low.push(num(m) && num(d) ? m - d / 2 : null);
      }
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
    const plot = new window.uPlot(
      {
        width: Math.max(220, Math.floor(plotEl.clientWidth || plotEl.parentElement?.clientWidth || 640)),
        height: opts.height,
        ms: false,
        padding: [6, 10, 0, 0],
        legend: { show: false },
        cursor: { points: { show: false }, drag: { x: !!opts.interactive, y: false, setScale: !!opts.interactive } },
        scales: { x: { time: true } },
        axes: makeAxes(opts.rangeSeconds, "ms"),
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
    const response = await fetch(`/api/v1/graph?${q.toString()}`, {
      headers: { Accept: "application/json" },
      cache: "no-store",
    });
    const data = await response.json().catch(() => ({}));
    if (!response.ok) throw new Error(data.error || `HTTP ${response.status}`);
    return data;
  }

  function initMinis(minis) {
    const keys = [];
    for (const el of minis) {
      for (const k of (el.dataset.seriesKeys || "").split(",")) {
        if (k && !keys.includes(k)) keys.push(k);
      }
    }
    if (!keys.length) return;
    const chunks = [];
    for (let i = 0; i < keys.length; i += 12) chunks.push(keys.slice(i, i + 12));
    Promise.all(
      // Let the server pick a step that fits the configured retention instead
      // of forcing 10m, which fails when 24h falls into the 1h rollup table.
      chunks.map((chunk) => fetchGraph(chunk, { range: "24h" }))
    )
      .then((results) => {
        const byKey = new Map();
        for (const res of results) {
          for (const s of res.series || []) {
            byKey.set(s.series_key, { ...s, _from: res.from, _to: res.to });
          }
        }
        for (const el of minis) renderMini(el, byKey);
      })
      .catch((err) => {
        for (const el of minis) el.textContent = `趋势图加载失败：${err && err.message ? err.message : "未知错误"}`;
      });
  }

  function renderMini(el, byKey) {
    const keys = (el.dataset.seriesKeys || "").split(",").filter(Boolean);
    const present = keys.map((k) => byKey.get(k)).filter(Boolean);
    el.replaceChildren();
    if (!present.length) {
      el.textContent = "暂无数据";
      return;
    }
    if (!window.uPlot) return;
    const plotEl = document.createElement("div");
    plotEl.className = "mini-plot";
    const legend = document.createElement("div");
    legend.className = "graph-legend";
    el.appendChild(plotEl);
    el.appendChild(legend);
    let plot;
    try {
      plot = buildOverlay(plotEl, present, {
        height: 120,
        rangeSeconds: RANGES["24h"],
        from: present[0]._from,
        to: present[0]._to,
        interactive: false,
      });
    } catch (_err) {
      el.textContent = "趋势图渲染失败。";
      return;
    }
    present.forEach((s, i) => legend.appendChild(legendItem(seriesLabel(s), COLORS[i % COLORS.length], s.stats)));
    if (window.ResizeObserver && plot) {
      let timer = null;
      const observer = new ResizeObserver(() => {
        if (!el.isConnected) {
          clearTimeout(timer);
          observer.disconnect();
          return;
        }
        clearTimeout(timer);
        timer = setTimeout(() => {
          if (!plotEl.isConnected) return;
          const width = plotEl.clientWidth || el.clientWidth;
          if (!width) return;
          plot.setSize({ width: Math.max(220, Math.floor(width)), height: 120 });
        }, 120);
      });
      observer.observe(el);
    }
  }

  function initCompare(panel) {
    const keys = (panel.dataset.seriesKeys || "").split(",").filter(Boolean);
    const buttons = Array.from(panel.querySelectorAll(".range-buttons button"));
    const message = document.getElementById("compare-message");
    const legendEl = document.getElementById("compare-legend");
    const chartEl = document.getElementById("multihost-chart");
    const params = new URLSearchParams(window.location.search);
    let currentRange = params.get("range");
    if (!Object.prototype.hasOwnProperty.call(RANGES, currentRange)) currentRange = "24h";
    let uplot = null;
    let controller = null;
    let bounds = null;

    function chartWidth() {
      return Math.max(280, Math.floor(chartEl.clientWidth || panel.clientWidth - 24));
    }

    function render(data) {
      const series = data.series || [];
      if (uplot) {
        uplot.destroy();
        uplot = null;
      }
      if (legendEl) legendEl.replaceChildren();
      if (!series.length) {
        message.textContent = "没有可绘制的数据系列。";
        return;
      }
      if (legendEl) {
        series.forEach((s, i) => legendEl.appendChild(legendItem(seriesLabel(s), COLORS[i % COLORS.length], s.stats)));
      }
      if (!window.uPlot) {
        message.textContent = "图表组件未能加载。";
        return;
      }
      try {
        uplot = buildOverlay(chartEl, series, {
          height: 380,
          rangeSeconds: RANGES[currentRange] || 86400,
          from: data.from,
          to: data.to,
          interactive: true,
        });
      } catch (_err) {
        message.textContent = "对比图渲染失败。";
        return;
      }
      const fromSec = parseISO(data.from);
      const toSec = parseISO(data.to);
      bounds = Number.isFinite(fromSec) && Number.isFinite(toSec) && toSec > fromSec ? [fromSec, toSec] : null;
      const hasData = series.some((s) => (s.stats && s.stats.samples > 0) || (s.points || []).some((p) => p.has_data));
      message.textContent = hasData
        ? `${RANGE_LABELS[currentRange]}，步长 ${data.step_seconds} 秒；可框选放大，双击重置。`
        : `${RANGE_LABELS[currentRange]}内没有数据，或数据已过保留期。`;
    }

    chartEl.addEventListener("dblclick", () => {
      if (uplot && bounds) uplot.setScale("x", { min: bounds[0], max: bounds[1] });
    });

    async function load(range) {
      currentRange = range;
      if (controller) controller.abort();
      controller = new AbortController();
      buttons.forEach((b) => b.classList.toggle("active", b.dataset.range === range));
      const url = new URL(window.location.href);
      url.searchParams.set("range", range);
      window.history.replaceState(null, "", url);
      const toSec = Math.floor(Date.now() / 1000);
      const fromSec = toSec - RANGES[range];
      const q = new URLSearchParams();
      for (const k of keys) q.append("series_key", k);
      q.set("from", new Date(fromSec * 1000).toISOString());
      q.set("to", new Date(toSec * 1000).toISOString());
      message.textContent = `正在加载${RANGE_LABELS[range]}数据…`;
      try {
        const response = await fetch(`/api/v1/graph?${q.toString()}`, {
          headers: { Accept: "application/json" },
          signal: controller.signal,
          cache: "no-store",
        });
        const data = await response.json().catch(() => ({}));
        if (!response.ok) throw new Error(data.error || `HTTP ${response.status}`);
        render(data);
      } catch (err) {
        if (err && err.name === "AbortError") return;
        message.textContent = `加载失败：${err && err.message ? err.message : "未知错误"}`;
      }
    }

    buttons.forEach((b) => b.addEventListener("click", () => load(b.dataset.range)));
    let resizeTimer = null;
    const observer = new ResizeObserver(() => {
      clearTimeout(resizeTimer);
      resizeTimer = setTimeout(() => {
        if (uplot) uplot.setSize({ width: chartWidth(), height: 380 });
      }, 120);
    });
    observer.observe(panel);
    load(currentRange);
  }

  const detailPanel = document.getElementById("chart-panel");
  if (detailPanel) initDetail(detailPanel);
  const comparePanel = document.getElementById("compare-panel");
  if (comparePanel) initCompare(comparePanel);
  const miniGraphs = Array.from(document.querySelectorAll(".mini-graph[data-series-keys]"));
  if (miniGraphs.length) initMinis(miniGraphs);
})();
