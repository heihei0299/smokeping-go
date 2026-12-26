import { useEffect, useRef, useState } from "preact/hooks";
import type { GraphResponse, PresentationConfig } from "../api/types";
import { createOverlayChart, observeResize, type OverlayChartHandle } from "../charts/createChart";
import { fitChartWidth, seriesLabel } from "../lib/detail";
import { overlayLegendStats } from "../lib/overlay";
import { ChartLegend } from "./ChartLegend";
import { GraphFooter } from "./GraphFooter";

export interface CompareChartProps {
  data: GraphResponse | null;
  presentation: PresentationConfig;
  rangeSeconds: number;
  onRenderError?: (message: string | null) => void;
}

// CompareChart renders the multihost overlay: legend, interactive uPlot
// canvas and footer. The plot is rebuilt whenever a new graph response
// arrives and destroyed on unmount.
export function CompareChart(props: CompareChartProps) {
  const chartRef = useRef<HTMLDivElement>(null);
  const { data, presentation, rangeSeconds, onRenderError } = props;
  const [localError, setLocalError] = useState<string | null>(null);
  const series = data?.series || [];

  useEffect(() => {
    const chartEl = chartRef.current;
    if (!chartEl) return;
    setLocalError(null);
    onRenderError?.(null);
    if (!data || !series.length) {
      chartEl.replaceChildren();
      return;
    }
    chartEl.replaceChildren();
    let handle: OverlayChartHandle;
    try {
      handle = createOverlayChart(chartEl, series, {
        width: presentation.detail.width,
        height: presentation.detail.height,
        rangeSeconds,
        colors: presentation.multihost.colors,
        from: data.from,
        to: data.to,
        interactive: true,
        logarithmic: presentation.detail.logarithmic,
        maxRTT: presentation.detail.max_rtt_seconds,
      });
    } catch {
      chartEl.replaceChildren();
      const text = "对比图渲染失败。";
      setLocalError(text);
      onRenderError?.(text);
      return;
    }
    const onDoubleClick = () => handle.resetZoom();
    chartEl.addEventListener("dblclick", onDoubleClick);
    const unobserve = observeResize(chartEl, () => {
      handle.setWidth(fitChartWidth(presentation.detail.width, chartEl));
    });
    return () => {
      unobserve();
      chartEl.removeEventListener("dblclick", onDoubleClick);
      handle.destroy();
      chartEl.replaceChildren();
    };
    // series is derived from data; depending on data covers replacement.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [data, presentation, rangeSeconds, onRenderError]);

  const items = series.map((s, i) => ({
    label: seriesLabel(s),
    color: presentation.multihost.colors[i % presentation.multihost.colors.length],
    stats: overlayLegendStats(s.stats, "multihost"),
  }));

  return (
    <>
      <ChartLegend items={items} id="compare-legend" />
      {localError && !onRenderError && (
        <div class="chart-message" role="alert">
          {localError}
        </div>
      )}
      <div id="multihost-chart" class="chart" ref={chartRef} />
      <GraphFooter id="compare-footer" ariaLive="polite" series={series} dateValue={data?.to} />
    </>
  );
}
