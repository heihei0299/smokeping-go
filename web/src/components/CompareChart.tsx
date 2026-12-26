import { useEffect, useMemo, useRef, useState } from "preact/hooks";
import type { GraphResponse, PresentationConfig } from "../api/types";
import type { OverlayChartHandle } from "../charts/createChart";
import { useChartLoad } from "../charts/loader";
import { observeResize } from "../charts/runtime";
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

function compareOptions(
  data: GraphResponse,
  presentation: PresentationConfig,
  rangeSeconds: number,
) {
  return {
    width: presentation.detail.width,
    height: presentation.detail.height,
    rangeSeconds,
    colors: presentation.multihost.colors,
    from: data.from,
    to: data.to,
    interactive: true,
    logarithmic: presentation.detail.logarithmic,
    maxRTT: presentation.detail.max_rtt_seconds,
  };
}

// CompareChart renders the multihost overlay: legend, interactive uPlot
// canvas and footer. A changed selection recreates the plot; a response for
// the same selection updates data and zoom bounds in place.
export function CompareChart(props: CompareChartProps) {
  const chartRef = useRef<HTMLDivElement>(null);
  const handleRef = useRef<OverlayChartHandle | null>(null);
  const appliedRef = useRef<{
    data: GraphResponse;
    series: GraphResponse["series"];
    presentation: PresentationConfig;
    rangeSeconds: number;
  } | null>(null);
  const { data, presentation, rangeSeconds, onRenderError } = props;
  const onRenderErrorRef = useRef(onRenderError);
  onRenderErrorRef.current = onRenderError;
  const series = useMemo(() => data?.series || [], [data]);
  const seriesKeys = series.map((s) => s.series_key).join("\0");
  const hasData = !!data && series.length > 0;
  const [localError, setLocalError] = useState<string | null>(null);
  const [rebuild, setRebuild] = useState(0);
  const { module: chartModule, error: chartError } = useChartLoad();

  useEffect(() => {
    if (!chartError) return;
    const text = "对比图渲染失败。";
    setLocalError(text);
    onRenderErrorRef.current?.(text);
  }, [chartError]);

  useEffect(() => {
    const chartEl = chartRef.current;
    if (!chartEl) return;
    if (!hasData) {
      setLocalError(null);
      onRenderErrorRef.current?.(null);
      handleRef.current?.destroy();
      handleRef.current = null;
      appliedRef.current = null;
      chartEl.replaceChildren();
      return;
    }
    chartEl.replaceChildren();
    if (!chartModule) return;
    try {
      const dataNow = data as GraphResponse;
      const seriesNow = series;
      const handle = chartModule.createOverlayChart(
        chartEl,
        seriesNow,
        compareOptions(dataNow, presentation, rangeSeconds),
      );
      handleRef.current = handle;
      appliedRef.current = { data: dataNow, series: seriesNow, presentation, rangeSeconds };
      setLocalError(null);
      onRenderErrorRef.current?.(null);
      const onDoubleClick = () => handle.resetZoom();
      chartEl.addEventListener("dblclick", onDoubleClick);
      const unobserve = observeResize(chartEl, () => {
        handle.setWidth(fitChartWidth(presentation.detail.width, chartEl));
      });
      return () => {
        unobserve();
        chartEl.removeEventListener("dblclick", onDoubleClick);
        handle.destroy();
        if (handleRef.current === handle) {
          handleRef.current = null;
          appliedRef.current = null;
        }
        chartEl.replaceChildren();
      };
    } catch {
      chartEl.replaceChildren();
      const text = "对比图渲染失败。";
      setLocalError(text);
      onRenderErrorRef.current?.(text);
      return;
    }
    // Same-selection responses are handled by the update effect below.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [hasData, seriesKeys, presentation, rebuild, chartModule]);

  useEffect(() => {
    const chartEl = chartRef.current;
    const handle = handleRef.current;
    if (!chartEl || !handle || !data || !series.length || !chartModule) return;
    const applied = appliedRef.current;
    if (
      applied &&
      applied.data === data &&
      applied.series === series &&
      applied.presentation === presentation &&
      applied.rangeSeconds === rangeSeconds
    ) {
      return;
    }
    try {
      setLocalError(null);
      onRenderErrorRef.current?.(null);
      if (
        !chartModule.updateOverlayChart(
          handle,
          series,
          compareOptions(data, presentation, rangeSeconds),
        )
      ) {
        setRebuild((n) => n + 1);
        return;
      }
      appliedRef.current = { data, series, presentation, rangeSeconds };
    } catch {
      chartEl.replaceChildren();
      const text = "对比图渲染失败。";
      setLocalError(text);
      onRenderErrorRef.current?.(text);
      setRebuild((n) => n + 1);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [data, series, presentation, rangeSeconds, chartModule]);

  const items = useMemo(
    () =>
      series.map((s, i) => ({
        label: seriesLabel(s),
        color: presentation.multihost.colors[i % presentation.multihost.colors.length],
        stats: overlayLegendStats(s.stats, "multihost"),
      })),
    [series, presentation],
  );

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
