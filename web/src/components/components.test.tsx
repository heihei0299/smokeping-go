import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { render } from "preact";
import { act } from "preact/test-utils";
import type { VNode } from "preact";
import normalFixture from "../../testdata/fixtures/graph-normal.json";
import targetFixture from "../../testdata/fixtures/target-detail.json";
import type { GraphResponse, GraphSeries, TargetDetailResponse } from "../api/types";

const mocks = vi.hoisted(() => {
  const makeHandle = () => ({
    destroy: vi.fn(),
    resetZoom: vi.fn(),
    setWidth: vi.fn(),
    plot: {},
    bounds: [0, 60] as [number, number],
  });
  const detailHandles: ReturnType<typeof makeHandle>[] = [];
  const overlayHandles: ReturnType<typeof makeHandle>[] = [];
  const unobserve = vi.fn();
  const createDetailChart = vi.fn(() => {
    const h = makeHandle();
    detailHandles.push(h);
    return h;
  });
  const createOverlayChart = vi.fn(() => {
    const h = makeHandle();
    overlayHandles.push(h);
    return h;
  });
  const observeResize = vi.fn(() => unobserve);
  const updateDetailChart = vi.fn(() => true);
  const updateOverlayChart = vi.fn(() => true);
  const observeVisible = vi.fn((el: Element, cb: () => void) => {
    if (typeof IntersectionObserver === "undefined") {
      cb();
      return () => {};
    }
    const observer = new IntersectionObserver(
      (entries) => {
        for (const entry of entries) {
          if (!entry.isIntersecting) continue;
          observer.unobserve(entry.target);
          cb();
        }
      },
      { rootMargin: "300px 0px" },
    );
    observer.observe(el);
    return () => observer.disconnect();
  });
  return {
    detailHandles,
    overlayHandles,
    createDetailChart,
    createOverlayChart,
    updateDetailChart,
    updateOverlayChart,
    observeResize,
    observeVisible,
    unobserve,
  };
});

vi.mock("../charts/loader", () => {
  const chartModule = {
    createDetailChart: mocks.createDetailChart,
    createOverlayChart: mocks.createOverlayChart,
    updateDetailChart: mocks.updateDetailChart,
    updateOverlayChart: mocks.updateOverlayChart,
  };
  return {
    loadChart: () => Promise.resolve(),
    useChartLoad: () => ({ module: chartModule, error: null }),
  };
});

vi.mock("../charts/runtime", () => ({
  observeResize: mocks.observeResize,
  observeVisible: mocks.observeVisible,
}));

import { ChartLegend } from "./ChartLegend";
import { CompareChart } from "./CompareChart";
import { DataTable } from "./DataTable";
import { DetailChart } from "./DetailChart";
import { DetailLegend } from "./DetailLegend";
import { MiniGraph } from "./MiniGraph";
import { NavigatorForm } from "./NavigatorForm";
import { PacketLossLegend } from "./PacketLossLegend";
import { StatusBadge } from "./StatusBadge";
import { TimeRangeBar } from "./TimeRangeBar";
import {
  buildDetailRows,
  detailLegendModel,
  type DetailLegendModel,
} from "../lib/detail";
import { detailLossPalette } from "../lib/colors";
import { readPresentation, normalizePresentation } from "../lib/presentation";

const presentation = normalizePresentation({});
const normalGraph = normalFixture as GraphResponse;
const rows = buildDetailRows(normalGraph);
const palette = detailLossPalette(rows, presentation);
const legendModel: DetailLegendModel = detailLegendModel(
  rows,
  normalGraph,
  palette,
  presentation,
);
const detailFixture = targetFixture as TargetDetailResponse;

let containers: HTMLElement[] = [];

function mount(vnode: VNode) {
  const container = document.createElement("div");
  document.body.appendChild(container);
  containers.push(container);
  return act(async () => {
    render(vnode, container);
  }).then(() => ({
    container,
    unmount: async () => {
      await act(async () => {
        render(null, container);
      });
      container.remove();
      containers = containers.filter((c) => c !== container);
    },
  }));
}

afterEach(async () => {
  for (const container of containers) {
    await act(async () => {
      render(null, container);
    });
    container.remove();
  }
  containers = [];
  mocks.detailHandles.length = 0;
  mocks.overlayHandles.length = 0;
  vi.clearAllMocks();
  delete (globalThis as { IntersectionObserver?: unknown }).IntersectionObserver;
});

beforeEach(() => {
  // Keep happy-dom's document without a real IntersectionObserver unless a
  // test installs a controllable stub.
  delete (globalThis as { IntersectionObserver?: unknown }).IntersectionObserver;
});

describe("shared presentational components", () => {
  it("TimeRangeBar marks the active range and reports clicks", async () => {
    const onSelect = vi.fn();
    const { container, unmount } = await mount(
      <TimeRangeBar
        id="range-buttons"
        ariaLabel="时间范围"
        ranges={[{ range: "3h", label: "3 小时" }, { range: "24h", label: "24 小时" }]}
        active="3h"
        onSelect={onSelect}
      />,
    );
    const buttons = container.querySelectorAll("button[data-range]");
    expect(buttons.length).toBe(2);
    expect(buttons[0].classList.contains("active")).toBe(true);
    expect(buttons[1].classList.contains("active")).toBe(false);
    (buttons[1] as HTMLButtonElement).click();
    expect(onSelect).toHaveBeenCalledWith("24h");
    await unmount();
  });

  it("StatusBadge renders label and dot variants", async () => {
    const { container, unmount } = await mount(
      <div>
        <StatusBadge statusClass="ok" label="正常" />
        <StatusBadge statusClass="down" dot title="不可达" />
      </div>,
    );
    expect(container.querySelector(".status.status-ok")?.textContent).toBe("正常");
    const dot = container.querySelector(".status-dot.status-down");
    expect(dot?.getAttribute("aria-hidden")).toBe("true");
    expect(dot?.getAttribute("title")).toBe("不可达");
    await unmount();
  });

  it("ChartLegend renders label, stats and colour swatches", async () => {
    const { container, unmount } = await mount(
      <ChartLegend
        id="compare-legend"
        items={[{ label: "med RTT", color: "#004586", stats: "1.00 ms av md" }]}
      />,
    );
    expect(container.querySelector("#compare-legend .legend-name")?.textContent).toBe("med RTT");
    expect(container.querySelector(".legend-stats")?.textContent).toBe("1.00 ms av md");
    const swatch = container.querySelector(".swatch") as HTMLElement;
    expect(swatch.style.background.toLowerCase()).toContain("004586");
    await unmount();
  });

  it("PacketLossLegend renders every bin and label", async () => {
    const { container, unmount } = await mount(
      <PacketLossLegend bins={[
        { threshold: 0, color: "#26ff00", label: "0" },
        { threshold: 5, color: "#a00000", label: "5/5" },
      ]} />,
    );
    expect(container.querySelectorAll(".loss-color-item").length).toBe(2);
    expect(container.textContent).toContain("loss color:");
    expect(container.textContent).toContain("5/5");
    await unmount();
  });

  it("DetailLegend renders stats, bins, probe and date lines", async () => {
    const { container, unmount } = await mount(<DetailLegend model={legendModel} />);
    const lines = Array.from(container.querySelectorAll(".legend-line")).map((el) => el.textContent);
    expect(lines.some((t) => t?.startsWith("median rtt:  "))).toBe(true);
    expect(lines.some((t) => t?.startsWith("packet loss:  "))).toBe(true);
    expect(lines.some((t) => t?.startsWith("packet loss window:  "))).toBe(true);
    expect(container.textContent).toContain("probe:  5 ICMP Echo Pings (56 Bytes) every 60s");
    expect(container.querySelector(".loss-color")).not.toBeNull();
    expect(container.querySelector(".legend-line.date")).not.toBeNull();
    await unmount();
  });

  it("DetailLegend renders the optional Link Up row", async () => {
    const withUptime = normalizePresentation({
      detail: {
        uptime_background: true,
        uptime_colors: [{ threshold: 3600, color: "ffd3d3", label: "<1h" }],
      },
    });
    const uptimeRows = buildDetailRows(normalGraph);
    const model = detailLegendModel(
      uptimeRows,
      normalGraph,
      detailLossPalette(uptimeRows, withUptime),
      withUptime,
    );
    expect(model.linkUp?.prefix).toBe("Link Up:     0.0 days  (");
    const { container, unmount } = await mount(<DetailLegend model={model} />);
    expect(container.querySelector(".link-up")?.textContent).toContain("Link Up:");
    expect(container.querySelector(".link-up-item")?.textContent).toContain("<1h");
    await unmount();
  });

  it("DataTable renders rows, summary and note override", async () => {
    const points = normalGraph.series[0].points;
    const { container, unmount } = await mount(
      <DataTable
        points={points}
        summary="查看数据表（第一个时间档）"
        scopeLabel="Last 3 Hours"
      />,
    );
    expect(container.querySelectorAll("tbody tr").length).toBe(3);
    expect(container.querySelector("#data-table-summary")?.textContent).toBe(
      "查看数据表（第一个时间档）",
    );
    expect(container.querySelector("#table-note")?.textContent).toContain(
      "数据表对应第一个时间档「Last 3 Hours」；共 3 个有数据的区间",
    );
    const empty = await mount(
      <DataTable points={[]} summary="查看数据表（第一个时间档）" note="第一个时间档没有可用数据。" />,
    );
    expect(empty.container.querySelector("#table-note")?.textContent).toBe(
      "第一个时间档没有可用数据。",
    );
    await empty.unmount();
    await unmount();
  });

  it("NavigatorForm keeps GET semantics, hidden fields and error text", async () => {
    const { container, unmount } = await mount(
      <NavigatorForm
        action="/target/alpha"
        hiddenFields={[{ name: "probe", value: "icmp" }]}
        startDefault="2024-01-02 03:04"
        endDefault="2024-01-02 04:04"
        error="时间范围无效：bad"
        forceOpen
      />,
    );
    const form = container.querySelector("#navigator-form") as HTMLFormElement;
    expect(form.getAttribute("method")).toBe("get");
    expect(form.getAttribute("action")).toBe("/target/alpha");
    expect((container.querySelector('input[name="probe"]') as HTMLInputElement).value).toBe("icmp");
    expect((container.querySelector("#navigator-start") as HTMLInputElement).value).toBe(
      "2024-01-02 03:04",
    );
    expect((container.querySelector("#navigator-end") as HTMLInputElement).value).toBe(
      "2024-01-02 04:04",
    );
    expect(container.querySelector("#navigator-error")?.textContent).toBe("时间范围无效：bad");
    expect((container.querySelector("details") as HTMLDetailsElement).open).toBe(true);
    await unmount();
  });

  it("readPresentation prefers the server data-presentation attribute", () => {
    document.body.innerHTML = `<main data-presentation='{"detail":{"width":700}}'></main>`;
    expect(readPresentation().detail.width).toBe(700);
    document.body.innerHTML = "";
  });
});

describe("chart component lifecycles", () => {
  const DetailProps = (overrides: Record<string, unknown> = {}) => (
    <DetailChart
      description="Last 3 Hours"
      rangeSeconds={10800}
      payload={normalGraph}
      rows={rows}
      upper={3.6}
      legend={legendModel}
      message=""
      presentation={presentation}
      {...overrides}
    />
  );

  it("DetailChart creates on mount, resets on double click, and destroys on unmount", async () => {
    const { container, unmount } = await mount(DetailProps());
    expect(mocks.createDetailChart).toHaveBeenCalledTimes(1);
    const handle = mocks.detailHandles[0];
    expect(container.querySelector(".detail-title")?.textContent).toBe(
      "Last 3 Hours from icmp",
    );
    const plotEl = container.querySelector(".detail-plot") as HTMLElement;
    plotEl.dispatchEvent(new Event("dblclick"));
    expect(handle.resetZoom).toHaveBeenCalledTimes(1);

    const resizeCall = mocks.observeResize.mock.calls[0] as unknown as [Element, () => void];
    resizeCall[1]();
    expect(handle.setWidth).toHaveBeenCalled();
    await unmount();
    expect(handle.destroy).toHaveBeenCalledTimes(1);
    expect(mocks.unobserve).toHaveBeenCalled();
  });

  it("DetailChart does not create a plot for empty rows", async () => {
    const emptyRows = buildDetailRows({ series: [] });
    const { unmount } = await mount(
      DetailProps({ rows: emptyRows, payload: { ...normalGraph, series: [] }, upper: null }),
    );
    expect(mocks.createDetailChart).not.toHaveBeenCalled();
    await unmount();
  });

  it("DetailChart reuses one instance across 20 data switches", async () => {
    const { container, unmount } = await mount(DetailProps({ upper: 3.6 }));
    const target = container.firstChild;
    expect(mocks.createDetailChart).toHaveBeenCalledTimes(1);
    for (let i = 1; i <= 20; i++) {
      await act(async () => {
        render(DetailProps({ upper: 3.6 + i }), container);
      });
      void target;
    }
    expect(mocks.createDetailChart).toHaveBeenCalledTimes(1);
    expect(mocks.updateDetailChart).toHaveBeenCalledTimes(20);
    expect(mocks.detailHandles[0].destroy).not.toHaveBeenCalled();
    await unmount();
    expect(mocks.detailHandles[0].destroy).toHaveBeenCalledTimes(1);
  });

  it("CompareChart creates and replaces its chart with each response", async () => {
    const { container, unmount } = await mount(
      <CompareChart data={normalGraph} presentation={presentation} rangeSeconds={180} />,
    );
    expect(mocks.createOverlayChart).toHaveBeenCalledTimes(1);
    const footer = container.querySelector("#compare-footer");
    expect(footer?.getAttribute("aria-live")).toBe("polite");
    const legend = container.querySelector("#compare-legend .legend-name");
    expect(legend?.textContent).toBe("Test / Alpha / icmp");
    const chartEl = container.querySelector("#multihost-chart") as HTMLElement;
    chartEl.dispatchEvent(new Event("dblclick"));
    expect(mocks.overlayHandles[0].resetZoom).toHaveBeenCalledTimes(1);

    const second = loadSecondSeries();
    await act(async () => {
      render(<CompareChart data={second} presentation={presentation} rangeSeconds={180} />, container);
    });
    expect(mocks.createOverlayChart).toHaveBeenCalledTimes(2);
    expect(mocks.overlayHandles[0].destroy).toHaveBeenCalledTimes(1);
    await unmount();
    expect(mocks.overlayHandles[1].destroy).toHaveBeenCalledTimes(1);

    const empty = { ...normalGraph, series: [] };
    const emptyMount = await mount(
      <CompareChart data={empty} presentation={presentation} rangeSeconds={180} />,
    );
    expect(mocks.createOverlayChart).toHaveBeenCalledTimes(2);
    await emptyMount.unmount();
  });

  it("CompareChart updates data in place when the selection is unchanged", async () => {
    const { container, unmount } = await mount(
      <CompareChart data={normalGraph} presentation={presentation} rangeSeconds={180} />,
    );
    expect(mocks.createOverlayChart).toHaveBeenCalledTimes(1);
    const next = { ...normalGraph, to: "2024-01-02T04:05:00Z" };
    await act(async () => {
      render(<CompareChart data={next} presentation={presentation} rangeSeconds={180} />, container);
    });
    expect(mocks.createOverlayChart).toHaveBeenCalledTimes(1);
    expect(mocks.updateOverlayChart).toHaveBeenCalledTimes(1);
    expect(mocks.overlayHandles[0].destroy).not.toHaveBeenCalled();
    await unmount();
    expect(mocks.overlayHandles[0].destroy).toHaveBeenCalledTimes(1);
  });

  it("CompareChart reports render failure and clears it on the next response", async () => {
    const onRenderError = vi.fn();
    mocks.createOverlayChart.mockImplementationOnce(() => {
      throw new Error("boom");
    });
    const { container, unmount } = await mount(
      <CompareChart
        data={normalGraph}
        presentation={presentation}
        rangeSeconds={180}
        onRenderError={onRenderError}
      />,
    );
    expect(onRenderError).toHaveBeenCalledWith("对比图渲染失败。");
    expect(container.querySelector("#multihost-chart")?.textContent).toBe("");
    expect(container.querySelector("#multihost-chart .uplot")).toBeNull();

    const second = loadSecondSeries();
    await act(async () => {
      render(
        <CompareChart
          data={second}
          presentation={presentation}
          rangeSeconds={180}
          onRenderError={onRenderError}
        />,
        container,
      );
    });
    expect(mocks.createOverlayChart).toHaveBeenCalledTimes(2);
    expect(onRenderError).toHaveBeenLastCalledWith(null);
    await unmount();
  });

  it("DetailChart clears a render error when later data has no chart", async () => {
    mocks.createDetailChart.mockImplementationOnce(() => {
      throw new Error("boom");
    });
    const { container, unmount } = await mount(DetailProps());
    expect(container.querySelector(".detail-message")?.textContent).toBe("渲染失败：boom");

    const empty = buildDetailRows({ series: [] });
    await act(async () => {
      render(
        DetailProps({ rows: empty, payload: { ...normalGraph, series: [] }, upper: null }),
        container,
      );
    });
    expect(container.querySelector(".detail-message")?.textContent).toBe("");
    expect(mocks.createDetailChart).toHaveBeenCalledTimes(1);
    await unmount();
  });

  function loadSecondSeries(): GraphResponse {
    const s: GraphSeries = {
      ...normalGraph.series[0],
      series_key: "series-beta-icmp",
      meta: { ...normalGraph.series[0].meta, target_id: "beta", target_title: "Beta" },
    };
    return { ...normalGraph, series: [s] };
  }
});

describe("MiniGraph lazy rendering", () => {
  let observerCallback: IntersectionObserverCallback | null = null;
  const observed: Element[] = [];

  beforeEach(() => {
    observed.length = 0;
    observerCallback = null;
    class FakeIntersectionObserver {
      root = null;
      rootMargin = "";
      thresholds = [];
      constructor(cb: IntersectionObserverCallback) {
        observerCallback = cb;
      }
      observe(el: Element) {
        observed.push(el);
      }
      unobserve() {}
      disconnect() {}
      takeRecords(): IntersectionObserverEntry[] {
        return [];
      }
    }
    (globalThis as { IntersectionObserver?: unknown }).IntersectionObserver =
      FakeIntersectionObserver;
  });

  it("waits for IntersectionObserver before creating the uPlot instance", async () => {
    const series = normalGraph.series[0];
    const byKey = new Map([[series.series_key, { ...series, _from: normalGraph.from, _to: normalGraph.to }]]);
    const { unmount } = await mount(
      <MiniGraph
        seriesKeys={series.series_key}
        ariaLabel="Alpha 中位 RTT 与标准差"
        byKey={byKey}
        status="ready"
        version={1}
        presentation={presentation}
      />,
    );
    expect(observed.length).toBe(1);
    expect(mocks.createOverlayChart).not.toHaveBeenCalled();
    await act(async () => {
      observerCallback?.(
        [{ isIntersecting: true, target: observed[0] } as IntersectionObserverEntry],
        {} as IntersectionObserver,
      );
    });
    expect(mocks.createOverlayChart).toHaveBeenCalledTimes(1);
    await unmount();
    expect(mocks.overlayHandles[0].destroy).toHaveBeenCalledTimes(1);
  });

  it("shows 暂无数据 when no fetched series match the keys", async () => {
    const { container, unmount } = await mount(
      <MiniGraph
        seriesKeys="missing"
        ariaLabel="Alpha"
        byKey={new Map()}
        status="ready"
        version={1}
        presentation={presentation}
      />,
    );
    expect(container.textContent).toContain("暂无数据");
    expect(mocks.createOverlayChart).not.toHaveBeenCalled();
    await unmount();
  });

  it("shows load errors instead of a chart", async () => {
    const { container, unmount } = await mount(
      <MiniGraph
        seriesKeys="missing"
        ariaLabel="Alpha"
        byKey={new Map()}
        status="error"
        error="请求超时"
        version={1}
        presentation={presentation}
      />,
    );
    expect(container.textContent).toBe("趋势图加载失败：请求超时");
    await unmount();
  });

  it("reuses the mini chart when only the data version changes", async () => {
    const series = normalGraph.series[0];
    const byKey = new Map([[series.series_key, { ...series, _from: normalGraph.from, _to: normalGraph.to }]]);
    const { container, unmount } = await mount(
      <MiniGraph
        seriesKeys={series.series_key}
        ariaLabel="Alpha 中位 RTT 与标准差"
        byKey={byKey}
        status="ready"
        version={1}
        presentation={presentation}
      />,
    );
    await act(async () => {
      observerCallback?.(
        [{ isIntersecting: true, target: observed[0] } as IntersectionObserverEntry],
        {} as IntersectionObserver,
      );
    });
    expect(mocks.createOverlayChart).toHaveBeenCalledTimes(1);
    expect(mocks.overlayHandles[0].destroy).not.toHaveBeenCalled();
    const updated = new Map([
      [series.series_key, { ...series, stats: { ...series.stats, samples: 2 }, _from: normalGraph.from, _to: normalGraph.to }],
    ]);
    await act(async () => {
      render(
        <MiniGraph
          seriesKeys={series.series_key}
          ariaLabel="Alpha 中位 RTT 与标准差"
          byKey={updated}
          status="ready"
          version={2}
          presentation={presentation}
        />,
        container,
      );
    });
    expect(mocks.createOverlayChart).toHaveBeenCalledTimes(1);
    expect(mocks.updateOverlayChart).toHaveBeenCalledTimes(1);
    expect(mocks.overlayHandles[0].destroy).not.toHaveBeenCalled();
    await unmount();
    expect(mocks.overlayHandles[0].destroy).toHaveBeenCalledTimes(1);
  });
});

describe("target fixture summary", () => {
  it("fixture exposes status and alert data used by the target page", () => {
    const series = detailFixture.target.series[0];
    expect(series.status_class).toBe("ok");
    expect(series.rtt_median_ms).toBe(2);
    expect(detailFixture.alerts[0].state).toBe("ok");
  });
});
