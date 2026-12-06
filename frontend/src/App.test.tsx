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

function sendStats(retransRate: number, count = 1) {
  for (let i = 0; i < count; i++) {
    act(() => {
      FakeWebSocket.latest().receive(
        JSON.stringify(stream.next({ retransRate, bitrate: 5, rtt: 40 }))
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
      "?onlineSceneName=Live&offlineSceneName=BRB"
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
    const { container } = renderApp("?type=simple");

    sendStats(0);
    expect(container.textContent).toContain("5.0Mbps");
    expect(container.textContent).toContain("40ms");
    expect(container.textContent).toContain("-%");

    sendStats(12);
    expect(container.textContent).toContain("12.0%");
  });

  it("uses the configured retransmission thresholds for both scene transitions", () => {
    const { setCurrentScene } = renderApp(
      "?retransOfflinePercent=45&retransOnlinePercent=10"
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
    "?retransOfflinePercent=30&retransOnlinePercent=30",
    "?retransOfflinePercent=&retransOnlinePercent=oops",
  ])("falls back to the default thresholds for %s", (query) => {
    const { setCurrentScene } = renderApp(query);
    sendStats(0, 4);
    sendStats(20, 3);
    expect(setCurrentScene).toHaveBeenLastCalledWith("OFFLINE");
    sendStats(5, 3);
    expect(setCurrentScene).toHaveBeenLastCalledWith("OFFLINE");
    sendStats(4, 3);
    expect(setCurrentScene).toHaveBeenLastCalledWith("ONLINE");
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
