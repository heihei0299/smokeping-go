import { probeSummary } from "../lib/detail";
import { footerDate } from "../lib/time";

export interface GraphFooterProps {
  series: { probe_desc?: string }[];
  dateValue: unknown;
  id?: string;
  ariaLive?: "off" | "polite" | "assertive";
}

export function GraphFooter(props: GraphFooterProps) {
  const probe = probeSummary(props.series);
  const date = footerDate(props.dateValue);
  return (
    <div class="graph-footer" id={props.id} aria-live={props.ariaLive}>
      {probe && <span class="graph-footer-probe">{probe}</span>}
      {date && <span class="graph-footer-date">{date}</span>}
    </div>
  );
}
