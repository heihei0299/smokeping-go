// Scenario matrix for the original-vs-current line-chart parity capture.
// The "original" implementation is the pre-rewrite frontend at ORIGINAL_REF.

export const ORIGINAL_REF = "c575cb8";

export const OVERVIEW_RANGES = ["3h", "6h", "24h", "1w", "30d"];
export const QUICK_RANGES = ["3h", "6h", "24h", "1w", "30d"];
export const COMPARE_RANGES = ["1h", "3h", "6h", "24h", "1w", "30d", "1y"];

export const VARIANTS = [
  {
    id: "default",
    detail: {},
    scenarios: "all",
  },
  {
    id: "logarithmic",
    detail: { logarithmic: true, max_rtt: 0.06 },
    scenarioIds: [
      "target-alpha-stack",
      "target-alpha-quick-3h",
      "target-alpha-quick-24h",
      "target-alpha-navigator",
      "compare-default",
    ],
  },
  {
    id: "loss-background",
    detail: {
      loss_background: true,
      nodata_color: "aabbcc",
      loss_colors: [
        { threshold: 0, color: "26ff00", label: "0" },
        { threshold: 1, color: "00b8ff", label: "1" },
        { threshold: 2, color: "0059ff", label: "2" },
        { threshold: 3, color: "ff0000", label: "3+" },
      ],
    },
    scenarioIds: [
      "target-alpha-stack",
      "target-alpha-quick-3h",
      "target-gappy-stack",
      "compare-default",
    ],
  },
  {
    id: "uptime-background",
    detail: { uptime_background: true },
    scenarioIds: ["target-alpha-stack", "target-alpha-quick-24h", "compare-default"],
  },
  {
    id: "nodata-unison",
    detail: { nodata_color: "aabbcc", unison_tolerance: 1.05 },
    scenarioIds: ["target-alpha-stack", "target-gappy-stack", "compare-default"],
  },
];

function seriesKey(assignments, target, probe) {
  return assignments.find((a) => a.target_id === target && a.probe_name === probe)?.series_key;
}

export function buildScenarios(assignments, t0Sec) {
  const key = (target, probe) => {
    const value = seriesKey(assignments, target, probe);
    if (!value) throw new Error(`missing assignment for ${target}/${probe}`);
    return value;
  };
  const multiKeys = [key("alpha", "icmp"), key("beta", "icmp"), key("beta", "tcp")];
  const oneKey = key("alpha", "icmp");
  const overviewCharts = new Set(assignments.map((a) => a.target_id)).size;
  const start = t0Sec - 2 * 3600;
  const end = t0Sec;
  const out = [];

  // Overview: default range plus every shortcut range and navigator start/end.
  out.push({
    id: "overview-default",
    url: "/",
    kind: "overview",
    selector: ".mini-graph .uplot",
    expectedCharts: overviewCharts,
    waitMessage: "折线图时间范围",
  });
  for (const range of OVERVIEW_RANGES) {
    out.push({
      id: `overview-${range}`,
      url: `/?range=${range}`,
      kind: "overview",
      selector: ".mini-graph .uplot",
      expectedCharts: overviewCharts,
    });
  }
  out.push({
    id: "overview-navigator",
    url: `/?start=${start}&end=${end}`,
    kind: "overview",
    selector: ".mini-graph .uplot",
    expectedCharts: overviewCharts,
  });

  // Target detail stack, quick ranges and navigator. Every distinct probe
  // sample count and probe type is represented; empty/all-loss/gap targets
  // cover the no-data, 100%-loss and missing-bucket cases.
  out.push({
    id: "target-alpha-stack",
    url: "/target/alpha?probe=icmp",
    kind: "stack",
    selector: "#detail-ranges .detail-range .uplot",
    expectedCharts: 4,
    waitMessage: "已加载 4/4 个时间档",
  });
  for (const range of QUICK_RANGES) {
    out.push({
      id: `target-alpha-quick-${range}`,
      url: `/target/alpha?probe=icmp&range=${range}`,
      kind: "quick",
      selector: "#detail-quick .uplot",
      expectedCharts: 1,
      waitMessage: "可框选放大",
    });
  }
  out.push({
    id: "target-alpha-navigator",
    url: `/target/alpha?probe=icmp&start=${start}&end=${end}`,
    kind: "navigator",
    selector: "#detail-navigator .uplot",
    expectedCharts: 1,
    waitMessage: "Navigator Graph",
  });
  out.push({
    id: "target-beta-icmp-stack",
    url: "/target/beta?probe=icmp",
    kind: "stack",
    selector: "#detail-ranges .detail-range .uplot",
    expectedCharts: 4,
    waitMessage: "已加载 4/4 个时间档",
  });
  out.push({
    id: "target-beta-tcp-stack",
    url: "/target/beta?probe=tcp",
    kind: "stack",
    selector: "#detail-ranges .detail-range .uplot",
    expectedCharts: 4,
    waitMessage: "已加载 4/4 个时间档",
  });
  for (const range of QUICK_RANGES) {
    out.push({
      id: `target-beta-tcp-quick-${range}`,
      url: `/target/beta?probe=tcp&range=${range}`,
      kind: "quick",
      selector: "#detail-quick .uplot",
      expectedCharts: 1,
      waitMessage: "可框选放大",
    });
  }
  out.push({
    id: "target-gappy-stack",
    url: "/target/gappy?probe=icmp",
    kind: "stack",
    selector: "#detail-ranges .detail-range .uplot",
    expectedCharts: 4,
    waitMessage: "已加载 4/4 个时间档",
  });
  out.push({
    id: "target-gappy-quick-3h",
    url: "/target/gappy?probe=icmp&range=3h",
    kind: "quick",
    selector: "#detail-quick .uplot",
    expectedCharts: 1,
    waitMessage: "可框选放大",
  });
  out.push({
    id: "target-lossy-stack",
    url: "/target/lossy?probe=icmp",
    kind: "stack",
    selector: "#detail-ranges .detail-range .uplot",
    expectedCharts: 4,
    waitMessage: "已加载 4/4 个时间档",
  });
  out.push({
    id: "target-empty-stack",
    url: "/target/empty?probe=icmp",
    kind: "stack",
    selector: "#detail-ranges .detail-range .uplot",
    expectedCharts: 0,
    waitMessage: "已加载 4/4 个时间档",
  });

  // Compare: selected-series default, every range button, navigator, and a
  // single-series graph.
  const compareURL = (query) =>
    `/compare?series_key=${encodeURIComponent(query.join(","))}`;
  out.push({
    id: "compare-default",
    url: compareURL(multiKeys),
    kind: "compare",
    selector: "#multihost-chart .uplot",
    expectedCharts: 1,
    waitMessage: "步长",
  });
  for (const range of COMPARE_RANGES) {
    out.push({
      id: `compare-${range}`,
      url: `${compareURL(multiKeys)}&range=${range}`,
      kind: "compare",
      selector: "#multihost-chart .uplot",
      expectedCharts: 1,
      waitMessage: "步长",
    });
  }
  out.push({
    id: "compare-navigator",
    url: `${compareURL(multiKeys)}&start=${start}&end=${end}`,
    kind: "compare",
    selector: "#multihost-chart .uplot",
    expectedCharts: 1,
    waitMessage: "Navigator Graph",
  });
  out.push({
    id: "compare-single",
    url: compareURL([oneKey]),
    kind: "compare",
    selector: "#multihost-chart .uplot",
    expectedCharts: 1,
    waitMessage: "步长",
  });

  return out;
}

export function variantScenarios(variant, scenarios) {
  if (variant.scenarios === "all") return scenarios;
  const wanted = new Set(variant.scenarioIds || []);
  return scenarios.filter((scenario) => wanted.has(scenario.id));
}
