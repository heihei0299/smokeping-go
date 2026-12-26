import type { NotificationRecord, SeriesView, TargetView } from "../api/types";
import { num } from "./format";

export interface StatusInfo {
  statusClass: string;
  statusLabel: string;
}

// Client-side fallbacks mirror seriesStatus()/aggregateTargetStatus() in
// internal/web/views.go. The API also supplies status_class/status, so these
// are only used when an older payload omits them.
export function deriveSeriesStatus(
  sv: Pick<SeriesView, "firing" | "has_data" | "stale" | "loss_pct">,
): StatusInfo {
  switch (true) {
    case sv.firing:
      return { statusClass: "firing", statusLabel: "告警" };
    case !sv.has_data:
      return { statusClass: "nodata", statusLabel: "无数据" };
    case sv.stale:
      return { statusClass: "stale", statusLabel: "数据过期" };
    case num(sv.loss_pct) && (sv.loss_pct as number) >= 100:
      return { statusClass: "down", statusLabel: "不可达" };
    case num(sv.loss_pct) && (sv.loss_pct as number) > 0:
      return { statusClass: "degraded", statusLabel: "部分丢包" };
    default:
      return { statusClass: "ok", statusLabel: "正常" };
  }
}

export function seriesStatusInfo(sv: SeriesView): StatusInfo {
  if (sv.status_class && sv.status) return { statusClass: sv.status_class, statusLabel: sv.status };
  return deriveSeriesStatus(sv);
}

export function targetStatusInfo(tv: TargetView): StatusInfo {
  if (tv.status_class && tv.status) return { statusClass: tv.status_class, statusLabel: tv.status };
  let anyData = false;
  let anyFresh = false;
  let anyStale = false;
  for (const sv of tv.series) {
    if (sv.has_data) {
      anyData = true;
      if (sv.stale) anyStale = true;
      else anyFresh = true;
    }
  }
  switch (true) {
    case tv.firing || tv.series.some((s) => s.firing):
      return { statusClass: "firing", statusLabel: "告警" };
    case !anyData:
      return { statusClass: "nodata", statusLabel: "无数据" };
    case !anyFresh:
      return { statusClass: "stale", statusLabel: "数据过期" };
    case anyStale:
      return { statusClass: "stale", statusLabel: "部分过期" };
    default:
      return { statusClass: "ok", statusLabel: "正常" };
  }
}

export function notificationStatusInfo(n: NotificationRecord): StatusInfo {
  if (n.status_class && n.status_label) {
    return { statusClass: n.status_class, statusLabel: n.status_label };
  }
  switch (n.status) {
    case "delivered":
      return { statusClass: "ok", statusLabel: "已发送" };
    case "failed":
      return { statusClass: "down", statusLabel: "永久失败" };
    default:
      return { statusClass: "degraded", statusLabel: "待发送/重试" };
  }
}

function pad(n: number): string {
  return String(n).padStart(2, "0");
}

export function formatUTC(iso?: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  return `${d.getUTCFullYear()}-${pad(d.getUTCMonth() + 1)}-${pad(d.getUTCDate())} ${pad(d.getUTCHours())}:${pad(d.getUTCMinutes())}:${pad(d.getUTCSeconds())} UTC`;
}

export function formatAge(seconds: number): string {
  let s = Math.max(0, Math.floor(seconds));
  if (s < 60) return `${s} 秒前`;
  if (s < 3600) return `${Math.floor(s / 60)} 分钟前`;
  if (s < 86400) return `${Math.floor(s / 3600)} 小时前`;
  return `${Math.floor(s / 86400)} 天前`;
}
