import { useEffect, useRef, useState } from "preact/hooks";
import type { GraphResponse, PresentationConfig } from "../api/types";
import { createDetailChart, observeResize, type DetailChartHandle } from "../charts/createChart";
import { detailSource, fitChartWidth, type DetailLegendModel, type DetailRows } from "../lib/detail";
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
}

// DetailChart owns one uPlot instance and its custom drawing layers. It
// recreates the chart when new result data arrives, and destroys the plot
// plus every observer on unmount or before a rebuild.
export function DetailChart(props: DetailChartProps) {
  const plotRef = useRef<HTMLDivElement>(null);
  const [renderError, setRenderError] = useState<string | null>(null);
  const { payload, rows, upper, rangeSeconds, presentation } = props;

  useEffect(() => {
    setRenderError(null);
    const plotEl = plotRef.current;
    if (!plotEl) return;
    plotEl.replaceChildren();
    if (!payload || !rows || upper == null || !rows.xs.length) return;
    let handle: DetailChartHandle;
    try {
      handle = createDetailChart(plotEl, payload, rows, upper, rangeSeconds, presentation);
    } catch (err) {
      plotEl.replaceChildren();
      setRenderError(err instanceof Error ? err.message : String(err));
      return;
    }
    const onDoubleClick = () => handle.resetZoom();
    plotEl.addEventListener("dblclick", onDoubleClick);
    const unobserve = observeResize(plotEl, () => {
      handle.setWidth(fitChartWidth(presentation.detail.width, plotEl));
    });
    return () => {
      unobserve();
      plotEl.removeEventListener("dblclick", onDoubleClick);
      handle.destroy();
      plotEl.replaceChildren();
    };
  }, [payload, rows, upper, rangeSeconds, presentation]);

  const source = rows ? detailSource(rows.meta) : "";
  const title = source ? (props.description ? `${props.description} from ${source}` : source) : props.description;
  const message = renderError ? `渲染失败：${renderError}` : props.message;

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
