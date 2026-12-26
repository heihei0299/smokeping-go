import { describe, expect, it } from "vitest";
import { parseRequested } from "./ComparePage";

describe("compare page series_key parsing", () => {
  it("accepts repeated and comma-separated keys, trims and deduplicates them", () => {
    const parsed = parseRequested(
      "?series_key=a,b%20,c&series_key=b&series_key=&series_key=%20",
    );
    expect(parsed.requested).toEqual(["a", "b", "c"]);
    expect(Array.from(parsed.selected)).toEqual(["a", "b", "c"]);
  });

  it("rejects overlong keys and caps selected keys at 24", () => {
    const longKey = "x".repeat(129);
    const params = new URLSearchParams();
    params.append("series_key", longKey);
    for (let i = 0; i < 30; i++) params.append("series_key", `k${i}`);
    const parsed = parseRequested(`?${params.toString()}`);
    expect(parsed.requested).toHaveLength(24);
    expect(parsed.requested).not.toContain(longKey);
    expect(parsed.requested[0]).toBe("k0");
    expect(parsed.requested[23]).toBe("k23");
  });

  it("returns no keys for an empty or missing query", () => {
    expect(parseRequested("")).toEqual({ requested: [], selected: new Set() });
    expect(parseRequested("?series_key=,,,")).toEqual({ requested: [], selected: new Set() });
  });
});
