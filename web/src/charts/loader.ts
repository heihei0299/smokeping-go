import { useEffect, useState } from "preact/hooks";

export type ChartModule = typeof import("./createChart");

export interface ChartLoadState {
  module: ChartModule | null;
  error: unknown;
}

export let chartState: ChartLoadState = { module: null, error: null };
let pending: Promise<void> | null = null;
const listeners = new Set<() => void>();

function notify() {
  for (const listener of listeners) listener();
}

// loadChart starts (or joins) the single dynamic import of the uPlot bundle.
// It never rejects; failures are exposed through chartState.
export function loadChart(): Promise<void> {
  if (chartState.module) return Promise.resolve();
  if (pending) return pending;
  return (pending = import("./createChart")
    .then((module) => {
      chartState = { module, error: null };
      notify();
    })
    .catch((error) => {
      pending = null;
      chartState = { module: null, error };
      notify();
    }));
}

export function useChartLoad(): ChartLoadState {
  const [snapshot, setSnapshot] = useState(chartState);
  useEffect(() => {
    const listener = () => setSnapshot(chartState);
    listeners.add(listener);
    if (!chartState.module && !chartState.error) void loadChart();
    setSnapshot(chartState);
    return () => {
      listeners.delete(listener);
    };
  }, []);
  return snapshot;
}
