export interface LossBin {
  threshold: number;
  color: string;
  label: string;
}

export interface PacketLossLegendProps {
  bins: LossBin[];
}

export function PacketLossLegend(props: PacketLossLegendProps) {
  return (
    <div class="legend-line loss-color">
      <span class="loss-color-prefix">loss color:</span>
      {props.bins.map((bin) => (
        <span class="loss-color-item" key={bin.threshold}>
          <span class="loss-color-swatch" style={{ background: bin.color }} />
          <span>{bin.label}</span>
        </span>
      ))}
    </div>
  );
}
