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
const GRAPH_CACHE_TTL_MS = 5000;
const GRAPH_CACHE_MAX_ENTRIES = 64;

interface GraphCacheEntry {
  key: string;
  baseKey: string;
  hasWindow: boolean;
  toMs: number;
  expiresAt: number | null;
  promise: Promise<GraphResponse>;
}

const graphCache = new Map<string, GraphCacheEntry>();
let graphCacheSeq = 0;

export function clearGraphCache() {
  graphCache.clear();
}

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
  if (query.fields) q.set("fields", query.fields);
  return `/api/v1/graph?${q.toString()}`;
}

function waitWithSignal<T>(promise: Promise<T>, signal?: AbortSignal): Promise<T> {
  if (!signal) return promise;
  if (signal.aborted) return Promise.reject(new DOMException("Aborted", "AbortError"));
  return new Promise<T>((resolve, reject) => {
    const onAbort = () => reject(new DOMException("Aborted", "AbortError"));
    signal.addEventListener("abort", onAbort, { once: true });
    promise.then(
      (value) => {
        signal.removeEventListener("abort", onAbort);
        resolve(value);
      },
      (err) => {
        signal.removeEventListener("abort", onAbort);
        reject(err);
      },
    );
  });
}

export function fetchGraph(query: GraphQuery, opts: RequestOptions = {}): Promise<GraphResponse> {
  const url = graphURL(query);
  const parsed = new URLSearchParams(url.slice(url.indexOf("?") + 1));
  const fromMs = Date.parse(parsed.get("from") || "");
  const toMs = Date.parse(parsed.get("to") || "");
  const hasWindow = Number.isFinite(fromMs) && Number.isFinite(toMs) && toMs >= fromMs;
  parsed.delete("from");
  parsed.delete("to");
  const baseKey = hasWindow ? `${parsed.toString()}|span=${toMs - fromMs}` : url;
  const now = Date.now();
  let entry: GraphCacheEntry | undefined;
  for (const [key, candidate] of graphCache) {
    if (candidate.expiresAt !== null && candidate.expiresAt <= now) {
      graphCache.delete(key);
      continue;
    }
    if (candidate.baseKey !== baseKey) continue;
    if (!hasWindow || (candidate.hasWindow && Math.abs(candidate.toMs - toMs) <= GRAPH_CACHE_TTL_MS)) {
      entry = candidate;
      break;
    }
  }
  if (!entry) {
    const key = `graph-${++graphCacheSeq}`;
    const promise = getJSON<GraphResponse>(url);
    entry = {
      key,
      baseKey,
      hasWindow,
      toMs,
      expiresAt: null,
      promise,
    };
    graphCache.set(key, entry);
    promise.then(
      () => {
        entry!.expiresAt = Date.now() + GRAPH_CACHE_TTL_MS;
      },
      () => {
        graphCache.delete(key);
      },
    );
    while (graphCache.size > GRAPH_CACHE_MAX_ENTRIES) {
      const oldest = graphCache.keys().next().value;
      if (oldest === undefined) break;
      graphCache.delete(oldest);
    }
  }
  return waitWithSignal(entry.promise, opts.signal);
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
