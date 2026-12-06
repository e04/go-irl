import { describe, expect, it } from "vitest";
import {
  type SwitchPolicy,
  defaultSwitchPolicy,
  nextConnectionQuality,
  readSwitchPolicy,
} from "./connectionQuality";

function read(query: string) {
  return readSwitchPolicy(new URLSearchParams(query));
}

const retrans = read("switchMetric=retrans").policy;

describe("readSwitchPolicy", () => {
  it("defaults to unrecovered loss over three seconds", () => {
    const retransDefaults = {
      metric: "retrans",
      offline: 20,
      online: 5,
      offlineSamples: 3,
      onlineSamples: 3,
    };
    expect(read("")).toEqual({
      policy: {
        metric: "loss",
        offline: 10,
        online: 2,
        offlineSamples: 3,
        onlineSamples: 3,
        fallback: retransDefaults,
      },
      warnings: [],
    });
    expect(defaultSwitchPolicy).toEqual(read("").policy);
    expect(retrans).toEqual(retransDefaults);
  });

  it.each([
    ["retransOfflinePercent=45", 45, 5],
    ["retransOnlinePercent=10", 20, 10],
    ["retransOfflinePercent=100&retransOnlinePercent=10", 100, 10],
  ])("reads %s as offline %d and online %d", (query, offline, online) => {
    const { policy, warnings } = read(`switchMetric=retrans&${query}`);
    expect(policy).toMatchObject({ metric: "retrans", offline, online });
    expect(warnings).toEqual([]);
  });

  it.each([
    "retransOfflinePercent=45&retransOnlinePercent=0",
    "retransOfflinePercent=101&retransOnlinePercent=10",
    "retransOfflinePercent=4",
    "retransOfflinePercent=&retransOnlinePercent=oops",
  ])("warns and uses both retransmission defaults for %s", (query) => {
    const { policy, warnings } = read(`switchMetric=retrans&${query}`);
    expect(policy).toMatchObject({ offline: 20, online: 5 });
    expect(warnings).toHaveLength(1);
    expect(warnings[0]).toContain("0 < online < offline <= 100");
  });

  it("reads loss thresholds in percent", () => {
    expect(read("").policy).toMatchObject({
      metric: "loss",
      offline: 10,
      online: 2,
    });
    const { policy, warnings } = read(
      "switchMetric=loss&lossOfflinePercent=25&lossOnlinePercent=0.5"
    );
    expect(policy).toMatchObject({ metric: "loss", offline: 25, online: 0.5 });
    expect(warnings).toEqual([]);
  });

  it("reads the retransmission thresholds as the fallback for loss", () => {
    const { policy, warnings } = read(
      "switchMetric=loss&retransOfflinePercent=45&offlineDelaySeconds=5"
    );
    expect(policy).toMatchObject({ metric: "loss", offline: 10, online: 2 });
    expect(policy.fallback).toEqual({
      metric: "retrans",
      offline: 45,
      online: 5,
      offlineSamples: 5,
      onlineSamples: 3,
    });
    expect(warnings).toEqual([]);
  });

  it("warns about invalid fallback thresholds in loss mode", () => {
    const { policy, warnings } = read(
      "switchMetric=loss&retransOfflinePercent=1"
    );
    expect(policy).toMatchObject({ offline: 10, online: 2 });
    expect(policy.fallback).toMatchObject({ offline: 20, online: 5 });
    expect(warnings).toEqual([
      expect.stringContaining("retransOfflinePercent=1"),
    ]);
  });

  it("warns and uses both loss defaults when online is not below offline", () => {
    const { policy, warnings } = read(
      "switchMetric=loss&lossOfflinePercent=5&lossOnlinePercent=5"
    );
    expect(policy).toMatchObject({ offline: 10, online: 2 });
    expect(warnings[0]).toContain("lossOfflinePercent=5");
  });

  it("warns about an unknown metric and keeps unrecovered loss", () => {
    const { policy, warnings } = read("switchMetric=bitrate");
    expect(policy.metric).toBe("loss");
    expect(warnings[0]).toContain("switchMetric=bitrate");
  });

  it("reads the delays as whole seconds from 1 to 60", () => {
    expect(
      read("offlineDelaySeconds=5&onlineDelaySeconds=60").policy
    ).toMatchObject({ offlineSamples: 5, onlineSamples: 60 });

    for (const raw of ["0", "61", "2.5", "", "soon"]) {
      const { policy, warnings } = read(`offlineDelaySeconds=${raw}`);
      expect(policy.offlineSamples).toBe(3);
      expect(warnings).toEqual([
        expect.stringContaining(`offlineDelaySeconds=${raw}`),
      ]);
    }
  });
});

describe("nextConnectionQuality", () => {
  it("keeps the current state until the history is full", () => {
    expect(nextConnectionQuality("unknown", [], retrans)).toBe("unknown");
    expect(nextConnectionQuality("unknown", [0, 0], retrans)).toBe("unknown");
    expect(nextConnectionQuality("poor", [0, 0], retrans)).toBe("poor");
  });

  it("resolves unknown to poor only on sustained high loss", () => {
    expect(nextConnectionQuality("unknown", [20, 30, 50], retrans)).toBe("poor");
    expect(nextConnectionQuality("unknown", [0, 0, 0], retrans)).toBe("good");
    expect(nextConnectionQuality("unknown", [10, 10, 10], retrans)).toBe("good");
    expect(nextConnectionQuality("unknown", [50, 50, 0], retrans)).toBe("good");
  });

  it("drops from good to poor when every sample is at or above 20%", () => {
    expect(nextConnectionQuality("good", [20, 20, 20], retrans)).toBe("poor");
    expect(nextConnectionQuality("good", [19.9, 50, 50], retrans)).toBe("good");
  });

  it("recovers from poor only when every sample is below 5%", () => {
    expect(nextConnectionQuality("poor", [0, 4.9, 1], retrans)).toBe("good");
    expect(nextConnectionQuality("poor", [0, 5, 0], retrans)).toBe("poor");
    expect(nextConnectionQuality("poor", [10, 10, 10], retrans)).toBe("poor");
  });
});

describe("nextConnectionQuality with other policies", () => {
  const loss: SwitchPolicy = {
    metric: "loss",
    offline: 10,
    online: 2,
    offlineSamples: 5,
    onlineSamples: 2,
  };

  it("drops to poor only when loss stays at or above offline for the whole offline window", () => {
    expect(nextConnectionQuality("good", [50, 50, 50, 50], loss)).toBe("good");
    expect(nextConnectionQuality("good", [50, 50, 50, 50, 9], loss)).toBe("good");
    expect(nextConnectionQuality("good", [0, 10, 100, 30, 12, 100], loss)).toBe("poor");
  });

  it("recovers once loss stays below online for the whole online window", () => {
    expect(nextConnectionQuality("poor", [50, 50, 50, 0], loss)).toBe("poor");
    expect(nextConnectionQuality("poor", [50, 50, 2, 0], loss)).toBe("poor");
    expect(nextConnectionQuality("poor", [50, 50, 50, 1.9, 0], loss)).toBe("good");
  });

  it("waits for the offline window before resolving unknown", () => {
    expect(nextConnectionQuality("unknown", [0, 0, 0, 0], loss)).toBe("unknown");
    expect(nextConnectionQuality("unknown", [0, 0, 0, 0, 0], loss)).toBe("good");
  });

  it("uses separate windows for the retransmission rate", () => {
    const policy = { ...retrans, offlineSamples: 2, onlineSamples: 4 };
    expect(nextConnectionQuality("good", [0, 30, 30], policy)).toBe("poor");
    expect(nextConnectionQuality("poor", [30, 0, 0, 0], policy)).toBe("poor");
    expect(nextConnectionQuality("poor", [0, 0, 0, 0], policy)).toBe("good");
  });
});
