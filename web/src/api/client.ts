import type { GraphQuery, GraphResponse, GraphSeries, TargetDetailResponse, TargetsResponse, NotificationsResponse } from "./types";

export class ApiError extends Error {
  status: number;
  constructor(message: string, status: number) {
    super(message);
    this.name = "ApiError";
    this.status = status;
  }
}

export function isAbortError(err: unknown): boolean {
  return !!err && typeof err === "object" && (err as { name?: string }).name === "AbortError";
}

export function errorText(err: unknown): string {
  if (err instanceof Error && err.message) return err.message;
  if (typeof err === "string" && err) return err;
  return "未知错误";
}

export interface RequestOptions {
  signal?: AbortSignal;
  timeoutMs?: number;
}

const DEFAULT_TIMEOUT_MS = 20000;

function errorMessageFromBody(text: string): string | null {
  if (!text) return null;
  try {
    const data = JSON.parse(text) as { error?: unknown };
    if (data && typeof data.error === "string" && data.error) return data.error;
  } catch {
    // Non-JSON error bodies fall back to the HTTP status message.
  }
  return null;
}

async function getJSON<T>(url: string, opts: RequestOptions = {}): Promise<T> {
  const controller = new AbortController();
  let timedOut = false;
  const timeoutMs = opts.timeoutMs ?? DEFAULT_TIMEOUT_MS;
  const timer = setTimeout(() => {
    timedOut = true;
    controller.abort();
  }, timeoutMs);
  const onAbort = () => controller.abort();
  if (opts.signal) {
    if (opts.signal.aborted) controller.abort();
    else opts.signal.addEventListener("abort", onAbort, { once: true });
  }
  try {
    const response = await fetch(url, {
      headers: { Accept: "application/json" },
      cache: "no-store",
      signal: controller.signal,
    });
    const text = await response.text();
    if (!response.ok) {
      const detail = errorMessageFromBody(text) || `HTTP ${response.status}`;
      throw new ApiError(detail, response.status);
    }
    try {
      return JSON.parse(text) as T;
    } catch {
      throw new Error("响应 JSON 解析失败");
    }
  } catch (err) {
    if (controller.signal.aborted) {
      if (timedOut) throw new Error("请求超时");
      throw new DOMException("Aborted", "AbortError");
    }
    if (err instanceof Error) throw err;
    throw new Error(String(err));
  } finally {
    clearTimeout(timer);
    if (opts.signal) opts.signal.removeEventListener("abort", onAbort);
  }
}

export function fetchTargets(opts: RequestOptions = {}): Promise<TargetsResponse> {
  return getJSON<TargetsResponse>("/api/v1/targets", opts);
}

export function fetchTarget(id: string, opts: RequestOptions = {}): Promise<TargetDetailResponse> {
  return getJSON<TargetDetailResponse>(`/api/v1/targets/${encodeURIComponent(id)}`, opts);
}

export function fetchNotifications(opts: RequestOptions = {}): Promise<NotificationsResponse> {
  return getJSON<NotificationsResponse>("/api/v1/notifications", opts);
}

export function graphURL(query: GraphQuery): string {
  const q = new URLSearchParams();
  for (const k of query.seriesKeys) q.append("series_key", k);
  if (query.range) q.set("range", query.range);
  if (query.from && query.to) {
    q.set("from", query.from);
    q.set("to", query.to);
  }
  if (query.step) q.set("step", query.step);
  if (query.uptime === false) q.set("uptime", "0");
  if (query.smoke === false) q.set("smoke", "0");
  if (query.compact !== false) q.set("compact", "1");
  return `/api/v1/graph?${q.toString()}`;
}

export function fetchGraph(query: GraphQuery, opts: RequestOptions = {}): Promise<GraphResponse> {
  return getJSON<GraphResponse>(graphURL(query), opts);
}

export function mergeGraphSeries(responses: GraphResponse[]): Map<string, GraphSeries> {
  const byKey = new Map<string, GraphSeries>();
  for (const res of responses) {
    for (const s of res.series || []) {
      byKey.set(s.series_key, { ...s, _from: res.from, _to: res.to });
    }
  }
  return byKey;
}
