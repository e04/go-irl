import {
  type SwitchPolicy,
  metricLevel,
  switchMetricValue,
} from "./connectionQuality";
import type { StatsSample } from "./stats";

const LEVEL_COLORS = {
  good: "#8BC34A",
  warning: "#FFC107",
  bad: "#E57373",
} as const;
const DISCONNECTED_COLOR = "#CFD8DC";

// The value that decides scene switching, so the overlay shows what the
// switch is reacting to.
export function displayedRate(
  policy: SwitchPolicy,
  sample: StatsSample | undefined
): number | null {
  return sample == null ? null : switchMetricValue(policy, sample);
}

export function statusColor(
  policy: SwitchPolicy,
  sample: StatsSample | undefined,
  isDisconnected: boolean
): string {
  if (isDisconnected) return DISCONNECTED_COLOR;
  const rate = displayedRate(policy, sample);
  return LEVEL_COLORS[rate == null ? "good" : metricLevel(policy, rate)];
}
