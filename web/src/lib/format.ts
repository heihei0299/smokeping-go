export function num(v: unknown): v is number {
  return typeof v === "number" && Number.isFinite(v);
}

export function fmtMs(v: unknown): string {
  return num(v) ? `${v.toFixed(2)} ms` : "—";
}

export function fmtPct(v: unknown): string {
  return num(v) ? `${v.toFixed(2)} %` : "—";
}

const SI_PREFIXES = [
  { factor: 1e24, symbol: "Y" },
  { factor: 1e21, symbol: "Z" },
  { factor: 1e18, symbol: "E" },
  { factor: 1e15, symbol: "P" },
  { factor: 1e12, symbol: "T" },
  { factor: 1e9, symbol: "G" },
  { factor: 1e6, symbol: "M" },
  { factor: 1e3, symbol: "k" },
  { factor: 1, symbol: "" },
  { factor: 1e-3, symbol: "m" },
  { factor: 1e-6, symbol: "µ" },
  { factor: 1e-9, symbol: "n" },
  { factor: 1e-12, symbol: "p" },
  { factor: 1e-15, symbol: "f" },
  { factor: 1e-18, symbol: "a" },
  { factor: 1e-21, symbol: "z" },
  { factor: 1e-24, symbol: "y" },
];

// formatSecondsSI formats a value in seconds with the SI prefix RRDtool
// uses for the Seconds axis (for example 0.01 -> "10 m", 0.0005 -> "500 µ").
export function formatSecondsSI(seconds: unknown): string {
  if (!num(seconds)) return "";
  if (seconds === 0) return "0";
  const abs = Math.abs(seconds);
  let prefix = SI_PREFIXES[SI_PREFIXES.length - 1];
  for (const p of SI_PREFIXES) {
    if (abs >= p.factor) {
      prefix = p;
      break;
    }
  }
  const scaled = seconds / prefix.factor;
  const magnitude = Math.abs(scaled);
  let text: string;
  if (magnitude >= 100) text = scaled.toFixed(0);
  else if (magnitude >= 10) text = scaled.toFixed(1);
  else text = scaled.toFixed(2);
  text = text.replace(/(\.\d*?[1-9])0+$/, "$1").replace(/\.0+$/, "");
  return prefix.symbol ? `${text} ${prefix.symbol}` : text;
}

export function msToSeconds(ms: unknown): number | null {
  return num(ms) ? ms / 1000 : null;
}

export function pad2(value: number): string {
  return String(value).padStart(2, "0");
}

export function displayLossRange(lower: number, upper: number): string {
  if (upper < lower) return String(upper);
  if (upper > lower) return `${lower}-${upper}`;
  return String(lower);
}

export function detailSI(seconds: unknown): string {
  return num(seconds) ? `${formatSecondsSI(seconds)}s` : "—";
}
