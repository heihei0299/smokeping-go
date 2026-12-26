import { afterEach, describe, expect, it, vi } from "vitest";

afterEach(() => {
  vi.doUnmock("./createChart");
  vi.resetModules();
});

describe("lazy chart module loader", () => {
  it("shares one dynamic import and exposes the loaded module", async () => {
    vi.resetModules();
    const createOverlayChart = vi.fn();
    vi.doMock("./createChart", () => ({ createOverlayChart }));
    const loader = await import("./loader");
    expect(loader.chartState.module).toBeNull();
    const first = loader.loadChart();
    const second = loader.loadChart();
    expect(second).toBe(first);
    await Promise.all([first, second]);
    expect(loader.chartState.module).toMatchObject({ createOverlayChart });
    expect(loader.chartState.error).toBeNull();
  });

  it("records a failed chunk import without rejecting callers", async () => {
    vi.resetModules();
    vi.doMock("./createChart", () => {
      throw new Error("chunk failed");
    });
    const loader = await import("./loader");
    await expect(loader.loadChart()).resolves.toBeUndefined();
    expect(loader.chartState.module).toBeNull();
    expect(loader.chartState.error).toBeTruthy();
  });
});
