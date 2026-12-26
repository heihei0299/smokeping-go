import { useMemo } from "preact/hooks";
import type { GraphPoint } from "../api/types";
import { detailTableModel } from "../lib/detail";

export interface DataTableProps {
  points: GraphPoint[];
  summary: string;
  tableId?: string;
  summaryId?: string;
  noteId?: string;
  scopeLabel?: string;
  scopePrefix?: string;
  note?: string;
}

const COLUMNS = ["时间", "中位 ms", "平均 ms", "最小 ms", "最大 ms", "标准差 ms", "丢包 %"];

// DataTable renders the detail page data table bound to the currently shown
// time window. Rows above 500 are sampled with a stride, matching the old UI.
export function DataTable(props: DataTableProps) {
  const model = useMemo(
    () => detailTableModel(props.points || [], props.scopeLabel, props.scopePrefix),
    [props.points, props.scopeLabel, props.scopePrefix],
  );
  return (
    <details class="data-table-wrap">
      <summary id="data-table-summary">{props.summary}</summary>
      <div class="table-scroll">
        <table class="data-table" id={props.tableId ?? "series-table"}>
          <thead>
            <tr>
              {COLUMNS.map((c) => (
                <th key={c}>{c}</th>
              ))}
            </tr>
          </thead>
          <tbody>
            {model.rows.map((cells, i) => (
              <tr key={i}>
                {cells.map((c, j) => (
                  <td key={j}>{c}</td>
                ))}
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <p class="muted" id={props.noteId ?? "table-note"}>
        {props.note ?? model.note}
      </p>
    </details>
  );
}
