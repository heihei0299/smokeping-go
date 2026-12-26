import { useEffect, useRef, useState } from "preact/hooks";
import type { GraphResponse, PresentationConfig } from "../api/types";
import type { DetailChartHandle } from "../charts/createChart";
import { useChartLoad } from "../charts/loader";
import { observeResize } from "../charts/runtime";
import { detailSource, fitChartWidth, type DetailLegendModel, type DetailRows } from "../lib/detail";
import type { LossPalette } from "../lib/colors";
import { DetailLegend } from "./DetailLegend";

export interface DetailChartProps {
  id?: string;
  className?: string;
  hidden?: boolean;
  description: string;
  rangeSeconds: number;
  payload: GraphResponse | null;
  rows: DetailRows | null;
  upper: number | null;
  legend: DetailLegendModel | null;
  message: string;
  presentation: PresentationConfig;
  palette?: LossPalette | null;
}

// DetailChart owns one uPlot instance and its custom drawing layers. A
// structural change creates or destroys the instance; data updates reuse it
// in place and survive loading placeholders.
export function DetailChart(props: DetailChartProps) {
  const plotRef = useRef<HTMLDivElement>(null);
  const handleRef = useRef<DetailChartHandle | null>(null);
  const appliedRef = useRef<{
    payload: GraphResponse;
    rows: DetailRows;
    upper: number;
    rangeSeconds: number;
    presentation: PresentationConfig;
    palette: LossPalette | null | undefined;
  } | null>(null);
  const [renderError, setRenderError] = useState<string | null>(null);
  const [rebuild, setRebuild] = useState(0);
  const { module: chartModule, error: chartError } = useChartLoad();
  const { payload, rows, upper, rangeSeconds, presentation, palette } = props;
  const chartable = !!payload && !!rows && upper != null && rows.xs.length > 0;

  useEffect(() => {
    const plotEl = plotRef.current;
    if (!plotEl) return;
    if (!chartable) {
      setRenderError(null);
      handleRef.current?.destroy();
      handleRef.current = null;
      appliedRef.current = null;
      plotEl.replaceChildren();
      return;
    }
    if (!chartModule) return;
    try {
      const handle = chartModule.createDetailChart(
        plotEl,
        payload as GraphResponse,
        rows as DetailRows,
        upper as number,
        rangeSeconds,
        presentation,
        palette,
      );
      handleRef.current = handle;
      appliedRef.current = { payload, rows, upper, rangeSeconds, presentation, palette } as {
        payload: GraphResponse;
        rows: DetailRows;
        upper: number;
        rangeSeconds: number;
        presentation: PresentationConfig;
        palette: LossPalette | null | undefined;
      };
      setRenderError(null);
      const onDoubleClick = () => handle.resetZoom();
      plotEl.addEventListener("dblclick", onDoubleClick);
      const unobserve = observeResize(plotEl, () => {
        handle.setWidth(fitChartWidth(presentation.detail.width, plotEl));
      });
      return () => {
        unobserve();
        plotEl.removeEventListener("dblclick", onDoubleClick);
        handle.destroy();
        if (handleRef.current === handle) {
          handleRef.current = null;
          appliedRef.current = null;
        }
        plotEl.replaceChildren();
      };
    } catch (err) {
      plotEl.replaceChildren();
      setRenderError(err instanceof Error ? err.message : String(err));
      return;
    }
    // Data changes are handled by the update effect below.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [chartable, presentation, rebuild, chartModule]);

  useEffect(() => {
    const handle = handleRef.current;
    if (!chartable || !handle || !chartModule) return;
    const applied = appliedRef.current;
    if (
      applied &&
      applied.payload === payload &&
      applied.rows === rows &&
      applied.upper === upper &&
      applied.rangeSeconds === rangeSeconds &&
      applied.presentation === presentation &&
      applied.palette === palette
    ) {
      return;
    }
    try {
      const updated = chartModule.updateDetailChart(
        handle,
        payload as GraphResponse,
        rows as DetailRows,
        upper as number,
        rangeSeconds,
        presentation,
        palette,
      );
      if (!updated) {
        setRebuild((n) => n + 1);
        return;
      }
      appliedRef.current = {
        payload: payload as GraphResponse,
        rows: rows as DetailRows,
        upper: upper as number,
        rangeSeconds,
        presentation,
        palette,
      };
      setRenderError(null);
    } catch (err) {
      setRenderError(err instanceof Error ? err.message : String(err));
      setRebuild((n) => n + 1);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [payload, rows, upper, rangeSeconds, presentation, palette, chartable, chartModule]);

  const source = rows ? detailSource(rows.meta) : "";
  const title = source ? (props.description ? `${props.description} from ${source}` : source) : props.description;
  const message = chartError
    ? "渲染失败：图表模块加载失败。"
    : renderError
      ? `渲染失败：${renderError}`
      : props.message;

  return (
    <article
      class={`detail-range${props.className ? ` ${props.className}` : ""}`}
      id={props.id}
      data-range-seconds={props.rangeSeconds}
      data-description={props.description}
      hidden={props.hidden}
    >
      <h3 class="detail-title">{title}</h3>
      <div class="detail-message" role="status" aria-live="polite">
        {message}
      </div>
      <div class="detail-plot" ref={plotRef} />
      <DetailLegend model={props.legend} />
    </article>
  );
}
