import { useEffect, useRef, useState } from "preact/hooks";
import type { GraphSeries, PresentationConfig } from "../api/types";
import { createOverlayChart, observeResize, type OverlayChartHandle } from "../charts/createChart";
import {
  fitChartWidth,
  overviewLabels,
} from "../lib/detail";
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

// MiniGraph renders one target's overview chart. The chart is created only
// when the element comes near the viewport; a shared ResizeObserver resizes
// visible charts on layout changes.
export function MiniGraph(props: MiniGraphProps) {
  const rootRef = useRef<HTMLDivElement>(null);
  const plotRef = useRef<HTMLDivElement>(null);
  const [visible, setVisible] = useState(typeof IntersectionObserver === "undefined");
  const keys = props.seriesKeys.split(",").filter(Boolean);
  const present = keys
    .map((k) => props.byKey.get(k))
    .filter((s): s is GraphSeries => !!s);

  useEffect(() => {
    const el = rootRef.current;
    if (!el || visible || typeof IntersectionObserver === "undefined") return;
    const observer = new IntersectionObserver(
      (entries) => {
        for (const entry of entries) {
          if (!entry.isIntersecting) continue;
          observer.unobserve(entry.target);
          setVisible(true);
        }
      },
      { rootMargin: "300px 0px" },
    );
    observer.observe(el);
    return () => observer.disconnect();
  }, [visible]);

  useEffect(() => {
    const plotEl = plotRef.current;
    if (!visible || props.status !== "ready" || !present.length || !plotEl) return;
    plotEl.replaceChildren();
    const first = present[0];
    const fromSec = parseISO(first._from);
    const toSec = parseISO(first._to);
    const spanSeconds =
      fromSec !== null && toSec !== null && toSec > fromSec
        ? toSec - fromSec
        : props.presentation.overview.range_seconds;
    let handle: OverlayChartHandle;
    try {
      handle = createOverlayChart(plotEl, present, {
        width: props.presentation.overview.width,
        height: props.presentation.overview.height,
        rangeSeconds: spanSeconds,
        colors: props.presentation.multihost.colors,
        from: first._from,
        to: first._to,
        interactive: false,
      });
    } catch {
      plotEl.replaceChildren();
      plotEl.textContent = "趋势图渲染失败。";
      return;
    }
    const unobserve = observeResize(rootRef.current ?? plotEl, () => {
      handle.setWidth(fitChartWidth(props.presentation.overview.width, plotEl));
    });
    return () => {
      unobserve();
      handle.destroy();
      plotEl.replaceChildren();
    };
    // version changes whenever the batched fetch result is replaced.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [visible, props.status, props.version, props.seriesKeys, props.presentation]);

  const labels = overviewLabels(present, present.length > 1);
  const items = present.map((s, i) => ({
    label: labels[i],
    color: props.presentation.multihost.colors[i % props.presentation.multihost.colors.length],
    stats: overlayLegendStats(s.stats, "overview"),
  }));

  return (
    <div
      class="mini-graph"
      data-series-keys={props.seriesKeys}
      aria-label={props.ariaLabel}
      ref={rootRef}
    >
      {props.status === "error" ? (
        <span>{`趋势图加载失败：${props.error || "未知错误"}`}</span>
      ) : props.status === "ready" && present.length ? (
        visible ? (
          <>
            <div class="mini-plot" ref={plotRef} />
            <ChartLegend items={items} />
            <GraphFooter series={present} dateValue={present[0]._to} />
          </>
        ) : null
      ) : props.status === "ready" ? (
        <span>暂无数据</span>
      ) : null}
    </div>
  );
}
