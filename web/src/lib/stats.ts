import { num } from "./format";

export interface Stats {
  avg: number;
  min: number;
  max: number;
  now: number;
}

// Population standard deviation, matching Smokeping::RRDhelpers::get_stddev.
export function popStddev(values: readonly unknown[]): number | null {
  const vals = values.filter(num);
  if (!vals.length) return null;
  let sum = 0;
  let sq = 0;
  for (const v of vals) {
    sum += v;
    sq += v * v;
  }
  const n = vals.length;
  const variance = (sq - (sum * sum) / n) / n;
  return variance > 0 ? Math.sqrt(variance) : 0;
}

export function statsOf(values: readonly unknown[]): Stats | null {
  const vals = values.filter(num);
  if (!vals.length) return null;
  let sum = 0;
  let min = vals[0];
  let max = vals[0];
  for (const v of vals) {
    sum += v;
    if (v < min) min = v;
    if (v > max) max = v;
  }
  return { avg: sum / vals.length, min, max, now: vals[vals.length - 1] };
}

// Fixed logarithmic lower bound from SmokePing.pm. Keep the bound strictly
// below a tiny upper limit so uPlot's log scale stays valid.
export function logLowerLimit(upper: unknown): number {
  const u = num(upper) && upper > 0 ? upper : 1e-6;
  const base = u > 0.01 ? 0.001 : 0.0001;
  return base < u ? base : u / 10;
}

// detailUpperLimits approximates the upstream findmax()/unison_tolerance
// logic: the sorted lower median of the per-tier maxima decides the unison
// group; the group shares its largest tier maximum, out-of-tolerance tiers
// keep their own maximum, all multiplied by 1.2. max_rtt caps the result.
export function detailUpperLimits(
  maxMedians: number[],
  tolerance: unknown,
  maxRTT: unknown,
): number[] {
  const n = maxMedians.length;
  if (!n) return [];
  const values = maxMedians.map((v) => (num(v) && v > 0 ? v : 0));
  const sorted = values.slice().sort((a, b) => a - b);
  const med = sorted[Math.floor((n - 1) / 2)];
  const tol = num(tolerance) && tolerance > 1 ? tolerance : null;
  const unified = new Array<boolean>(n).fill(false);
  let groupMax = 1e-6;
  for (let i = 0; i < n; i++) {
    const m = values[i];
    if (!tol || (m <= tol * med && m >= med / tol)) {
      unified[i] = true;
      if (m > groupMax) groupMax = m;
    }
  }
  return values.map((m, i) => {
    let upper = (unified[i] ? groupMax : m) * 1.2;
    if (num(maxRTT) && maxRTT > 0 && upper > maxRTT) upper = maxRTT;
    if (!(upper > 0)) upper = 1e-6;
    return upper;
  });
}

export function detailMaxMedian(rows: { median: (number | null)[] }): number {
  let max = 0;
  for (const v of rows.median) {
    if (num(v) && v > max) max = v;
  }
  return max;
}

// Navigator graphs use the maximum median over the requested range * 1.5.
export function navigatorUpper(rows: { median: (number | null)[] }): number {
  const max = detailMaxMedian(rows);
  return (max > 0 ? max : 1) * 1.5;
}
