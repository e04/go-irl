import { describe, expect, it } from "vitest";
import {
  nextConnectionQuality,
  readRetransmissionThresholds,
} from "./connectionQuality";

describe("readRetransmissionThresholds", () => {
  it.each([
    ["retransOfflinePercent=45", 45, 5],
    ["retransOnlinePercent=10", 20, 10],
    ["retransOfflinePercent=45&retransOnlinePercent=0", 20, 5],
    ["retransOfflinePercent=100&retransOnlinePercent=10", 100, 10],
    ["retransOfflinePercent=101&retransOnlinePercent=10", 20, 5],
  ])("reads %s as offline %i and online %i", (query, offline, online) => {
    expect(readRetransmissionThresholds(new URLSearchParams(query))).toEqual({
      offline,
      online,
    });
  });
});

describe("nextConnectionQuality", () => {
  it("keeps the current state until the history is full", () => {
    expect(nextConnectionQuality("unknown", [])).toBe("unknown");
    expect(nextConnectionQuality("unknown", [0, 0])).toBe("unknown");
    expect(nextConnectionQuality("poor", [0, 0])).toBe("poor");
  });

  it("resolves unknown to poor only on sustained high loss", () => {
    expect(nextConnectionQuality("unknown", [20, 30, 50])).toBe("poor");
    expect(nextConnectionQuality("unknown", [0, 0, 0])).toBe("good");
    expect(nextConnectionQuality("unknown", [10, 10, 10])).toBe("good");
    expect(nextConnectionQuality("unknown", [50, 50, 0])).toBe("good");
  });

  it("drops from good to poor when every sample is at or above 20%", () => {
    expect(nextConnectionQuality("good", [20, 20, 20])).toBe("poor");
    expect(nextConnectionQuality("good", [19.9, 50, 50])).toBe("good");
  });

  it("recovers from poor only when every sample is below 5%", () => {
    expect(nextConnectionQuality("poor", [0, 4.9, 1])).toBe("good");
    expect(nextConnectionQuality("poor", [0, 5, 0])).toBe("poor");
    expect(nextConnectionQuality("poor", [10, 10, 10])).toBe("poor");
  });
});
