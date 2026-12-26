import { useEffect, useMemo, useRef, useState } from "preact/hooks";
import { errorText, fetchGraph, fetchTarget, isAbortError } from "../api/client";
import type {
  DetailRangeView,
  GraphPoint,
  GraphResponse,
  TargetDetailResponse,
  TargetView,
} from "../api/types";
import { DataTable } from "../components/DataTable";
import { DetailChart } from "../components/DetailChart";
import { NavigatorForm } from "../components/NavigatorForm";
import { StatusBadge } from "../components/StatusBadge";
import { TimeRangeBar, type RangeButton } from "../components/TimeRangeBar";
import {
  buildDetailRows,
  detailLegendModel,
  detailMaxMedian,
  type DetailLegendModel,
  type DetailRows,
} from "../lib/detail";
import { detailLossPalette, type LossPalette } from "../lib/colors";
import { detailUpperLimits, navigatorUpper } from "../lib/stats";
import { readPresentation } from "../lib/presentation";
import { seriesStatusInfo, targetStatusInfo, formatAge, formatUTC } from "../lib/status";
import {
  formatTimeInput,
  parseRangeParams,
  RANGE_LABELS,
  RANGE_TITLES,
  RANGES,
  type RangeParams,
} from "../lib/time";

const QUICK_BUTTONS: RangeButton[] = ["3h", "6h", "24h", "1w", "30d"].map((range) => ({
  range,
  label: RANGE_LABELS[range],
}));

type ChartMode = "stack" | "quick" | "navigator";

interface TierResult {
  key: string;
  description: string;
  rangeSeconds: number;
  payload: GraphResponse | null;
  rows: DetailRows | null;
  upper: number | null;
  legend: DetailLegendModel | null;
  palette: LossPalette | null;
  message: string;
}

interface TableState {
  summary: string;
  points: GraphPoint[];
  scopeLabel?: string;
  scopePrefix?: string;
  note?: string;
}

function emptyTier(key: string, description: string, rangeSeconds: number): TierResult {
  return {
    key,
    description,
    rangeSeconds,
    payload: null,
    rows: null,
    upper: null,
    legend: null,
    palette: null,
    message: "",
  };
}

function initialTable(): TableState {
  return { summary: "查看数据表（第一个时间档）", points: [] };
}

interface StackResult {
  description: string;
  rangeSeconds: number;
  data?: GraphResponse;
  rows?: DetailRows;
  error?: unknown;
}

export function TargetPage() {
  const presentation = useMemo(() => readPresentation(), []);
  const appEl = document.getElementById("app");
  const targetId = appEl?.getAttribute("data-target-id") || "";
  const serverSeriesKey = appEl?.getAttribute("data-series-key") || "";
  const [detail, setDetail] = useState<{
    status: "loading" | "ready" | "error";
    data?: TargetDetailResponse;
    error?: string;
  }>({ status: "loading" });
  const [mode, setMode] = useState<ChartMode>("stack");
  const [activeRange, setActiveRange] = useState("");
  const [stackTiers, setStackTiers] = useState<TierResult[]>([]);
  const [quickTier, setQuickTier] = useState<TierResult | null>(null);
  const [navigatorTier, setNavigatorTier] = useState<TierResult | null>(null);
  const [message, setMessage] = useState("");
  const [table, setTable] = useState<TableState>(initialTable);
  const [navigatorError, setNavigatorError] = useState("");
  const seqRef = useRef(0);
  const abortRef = useRef<AbortController | null>(null);

  useEffect(() => {
    const controller = new AbortController();
    fetchTarget(targetId, { signal: controller.signal })
      .then((data) => setDetail({ status: "ready", data }))
      .catch((err) => {
        if (isAbortError(err)) return;
        setDetail({ status: "error", error: errorText(err) });
      });
    return () => controller.abort();
  }, [targetId]);

  useEffect(
    () => () => {
      seqRef.current++;
      abortRef.current?.abort();
    },
    [],
  );

  const target: TargetView | undefined = detail.data?.target;
  const wantedProbe = new URLSearchParams(window.location.search).get("probe") || "";
  const selected = target
    ? target.series.find((sv) => sv.probe_name === wantedProbe) || target.series[0]
    : undefined;
  const ranges: DetailRangeView[] =
    detail.data && detail.data.detail_ranges.length
      ? detail.data.detail_ranges
      : presentation.detail.ranges;
  // The API response is authoritative once it arrives; the shell attribute
  // only lets the first graph requests overlap the target fetch.
  const selectedKey = selected?.series_key || serverSeriesKey || "";

  function beginRequest(): { signal: AbortSignal; seq: number } {
    abortRef.current?.abort();
    const controller = new AbortController();
    abortRef.current = controller;
    const seq = ++seqRef.current;
    return { signal: controller.signal, seq };
  }

  function loadedTier(
    key: string,
    description: string,
    rangeSeconds: number,
    payload: GraphResponse,
    rows: DetailRows,
    upper: number,
  ): TierResult {
    const palette = detailLossPalette(rows, presentation);
    const legend = detailLegendModel(rows, payload, palette, presentation);
    return {
      key,
      description,
      rangeSeconds,
      payload,
      rows,
      upper,
      legend,
      palette,
      message: rows.xs.length ? "" : "该时间档没有数据，或数据已过保留期。",
    };
  }

  async function loadStack() {
    const { signal, seq } = beginRequest();
    setActiveRange("");
    setMode("stack");
    setQuickTier(null);
    setNavigatorTier(null);
    setStackTiers((prev) =>
      prev.length === ranges.length
        ? prev
        : ranges.map((r, i) => emptyTier(`stack-${i}`, r.description, r.range_seconds)),
    );
    setTable((t) => ({ ...t, summary: "查看数据表（第一个时间档）" }));
    if (!ranges.length) return;
    setMessage(`正在加载 ${ranges.length} 个时间档…`);
    const toSec = Math.floor(Date.now() / 1000);
    const toIso = new Date(toSec * 1000).toISOString();
    const results: StackResult[] = await Promise.all(
      ranges.map(async (range) => {
        try {
          const data = await fetchGraph(
            {
              seriesKeys: [selectedKey],
              from: new Date((toSec - range.range_seconds) * 1000).toISOString(),
              to: toIso,
            },
            { signal },
          );
          return {
            description: range.description,
            rangeSeconds: range.range_seconds,
            data,
            rows: buildDetailRows(data),
          };
        } catch (err) {
          return { description: range.description, rangeSeconds: range.range_seconds, error: err };
        }
      }),
    );
    if (seq !== seqRef.current) return;
    const limitIndices: number[] = [];
    const maxMedians: number[] = [];
    results.forEach((res, i) => {
      if (!res.error && res.rows && res.rows.xs.length) {
        limitIndices.push(i);
        maxMedians.push(detailMaxMedian(res.rows));
      }
    });
    const computedUppers = detailUpperLimits(
      maxMedians,
      presentation.detail.unison_tolerance,
      presentation.detail.max_rtt_seconds,
    );
    const uppers: (number | null)[] = results.map(() => null);
    limitIndices.forEach((idx, j) => {
      uppers[idx] = computedUppers[j];
    });
    const tiers: TierResult[] = results.map((res, i) => {
      if (res.error !== undefined || !res.data || !res.rows) {
        return {
          ...emptyTier(`stack-${i}`, res.description, res.rangeSeconds),
          message: `加载失败：${errorText(res.error)}`,
        };
      }
      return loadedTier(
        `stack-${i}`,
        res.description,
        res.rangeSeconds,
        res.data,
        res.rows,
        uppers[i] as number,
      );
    });
    setStackTiers(tiers);
    const loaded = tiers.filter((t) => t.payload).length;
    setMessage(
      loaded
        ? `已加载 ${loaded}/${ranges.length} 个时间档，每档独立取数与纵轴缩放；可框选放大，双击重置。`
        : "所有时间档均加载失败。",
    );
    const firstLabel = ranges[0]?.description || "";
    const first = results[0];
    if (first && !first.error && first.data) {
      setTable({
        summary: "查看数据表（第一个时间档）",
        points: first.data.series?.[0]?.points || [],
        scopeLabel: firstLabel,
      });
    } else if (ranges.length) {
      setTable({
        summary: "查看数据表（第一个时间档）",
        points: [],
        note: firstLabel ? `第一个时间档「${firstLabel}」没有可用数据。` : "没有可用的时间档数据。",
      });
    }
  }

  async function loadQuickRange(range: string, updateURL: boolean) {
    const seconds = RANGES[range];
    if (!seconds) return;
    const title = RANGE_TITLES[range] || RANGE_LABELS[range] || range;
    setActiveRange(range);
    setMode("quick");
    setNavigatorTier(null);
    const placeholder = emptyTier("quick", title, seconds);
    setQuickTier((prev) =>
      prev && prev.payload
        ? {
            ...prev,
            key: "quick",
            description: title,
            message: "",
          }
        : placeholder,
    );
    setTable((t) => ({ ...t, summary: `查看数据表（${RANGE_LABELS[range] || title}）` }));
    if (updateURL) {
      const url = new URL(window.location.href);
      url.searchParams.set("range", range);
      url.searchParams.delete("start");
      url.searchParams.delete("end");
      window.history.replaceState(null, "", url);
    }
    const { signal, seq } = beginRequest();
    setMessage(`正在加载 ${title}…`);
    const toSec = Math.floor(Date.now() / 1000);
    try {
      const data = await fetchGraph(
        {
          seriesKeys: [selectedKey],
          from: new Date((toSec - seconds) * 1000).toISOString(),
          to: new Date(toSec * 1000).toISOString(),
        },
        { signal },
      );
      if (seq !== seqRef.current) return;
      const rows = buildDetailRows(data);
      const upper = detailUpperLimits(
        [detailMaxMedian(rows)],
        presentation.detail.unison_tolerance,
        presentation.detail.max_rtt_seconds,
      )[0];
      setQuickTier(loadedTier("quick", title, seconds, data, rows, upper));
      setTable({
        summary: `查看数据表（${RANGE_LABELS[range] || title}）`,
        points: data.series?.[0]?.points || [],
        scopeLabel: title,
      });
      setMessage(rows.xs.length ? `${title}：可框选放大，双击重置。` : `${title}：该时间范围没有数据。`);
    } catch (err) {
      if (isAbortError(err) || seq !== seqRef.current) return;
      setQuickTier({ ...placeholder, message: `加载失败：${errorText(err)}` });
      setMessage(`${title} 加载失败。`);
    }
  }

  async function loadNavigator(nav: RangeParams) {
    if (!nav.active || nav.start == null || nav.end == null) return;
    const span = Math.max(1, nav.end - nav.start);
    setActiveRange("");
    setMode("navigator");
    setQuickTier(null);
    const placeholder = emptyTier("navigator", "Navigator Graph", span);
    setNavigatorTier(placeholder);
    const label = `${formatTimeInput(nav.start)} — ${formatTimeInput(nav.end)}`;
    setTable((t) => ({ ...t, summary: "查看数据表（当前 Navigator Graph）" }));
    const { signal, seq } = beginRequest();
    setMessage(`正在加载 Navigator Graph（${label}）…`);
    try {
      const data = await fetchGraph(
        {
          seriesKeys: [selectedKey],
          from: new Date(nav.start * 1000).toISOString(),
          to: new Date(nav.end * 1000).toISOString(),
        },
        { signal },
      );
      if (seq !== seqRef.current) return;
      const rows = buildDetailRows(data);
      setNavigatorTier(
        loadedTier("navigator", "Navigator Graph", span, data, rows, navigatorUpper(rows)),
      );
      setTable({
        summary: "查看数据表（当前 Navigator Graph）",
        points: data.series?.[0]?.points || [],
        scopeLabel: "Navigator Graph",
        scopePrefix: "数据表对应当前 Navigator Graph；",
      });
      setMessage(`Navigator Graph：${label}，可框选放大，双击重置。`);
    } catch (err) {
      if (isAbortError(err) || seq !== seqRef.current) return;
      setNavigatorTier(null);
      setNavigatorError(`Navigator Graph 加载失败：${errorText(err)}；已显示默认时间档。`);
      void loadStack();
    }
  }

  useEffect(() => {
    if (!selectedKey) return;
    const nav = parseRangeParams(window.location.search);
    setNavigatorError(
      nav.error ? `时间范围无效：${nav.error}。已显示默认时间档。` : "",
    );
    const requestedRange = new URLSearchParams(window.location.search).get("range") || "";
    if (nav.active) {
      void loadNavigator(nav);
    } else if (Object.prototype.hasOwnProperty.call(RANGES, requestedRange)) {
      void loadQuickRange(requestedRange, false);
    } else {
      void loadStack();
    }
    return () => {
      seqRef.current++;
      abortRef.current?.abort();
    };
    // With the server-injected series key the initial graph requests start
    // immediately and overlap the target summary/API fetch; later loads are
    // triggered by the range controls.
  }, [selectedKey]);

  function handleRangeClick(range: string) {
    if (range === activeRange) {
      const url = new URL(window.location.href);
      url.searchParams.delete("range");
      url.searchParams.delete("start");
      url.searchParams.delete("end");
      window.history.replaceState(null, "", url);
      void loadStack();
    } else {
      void loadQuickRange(range, true);
    }
  }

  if (detail.status === "loading") {
    return (
      <>
        <div class="page-head">
          <div>
            <h1>目标详情</h1>
          </div>
        </div>
        <section class="panel">
          <p class="muted">正在加载监控数据…</p>
        </section>
      </>
    );
  }
  if (detail.status === "error" || !target) {
    return (
      <>
        <div class="page-head">
          <div>
            <h1>目标详情</h1>
          </div>
        </div>
        <section class="panel">
          <p class="muted">加载失败：{detail.error || "目标不存在"}</p>
        </section>
      </>
    );
  }
  if (!selected) {
    return (
      <section class="panel">
        <p class="muted">该目标没有可用的探测系列。</p>
      </section>
    );
  }

  const tst = targetStatusInfo(target);
  const sst = seriesStatusInfo(selected);
  const alerts = (detail.data?.alerts || []).filter((a) => a.series_key === selected.series_key);
  const nav = parseRangeParams(window.location.search);
  const params = new URLSearchParams(window.location.search);
  const rawStart = (params.get("start") || "").trim();
  const rawEnd = (params.get("end") || "").trim();
  const startDefault = nav.active ? formatTimeInput(nav.start) : rawStart;
  const endDefault = nav.active ? formatTimeInput(nav.end) : rawEnd;
  const lastSeenAgo =
    selected.has_data && selected.last_scheduled_at
      ? formatAge((Date.now() - Date.parse(selected.last_scheduled_at)) / 1000)
      : "";

  return (
    <>
      <nav class="breadcrumb" aria-label="面包屑">
        <a href="/">监控总览</a>
        <span>/</span>
        <span>{target.group || "未分组"}</span>
      </nav>

      <section class="page-head target-title">
        <div>
          <h1>
            {target.title} <StatusBadge statusClass={tst.statusClass} label={tst.statusLabel} />
          </h1>
          <p class="muted">
            <code>{target.host}</code>
            {target.agent_id ? ` · 执行节点 ${target.agent_id}` : " · 中心节点探测"}
          </p>
        </div>
      </section>

      <nav class="probe-tabs" aria-label="探测类型">
        {(target.series || []).map((sv) => {
          const st = seriesStatusInfo(sv);
          return (
            <a
              key={sv.series_key}
              href={`/target/${encodeURIComponent(target.id)}?probe=${encodeURIComponent(sv.probe_name)}`}
              class={sv.probe_name === selected.probe_name ? "active" : undefined}
            >
              {sv.probe_name} <StatusBadge dot statusClass={st.statusClass} />
            </a>
          );
        })}
      </nav>

      <section class="summary-grid" aria-label="最新测量">
        <div class="metric">
          <span class="metric-label">中位延迟</span>
          <strong>{selected.rtt_median_ms != null ? `${selected.rtt_median_ms.toFixed(2)} ms` : "—"}</strong>
        </div>
        <div class="metric">
          <span class="metric-label">丢包率</span>
          <strong>{selected.loss_pct != null ? `${selected.loss_pct.toFixed(1)}%` : "—"}</strong>
        </div>
        <div class="metric">
          <span class="metric-label">最近采样</span>
          <strong>{selected.last_scheduled_at ? formatUTC(selected.last_scheduled_at) : "从未采集"}</strong>
          {selected.has_data && (
            <small>
              {lastSeenAgo}
              {selected.stale ? " · 数据过期" : ""}
            </small>
          )}
        </div>
        <div class="metric">
          <span class="metric-label">状态 / 样本</span>
          <strong>{sst.statusLabel}</strong>
          {selected.has_data && (
            <small>
              {selected.received ?? 0}/{selected.sent ?? 0} 成功
              {selected.error ? ` · ${selected.error}` : ""}
            </small>
          )}
        </div>
      </section>

      <section class="panel chart-panel" id="chart-panel" data-series-key={selected.series_key} data-probe={selected.probe_name}>
        <div class="chart-toolbar">
          <div>
            <h2>{selected.probe_name} 延迟详情</h2>
            <p class="muted">
              按原版 SmokePing detail 图绘制：多层烟雾灰带、按每轮丢包个数着色的中位带、固定 Seconds 纵轴；每个时间档独立取数与缩放，可框选放大，双击重置。右侧按钮可快速切换 3 小时 / 6 小时 / 24 小时 / 1 周 / 30 天单张曲线，再点当前按钮回到配置档位。
              <a href={`/compare?series_key=${encodeURIComponent(selected.series_key)}`}>加入多主机对比</a>
            </p>
          </div>
          <TimeRangeBar
            id="detail-range-buttons"
            ariaLabel="快速时间范围"
            ranges={QUICK_BUTTONS}
            active={activeRange}
            onSelect={handleRangeClick}
          />
        </div>
        <div id="chart-message" class="chart-message" role="status" aria-live="polite">
          {message}
        </div>
        <NavigatorForm
          action={`/target/${encodeURIComponent(target.id)}`}
          hiddenFields={[{ name: "probe", value: selected.probe_name }]}
          startDefault={startDefault}
          endDefault={endDefault}
          error={navigatorError}
          forceOpen={nav.active || !!nav.error}
        />
        <DetailChart
          id="detail-quick"
          className="range-quick"
          hidden={mode !== "quick"}
          description={quickTier?.description ?? ""}
          rangeSeconds={quickTier?.rangeSeconds ?? 0}
          payload={quickTier?.payload ?? null}
          rows={quickTier?.rows ?? null}
          upper={quickTier?.upper ?? null}
          legend={quickTier?.legend ?? null}
          message={quickTier?.message ?? ""}
          presentation={presentation}
          palette={quickTier?.palette ?? null}
        />
        <DetailChart
          id="detail-navigator"
          className="navigator-range"
          hidden={mode !== "navigator"}
          description="Navigator Graph"
          rangeSeconds={navigatorTier?.rangeSeconds ?? 0}
          payload={navigatorTier?.payload ?? null}
          rows={navigatorTier?.rows ?? null}
          upper={navigatorTier?.upper ?? null}
          legend={navigatorTier?.legend ?? null}
          message={navigatorTier?.message ?? ""}
          presentation={presentation}
          palette={navigatorTier?.palette ?? null}
        />
        <div id="detail-ranges" class="detail-ranges" hidden={mode !== "stack"}>
          {mode === "stack" &&
            stackTiers.map((tier) => (
              <DetailChart
                key={tier.key}
                description={tier.description}
                rangeSeconds={tier.rangeSeconds}
                payload={tier.payload}
                rows={tier.rows}
                upper={tier.upper}
                legend={tier.legend}
                message={tier.message}
                presentation={presentation}
                palette={tier.palette}
              />
            ))}
        </div>
        <DataTable
          points={table.points}
          summary={table.summary}
          scopeLabel={table.scopeLabel}
          scopePrefix={table.scopePrefix}
          note={table.note}
        />
      </section>

      <section class="panel">
        <h2>当前告警</h2>
        {alerts.length ? (
          <div class="table-scroll">
            <table class="data-table">
              <thead>
                <tr>
                  <th>规则</th>
                  <th>状态</th>
                  <th>失败/恢复计数</th>
                  <th>最近值</th>
                  <th>更新时间</th>
                </tr>
              </thead>
              <tbody>
                {alerts.map((a, i) => (
                  <tr key={`${a.rule}-${a.series_key}-${i}`}>
                    <td>{a.rule}</td>
                    <td>
                      <StatusBadge
                        statusClass={a.state}
                        label={a.state === "firing" ? "告警中" : "正常"}
                      />
                    </td>
                    <td>
                      {a.fail_count} / {a.ok_count}
                    </td>
                    <td>
                      {Object.entries(a.values || {}).map(([k, v]) => `${k}=${v.toFixed(2)} `)}
                    </td>
                    <td>{formatUTC(a.updated_at)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : (
          <p class="muted">该探测系列当前没有告警记录。</p>
        )}
      </section>
    </>
  );
}
