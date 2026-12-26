import type { DetailLegendModel } from "../lib/detail";
import { PacketLossLegend } from "./PacketLossLegend";

export interface DetailLegendProps {
  model: DetailLegendModel | null;
}

function LegendLine(props: { text: string; class?: string }) {
  return <div class={props.class ? `legend-line ${props.class}` : "legend-line"}>{props.text}</div>;
}

// DetailLegend mirrors the original detail-graph legend: optional Link Up
// row, median/loss/window stats, loss colour swatches, probe line and date.
export function DetailLegend(props: DetailLegendProps) {
  const model = props.model;
  if (!model) return <div class="detail-legend" aria-label="图例" />;
  return (
    <div class="detail-legend" aria-label="图例">
      {model.linkUp && (
        <div class="legend-line link-up">
          <span class="link-up-prefix">{model.linkUp.prefix}</span>
          {model.linkUp.items.map((item, i) => (
            <span class="link-up-item" key={i}>
              <span class="link-up-swatch" style={{ background: item.color }} />
              <span>{item.label}</span>
            </span>
          ))}
          <span class="link-up-suffix">{model.linkUp.suffix}</span>
        </div>
      )}
      <LegendLine text={model.stats.median} />
      <LegendLine text={model.stats.loss} />
      <LegendLine text={model.stats.window} />
      <PacketLossLegend bins={model.bins} />
      {model.note && <LegendLine text={model.note} class="legend-note" />}
      <LegendLine text={model.probeLine} />
      {model.date && <LegendLine text={model.date} class="date" />}
    </div>
  );
}
