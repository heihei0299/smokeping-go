import { describe, expect, it } from "vitest";
import allLoss from "../../testdata/fixtures/graph-all-loss.json";
import emptyBucket from "../../testdata/fixtures/graph-empty-bucket.json";
import empty from "../../testdata/fixtures/graph-empty.json";
import mixedInterval from "../../testdata/fixtures/graph-mixed-interval.json";
import normal from "../../testdata/fixtures/graph-normal.json";
import retired from "../../testdata/fixtures/graph-retired.json";
import singleLoss from "../../testdata/fixtures/graph-single-loss.json";
import targetDetail from "../../testdata/fixtures/target-detail.json";
import type { GraphResponse, TargetDetailResponse } from "../api/types";
import { detailLossPalette } from "./colors";
import {
  buildDetailRows,
  detailLegendModel,
  detailMaxMedian,
  overviewLabels,
  seriesLabel,
} from "./detail";
import { normalizePresentation } from "./presentation";
import { detailUpperLimits, navigatorUpper } from "./stats";

const presentation = normalizePresentation({});
const graph = (fixture: unknown) => fixture as GraphResponse;

describe("fixture-driven detail contracts", () => {
  it("normal graph builds second-based rows, legend and limits", () => {
    const payload = graph(normal);
    const rows = buildDetailRows(payload);
    expect(rows.xs.length).toBe(3);
    expect(rows.median).toEqual([2, 3, 2.5]);
    expect(rows.samples).toBe(5);
    expect(rows.probeDesc).toBe("ICMP Echo Pings (56 Bytes)");
    expect(rows.interval).toBe(60);
    const palette = detailLossPalette(rows, presentation);
    expect(palette.p).toBe(5);
    expect(palette.keys).toEqual([0, 1, 2, 3, 4, 5]);
    const legend = detailLegendModel(rows, payload, palette, presentation);
    expect(legend.stats.median).toMatch(/^median rtt:  /);
    expect(legend.stats.loss).toMatch(/^packet loss:  /);
    expect(legend.stats.window).toMatch(/^packet loss window:  /);
    expect(legend.bins.map((b) => b.threshold)).toEqual([0, 1, 2, 3, 4, 5]);
    expect(legend.probeLine).toBe("probe:  5 ICMP Echo Pings (56 Bytes) every 60s");
    expect(legend.note).toBeUndefined();
    expect(detailMaxMedian(rows)).toBe(3);
    expect(detailUpperLimits([detailMaxMedian(rows)], 2, null)[0]).toBeCloseTo(3.6, 9);
    expect(navigatorUpper(rows)).toBe(4.5);
  });

  it("empty graph keeps empty rows but produces a legend", () => {
    const payload = graph(empty);
    const rows = buildDetailRows(payload);
    expect(rows.xs).toEqual([]);
    const palette = detailLossPalette(rows, presentation);
    const legend = detailLegendModel(rows, payload, palette, presentation);
    expect(legend.stats.median).toContain("— avg");
    expect(legend.stats.window).toBe("packet loss window:  — % total  no packets");
    expect(legend.note).toBeUndefined();
    expect(detailUpperLimits([detailMaxMedian(rows)], 2, null)).toEqual([1.2e-6]);
  });

  it("all-loss graph has no median and encodes 100% loss", () => {
    const payload = graph(allLoss);
    const rows = buildDetailRows(payload);
    expect(rows.median).toEqual([null, null]);
    expect(rows.loss).toEqual([100, 100]);
    expect(rows.stats.total_loss_pct).toBe(100);
    expect(rows.stats.total_received).toBe(0);
    expect(rows.samples).toBe(5);
    const legend = detailLegendModel(
      rows,
      payload,
      detailLossPalette(rows, presentation),
      presentation,
    );
    expect(legend.stats.window).toContain("100.00 % total");
    expect(legend.stats.window).toContain("0/10 recv/sent");
  });

  it("single-point loss and gap markers stay distinct", () => {
    const single = graph(singleLoss);
    const rows = buildDetailRows(single);
    expect(rows.xs.length).toBe(2);
    expect(rows.median).toEqual([2, null]);
    expect(rows.loss).toEqual([20, 100]);

    const bucket = graph(emptyBucket);
    const gapRows = buildDetailRows(bucket);
    expect(gapRows.xs.length).toBe(3);
    expect(gapRows.median).toEqual([2, null, 2.5]);
    expect(gapRows.loss).toEqual([0, null, 0]);
    expect(gapRows.smoke[1]).toBeNull();
  });

  it("mixed intervals and retired series preserve sample fallback", () => {
    const mixedRows = buildDetailRows(graph(mixedInterval));
    expect(mixedRows.interval).toBe(300);
    expect(mixedRows.xs).toEqual([1798286400, 1798286700, 1798287000]);
    expect(mixedRows.median).toEqual([2, 3, 2.5]);

    const retiredPayload = graph(retired);
    const retiredRows = buildDetailRows(retiredPayload);
    expect(retiredRows.samples).toBe(5);
    expect(retiredPayload.series[0].meta.retired_at).toBe("2026-12-20T00:00:00Z");
    expect(retiredRows.smoke[0]?.length).toBe(5);
  });

  it("target detail fixture carries startup summary and alerts", () => {
    const detail = targetDetail as TargetDetailResponse;
    expect(detail.target.id).toBe("alpha");
    expect(detail.target.status_class).toBe("ok");
    expect(detail.target.series[0].status_class).toBe("ok");
    expect(detail.alerts[0].rule).toBe("loss-high");
    expect(detail.alerts[0].series_key).toBe("series-alpha-icmp");
    expect(detail.detail_ranges[0].range_seconds).toBe(10800);
  });

  it("overview multi-series labels are source-derived and stable", () => {
    const a = graph(normal).series[0];
    const b = {
      ...a,
      series_key: "series-beta-icmp",
      meta: { ...a.meta, target_title: "Beta" },
    };
    expect(overviewLabels([a], false)).toEqual(["med RTT"]);
    const labels = overviewLabels([a, b], true);
    expect(labels).toEqual([
      "median RTT from series-alpha-icmp",
      "median RTT from series-beta-icmp",
    ]);
    const withAgent = {
      ...b,
      meta: { ...b.meta, agent_id: "edge1" },
    };
    const unique = overviewLabels([a, withAgent], true);
    expect(unique).toEqual(["median RTT from icmp", "median RTT from icmp @ edge1"]);
    expect(seriesLabel(withAgent)).toBe("Test / Beta / icmp @ edge1");
  });

  it("compact graph points with omitted nil fields behave like explicit nulls", () => {
    const compact = JSON.parse(JSON.stringify(normal)) as GraphResponse;
    for (const series of compact.series) {
      for (const point of series.points) {
        for (const field of [
          "rtt_median_ms",
          "rtt_avg_ms",
          "rtt_min_ms",
          "rtt_max_ms",
          "rtt_stddev_ms",
          "loss_pct",
          "uptime_s",
          "smoke_us",
        ] as const) {
          if (point[field] == null) delete point[field];
        }
      }
    }
    expect(buildDetailRows(compact)).toEqual(buildDetailRows(normal));
    const palette = detailLossPalette(buildDetailRows(compact), presentation);
    expect(detailLegendModel(buildDetailRows(compact), compact, palette, presentation)).toEqual(
      detailLegendModel(
        buildDetailRows(normal),
        graph(normal),
        detailLossPalette(buildDetailRows(normal), presentation),
        presentation,
      ),
    );
  });
});
