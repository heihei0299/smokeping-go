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

test("overview loads cards and mini graphs, and switches ranges", async ({ page }) => {
  const errors = collectErrors(page);
  await page.goto("/");
  await expect(page.locator("#overview-range-buttons")).toBeVisible();
  await expect(page.locator(".target-card", { hasText: "Alpha" })).toBeVisible();
  await expect(page.locator(".target-card", { hasText: "Beta" })).toBeVisible();
  await expectChartVisible(page, ".mini-graph");

  const emptyCard = page.locator(".target-card", { hasText: "Empty Data" });
  // The graph API still returns the series shape when it has no buckets, so
  // the empty target draws an empty overlay with missing stats rather than
  // the "暂无数据" placeholder (which is only for absent series).
  await expect(emptyCard.locator(".mini-graph")).toContainText("— av md");

  for (const range of ["3h", "24h", "30d"]) {
    await page.locator(`#overview-range-buttons button[data-range="${range}"]`).click();
    await expect(page).toHaveURL(new RegExp(`[?&]range=${range}`));
    await expect(
      page.locator(`#overview-range-buttons button[data-range="${range}"]`),
    ).toHaveClass(/active/);
    await expectChartVisible(page, ".mini-graph");
  }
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

  await page.locator("#compare-panel button[data-range='3h']").click();
  await expect(
    page.locator("#compare-panel button[data-range='3h']"),
  ).toHaveClass(/active/);
  await expect(page.locator("#compare-message")).toContainText("3 小时");
  await expectChartVisible(page, "#multihost-chart");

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
