export interface LegendItemData {
  label: string;
  color: string;
  stats: string;
}

export interface ChartLegendProps {
  items: LegendItemData[];
  id?: string;
  class?: string;
}

// ChartLegend renders the overlay legend rows shared by the overview mini
// graphs and the multihost compare chart.
export function ChartLegend(props: ChartLegendProps) {
  return (
    <div class={`graph-legend${props.class ? ` ${props.class}` : ""}`} id={props.id} aria-label="图例">
      {props.items.map((item, i) => (
        <div class="legend-item" key={i}>
          <span class="swatch" style={{ background: item.color }} />
          <span class="legend-name">{item.label}</span>
          <span class="legend-stats">{item.stats}</span>
        </div>
      ))}
    </div>
  );
}
