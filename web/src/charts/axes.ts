import { formatSecondsSI } from "../lib/format";
import { rrdAxisValues } from "../lib/time";

// Overlay graphs (overview and multihost) use Seconds on the y axis with SI
// prefixes, and an RRDtool-like automatic x-axis label style.
export function overlayAxes(spanSeconds: number, height: number) {
  const compact = height < 100;
  const font = compact ? "8px system-ui, sans-serif" : "10px system-ui, sans-serif";
  return [
    {
      stroke: "#94a3b8",
      grid: { stroke: "rgba(148, 163, 184, 0.16)", width: 1 },
      ticks: { stroke: "rgba(148, 163, 184, 0.28)", width: 1, size: compact ? 3 : 5 },
      size: compact ? 16 : 24,
      font,
      values: rrdAxisValues(spanSeconds),
    },
    {
      stroke: "#94a3b8",
      grid: { stroke: "rgba(148, 163, 184, 0.16)", width: 1 },
      ticks: { stroke: "rgba(148, 163, 184, 0.28)", width: 1, size: compact ? 3 : 5 },
      size: compact ? 34 : 46,
      font,
      label: "Seconds",
      labelSize: compact ? 10 : 14,
      labelFont: font,
      values: (_u: unknown, vals: number[]) => vals.map((v) => formatSecondsSI(v)),
    },
  ];
}
