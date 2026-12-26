import { useEffect, useMemo, useRef, useState } from "preact/hooks";
import {
  errorText,
  fetchGraph,
  fetchNotifications,
  fetchTargets,
  isAbortError,
  mergeGraphSeries,
} from "../api/client";
import type { GraphSeries, NotificationRecord, TargetView } from "../api/types";
import { MiniGraph } from "../components/MiniGraph";
import { EmptyPanel, StatusBadge } from "../components/StatusBadge";
import { TimeRangeBar, type RangeButton } from "../components/TimeRangeBar";
import { fmtMs } from "../lib/format";
import { readPresentation } from "../lib/presentation";
import {
  formatUTC,
  notificationStatusInfo,
  seriesStatusInfo,
  targetStatusInfo,
} from "../lib/status";
import { parseRangeParams, RANGE_LABELS, RANGES } from "../lib/time";

const OVERVIEW_BUTTONS: RangeButton[] = ["3h", "6h", "24h", "1w", "30d"].map((range) => ({
  range,
  label: RANGE_LABELS[range],
}));

function initialRange(): string {
  const raw = new URLSearchParams(window.location.search).get("range") || "";
  return Object.prototype.hasOwnProperty.call(RANGES, raw) ? raw : "";
}

function buildGroups(targets: TargetView[]): { name: string; targets: TargetView[] }[] {
  const map = new Map<string, TargetView[]>();
  for (const t of targets) {
    const key = t.group || "";
    const list = map.get(key);
    if (list) list.push(t);
    else map.set(key, [t]);
  }
  return Array.from(map.keys())
    .sort()
    .map((name) => ({ name, targets: map.get(name) as TargetView[] }));
}

interface MiniState {
  status: "idle" | "loading" | "ready" | "error";
  byKey: Map<string, GraphSeries>;
  versions: Map<string, number>;
  error?: string;
  version: number;
}

export function OverviewPage() {
  const presentation = useMemo(() => readPresentation(), []);
  const [targetState, setTargetState] = useState<{
    status: "loading" | "ready" | "error";
    targets: TargetView[];
    error?: string;
  }>({ status: "loading", targets: [] });
  const [notifState, setNotifState] = useState<{
    status: "loading" | "ready" | "error";
    list: NotificationRecord[];
    error?: string;
  }>({ status: "loading", list: [] });
  const [activeRange, setActiveRange] = useState(initialRange);
  const [reloadNonce, setReloadNonce] = useState(0);
  const [mini, setMini] = useState<MiniState>({
    status: "idle",
    byKey: new Map(),
    versions: new Map(),
    version: 0,
  });
  const miniSeq = useRef(0);
  const miniVersion = useRef(0);

  useEffect(() => {
    const controller = new AbortController();
    fetchTargets({ signal: controller.signal })
      .then((res) => setTargetState({ status: "ready", targets: res.targets || [] }))
      .catch((err) => {
        if (isAbortError(err)) return;
        setTargetState({ status: "error", targets: [], error: errorText(err) });
      });
    fetchNotifications({ signal: controller.signal })
      .then((res) => setNotifState({ status: "ready", list: res.notifications || [] }))
      .catch((err) => {
        if (isAbortError(err)) return;
        setNotifState({ status: "error", list: [], error: errorText(err) });
      });
    return () => controller.abort();
  }, []);

  const groups = useMemo(() => buildGroups(targetState.targets), [targetState.targets]);

  useEffect(() => {
    if (targetState.status !== "ready") return;
    const keys: string[] = [];
    const seen = new Set<string>();
    // Keep the legacy request order: groups sorted by name, then targets in
    // configuration order. It does not change the mini graphs, but keeps the
    // batched graph API request identical to the pre-rewrite page.
    for (const group of groups) {
      for (const t of group.targets) {
        for (const sv of t.series || []) {
          if (seen.has(sv.series_key)) continue;
          seen.add(sv.series_key);
          keys.push(sv.series_key);
        }
      }
    }
    const seq = ++miniSeq.current;
    const controller = new AbortController();
    // Keep the previous charts mounted (and visible) while the new range
    // loads, so switching ranges updates charts instead of blanking them.
    setMini((prev) => ({ ...prev, status: "loading", error: undefined }));
    if (!keys.length) {
      setMini({
        status: "ready",
        byKey: new Map(),
        versions: new Map(),
        version: seq,
      });
      return () => controller.abort();
    }
    const chunks: string[][] = [];
    // Keep the 40-target view at the original 24-series batch so the first
    // batch arrives sooner, but use larger batches for very large target sets.
    const batchSize = keys.length > 240 ? 48 : 24;
    for (let i = 0; i < keys.length; i += batchSize) {
      chunks.push(keys.slice(i, i + batchSize));
    }
    const nav = parseRangeParams(window.location.search);
    const nowSec = Math.floor(Date.now() / 1000);
    const toSec = nav.active ? (nav.end as number) : nowSec;
    const spanSeconds = activeRange ? RANGES[activeRange] : presentation.overview.range_seconds;
    const fromSec = nav.active ? (nav.start as number) : toSec - spanSeconds;
    const query = {
      from: new Date(fromSec * 1000).toISOString(),
      to: new Date(toSec * 1000).toISOString(),
      uptime: false,
      smoke: false,
      fields: "overlay" as const,
    };
    const failChunk = (err: unknown) => {
      if (isAbortError(err) || seq !== miniSeq.current) return;
      setMini((prev) => {
        if (seq !== miniSeq.current) return prev;
        if (prev.byKey.size) return { ...prev, status: "ready", error: undefined };
        return {
          status: "error",
          byKey: new Map(),
          versions: new Map(),
          error: errorText(err),
          version: seq,
        };
      });
    };
    for (const chunk of chunks) {
      void fetchGraph({ seriesKeys: chunk, ...query }, { signal: controller.signal })
        .then((data) => {
        if (seq !== miniSeq.current) return;
          const fetched = mergeGraphSeries([data]);
          const chunkVersion = ++miniVersion.current;
          setMini((prev) => {
            if (seq !== miniSeq.current) return prev;
            const byKey = new Map(prev.byKey);
            const versions = new Map(prev.versions);
            for (const [key, series] of fetched) byKey.set(key, series);
            for (const key of chunk) versions.set(key, chunkVersion);
            return { status: "ready", byKey, versions, version: chunkVersion };
          });
        })
        .catch(failChunk);
    }
    return () => controller.abort();
  }, [targetState.status, groups, activeRange, presentation, reloadNonce]);

  function selectRange(range: string) {
    const url = new URL(window.location.href);
    url.searchParams.set("range", range);
    url.searchParams.delete("start");
    url.searchParams.delete("end");
    window.history.replaceState(null, "", url);
    setActiveRange(range);
    setReloadNonce((n) => n + 1);
  }

  return (
    <>
      <div class="page-head">
        <div>
          <h1>网络质量监控</h1>
          <p class="muted">ICMP、TCP 与 UDP 的延迟、抖动和丢包。</p>
        </div>
      </div>

      {targetState.status === "loading" && (
        <section class="panel">
          <p class="muted">正在加载监控数据…</p>
        </section>
      )}
      {targetState.status === "error" && (
        <section class="panel">
          <p class="muted">读取监控数据失败：{targetState.error || "未知错误"}</p>
        </section>
      )}

      {targetState.status === "ready" && groups.length > 0 && (
        <div class="overview-range">
          <span class="muted">折线图时间范围</span>
          <TimeRangeBar
            id="overview-range-buttons"
            ariaLabel="折线图时间范围"
            ranges={OVERVIEW_BUTTONS}
            active={activeRange}
            onSelect={selectRange}
          />
        </div>
      )}

      {targetState.status === "ready" && groups.length === 0 && (
        <EmptyPanel>
          <h2>还没有配置目标</h2>
          <p>添加目标并重新加载配置后，探测结果会显示在这里。</p>
        </EmptyPanel>
      )}

      {targetState.status === "ready" &&
        groups.map((group) => (
          <section class="group" aria-labelledby={`group-${group.name}`} key={group.name}>
            <h2 id={`group-${group.name}`}>{group.name || "未分组"}</h2>
            <div class="target-grid">
              {group.targets.map((t) => {
                const tst = targetStatusInfo(t);
                const seriesKeys = (t.series || []).map((sv) => sv.series_key).join(",");
                const version = (t.series || []).reduce(
                  (max, sv) => Math.max(max, mini.versions.get(sv.series_key) || 0),
                  0,
                );
                return (
                  <article class={`target-card status-${tst.statusClass}`} key={t.id}>
                    <header class="target-head">
                      <div>
                        <h3>
                          <a href={`/target/${encodeURIComponent(t.id)}`}>{t.title}</a>
                        </h3>
                        <p class="target-host">
                          {t.host}
                          {t.agent_id && (
                            <>
                              {" "}
                              <span class="badge">agent: {t.agent_id}</span>
                            </>
                          )}
                        </p>
                      </div>
                      <StatusBadge statusClass={tst.statusClass} label={tst.statusLabel} />
                    </header>
                    <ul class="probe-list">
                      {(t.series || []).map((sv) => {
                        const st = seriesStatusInfo(sv);
                        return (
                          <li class={`probe-row status-${st.statusClass}`} key={sv.series_key}>
                            <span class="probe-name">
                              {sv.probe_name}{" "}
                              <small>
                                {sv.probe_type}
                                {sv.port ? `:${sv.port}` : ""}
                                {sv.mode ? ` · ${sv.mode}` : ""}
                              </small>
                            </span>
                            <span class="probe-rtt">
                              {sv.rtt_median_ms != null ? fmtMs(sv.rtt_median_ms) : "—"}
                            </span>
                            <span class="probe-loss">
                              丢包 {sv.loss_pct != null ? `${sv.loss_pct.toFixed(1)}%` : "—"}
                            </span>
                            <StatusBadge
                              statusClass={st.statusClass}
                              label={st.statusLabel}
                              title={st.statusLabel}
                            />
                          </li>
                        );
                      })}
                    </ul>
                    {seriesKeys && (
                      <MiniGraph
                        seriesKeys={seriesKeys}
                        ariaLabel={`${t.title} 中位 RTT 与标准差`}
                        byKey={mini.byKey}
                        status={mini.status}
                        version={version}
                        error={mini.error}
                        presentation={presentation}
                      />
                    )}
                    {t.stale && <p class="stale-note">部分数据超过新鲜度窗口。</p>}
                  </article>
                );
              })}
            </div>
          </section>
        ))}

      {notifState.status === "error" && (
        <section class="panel">
          <p class="muted">读取通知状态失败：{notifState.error || "未知错误"}</p>
        </section>
      )}
      {notifState.status === "ready" && notifState.list.length > 0 && (
        <section class="panel">
          <h2>最近通知投递</h2>
          <div class="table-scroll">
            <table class="data-table">
              <thead>
                <tr>
                  <th>时间</th>
                  <th>通知器</th>
                  <th>事件</th>
                  <th>状态</th>
                  <th>尝试</th>
                  <th>最近错误</th>
                </tr>
              </thead>
              <tbody>
                {notifState.list.map((n) => {
                  const st = notificationStatusInfo(n);
                  return (
                    <tr key={n.id}>
                      <td>{formatUTC(n.created_at)}</td>
                      <td>{n.notifier}</td>
                      <td>{n.event}</td>
                      <td>
                        <StatusBadge statusClass={st.statusClass} label={st.statusLabel} />
                      </td>
                      <td>{n.attempts}</td>
                      <td>{n.last_error ? <code>{n.last_error}</code> : "—"}</td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        </section>
      )}
    </>
  );
}
