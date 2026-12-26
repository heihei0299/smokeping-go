import type { DetailRangeConfig, PresentationConfig } from "../api/types";
import { DEFAULT_PALETTE, normalizeHexColor } from "./colors";
import { num } from "./format";

const DEFAULT_RANGES: DetailRangeConfig[] = [
  { description: "Last 3 Hours", range_seconds: 3 * 3600 },
  { description: "Last 30 Hours", range_seconds: 30 * 3600 },
  { description: "Last 10 Days", range_seconds: 10 * 86400 },
  { description: "Last 360 Days", range_seconds: 360 * 86400 },
];

// Presentation configuration is rendered by html/template as an escaped
// data attribute; the CSP forbids inline scripts, so the page reads it here.
// Missing sizing, range and unison_tolerance fields use defaults; absent
// detail colour tables stay unset (no synthetic loss/uptime palettes).
export function normalizePresentation(raw: unknown): PresentationConfig {
  const data = raw && typeof raw === "object" ? (raw as Record<string, unknown>) : {};
  const ov = data.overview && typeof data.overview === "object" ? (data.overview as Record<string, unknown>) : {};
  const dt = data.detail && typeof data.detail === "object" ? (data.detail as Record<string, unknown>) : {};
  const mh = data.multihost && typeof data.multihost === "object" ? (data.multihost as Record<string, unknown>) : {};
  const rawColors = Array.isArray(mh.colors)
    ? (mh.colors as unknown[]).filter((c): c is string => typeof c === "string" && /^#?[0-9a-fA-F]{6}$/.test(c))
    : [];
  const colors = (rawColors.length ? rawColors : DEFAULT_PALETTE).map((c) =>
    c.startsWith("#") ? c : `#${c}`,
  );
  let ranges: DetailRangeConfig[] = Array.isArray(dt.ranges)
    ? (dt.ranges as unknown[])
        .filter(
          (r): r is { description: string; range_seconds: number } =>
            !!r &&
            typeof r === "object" &&
            typeof (r as Record<string, unknown>).description === "string" &&
            num((r as Record<string, unknown>).range_seconds) &&
            ((r as Record<string, unknown>).range_seconds as number) > 0,
        )
        .map((r) => ({ description: r.description, range_seconds: Math.round(r.range_seconds) }))
    : [];
  if (!ranges.length) ranges = DEFAULT_RANGES;
  return {
    overview: {
      width: num(ov.width) && ov.width >= 10 ? Math.round(ov.width) : 600,
      height: num(ov.height) && ov.height >= 10 ? Math.round(ov.height) : 50,
      range_seconds: num(ov.range_seconds) && ov.range_seconds > 0 ? ov.range_seconds : 10 * 3600,
    },
    detail: {
      width: num(dt.width) && dt.width >= 10 ? Math.round(dt.width) : 600,
      height: num(dt.height) && dt.height >= 10 ? Math.round(dt.height) : 200,
      ranges,
      logarithmic: dt.logarithmic === true,
      loss_background: dt.loss_background === true,
      uptime_background: dt.uptime_background === true,
      nodata_color:
        typeof dt.nodata_color === "string" && normalizeHexColor(dt.nodata_color)
          ? (normalizeHexColor(dt.nodata_color) as string)
          : null,
      loss_colors: Array.isArray(dt.loss_colors) ? (dt.loss_colors as PresentationConfig["detail"]["loss_colors"]) : null,
      uptime_colors: Array.isArray(dt.uptime_colors)
        ? (dt.uptime_colors as PresentationConfig["detail"]["uptime_colors"])
        : [],
      unison_tolerance: num(dt.unison_tolerance) && dt.unison_tolerance > 1 ? dt.unison_tolerance : 2,
      max_rtt_seconds: num(dt.max_rtt_seconds) && dt.max_rtt_seconds > 0 ? dt.max_rtt_seconds : null,
    },
    multihost: { colors },
  };
}

export function parsePresentation(json: string | null | undefined): PresentationConfig {
  if (!json) return normalizePresentation({});
  try {
    return normalizePresentation(JSON.parse(json));
  } catch {
    return normalizePresentation({});
  }
}

export function readPresentation(): PresentationConfig {
  if (typeof document === "undefined") return normalizePresentation({});
  const host = document.querySelector("[data-presentation]");
  return parsePresentation(host ? host.getAttribute("data-presentation") : null);
}
