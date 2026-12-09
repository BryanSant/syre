import { render, screen } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { AppContext, createAppContainer } from "../core/app-context";
import type { Worker } from "../core/models/syre.models";
import { MachineDetailModal } from "./MachineDetailModal";

describe("MachineDetailModal", () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('keeps "last seen" current while it stays open', async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval", "Date"] });
    vi.setSystemTime(new Date("2026-12-01T00:00:00Z"));
    const app = createAppContainer({ hostWindow: null });
    vi.spyOn(app.api, "request").mockRejectedValue(
      new Error("not in this test"),
    );
    const worker: Worker = {
      id: "w1",
      sid: "mw1",
      name: "box",
      host_group: "",
      os: "linux",
      arch: "amd64",
      isolation: "host",
      permission_mode: "sandboxed",
      tags: {},
      status: "online",
      agents: [],
      active_tasks: 0,
      last_seen_at: "2026-12-01T00:00:00Z",
      transport: "outbound",
      drained: false,
      agents_use_git_bash: false,
    };
    const { unmount } = render(() => (
      <AppContext value={app}>
        <MachineDetailModal worker={worker} onClose={() => {}} />
      </AppContext>
    ));
    expect(await screen.findByText("just now")).toBeInTheDocument();
    vi.advanceTimersByTime(3 * 60_000);
    flush();
    expect(screen.getByText("3 min ago")).toBeInTheDocument();
    unmount();
    app.dispose();
  });

  it("says a guest machine is started as a guest on its host, not on the hub machine (F10)", async () => {
    const app = createAppContainer({ hostWindow: null });
    vi.spyOn(app.api, "getWorkerDaemon").mockReturnValue(
      new Promise(() => undefined),
    );
    app.fleet.upsertWorker({
      id: "host-1",
      name: "bocaminipc",
      status: "online",
    } as Worker);
    const guest = {
      id: "g-1",
      name: "ubuntu",
      status: "offline",
      launch: "guest",
      parent_worker_id: "host-1",
      guest_kind: "wsl",
      guest_target: "Ubuntu-24.04",
    } as Worker;
    const { unmount } = render(() => (
      <AppContext value={app}>
        <MachineDetailModal worker={guest} onClose={() => undefined} />
      </AppContext>
    ));
    const row = await screen.findByTestId("worker-launch");
    expect(row.textContent).toContain(
      "as a wsl guest (Ubuntu-24.04) on bocaminipc",
    );
    unmount();
    app.dispose();
  });
});
