import { useEffect, useMemo, useRef, useState } from "preact/hooks";
import type { GraphSeries, PresentationConfig } from "../api/types";
import type { OverlayChartHandle } from "../charts/createChart";
import { useChartLoad } from "../charts/loader";
import { observeResize, observeVisible } from "../charts/runtime";
import { fitChartWidth, overviewLabels } from "../lib/detail";
import { parseISO } from "../lib/time";
import { overlayLegendStats } from "../lib/overlay";
import { ChartLegend } from "./ChartLegend";
import { GraphFooter } from "./GraphFooter";

export interface MiniGraphProps {
  seriesKeys: string;
  ariaLabel: string;
  byKey: Map<string, GraphSeries>;
  status: "idle" | "loading" | "ready" | "error";
  version: number;
  error?: string;
  presentation: PresentationConfig;
}

function miniOptions(present: GraphSeries[], presentation: PresentationConfig) {
  const first = present[0];
  const fromSec = parseISO(first._from);
  const toSec = parseISO(first._to);
  const spanSeconds =
    fromSec !== null && toSec !== null && toSec > fromSec
      ? toSec - fromSec
      : presentation.overview.range_seconds;
  return {
    width: presentation.overview.width,
    height: presentation.overview.height,
    rangeSeconds: spanSeconds,
    colors: presentation.multihost.colors,
    from: first._from,
    to: first._to,
    interactive: false,
  };
}

function sameSeries(a: GraphSeries[], b: GraphSeries[]): boolean {
  return a.length === b.length && a.every((s, i) => s === b[i]);
}

// MiniGraph renders one target's overview chart. The chart is created only
// when the element comes near the viewport; a shared IntersectionObserver
// tracks visibility and a shared ResizeObserver resizes visible charts on
// layout changes. Data updates reuse the same uPlot instance.
export function MiniGraph(props: MiniGraphProps) {
  const rootRef = useRef<HTMLDivElement>(null);
  const plotRef = useRef<HTMLDivElement>(null);
  const handleRef = useRef<OverlayChartHandle | null>(null);
  const appliedRef = useRef<{ present: GraphSeries[]; presentation: PresentationConfig } | null>(
    null,
  );
  const [visible, setVisible] = useState(typeof IntersectionObserver === "undefined");
  const [rebuild, setRebuild] = useState(0);
  const { module: chartModule, error: chartError } = useChartLoad();
  const keys = useMemo(() => props.seriesKeys.split(",").filter(Boolean), [props.seriesKeys]);
  const present = useMemo(
    () =>
      keys
        .map((k) => props.byKey.get(k))
        .filter((s): s is GraphSeries => !!s),
    [keys, props.byKey],
  );

  useEffect(() => {
    const el = rootRef.current;
    if (!el || visible) return;
    return observeVisible(el, () => setVisible(true));
  }, [visible]);

  const canShow = visible && props.status !== "error" && present.length > 0;

  useEffect(() => {
    const plotEl = plotRef.current;
    if (!plotEl) return;
    if (!canShow) {
      handleRef.current?.destroy();
      handleRef.current = null;
      appliedRef.current = null;
      plotEl.replaceChildren();
      return;
    }
    if (!chartModule) return;
    try {
      const handle = chartModule.createOverlayChart(
        plotEl,
        present,
        miniOptions(present, props.presentation),
      );
      handleRef.current = handle;
      appliedRef.current = { present, presentation: props.presentation };
      const unobserve = observeResize(plotEl, () => {
        handle.setWidth(fitChartWidth(props.presentation.overview.width, plotEl));
      });
      return () => {
        unobserve();
        handle.destroy();
        if (handleRef.current === handle) {
          handleRef.current = null;
          appliedRef.current = null;
        }
        plotEl.replaceChildren();
      };
    } catch {
      plotEl.replaceChildren();
      plotEl.textContent = "趋势图渲染失败。";
      return;
    }
    // The data effect below updates an existing handle in place; only a
    // structural change or a failed update rebuilds the chart.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [canShow, props.seriesKeys, props.presentation, rebuild, chartModule]);

  useEffect(() => {
    const handle = handleRef.current;
    if (!visible || props.status === "error" || !present.length || !handle || !chartModule) return;
    const applied = appliedRef.current;
    if (
      applied &&
      sameSeries(applied.present, present) &&
      applied.presentation === props.presentation
    ) {
      return;
    }
    try {
      if (!chartModule.updateOverlayChart(handle, present, miniOptions(present, props.presentation))) {
        setRebuild((n) => n + 1);
        return;
      }
      appliedRef.current = { present, presentation: props.presentation };
    } catch {
      setRebuild((n) => n + 1);
    }
    // version changes only for targets touched by an arriving overview batch.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [visible, props.version, props.status, props.seriesKeys, props.presentation, chartModule]);

  const items = useMemo(() => {
    const labels = overviewLabels(present, present.length > 1);
    return present.map((s, i) => ({
      label: labels[i],
      color: props.presentation.multihost.colors[i % props.presentation.multihost.colors.length],
      stats: overlayLegendStats(s.stats, "overview"),
    }));
  }, [present, props.presentation]);

  return (
    <div
      class="mini-graph"
      data-series-keys={props.seriesKeys}
      aria-label={props.ariaLabel}
      ref={rootRef}
    >
      {props.status === "error" ? (
        <span>{`趋势图加载失败：${props.error || "未知错误"}`}</span>
      ) : chartError ? (
        <span>趋势图渲染失败。</span>
      ) : canShow ? (
        <>
          <div class="mini-plot" ref={plotRef} />
          <ChartLegend items={items} />
          <GraphFooter series={present} dateValue={present[0]._to} />
        </>
      ) : props.status === "ready" && !present.length ? (
        <span>暂无数据</span>
      ) : null}
    </div>
  );
}
