import { expect, test, type Page } from "@playwright/test";

function collectErrors(page: Page): string[] {
  const errors: string[] = [];
  page.on("pageerror", (err) => errors.push(`pageerror: ${err.message}`));
  page.on("console", (msg) => {
    if (msg.type() === "error") errors.push(`console: ${msg.text()}`);
  });
  return errors;
}

async function expectChartVisible(page: Page, selector: string) {
  await expect(page.locator(`${selector} .uplot canvas`).first()).toBeVisible();
}

async function expectAllMiniGraphs(page: Page) {
  const cards = page.locator(".target-card");
  const count = await cards.count();
  expect(count).toBeGreaterThan(0);
  for (let i = 0; i < count; i++) {
    const card = cards.nth(i);
    await card.scrollIntoViewIfNeeded();
    await expect(card.locator(".mini-graph .uplot canvas")).toHaveCount(1);
  }
}

test("overview loads cards and mini graphs, and switches ranges", async ({ page }) => {
  const errors = collectErrors(page);
  await page.goto("/");
  await expect(page.locator("#overview-range-buttons")).toBeVisible();
  await expect(page.locator(".target-card", { hasText: "Alpha" })).toBeVisible();
  await expect(page.locator(".target-card", { hasText: "Beta" })).toBeVisible();
  await expectAllMiniGraphs(page);

  const emptyCard = page.locator(".target-card", { hasText: "Empty Data" });
  // The graph API still returns the series shape when it has no buckets, so
  // the empty target draws an empty overlay with missing stats rather than
  // the "暂无数据" placeholder (which is only for absent series).
  await expect(emptyCard.locator(".mini-graph")).toContainText("— av md");
  const alphaCanvas = await page
    .locator(".target-card", { hasText: "Alpha" })
    .locator(".mini-graph canvas")
    .first()
    .elementHandle();
  expect(alphaCanvas).not.toBeNull();

  for (const range of ["3h", "24h", "30d"]) {
    await page.locator(`#overview-range-buttons button[data-range="${range}"]`).click();
    await expect(page).toHaveURL(new RegExp(`[?&]range=${range}`));
    await expect(
      page.locator(`#overview-range-buttons button[data-range="${range}"]`),
    ).toHaveClass(/active/);
    await expectAllMiniGraphs(page);
  }
  expect(await alphaCanvas!.evaluate((el) => el.isConnected)).toBe(true);
  const targetEntries = await page.evaluate(() =>
    performance
      .getEntriesByType("resource")
      .filter((entry) => new URL(entry.name).pathname === "/api/v1/targets")
      .map((entry) => ({
        initiatorType: (entry as PerformanceResourceTiming).initiatorType,
        transferSize: (entry as PerformanceResourceTiming).transferSize,
        decodedBodySize: (entry as PerformanceResourceTiming).decodedBodySize,
      })),
  );
  expect(targetEntries).toHaveLength(1);
  expect(errors).toEqual([]);
});

test("target detail stacks tiers, switches quick ranges and navigator", async ({ page }) => {
  const errors = collectErrors(page);
  await page.goto("/target/alpha?probe=icmp");
  await expect(page.locator("#chart-message")).toContainText("已加载 4/4 个时间档");
  await expect(page.locator("#detail-ranges .detail-range")).toHaveCount(4);
  await expectChartVisible(page, "#detail-ranges .detail-range");
  await expect(page.locator("#detail-ranges .detail-legend").first()).toContainText("loss color:");
  await expect(page.locator("#detail-ranges .detail-legend").first()).toContainText("probe:");
  await page.locator(".data-table-wrap summary").click();
  await expect(page.locator("#series-table tbody tr").first()).toBeVisible();
  await expect(page.locator("#detail-quick")).toBeHidden();
  await expect(page.locator("#detail-navigator")).toBeHidden();

  for (const [range, title] of [
    ["3h", "Last 3 Hours"],
    ["6h", "Last 6 Hours"],
    ["24h", "Last 24 Hours"],
    ["1w", "Last 7 Days"],
    ["30d", "Last 30 Days"],
  ]) {
    await page.locator(`#detail-range-buttons button[data-range="${range}"]`).click();
    await expect(page).toHaveURL(new RegExp(`[?&]range=${range}`));
    await expect(page.locator("#detail-quick")).toBeVisible();
    await expect(page.locator("#chart-message")).toContainText(`${title}：可框选放大`);
    await expectChartVisible(page, "#detail-quick");
    if (range === "6h") {
      const quickCanvas = await page.locator("#detail-quick canvas").first().elementHandle();
      await page.locator(`#detail-range-buttons button[data-range="24h"]`).click();
      await expect(page.locator("#chart-message")).toContainText("Last 24 Hours：可框选放大");
      expect(await quickCanvas?.evaluate((el) => el.isConnected)).toBe(true);
      // Continue the matrix from 6h would repeat it; return to 6h then let
      // the next iteration visit 24h normally without duplicating requests.
      await page.locator(`#detail-range-buttons button[data-range="6h"]`).click();
      await expect(page.locator("#chart-message")).toContainText("Last 6 Hours：可框选放大");
    }
  }

  // Clicking the active range returns to the configured tier stack.
  await page.locator('#detail-range-buttons button[data-range="30d"]').click();
  await expect(page).not.toHaveURL(/[?&]range=/);
  await expect(page.locator("#detail-ranges")).toBeVisible();
  await expect(page.locator("#chart-message")).toContainText("已加载 4/4 个时间档");
  await expect(page.locator("#detail-quick")).toBeHidden();

  const now = Math.floor(Date.now() / 1000);
  const search = new URLSearchParams({
    probe: "icmp",
    start: String(now - 2 * 3600),
    end: String(now),
  });
  await page.goto(`/target/alpha?${search.toString()}`);
  await expect(page.locator("#detail-navigator")).toBeVisible();
  await expect(page.locator("#chart-message")).toContainText("Navigator Graph");
  await expectChartVisible(page, "#detail-navigator");
  await expect(page.locator("#navigator-start")).not.toHaveValue("");
  await expect(page.locator("#navigator-end")).not.toHaveValue("");

  // Reloading the direct URL keeps the navigator view.
  await page.reload();
  await expect(page.locator("#detail-navigator")).toBeVisible();
  await expectChartVisible(page, "#detail-navigator");
  expect(errors).toEqual([]);
});

test("compare adds, removes and redraws selected series", async ({ page }) => {
  const errors = collectErrors(page);
  await page.goto("/compare");
  await expect(page.locator(".compare-options input[name='series_key']")).toHaveCount(4);
  await expect(page.locator("#compare-panel")).toHaveCount(0);

  const alphaBox = page
    .locator(".compare-options label", { hasText: "Lab / Alpha / icmp" })
    .locator("input");
  const betaBox = page
    .locator(".compare-options label", { hasText: "Lab / Beta / icmp" })
    .locator("input");
  await alphaBox.check();
  await page.locator(".compare-form button[type=submit]").click();

  await expect(page.locator("#compare-panel")).toBeVisible();
  await expect(page.locator("#compare-legend .legend-item")).toHaveCount(1);
  await expect(page.locator("#compare-message")).toContainText("步长");
  await expectChartVisible(page, "#multihost-chart");

  await betaBox.check();
  await page.locator(".compare-form button[type=submit]").click();
  await expect(page.locator("#compare-panel")).toBeVisible();
  await expect(page.locator("#compare-legend .legend-item")).toHaveCount(2);
  await expect(page.locator("#compare-legend")).toContainText("Beta");
  await expectChartVisible(page, "#multihost-chart");
  const compareCanvas = await page
    .locator("#multihost-chart canvas")
    .first()
    .elementHandle();

  await page.locator("#compare-panel button[data-range='3h']").click();
  await expect(
    page.locator("#compare-panel button[data-range='3h']"),
  ).toHaveClass(/active/);
  await expect(page.locator("#compare-message")).toContainText("3 小时");
  await expectChartVisible(page, "#multihost-chart");
  expect(await compareCanvas?.evaluate((el) => el.isConnected)).toBe(true);

  await alphaBox.uncheck();
  await page.locator(".compare-form button[type=submit]").click();
  await expect(page.locator("#compare-legend .legend-item")).toHaveCount(1);
  await expect(page.locator("#compare-legend")).toContainText("Beta");
  await expectChartVisible(page, "#multihost-chart");
  expect(errors).toEqual([]);
});

test("no-data and API error states are rendered explicitly", async ({ page }) => {
  await page.goto("/target/empty");
  await expect(page.locator("#chart-message")).toContainText("已加载 4/4 个时间档");
  await expect(page.locator("#detail-ranges .detail-range")).toHaveCount(4);
  await expect(page.locator("#detail-ranges .detail-range .detail-message").first()).toContainText(
    "该时间档没有数据，或数据已过保留期。",
  );
  await expect(page.locator("#detail-ranges .uplot")).toHaveCount(0);
  await expect(page.locator("#table-note")).toContainText("所选范围内没有数据");

  await page.route("**/api/v1/targets/alpha", (route) =>
    route.fulfill({
      status: 500,
      contentType: "application/json",
      body: JSON.stringify({ error: "boom" }),
    }),
  );
  await page.goto("/target/alpha");
  await expect(page.locator("main")).toContainText("加载失败：boom");

  await page.unroute("**/api/v1/targets/alpha");
  await page.route(/\/api\/v1\/targets$/, (route) =>
    route.fulfill({
      status: 500,
      contentType: "application/json",
      body: JSON.stringify({ error: "targets-down" }),
    }),
  );
  await page.goto("/");
  await expect(page.locator("main")).toContainText("读取监控数据失败：targets-down");
});

test("compare keeps invalid time inputs and reports range errors", async ({ page }) => {
  const errors = collectErrors(page);
  const targetsResponse = await page.request.get("/api/v1/targets");
  expect(targetsResponse.ok()).toBe(true);
  const targetsPayload = (await targetsResponse.json()) as {
    targets: { id: string; series: { series_key: string }[] }[];
  };
  const key = targetsPayload.targets.find((t) => t.id === "alpha")?.series[0]?.series_key;
  expect(key).toBeTruthy();

  await page.goto(
    `/compare?series_key=${encodeURIComponent(key as string)}&start=bad&end=bad`,
  );
  await expect(page.locator("#compare-panel")).toBeVisible();
  await expect(page.locator("#time-navigator")).toHaveJSProperty("open", true);
  await expect(page.locator("#navigator-start")).toHaveValue("bad");
  await expect(page.locator("#navigator-end")).toHaveValue("bad");
  await expect(page.locator("#navigator-error")).toContainText("无法解析开始时间");
  await expect(page.locator("#navigator-error")).toContainText("无法解析结束时间");
  await expect(page.locator("#compare-message")).toContainText("步长");
  expect(errors).toEqual([]);
});

test("compare parses comma-separated, repeated and invalid series keys", async ({ page }) => {
  const errors = collectErrors(page);
  const targetsResponse = await page.request.get("/api/v1/targets");
  const targetsPayload = (await targetsResponse.json()) as {
    targets: { id: string; series: { probe_name: string; series_key: string }[] }[];
  };
  const alpha = targetsPayload.targets
    .find((t) => t.id === "alpha")
    ?.series[0]?.series_key;
  const beta = targetsPayload.targets
    .find((t) => t.id === "beta")
    ?.series.find((s) => s.probe_name === "icmp")?.series_key;
  expect(alpha).toBeTruthy();
  expect(beta).toBeTruthy();

  const search = new URLSearchParams();
  search.append("series_key", `not-a-series,${alpha}`);
  search.append("series_key", `${beta},${alpha}`);
  search.append("series_key", beta as string);
  await page.goto(`/compare?${search.toString()}`);
  await expect(page.locator("#compare-panel")).toBeVisible();
  await expect(page.locator("#compare-legend .legend-item")).toHaveCount(2);
  await expect(page.locator("#compare-legend")).toContainText("Alpha");
  await expect(page.locator("#compare-legend")).toContainText("Beta");
  await expect(page.locator(".compare-options input:checked")).toHaveCount(2);
  await expectChartVisible(page, "#multihost-chart");
  // The invalid key is dropped after /api/v1/targets resolves; the immediate
  // prefetch of that unvalidated key is expected to 404 once.
  expect(errors).toEqual([
    "console: Failed to load resource: the server responded with a status of 404 (Not Found)",
  ]);
});
