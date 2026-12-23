(() => {
  "use strict";

  const panel = document.getElementById("chart-panel");
  if (!panel) return;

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

  const seriesKey = panel.dataset.seriesKey;
  const buttons = Array.from(panel.querySelectorAll(".range-buttons button"));
  const message = document.getElementById("chart-message");
  const rttEl = document.getElementById("chart");
  const lossEl = document.getElementById("loss-chart");
  const tableBody = document.querySelector("#series-table tbody");
  const tableNote = document.getElementById("table-note");

  let uplot = null;
  let lossPlot = null;
  let controller = null;
  let currentData = null;

  const params = new URLSearchParams(window.location.search);
  let currentRange = params.get("range");
  if (!Object.prototype.hasOwnProperty.call(RANGES, currentRange)) currentRange = "24h";

  const timeFormat = new Intl.DateTimeFormat("zh-CN", {
    hour12: false,
    year: "2-digit",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
  });
  const shortTimeFormat = new Intl.DateTimeFormat("zh-CN", {
    hour12: false,
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
  });

  function formatValue(unit) {
    return (_u, v) => {
      if (v == null || Number.isNaN(v)) return "—";
      return `${v.toFixed(2)}${unit}`;
    };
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

  function chartWidth() {
    const width = rttEl.clientWidth || panel.clientWidth - 24;
    return Math.max(280, Math.floor(width));
  }

  function baseAxes(rangeSeconds) {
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
        size: 54,
        label: "ms",
        labelSize: 22,
        labelFont: "11px system-ui, sans-serif",
      },
    ];
  }

  function makeData(payload) {
    const xs = [];
    const median = [];
    const avg = [];
    const min = [];
    const max = [];
    const loss = [];
    const step = Math.max(1, payload.step_seconds || 1);
    const interval = Math.max(0, payload.interval_seconds || 0);
    // A raw series can have fewer stored rounds than output buckets because
    // the display step is not a multiple of the probe interval. Connect
    // those sparse normal samples, but break the line across a real gap.
    const gapThreshold = step + (interval > 0 ? interval : step);
    let prevT = null;
    const pushGap = () => {
      if (prevT === null) return;
      xs.push(prevT + step);
      median.push(null);
      avg.push(null);
      min.push(null);
      max.push(null);
      loss.push(null);
    };
    for (const p of payload.points || []) {
      if (!p.has_data) continue;
      if (prevT !== null && p.t - prevT > gapThreshold) pushGap();
      xs.push(p.t);
      median.push(p.rtt_median_ms != null ? p.rtt_median_ms : null);
      avg.push(p.rtt_avg_ms != null ? p.rtt_avg_ms : null);
      min.push(p.rtt_min_ms != null ? p.rtt_min_ms : null);
      max.push(p.rtt_max_ms != null ? p.rtt_max_ms : null);
      loss.push(p.loss_pct != null ? p.loss_pct : null);
      prevT = p.t;
    }
    return [xs, median, avg, min, max, loss];
  }

  function destroyCharts() {
    if (uplot) {
      uplot.destroy();
      uplot = null;
    }
    if (lossPlot) {
      lossPlot.destroy();
      lossPlot = null;
    }
  }

  function renderCharts(data) {
    if (!window.uPlot) {
      message.textContent = "图表组件未能加载，可使用下方数据表。";
      return;
    }
    destroyCharts();
    const rows = makeData(data);
    const xs = rows[0];
    if (!xs.length) return;
    const width = chartWidth();
    const rangeSeconds = RANGES[currentRange] || 86400;
    const rttAxes = baseAxes(rangeSeconds);
    const lossAxes = baseAxes(rangeSeconds);
    const fromSec = Date.parse(data.from) / 1000;
    const toSec = Date.parse(data.to) / 1000;
    const fixedXRange = Number.isFinite(fromSec) && Number.isFinite(toSec) && toSec > fromSec
      ? () => [fromSec, toSec]
      : null;

    const rttData = [xs, rows[1], rows[2], rows[3], rows[4]];
    uplot = new window.uPlot(
      {
        width,
        height: 340,
        ms: false,
        padding: [16, 12, 0, 0],
        legend: { show: true },
        cursor: {
          points: { show: true, size: 6 },
        },
        scales: { x: fixedXRange ? { time: true, range: fixedXRange } : { time: true } },
        axes: rttAxes,
        series: [
          { label: "时间" },
          { label: "中位", stroke: "#38bdf8", width: 2, spanGaps: false, value: formatValue(" ms") },
          { label: "平均", stroke: "#a78bfa", width: 1.5, dash: [6, 4], spanGaps: false, value: formatValue(" ms") },
          { label: "最小", stroke: "#34d399", width: 1, spanGaps: false, value: formatValue(" ms") },
          { label: "最大", stroke: "#fb7185", width: 1, spanGaps: false, value: formatValue(" ms") },
        ],
      },
      rttData,
      rttEl
    );

    const lossData = [xs, rows[5]];
    lossPlot = new window.uPlot(
      {
        width,
        height: 150,
        ms: false,
        padding: [10, 12, 0, 0],
        legend: { show: true },
        cursor: {
          points: { show: true, size: 5 },
        },
        scales: {
          x: fixedXRange ? { time: true, range: fixedXRange } : { time: true },
          loss: { auto: false, range: [0, 100] },
        },
        axes: [
          lossAxes[0],
          { ...lossAxes[1], scale: "loss", label: "丢包 %", size: 54 },
        ],
        series: [
          { label: "时间" },
          { label: "丢包 %", stroke: "#f59e0b", width: 1.5, spanGaps: false, scale: "loss", value: formatValue(" %") },
        ],
      },
      lossData,
      lossEl
    );
  }

  function renderTable(points) {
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
    if (!nonEmpty.length) {
      tableNote.textContent = "所选范围内没有数据。";
    } else if (omitted > 0) {
      tableNote.textContent = `共 ${nonEmpty.length} 个有数据的区间，表格抽样显示 ${shown.length} 行。`;
    } else {
      tableNote.textContent = `共 ${nonEmpty.length} 个有数据的区间，时间按浏览器本地时区显示。`;
    }
  }

  async function load(range) {
    currentRange = range;
    if (controller) controller.abort();
    controller = new AbortController();
    buttons.forEach((b) => b.classList.toggle("active", b.dataset.range === range));
    const url = new URL(window.location.href);
    if (url.searchParams.get("probe")) {
      url.searchParams.set("range", range);
    } else {
      url.searchParams.set("range", range);
    }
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
      currentData = data;
      const hasData = (data.points || []).some((p) => p.has_data);
      message.textContent = hasData
        ? `${RANGE_LABELS[range]}，步长 ${data.step_seconds} 秒；时间按本地时区显示。`
        : `${RANGE_LABELS[range]}内没有数据，或数据已过保留期。`;
      renderCharts(data);
      renderTable(data.points || []);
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
      if (!currentData) return;
      const width = chartWidth();
      if (uplot) uplot.setSize({ width, height: 340 });
      if (lossPlot) lossPlot.setSize({ width, height: 150 });
    }, 120);
  });
  observer.observe(panel);

  load(currentRange);
})();
