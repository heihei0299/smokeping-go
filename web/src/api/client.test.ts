import { afterEach, describe, expect, it, vi } from "vitest";
import {
  ApiError,
  clearGraphCache,
  fetchGraph,
  fetchTarget,
  fetchTargets,
  graphURL,
  mergeGraphSeries,
} from "./client";

afterEach(() => {
  clearGraphCache();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe("API client", () => {
  it("builds graph queries with repeated series_key and optional flags", () => {
    const url = graphURL({
      seriesKeys: ["a", "b"],
      range: "3h",
      uptime: false,
      smoke: false,
      step: "60s",
      fields: "overlay",
    });
    const parsed = new URL(url, "http://example.test");
    expect(parsed.pathname).toBe("/api/v1/graph");
    expect(parsed.searchParams.getAll("series_key")).toEqual(["a", "b"]);
    expect(parsed.searchParams.get("range")).toBe("3h");
    expect(parsed.searchParams.get("uptime")).toBe("0");
    expect(parsed.searchParams.get("smoke")).toBe("0");
    expect(parsed.searchParams.get("step")).toBe("60s");
    expect(parsed.searchParams.get("compact")).toBe("1");
    expect(parsed.searchParams.get("fields")).toBe("overlay");

    const legacy = new URL(
      graphURL({ seriesKeys: ["k"], compact: false }),
      "http://example.test",
    );
    expect(legacy.searchParams.has("compact")).toBe(false);

    const fromTo = new URL(
      graphURL({
        seriesKeys: ["k"],
        from: "2026-01-01T00:00:00Z",
        to: "2026-01-01T01:00:00Z",
      }),
      "http://example.test",
    );
    expect(fromTo.searchParams.get("from")).toBe("2026-01-01T00:00:00Z");
    expect(fromTo.searchParams.get("to")).toBe("2026-01-01T01:00:00Z");
  });

  it("fetches targets and encodes target ids", async () => {
    const fetchMock = vi.fn(async (url: string) => {
      if (url === "/api/v1/targets") {
        return new Response(JSON.stringify({ targets: [] }), { status: 200 });
      }
      return new Response(
        JSON.stringify({ target: { id: "a/b" }, alerts: [], detail_ranges: [] }),
        { status: 200 },
      );
    });
    vi.stubGlobal("fetch", fetchMock);
    await expect(fetchTargets()).resolves.toEqual({ targets: [] });
    await expect(fetchTarget("a/b")).resolves.toMatchObject({ target: { id: "a/b" } });
    expect(fetchMock).toHaveBeenNthCalledWith(
      2,
      "/api/v1/targets/a%2Fb",
      expect.objectContaining({ cache: "no-store" }),
    );
  });

  it("normalizes HTTP errors with JSON error messages and status", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response(JSON.stringify({ error: "series not found" }), { status: 404 })),
    );
    await expect(fetchGraph({ seriesKeys: ["k"] })).rejects.toMatchObject({
      name: "ApiError",
      message: "series not found",
      status: 404,
    });

    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response("bad gateway", { status: 502 })),
    );
    const err = await fetchTargets().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect((err as ApiError).message).toBe("HTTP 502");
  });

  it("rejects malformed JSON on successful responses", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response("not json", { status: 200 })));
    await expect(fetchTargets()).rejects.toThrow("响应 JSON 解析失败");
  });

  it("propagates AbortController cancellation as AbortError", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (_url: string, init?: RequestInit) => {
        expect(init?.signal?.aborted).toBe(true);
        throw new DOMException("Aborted", "AbortError");
      }),
    );
    const controller = new AbortController();
    controller.abort();
    await expect(fetchTargets({ signal: controller.signal })).rejects.toMatchObject({
      name: "AbortError",
    });
  });

  it("times out a hung request", async () => {
    vi.useFakeTimers();
    vi.stubGlobal(
      "fetch",
      vi.fn(
        (_url: string, init?: RequestInit) =>
          new Promise<Response>((_resolve, reject) => {
            init?.signal?.addEventListener("abort", () =>
              reject(new DOMException("Aborted", "AbortError")),
            );
          }),
      ),
    );
    const promise = fetchTargets({ timeoutMs: 50 });
    const assertion = expect(promise).rejects.toThrow("请求超时");
    vi.advanceTimersByTime(60);
    await assertion;
  });

  it("merges graph series and attaches the window bounds", () => {
    const merged = mergeGraphSeries([
      {
        from: "2026-01-01T00:00:00Z",
        to: "2026-01-01T01:00:00Z",
        step_seconds: 60,
        unit: "ms",
        series: [{ series_key: "a" } as never],
      },
      {
        from: "2026-01-01T00:00:00Z",
        to: "2026-01-01T01:00:00Z",
        step_seconds: 60,
        unit: "ms",
        series: [{ series_key: "b" } as never],
      },
    ]);
    expect(merged.get("a")).toMatchObject({
      series_key: "a",
      _from: "2026-01-01T00:00:00Z",
      _to: "2026-01-01T01:00:00Z",
    });
    expect(merged.get("b")?._to).toBe("2026-01-01T01:00:00Z");
  });

  it("caches short graph windows and expires them", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-01-01T01:00:05Z"));
    const payload = {
      from: "2026-01-01T00:00:00Z",
      to: "2026-01-01T01:00:00Z",
      step_seconds: 60,
      unit: "ms",
      series: [],
    };
    const fetchMock = vi.fn(async () => new Response(JSON.stringify(payload), { status: 200 }));
    vi.stubGlobal("fetch", fetchMock);
    const query = {
      seriesKeys: ["a"],
      from: "2026-01-01T00:00:00Z",
      to: "2026-01-01T01:00:00Z",
      uptime: false,
      smoke: false,
    };
    await fetchGraph(query);
    await fetchGraph({
      ...query,
      from: "2026-01-01T00:00:01Z",
      to: "2026-01-01T01:00:01Z",
    });
    expect(fetchMock).toHaveBeenCalledTimes(1);
    await fetchGraph({ ...query, seriesKeys: ["b"] });
    expect(fetchMock).toHaveBeenCalledTimes(2);
    vi.advanceTimersByTime(5001);
    await fetchGraph(query);
    expect(fetchMock).toHaveBeenCalledTimes(3);
  });

  it("shares an in-flight graph request across waiters and aborts only the waiter", async () => {
    let respond: ((response: Response) => void) | undefined;
    const fetchMock = vi.fn(
      () =>
        new Promise<Response>((resolve) => {
          respond = resolve;
        }),
    );
    vi.stubGlobal("fetch", fetchMock);
    const controller = new AbortController();
    const query = { seriesKeys: ["a"] };
    const aborted = fetchGraph(query, { signal: controller.signal });
    const shared = fetchGraph(query);
    controller.abort();
    await expect(aborted).rejects.toMatchObject({ name: "AbortError" });
    respond?.(
      new Response(JSON.stringify({ from: "", to: "", step_seconds: 60, unit: "ms", series: [] }), {
        status: 200,
      }),
    );
    await expect(shared).resolves.toMatchObject({ series: [] });
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("does not cache failed graph responses", async () => {
    const payload = { from: "", to: "", step_seconds: 60, unit: "ms", series: [] };
    const fetchMock = vi
      .fn()
      .mockRejectedValueOnce(new Error("network down"))
      .mockResolvedValueOnce(new Response(JSON.stringify(payload), { status: 200 }));
    vi.stubGlobal("fetch", fetchMock);
    await expect(fetchGraph({ seriesKeys: ["a"] })).rejects.toThrow("network down");
    await fetchGraph({ seriesKeys: ["a"] });
    expect(fetchMock).toHaveBeenCalledTimes(2);
  });
});
