import { useEffect, useRef } from "preact/hooks";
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
}

// CompareChart renders the multihost overlay: legend, interactive uPlot
// canvas and footer. The plot is rebuilt whenever a new graph response
// arrives and destroyed on unmount.
export function CompareChart(props: CompareChartProps) {
  const chartRef = useRef<HTMLDivElement>(null);
  const { data, presentation, rangeSeconds } = props;
  const series = data?.series || [];

  useEffect(() => {
    const chartEl = chartRef.current;
    if (!chartEl || !data || !series.length) return;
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
      chartEl.textContent = "对比图渲染失败。";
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
  }, [data, presentation, rangeSeconds]);

  const items = series.map((s, i) => ({
    label: seriesLabel(s),
    color: presentation.multihost.colors[i % presentation.multihost.colors.length],
    stats: overlayLegendStats(s.stats, "multihost"),
  }));

  return (
    <>
      <ChartLegend items={items} id="compare-legend" />
      <div id="multihost-chart" class="chart" ref={chartRef} />
      <GraphFooter series={series} dateValue={data?.to} />
    </>
  );
}
