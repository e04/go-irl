import { useState, useEffect, useRef } from "react";
import { WebSocketMessageSchema } from "./types";
import { type StatsMessage, type StatsSample, toSample } from "./stats";
import {
  type ConnectionQuality,
  type SwitchPolicy,
  defaultSwitchPolicy,
  historySize,
  nextConnectionQuality,
  policyFor,
  switchMetricValue,
} from "./connectionQuality";

// Stats arrive about once per second; keep a bit more than the graph window.
const MAX_SAMPLES = 120;
const CONNECTION_WAIT_TIME = 5000;
const RECONNECT_DELAY = 1000;
// Re-render periodically so disconnection is detected even without messages.
const TICK_INTERVAL = 500;

export function useWebSocket({
  url,
  switchPolicy = defaultSwitchPolicy,
  onConnected,
  onDisconnected,
  onPoorConnection,
  onGoodConnection,
}: {
  url: string;
  switchPolicy?: SwitchPolicy;
  onConnected?: () => void;
  onDisconnected?: () => void;
  onPoorConnection?: () => void;
  onGoodConnection?: () => void;
}) {
  const [samples, setSamples] = useState<StatsSample[]>([]);
  const [, setTick] = useState(0);
  const socket = useRef<WebSocket | null>(null);
  const lastReceivedTime = useRef<number>(0);
  const previousConnectionState = useRef<boolean | null>(null);
  // Rates are derived from the accumulated counters of consecutive messages.
  const previousMessage = useRef<StatsMessage | null>(null);

  // The policy deciding the scene: switchPolicy, or its fallback while the
  // server does not report what switchPolicy needs. Rendered so the overlay
  // shows the value the switch reacts to.
  const [activePolicy, setActivePolicy] = useState(switchPolicy);
  const activePolicyRef = useRef(switchPolicy);
  // Recent values of the active policy's metric, oldest first.
  const metricHistory = useRef<number[]>([]);
  // "unknown" until enough samples arrive after (re)connecting. Scene
  // switching to online only happens via a transition to "good", so a
  // reconnect with a still-lossy link does not flip back to the online scene.
  const connectionQualityRef = useRef<ConnectionQuality>("unknown");

  const connect = () => {
    if (socket.current) {
      return;
    }
    socket.current = new WebSocket(url);
    socket.current.addEventListener("message", handleMessage);
    socket.current.addEventListener("close", handleClose);
  };

  const activatePolicy = (policy: SwitchPolicy) => {
    if (policy === activePolicyRef.current) {
      return;
    }
    if (policy === switchPolicy.fallback) {
      console.warn(
        "go-irl does not report unrecovered loss, so the scene switches on the retransmission rate instead. Update go-irl on the server to switch on loss."
      );
    }
    // Values of different metrics must not decide together.
    metricHistory.current = [];
    activePolicyRef.current = policy;
    setActivePolicy(policy);
  };

  const updateConnectionQuality = (value: number) => {
    const policy = activePolicyRef.current;
    metricHistory.current.push(value);
    if (metricHistory.current.length > historySize(policy)) {
      metricHistory.current.shift();
    }

    const next = nextConnectionQuality(
      connectionQualityRef.current,
      metricHistory.current,
      policy
    );
    if (next === connectionQualityRef.current) {
      return;
    }
    connectionQualityRef.current = next;
    if (next === "poor") {
      onPoorConnection?.();
    } else if (next === "good") {
      onGoodConnection?.();
    }
  };

  const handleMessage = (event: MessageEvent) => {
    let data: unknown;
    try {
      data = JSON.parse(event.data);
    } catch (e) {
      console.error(e);
      return;
    }
    const parsed = WebSocketMessageSchema.safeParse(data);
    if (!parsed.success) {
      console.error(parsed.error.errors);
      return;
    }
    if (parsed.data.type !== "reader") {
      // Ignore non-reader messages
      return;
    }

    const now = Date.now();
    const sample = toSample(parsed.data, previousMessage.current, now);
    previousMessage.current = parsed.data;
    activatePolicy(policyFor(switchPolicy, parsed.data));
    const value = switchMetricValue(activePolicyRef.current, sample);
    if (value !== null) {
      updateConnectionQuality(value);
    }

    lastReceivedTime.current = now;

    setSamples((prev) => {
      const next = [...prev, sample];
      if (next.length > MAX_SAMPLES) next.shift();
      return next;
    });
  };

  const handleClose = () => {
    socket.current?.removeEventListener("message", handleMessage);
    socket.current?.removeEventListener("close", handleClose);
    socket.current = null;
    setTimeout(() => connect(), RECONNECT_DELAY);
  };

  useEffect(() => {
    const intervalId = setInterval(() => {
      setTick((tick) => tick + 1);
    }, TICK_INTERVAL);

    return () => clearInterval(intervalId);
  }, []);

  useEffect(() => {
    connect();

    return () => {
      handleClose();
    };
  }, []);

  const isDisconnected =
    Date.now() - lastReceivedTime.current > CONNECTION_WAIT_TIME;

  useEffect(() => {
    const currentDisconnectedState = isDisconnected;

    if (previousConnectionState.current !== null) {
      if (
        previousConnectionState.current === false &&
        currentDisconnectedState === true
      ) {
        // Stale samples must not decide the scene after reconnecting.
        metricHistory.current = [];
        previousMessage.current = null;
        connectionQualityRef.current = "unknown";
        onDisconnected?.();
      } else if (
        previousConnectionState.current === true &&
        currentDisconnectedState === false
      ) {
        onConnected?.();
      }
    }

    previousConnectionState.current = currentDisconnectedState;
  }, [
    isDisconnected,
    onConnected,
    onDisconnected,
    onPoorConnection,
    onGoodConnection,
  ]);

  return { samples, isDisconnected, activePolicy };
}
