export const RETRANS_RATE_HISTORY_SIZE = 3;
export const HIGH_RETRANS_RATE_THRESHOLD = 20;
export const LOW_RETRANS_RATE_THRESHOLD = 5;

export type RetransmissionThresholds = {
  offline: number;
  online: number;
};

const defaultThresholds: RetransmissionThresholds = {
  offline: HIGH_RETRANS_RATE_THRESHOLD,
  online: LOW_RETRANS_RATE_THRESHOLD,
};

export function readRetransmissionThresholds(params: URLSearchParams) {
  const offline = Number(
    params.get("retransOfflinePercent") ?? defaultThresholds.offline
  );
  const online = Number(
    params.get("retransOnlinePercent") ?? defaultThresholds.online
  );
  return online > 0 && online < offline && offline <= 100
    ? { offline, online }
    : defaultThresholds;
}

export type ConnectionQuality = "unknown" | "good" | "poor";

export function nextConnectionQuality(
  current: ConnectionQuality,
  history: number[],
  thresholds = defaultThresholds
): ConnectionQuality {
  if (history.length < RETRANS_RATE_HISTORY_SIZE) {
    return current;
  }
  const allHighLoss = history.every((rate) => rate >= thresholds.offline);
  const allLowLoss = history.every((rate) => rate < thresholds.online);

  if (current === "poor") {
    return allLowLoss ? "good" : "poor";
  }
  // Both "unknown" and "good" only drop to "poor" on sustained high loss.
  return allHighLoss ? "poor" : "good";
}
