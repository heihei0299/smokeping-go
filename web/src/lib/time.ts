import { num, pad2 } from "./format";

export const RANGES: Record<string, number> = {
  "1h": 3600,
  "3h": 3 * 3600,
  "6h": 6 * 3600,
  "24h": 24 * 3600,
  "7d": 7 * 86400,
  "1w": 7 * 86400,
  "30d": 30 * 86400,
  "1y": 365 * 86400,
};

export const RANGE_LABELS: Record<string, string> = {
  "1h": "1 小时",
  "3h": "3 小时",
  "6h": "6 小时",
  "24h": "24 小时",
  "7d": "7 天",
  "1w": "1 周",
  "30d": "30 天",
  "1y": "1 年",
};

export const RANGE_TITLES: Record<string, string> = {
  "1h": "Last 1 Hour",
  "3h": "Last 3 Hours",
  "6h": "Last 6 Hours",
  "24h": "Last 24 Hours",
  "7d": "Last 7 Days",
  "1w": "Last 7 Days",
  "30d": "Last 30 Days",
  "1y": "Last 1 Year",
};

export function parseISO(s: unknown): number | null {
  if (typeof s !== "string") return null;
  const t = Date.parse(s);
  return Number.isFinite(t) ? t / 1000 : null;
}

export function parseTimeInput(value: unknown, nowSec?: number): number | null {
  if (typeof value !== "string") return null;
  const v = value.trim();
  if (!v) return null;
  if (/^\d+$/.test(v)) {
    const n = Number(v);
    return Number.isSafeInteger(n) && n >= 0 ? n : null;
  }
  if (v.toLowerCase() === "now") {
    return Math.floor(num(nowSec) ? nowSec : Date.now() / 1000);
  }
  const m = /^(\d{4})-(\d{1,2})-(\d{1,2})(?:\s+(\d{1,2}):(\d{2})(?::(\d{2}))?)?$/.exec(v);
  if (!m) return null;
  const year = Number(m[1]);
  const month = Number(m[2]);
  const day = Number(m[3]);
  const hour = m[4] === undefined ? 0 : Number(m[4]);
  const minute = m[5] === undefined ? 0 : Number(m[5]);
  const second = m[6] === undefined ? 0 : Number(m[6]);
  if (month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || minute > 59 || second > 59) {
    return null;
  }
  const date = new Date(year, month - 1, day, hour, minute, second, 0);
  if (
    date.getFullYear() !== year ||
    date.getMonth() !== month - 1 ||
    date.getDate() !== day ||
    date.getHours() !== hour ||
    date.getMinutes() !== minute ||
    date.getSeconds() !== second
  ) {
    return null;
  }
  return Math.floor(date.getTime() / 1000);
}

export interface RangeParams {
  active: boolean;
  hasStart: boolean;
  hasEnd: boolean;
  start?: number;
  end?: number;
  error?: string;
}

export function parseRangeParams(search: string, nowSec?: number): RangeParams {
  const q = new URLSearchParams(search || "");
  const now = Math.floor(num(nowSec) ? nowSec : Date.now() / 1000);
  const rawStart = q.get("start");
  const rawEnd = q.get("end");
  const hasStart = rawStart !== null && rawStart.trim() !== "";
  const hasEnd = rawEnd !== null && rawEnd.trim() !== "";
  if (!hasStart && !hasEnd) return { active: false, hasStart, hasEnd };
  let start = hasStart ? parseTimeInput(rawStart, now) : null;
  let end = hasEnd ? parseTimeInput(rawEnd, now) : null;
  const problems: string[] = [];
  if (hasStart && start === null) problems.push(`无法解析开始时间「${rawStart}」`);
  if (hasEnd && end === null) problems.push(`无法解析结束时间「${rawEnd}」`);
  if (problems.length) return { active: false, hasStart, hasEnd, error: problems.join("；") };
  if (!hasEnd) end = now;
  if (end !== null && end > now) end = now;
  if (!hasStart && end !== null) start = end - 3600;
  if (start === null || end === null || !(end > start)) {
    return { active: false, hasStart, hasEnd, error: "结束时间必须晚于开始时间" };
  }
  return { active: true, start, end, hasStart, hasEnd };
}

export function formatTimeInput(sec?: number): string {
  const date = new Date((num(sec) ? sec : Math.floor(Date.now() / 1000)) * 1000);
  if (Number.isNaN(date.getTime())) return "";
  return `${date.getFullYear()}-${pad2(date.getMonth() + 1)}-${pad2(date.getDate())} ${pad2(date.getHours())}:${pad2(date.getMinutes())}`;
}

const WEEKDAYS = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];
const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

function isoWeekNumber(date: Date): number {
  const d = new Date(Date.UTC(date.getFullYear(), date.getMonth(), date.getDate()));
  const day = d.getUTCDay() || 7;
  d.setUTCDate(d.getUTCDate() + 4 - day);
  const yearStart = new Date(Date.UTC(d.getUTCFullYear(), 0, 1));
  return Math.ceil(((d.getTime() - yearStart.getTime()) / 86400000 + 1) / 7);
}

// Approximate RRDtool's automatic x-grid labels: HH:MM for intraday spans,
// weekday + day for multi-day spans and ISO weeks for long spans.
export function rrdTickLabel(value: unknown, spanSeconds: number): string {
  if (!num(value)) return "";
  const date = new Date(value * 1000);
  if (spanSeconds > 45 * 86400) return `Week ${isoWeekNumber(date)}`;
  if (spanSeconds > 2 * 86400) return `${WEEKDAYS[date.getDay()]} ${pad2(date.getDate())}`;
  if (spanSeconds <= 15 * 60) {
    return `${pad2(date.getHours())}:${pad2(date.getMinutes())}:${pad2(date.getSeconds())}`;
  }
  return `${pad2(date.getHours())}:${pad2(date.getMinutes())}`;
}

export function rrdAxisValues(spanSeconds: number) {
  return (_u: unknown, vals: number[]) => vals.map((v) => rrdTickLabel(v, spanSeconds));
}

// Footer dates use the browser's local time in the C-locale style of Perl
// localtime, e.g. "Fri Dec 26 12:44:03 2026".
export function footerDate(value: unknown): string {
  let date: Date | null = null;
  if (value instanceof Date) date = value;
  else if (num(value)) date = new Date(value * 1000);
  else {
    const t = Date.parse(typeof value === "string" ? value : "");
    if (!Number.isFinite(t)) return "";
    date = new Date(t);
  }
  if (Number.isNaN(date.getTime())) return "";
  return `${WEEKDAYS[date.getDay()]} ${MONTHS[date.getMonth()]} ${pad2(date.getDate())} ${pad2(date.getHours())}:${pad2(date.getMinutes())}:${pad2(date.getSeconds())} ${date.getFullYear()}`;
}
