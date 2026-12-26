export interface RangeButton {
  range: string;
  label: string;
}

export interface TimeRangeBarProps {
  id?: string;
  ariaLabel: string;
  ranges: RangeButton[];
  active: string;
  onSelect: (range: string) => void;
}

export function TimeRangeBar(props: TimeRangeBarProps) {
  return (
    <div class="range-buttons" id={props.id} role="group" aria-label={props.ariaLabel}>
      {props.ranges.map((r) => (
        <button
          key={r.range}
          type="button"
          data-range={r.range}
          class={r.range === props.active ? "active" : undefined}
          onClick={() => props.onSelect(r.range)}
        >
          {r.label}
        </button>
      ))}
    </div>
  );
}
