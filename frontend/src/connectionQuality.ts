import type { StatsMessage, StatsSample } from "./stats";

export type SwitchMetric = "retrans" | "loss";

export type SwitchPolicy = {
  metric: SwitchMetric;
  offline: number;
  online: number;
  // Statistics arrive once per second, so these are also seconds.
  offlineSamples: number;
  onlineSamples: number;
  // Used while the server does not report what the metric needs: go-irl
  // servers before loss-based switching send no delivery counts.
  fallback?: SwitchPolicy;
};

type MetricRule = {
  offlineParam: string;
  onlineParam: string;
  defaults: { offline: number; online: number };
  validRange: string;
  isValid: (offline: number, online: number) => boolean;
  value: (sample: StatsSample) => number | null;
  isBad: (value: number, policy: SwitchPolicy) => boolean;
  isGood: (value: number, policy: SwitchPolicy) => boolean;
};

const metricRules: Record<SwitchMetric, MetricRule> = {
  retrans: {
    offlineParam: "retransOfflinePercent",
    onlineParam: "retransOnlinePercent",
    defaults: { offline: 20, online: 5 },
    validRange: "0 < online < offline <= 100",
    isValid: (offline, online) =>
      online > 0 && online < offline && offline <= 100,
    value: (sample) => sample.retransRate,
    isBad: (rate, policy) => rate >= policy.offline,
    isGood: (rate, policy) => rate < policy.online,
  },
  loss: {
    offlineParam: "lossOfflinePercent",
    onlineParam: "lossOnlinePercent",
    defaults: { offline: 10, online: 2 },
    validRange: "0 < online < offline <= 100",
    isValid: (offline, online) =>
      online > 0 && online < offline && offline <= 100,
    value: (sample) => sample.lossRate,
    isBad: (rate, policy) => rate >= policy.offline,
    isGood: (rate, policy) => rate < policy.online,
  },
};

const DEFAULT_DELAY_SECONDS = 3;
const MAX_DELAY_SECONDS = 60;

// Unrecovered loss is what viewers see. Bonded links often retransmit 30%
// or more while the video plays smoothly, which the retransmission rate
// would take offline.
const DEFAULT_METRIC: SwitchMetric = "loss";

function isSwitchMetric(value: string): value is SwitchMetric {
  return Object.prototype.hasOwnProperty.call(metricRules, value);
}

function readDelay(
  params: URLSearchParams,
  name: string,
  warnings: string[]
): number {
  const raw = params.get(name);
  if (raw == null) {
    return DEFAULT_DELAY_SECONDS;
  }
  const seconds = Number(raw);
  const valid =
    raw.trim() !== "" &&
    Number.isInteger(seconds) &&
    seconds >= 1 &&
    seconds <= MAX_DELAY_SECONDS;
  if (!valid) {
    warnings.push(
      `Ignoring ${name}=${raw}: expected a whole number of seconds from 1 to ${MAX_DELAY_SECONDS}. Using ${DEFAULT_DELAY_SECONDS}.`
    );
    return DEFAULT_DELAY_SECONDS;
  }
  return seconds;
}

function readThresholds(
  params: URLSearchParams,
  metric: SwitchMetric,
  warnings: string[]
): { offline: number; online: number } {
  const rule = metricRules[metric];
  const rawOffline = params.get(rule.offlineParam);
  const rawOnline = params.get(rule.onlineParam);
  const offline = rawOffline == null ? rule.defaults.offline : Number(rawOffline);
  const online = rawOnline == null ? rule.defaults.online : Number(rawOnline);
  const valid =
    rawOffline?.trim() !== "" &&
    rawOnline?.trim() !== "" &&
    rule.isValid(offline, online);
  if (!valid) {
    warnings.push(
      `Ignoring ${rule.offlineParam}=${rawOffline ?? "(default)"} and ${rule.onlineParam}=${rawOnline ?? "(default)"}: ` +
        `the thresholds must satisfy ${rule.validRange}. Using ${rule.defaults.offline} and ${rule.defaults.online}.`
    );
    return rule.defaults;
  }
  return { offline, online };
}

// Parses the Browser Source URL. Invalid settings fall back to defaults and
// are reported in warnings, so the operator can find them in the OBS log.
export function readSwitchPolicy(params: URLSearchParams): {
  policy: SwitchPolicy;
  warnings: string[];
} {
  const warnings: string[] = [];

  const rawMetric = params.get("switchMetric");
  let metric = DEFAULT_METRIC;
  if (rawMetric != null) {
    if (isSwitchMetric(rawMetric)) {
      metric = rawMetric;
    } else {
      warnings.push(
        `Ignoring switchMetric=${rawMetric}: expected ${Object.keys(metricRules).join(" or ")}. Using ${metric}.`
      );
    }
  }

  const thresholds = readThresholds(params, metric, warnings);
  const fallbackThresholds =
    metric === "loss" ? readThresholds(params, "retrans", warnings) : null;
  const delays = {
    offlineSamples: readDelay(params, "offlineDelaySeconds", warnings),
    onlineSamples: readDelay(params, "onlineDelaySeconds", warnings),
  };
  const policy: SwitchPolicy = { metric, ...thresholds, ...delays };
  if (fallbackThresholds != null) {
    policy.fallback = { metric: "retrans", ...fallbackThresholds, ...delays };
  }
  return { policy, warnings };
}

export const defaultSwitchPolicy: SwitchPolicy = readSwitchPolicy(
  new URLSearchParams()
).policy;

// The policy that decides on message: the fallback when the server does not
// report delivery counts.
export function policyFor(
  policy: SwitchPolicy,
  message: StatsMessage
): SwitchPolicy {
  return message.delivery == null && policy.fallback != null
    ? policy.fallback
    : policy;
}

// Both metrics are percentages where more is worse, so a second in which
// nothing arrived counts as 100%.
const STALLED_VALUE = 100;

export function switchMetricValue(
  policy: SwitchPolicy,
  sample: StatsSample
): number | null {
  return sample.stalled ? STALLED_VALUE : metricRules[policy.metric].value(sample);
}

// How a value compares with the policy's thresholds, for the status display.
export type MetricLevel = "good" | "warning" | "bad";

export function metricLevel(policy: SwitchPolicy, value: number): MetricLevel {
  const rule = metricRules[policy.metric];
  if (rule.isBad(value, policy)) return "bad";
  return rule.isGood(value, policy) ? "good" : "warning";
}

export const metricLabels: Record<SwitchMetric, string> = {
  retrans: "Retrans",
  loss: "Loss",
};

export function historySize(policy: SwitchPolicy): number {
  return Math.max(policy.offlineSamples, policy.onlineSamples);
}

export type ConnectionQuality = "unknown" | "good" | "poor";

// history holds the most recent metric values, oldest first.
export function nextConnectionQuality(
  current: ConnectionQuality,
  history: number[],
  policy: SwitchPolicy
): ConnectionQuality {
  const rule = metricRules[policy.metric];

  if (current === "poor") {
    const window = history.slice(-policy.onlineSamples);
    const recovered =
      window.length === policy.onlineSamples &&
      window.every((value) => rule.isGood(value, policy));
    return recovered ? "good" : "poor";
  }

  if (history.length < policy.offlineSamples) {
    return current;
  }
  // Both "unknown" and "good" only drop to "poor" when the whole offline
  // window is bad.
  const window = history.slice(-policy.offlineSamples);
  return window.every((value) => rule.isBad(value, policy)) ? "poor" : "good";
}
