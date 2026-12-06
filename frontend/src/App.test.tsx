import { act, render } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import App from "./App";
import { FakeWebSocket, StatsStream } from "./test/helpers";

vi.mock("./Graph", () => ({
  Graph: () => <div data-testid="graph" />,
}));

function renderApp(query: string) {
  window.history.replaceState(null, "", `/app${query}`);
  const setCurrentScene = vi.fn();
  vi.stubGlobal("obsstudio", { setCurrentScene });
  const view = render(<App />);
  return { setCurrentScene, ...view };
}

let stream: StatsStream;

function sendStats(
  retransRate: number,
  count = 1,
  loss: { lossRate?: number; stalled?: boolean; withoutDelivery?: boolean } = {}
) {
  for (let i = 0; i < count; i++) {
    act(() => {
      FakeWebSocket.latest().receive(
        JSON.stringify(
          stream.next({ retransRate, ...loss, bitrate: 5, rtt: 40 })
        )
      );
      vi.advanceTimersByTime(1000);
    });
  }
}

describe("App", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    FakeWebSocket.reset();
    vi.stubGlobal("WebSocket", FakeWebSocket);
    vi.spyOn(console, "log").mockImplementation(() => {});
    stream = new StatsStream();
  });

  it("connects to the WebSocket port from the query string", () => {
    renderApp("?wsport=1234");
    expect(FakeWebSocket.latest().url).toBe("ws://localhost:1234/ws");
  });

  it("defaults to port 8888", () => {
    renderApp("");
    expect(FakeWebSocket.latest().url).toBe("ws://localhost:8888/ws");
  });

  it("switches between the configured scenes", () => {
    const { setCurrentScene } = renderApp(
      "?switchMetric=retrans&onlineSceneName=Live&offlineSceneName=BRB"
    );

    // The first message after connecting only sets the baseline.
    sendStats(0, 4);
    expect(setCurrentScene).toHaveBeenLastCalledWith("Live");

    sendStats(50, 3);
    expect(setCurrentScene).toHaveBeenLastCalledWith("BRB");

    act(() => {
      vi.advanceTimersByTime(6000);
    });
    expect(setCurrentScene).toHaveBeenLastCalledWith("BRB");

    // Reconnecting with a still-lossy link must not go back online.
    sendStats(50, 4);
    expect(setCurrentScene).not.toHaveBeenLastCalledWith("Live");

    sendStats(0, 3);
    expect(setCurrentScene).toHaveBeenLastCalledWith("Live");
  });

  it("shows the latest stats in the simple view", () => {
    const { container } = renderApp("?type=simple&switchMetric=retrans");

    sendStats(0);
    expect(container.textContent).toContain("5.0Mbps");
    expect(container.textContent).toContain("40ms");
    expect(container.textContent).toContain("-%");

    sendStats(12);
    expect(container.textContent).toContain("12.0%");
  });

  it("shows the rate that decides the scene switch in loss mode", () => {
    const { container } = renderApp("?type=simple&switchMetric=loss");

    sendStats(0);
    sendStats(40, 1, { lossRate: 3 });
    expect(container.textContent).toContain("3.0%");
    expect(container.textContent).not.toContain("40.0%");

    sendStats(0, 1, { stalled: true });
    expect(container.textContent).toContain("100.0%");
  });

  it("colors the status dot by the configured thresholds", () => {
    const { container } = renderApp(
      "?type=simple&switchMetric=retrans&retransOfflinePercent=45&retransOnlinePercent=10"
    );
    const dot = () =>
      (container.firstElementChild!.firstElementChild as HTMLElement).style
        .backgroundColor;

    sendStats(0);
    sendStats(5);
    expect(dot()).toBe("rgb(139, 195, 74)");
    sendStats(30);
    expect(dot()).toBe("rgb(255, 193, 7)");
    sendStats(45);
    expect(dot()).toBe("rgb(229, 115, 115)");
  });

  it("uses the configured retransmission thresholds for both scene transitions", () => {
    const { setCurrentScene } = renderApp(
      "?switchMetric=retrans&retransOfflinePercent=45&retransOnlinePercent=10"
    );

    sendStats(0, 4);
    expect(setCurrentScene).toHaveBeenLastCalledWith("ONLINE");
    sendStats(35, 4);
    expect(setCurrentScene).not.toHaveBeenCalledWith("OFFLINE");

    sendStats(45, 3);
    expect(setCurrentScene).toHaveBeenLastCalledWith("OFFLINE");
    sendStats(10, 3);
    expect(setCurrentScene).toHaveBeenLastCalledWith("OFFLINE");
    sendStats(8, 3);
    expect(setCurrentScene).toHaveBeenLastCalledWith("ONLINE");
  });

  it.each([
    "?switchMetric=retrans&retransOfflinePercent=30&retransOnlinePercent=30",
    "?switchMetric=retrans&retransOfflinePercent=&retransOnlinePercent=oops",
  ])("falls back to the default thresholds for %s", (query) => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    const { setCurrentScene } = renderApp(query);
    expect(warn).toHaveBeenCalledOnce();
    sendStats(0, 4);
    sendStats(20, 3);
    expect(setCurrentScene).toHaveBeenLastCalledWith("OFFLINE");
    sendStats(5, 3);
    expect(setCurrentScene).toHaveBeenLastCalledWith("OFFLINE");
    sendStats(4, 3);
    expect(setCurrentScene).toHaveBeenLastCalledWith("ONLINE");
  });

  it("switches on unrecovered loss by default", () => {
    const { setCurrentScene } = renderApp("");

    sendStats(0, 4);
    expect(setCurrentScene).toHaveBeenLastCalledWith("ONLINE");
    sendStats(40, 5, { lossRate: 2 });
    expect(setCurrentScene).not.toHaveBeenCalledWith("OFFLINE");

    sendStats(40, 3, { lossRate: 10 });
    expect(setCurrentScene).toHaveBeenLastCalledWith("OFFLINE");
    sendStats(40, 3, { lossRate: 1.9 });
    expect(setCurrentScene).toHaveBeenLastCalledWith("ONLINE");
  });

  it("stays online through recovered retransmissions in loss mode", () => {
    const { setCurrentScene } = renderApp(
      "?switchMetric=loss&lossOfflinePercent=20&lossOnlinePercent=5"
    );

    sendStats(0, 4);
    expect(setCurrentScene).toHaveBeenLastCalledWith("ONLINE");
    sendStats(40, 5, { lossRate: 2 });
    expect(setCurrentScene).not.toHaveBeenCalledWith("OFFLINE");

    sendStats(40, 3, { lossRate: 20 });
    expect(setCurrentScene).toHaveBeenLastCalledWith("OFFLINE");
    sendStats(0, 3, { lossRate: 5 });
    expect(setCurrentScene).toHaveBeenLastCalledWith("OFFLINE");
    sendStats(0, 3, { lossRate: 4 });
    expect(setCurrentScene).toHaveBeenLastCalledWith("ONLINE");
  });

  it("goes offline when the stream stalls for the offline delay", () => {
    const { setCurrentScene } = renderApp("");

    sendStats(0, 4);
    sendStats(0, 2, { stalled: true });
    expect(setCurrentScene).not.toHaveBeenCalledWith("OFFLINE");
    sendStats(0, 1, { stalled: true });
    expect(setCurrentScene).toHaveBeenLastCalledWith("OFFLINE");

    sendStats(0, 3);
    expect(setCurrentScene).toHaveBeenLastCalledWith("ONLINE");
  });

  it("switches on retransmissions in loss mode when the server does not report loss", () => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    const { setCurrentScene, container } = renderApp(
      "?type=simple&switchMetric=loss&retransOfflinePercent=45&retransOnlinePercent=10"
    );
    const olderServer = { withoutDelivery: true };

    sendStats(0, 4, olderServer);
    expect(setCurrentScene).toHaveBeenLastCalledWith("ONLINE");
    expect(warn).toHaveBeenCalledOnce();
    expect(warn.mock.calls[0][0]).toContain("retransmission");

    sendStats(0, 3, { ...olderServer, stalled: true });
    expect(setCurrentScene).toHaveBeenLastCalledWith("OFFLINE");
    sendStats(8, 3, olderServer);
    expect(setCurrentScene).toHaveBeenLastCalledWith("ONLINE");
    // The overlay shows the retransmission rate that now decides.
    expect(container.textContent).toContain("8.0%");

    sendStats(45, 3, olderServer);
    expect(setCurrentScene).toHaveBeenLastCalledWith("OFFLINE");
    expect(warn).toHaveBeenCalledOnce();
  });

  it("goes offline in loss mode when the stream stalls", () => {
    const { setCurrentScene } = renderApp("?switchMetric=loss");

    sendStats(0, 4);
    sendStats(0, 3, { stalled: true });
    expect(setCurrentScene).toHaveBeenLastCalledWith("OFFLINE");
  });

  it("waits the configured delays before switching", () => {
    const { setCurrentScene } = renderApp(
      "?switchMetric=retrans&offlineDelaySeconds=5&onlineDelaySeconds=2"
    );

    sendStats(0, 6);
    sendStats(50, 4);
    expect(setCurrentScene).not.toHaveBeenCalledWith("OFFLINE");
    sendStats(50);
    expect(setCurrentScene).toHaveBeenLastCalledWith("OFFLINE");

    sendStats(0);
    expect(setCurrentScene).toHaveBeenLastCalledWith("OFFLINE");
    sendStats(0);
    expect(setCurrentScene).toHaveBeenLastCalledWith("ONLINE");
  });

  it("logs a warning once for each ignored setting", () => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    renderApp("?switchMetric=bitrate&onlineDelaySeconds=0");
    sendStats(0, 5);

    expect(warn.mock.calls.map(([message]) => message)).toEqual([
      expect.stringContaining("switchMetric=bitrate"),
      expect.stringContaining("onlineDelaySeconds=0"),
    ]);
  });

  it("renders the graph view when requested", () => {
    const { getByTestId } = renderApp("?type=graph");
    expect(getByTestId("graph")).toBeTruthy();
  });

  it("renders nothing for type=none", () => {
    const { container } = renderApp("?type=none");
    sendStats(0);
    expect(container.innerHTML).toBe("");
  });
});
