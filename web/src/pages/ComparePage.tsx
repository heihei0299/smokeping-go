import { useEffect, useMemo, useRef, useState } from "preact/hooks";
import { errorText, fetchGraph, fetchTargets, isAbortError } from "../api/client";
import type { GraphResponse, TargetView } from "../api/types";
import { CompareChart } from "../components/CompareChart";
import { NavigatorForm } from "../components/NavigatorForm";
import { TimeRangeBar, type RangeButton } from "../components/TimeRangeBar";
import { readPresentation } from "../lib/presentation";
import {
  formatTimeInput,
  parseRangeParams,
  RANGE_LABELS,
  RANGE_TITLES,
  RANGES,
  type RangeParams,
} from "../lib/time";

const MAX_COMPARE_SERIES = 24;

const COMPARE_BUTTONS: RangeButton[] = ["1h", "3h", "6h", "24h", "1w", "30d", "1y"].map(
  (range) => ({ range, label: RANGE_LABELS[range] }),
);

interface CompareOption {
  key: string;
  label: string;
}

function buildOptions(targets: TargetView[]): CompareOption[] {
  const options: CompareOption[] = [];
  for (const t of targets) {
    for (const sv of t.series || []) {
      let label = `${t.title} / ${sv.probe_name}`;
      if (t.group) label = `${t.group} / ${label}`;
      if (sv.agent_id) label += ` @ ${sv.agent_id}`;
      options.push({ key: sv.series_key, label });
    }
  }
  return options;
}

export function parseRequested(search: string): { requested: string[]; selected: Set<string> } {
  const selected = new Set<string>();
  const requested: string[] = [];
  const q = new URLSearchParams(search || "");
  for (const raw of q.getAll("series_key")) {
    for (const part of raw.split(",")) {
      const key = part.trim();
      if (!key || key.length > 128 || selected.has(key) || requested.length >= MAX_COMPARE_SERIES) {
        continue;
      }
      selected.add(key);
      requested.push(key);
    }
  }
  return { requested, selected };
}

interface InitialRangeState {
  nav: RangeParams;
  rawRange: string;
  rawStart: string;
  rawEnd: string;
  error: string;
}

function readInitialRange(): InitialRangeState {
  const search = window.location.search;
  const nav = parseRangeParams(search);
  const params = new URLSearchParams(search);
  return {
    nav,
    rawRange: params.get("range") || "",
    rawStart: (params.get("start") || "").trim(),
    rawEnd: (params.get("end") || "").trim(),
    error: nav.error ? `时间范围无效：${nav.error}。已使用默认时间范围。` : "",
  };
}

interface LoadWindowOptions {
  label: string;
  title: string;
  range: string;
}

export function ComparePage() {
  const presentation = useMemo(() => readPresentation(), []);
  // Keep the first URL parse for the navigator form: range loading below
  // rewrites start/end out of the URL, but the old form must still show the
  // original invalid input and its error.
  const initialRange = useMemo(readInitialRange, []);
  const [targetState, setTargetState] = useState<{
    status: "loading" | "ready" | "error";
    targets: TargetView[];
    error?: string;
  }>({ status: "loading", targets: [] });
  const options = useMemo(() => buildOptions(targetState.targets), [targetState.targets]);
  const [filter, setFilter] = useState("");
  const filteredOptions = useMemo(() => {
    const q = filter.trim().toLowerCase();
    if (!q) return options;
    return options.filter(
      (o) => o.label.toLowerCase().includes(q) || o.key.toLowerCase().includes(q),
    );
  }, [options, filter]);
  const shownOptions = filteredOptions.slice(0, 200);
  const requestedInfo = useMemo(() => parseRequested(window.location.search), []);
  const [picked, setPicked] = useState<Set<string>>(() => new Set(requestedInfo.selected));
  const valid = useMemo(() => {
    const known = new Set(options.map((o) => o.key));
    return requestedInfo.requested.filter((k) => known.has(k));
  }, [options, requestedInfo]);
  const validKey = valid.join(",");
  const [chart, setChart] = useState<{ data: GraphResponse | null; rangeSeconds: number }>({
    data: null,
    rangeSeconds: 0,
  });
  const [activeRange, setActiveRange] = useState("");
  const [titleRange, setTitleRange] = useState("");
  const [message, setMessage] = useState("");
  const [chartError, setChartError] = useState<string | null>(null);
  const seqRef = useRef(0);
  const abortRef = useRef<AbortController | null>(null);

  useEffect(() => {
    const controller = new AbortController();
    fetchTargets({ signal: controller.signal })
      .then((res) => setTargetState({ status: "ready", targets: res.targets || [] }))
      .catch((err) => {
        if (isAbortError(err)) return;
        setTargetState({ status: "error", targets: [], error: errorText(err) });
      });
    return () => controller.abort();
  }, []);

  useEffect(
    () => () => {
      seqRef.current++;
      abortRef.current?.abort();
    },
    [],
  );

  async function loadWindow(
    keys: string[],
    fromSec: number,
    toSec: number,
    opts: LoadWindowOptions,
  ) {
    abortRef.current?.abort();
    const controller = new AbortController();
    abortRef.current = controller;
    const seq = ++seqRef.current;
    setChartError(null);
    setActiveRange(opts.range || "");
    setTitleRange(opts.title || "");
    setMessage(`正在加载${opts.label}数据…`);
    try {
      const data = await fetchGraph(
        {
          seriesKeys: keys,
          from: new Date(fromSec * 1000).toISOString(),
          to: new Date(toSec * 1000).toISOString(),
          uptime: false,
          smoke: false,
          fields: "overlay",
        },
        { signal: controller.signal },
      );
      if (seq !== seqRef.current) return;
      const series = data.series || [];
      setChart({ data, rangeSeconds: Math.max(1, toSec - fromSec) });
      const hasData = series.some(
        (s) => (s.stats && (s.stats.samples || 0) > 0) || (s.points || []).some((p) => p.has_data),
      );
      setMessage(
        !series.length
          ? "没有可绘制的数据系列。"
          : hasData
            ? `${opts.label}，步长 ${data.step_seconds} 秒；可框选放大，双击重置。`
            : `${opts.label}内没有数据，或数据已过保留期。`,
      );
    } catch (err) {
      if (isAbortError(err) || seq !== seqRef.current) return;
      setMessage(`加载失败：${errorText(err)}`);
    }
  }

  async function loadRangeWithKeys(keys: string[], range: string, updateURL = true) {
    const seconds = RANGES[range];
    if (!seconds) return;
    if (updateURL) {
      const url = new URL(window.location.href);
      url.searchParams.set("range", range);
      url.searchParams.delete("start");
      url.searchParams.delete("end");
      window.history.replaceState(null, "", url);
    }
    const toSec = Math.floor(Date.now() / 1000);
    const fromSec = toSec - seconds;
    await loadWindow(keys, fromSec, toSec, {
      label: RANGE_LABELS[range] || range,
      title: RANGE_TITLES[range] || "",
      range,
    });
  }

  function loadRange(range: string) {
    return loadRangeWithKeys(valid, range);
  }

  // The graph only needs series_key values from the URL, so start the chart
  // request immediately while /api/v1/targets loads the picker options. Once
  // options arrive, invalid keys are dropped and the graph is reloaded only
  // when the validated key list differs from the prefetched one.
  useEffect(() => {
    if (!requestedInfo.requested.length) return;
    const nav = initialRange.nav;
    if (nav.active && nav.start != null && nav.end != null) {
      const label = `Navigator Graph（${formatTimeInput(nav.start)} — ${formatTimeInput(nav.end)}）`;
      void loadWindow(requestedInfo.requested, nav.start, nav.end, {
        label,
        title: "Navigator Graph",
        range: "",
      });
      return;
    }
    const currentRange = Object.prototype.hasOwnProperty.call(RANGES, initialRange.rawRange)
      ? initialRange.rawRange
      : "24h";
    void loadRangeWithKeys(requestedInfo.requested, currentRange);
    return () => {
      seqRef.current++;
      abortRef.current?.abort();
    };
  }, []);

  useEffect(() => {
    if (targetState.status !== "ready") return;
    if (validKey === requestedInfo.requested.join(",")) return;
    if (!valid.length) {
      abortRef.current?.abort();
      setChart({ data: null, rangeSeconds: 0 });
      setMessage("");
      return;
    }
    const nav = initialRange.nav;
    if (nav.active && nav.start != null && nav.end != null) {
      const label = `Navigator Graph（${formatTimeInput(nav.start)} — ${formatTimeInput(nav.end)}）`;
      void loadWindow(valid, nav.start, nav.end, { label, title: "Navigator Graph", range: "" });
      return;
    }
    const currentRange = Object.prototype.hasOwnProperty.call(RANGES, initialRange.rawRange)
      ? initialRange.rawRange
      : "24h";
    void loadRangeWithKeys(valid, currentRange);
  }, [targetState.status, validKey]);

  function togglePicked(key: string, checked: boolean) {
    setPicked((prev) => {
      const next = new Set(prev);
      if (checked) next.add(key);
      else next.delete(key);
      return next;
    });
  }

  const nav = initialRange.nav;
  const rawStart = initialRange.rawStart;
  const rawEnd = initialRange.rawEnd;
  const startDefault = nav.active ? formatTimeInput(nav.start) : rawStart;
  const endDefault = nav.active ? formatTimeInput(nav.end) : rawEnd;
  const displayMessage = chartError ?? message;

  return (
    <>
      <div class="page-head">
        <div>
          <h1>多主机对比</h1>
          <p class="muted">选择探测系列后叠加中位 RTT 折线与 ±标准差带，图例统计口径与原版一致。</p>
        </div>
      </div>

      <section class="panel compare-picker">
        <h2>选择探测系列（最多 24 个）</h2>
        {targetState.status === "loading" && <p class="muted">正在加载可对比的探测系列…</p>}
        {targetState.status === "error" && (
          <p class="muted">读取监控数据失败：{targetState.error || "未知错误"}</p>
        )}
        {targetState.status === "ready" &&
          (options.length ? (
            <form method="get" action="/compare" class="compare-form">
              {options.length > 40 && (
                <input
                  type="search"
                  class="compare-filter"
                  placeholder="筛选探测系列…"
                  aria-label="筛选探测系列"
                  value={filter}
                  onInput={(event) => setFilter(event.currentTarget.value)}
                />
              )}
              {filteredOptions.length > 200 && (
                <p class="muted">
                  共 {filteredOptions.length} 项匹配，仅显示前 200 项，请继续筛选。
                </p>
              )}
              <ul class="compare-options">
                {shownOptions.map((o) => (
                  <li key={o.key}>
                    <label>
                      <input
                        type="checkbox"
                        name="series_key"
                        value={o.key}
                        checked={picked.has(o.key)}
                        onChange={(e) => togglePicked(o.key, e.currentTarget.checked)}
                      />{" "}
                      <span>{o.label}</span>
                    </label>
                  </li>
                ))}
              </ul>
              {Array.from(picked)
                .filter(
                  (key) =>
                    options.some((o) => o.key === key) &&
                    !shownOptions.some((o) => o.key === key),
                )
                .map((key) => (
                  <input type="hidden" name="series_key" value={key} key={`picked-${key}`} />
                ))}
              <button type="submit" class="button">
                绘制对比图
              </button>
            </form>
          ) : (
            <p class="muted">还没有可对比的探测系列。</p>
          ))}
      </section>

      {valid.length > 0 && (
        <section class="panel chart-panel" id="compare-panel" data-series-keys={validKey}>
          <div class="chart-toolbar">
            <div>
              <h2>
                对比图 <span id="compare-title-range" class="range-title">{titleRange}</span>
              </h2>
              <p class="muted">
                中位 RTT 折线，线周围深色带为 ±标准差/2；图例：av md 平均中位、av ls 平均丢包、sd 中位序列标准差、am/as = av md / av sd（av sd 为各点标准差平均）。
              </p>
            </div>
            <TimeRangeBar
              ariaLabel="时间范围"
              ranges={COMPARE_BUTTONS}
              active={activeRange}
              onSelect={(range) => {
                void loadRange(range);
              }}
            />
          </div>
          <div id="compare-message" class="chart-message" role="status" aria-live="polite">
            {displayMessage}
          </div>
          <NavigatorForm
            action="/compare"
            hiddenFields={valid.map((key) => ({ name: "series_key", value: key }))}
            startDefault={startDefault}
            endDefault={endDefault}
            error={initialRange.error}
            forceOpen={nav.active || !!nav.error}
          />
          <CompareChart
            data={chart.data}
            presentation={presentation}
            rangeSeconds={chart.rangeSeconds}
            onRenderError={setChartError}
          />
        </section>
      )}

      {valid.length === 0 && targetState.status === "ready" && options.length > 0 && (
        <section class="panel">
          <p class="muted">勾选上面的探测系列后点击“绘制对比图”。</p>
        </section>
      )}
    </>
  );
}
