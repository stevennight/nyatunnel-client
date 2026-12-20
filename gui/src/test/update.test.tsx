import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { App } from "../App";
import { UpdateHud } from "../pages/UpdateHud";
import type { CoreState } from "../api";
import { ToastProvider } from "../components/ui";
import { enrolled } from "./fixtures";
import { coreCalls, calls, mockCommands } from "./tauri";

const newer = {
  current: "0.1.1",
  latest: "0.1.2",
  newer: true,
  url: "https://github.com/stevennight/nyatunnel-client/releases/tag/v0.1.2"
};

function start(state: CoreState, installUpdate: unknown = "nsis", updateInfo: unknown = newer) {
  mockCommands({
    core_status: { state: "running", version: "v0.1.1", restarts: 0 },
    take_pending_links: [],
    "GET /v1/state": state,
    "GET /v1/logs": { lines: [] },
    "GET /v1/update": updateInfo,
    autostart_status: false,
    install_update: installUpdate
  });
  render(
    <ToastProvider>
      <App />
    </ToastProvider>
  );
}

const installs = () => calls.filter((c) => c.cmd === "install_update").length;

describe("automatic updates", () => {
  beforeEach(() => {
    vi.stubEnv("DEV", false);
    localStorage.clear();
  });
  afterEach(() => {
    vi.unstubAllEnvs();
  });

  it("downloads and installs a newer release without asking", async () => {
    start(enrolled());
    expect(await screen.findByTestId("installing")).toHaveTextContent("正在下载并安装 NyaTunnel 0.1.2");
    expect(installs()).toBe(1);
  });

  it("offers a retry when installing fails", async () => {
    start(enrolled(), () => {
      throw { error: "update_download_failed", message: "checksum mismatch: refusing to install" };
    });
    expect(await screen.findByText(/自动更新失败：checksum mismatch/)).toBeInTheDocument();
    await userEvent.setup().click(screen.getByRole("button", { name: "重试" }));
    await waitFor(() => expect(installs()).toBe(2));
  });

  it("waits for the user when automatic updates are off", async () => {
    localStorage.setItem("nyatunnel.autoUpdate", "off");
    start(enrolled());
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "设置 · 有新版本" }));
    expect(screen.getByRole("checkbox", { name: "自动下载并安装新版本" })).not.toBeChecked();
    expect(installs()).toBe(0);

    await user.click(screen.getByRole("button", { name: "立即更新" }));
    expect(await screen.findByTestId("installing")).toBeInTheDocument();
    expect(installs()).toBe(1);
  });

  it("remembers the setting", async () => {
    localStorage.setItem("nyatunnel.autoUpdate", "off");
    start(enrolled());
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "设置 · 有新版本" }));
    await user.click(screen.getByRole("checkbox", { name: "自动下载并安装新版本" }));
    expect(localStorage.getItem("nyatunnel.autoUpdate")).toBe("on");
  });

  it("waits while a system service still runs the app's own core", async () => {
    start(enrolled({ service: { running: true, server: "https://old.example.net", deviceId: "dev_9", deviceName: "nas", sharesCore: true } }));
    expect(await screen.findByRole("button", { name: "设置 · 有新版本" })).toBeInTheDocument();
    expect(installs()).toBe(0);
  });

  it("still updates the app when the service has its own copy", async () => {
    start(enrolled({ service: { running: true, server: "https://old.example.net", deviceId: "dev_9", deviceName: "nas" } }));
    expect(await screen.findByTestId("installing")).toBeInTheDocument();
    expect(installs()).toBe(1);
  });

  it("reports a rolled-back update and does not retry that version for a day", async () => {
    const at = new Date(Date.now() - 60_000).toISOString();
    start(enrolled(), "nsis", {
      ...newer,
      lastAttempt: { from: "0.1.1", to: "0.1.2", ok: false, rolledBack: true, error: "新版本 0.1.2 在 2m0s 内没有启动", at }
    });
    const banner = await screen.findByTestId("update-rolled-back");
    expect(banner).toHaveTextContent("已恢复为 0.1.1");
    expect(installs()).toBe(0);
    await userEvent.setup().click(screen.getByRole("button", { name: "知道了" }));
    await waitFor(() => expect(screen.queryByTestId("update-rolled-back")).toBeNull());
    expect(localStorage.getItem("nyatunnel.updateResultSeen")).toBe(at);
  });

  it("says so once after an unattended update", async () => {
    const at = new Date(Date.now() - 60_000).toISOString();
    start(enrolled(), "nsis", { current: "0.1.2", latest: "0.1.2", newer: false, url: "", lastAttempt: { from: "0.1.1", to: "0.1.2", ok: true, at } });
    expect(await screen.findByText("已自动更新到 0.1.2")).toBeInTheDocument();
    expect(localStorage.getItem("nyatunnel.updateResultSeen")).toBe(at);
  });

  it("renders update progress and error close button in the detached HUD", async () => {
    mockCommands({
      hud_status: {
        from: "0.1.8",
        to: "0.1.9",
        progress: 100,
        step: "更新失败，已恢复到 0.1.8",
        done: true,
        ok: false
      },
      hud_close: null
    });
    render(<UpdateHud />);
    expect(await screen.findByText("0.1.8 → 0.1.9")).toBeInTheDocument();
    expect(screen.getByText("更新失败，已恢复到 0.1.8")).toBeInTheDocument();
    await userEvent.setup().click(screen.getByRole("button", { name: "关闭" }));
    expect(calls.some((c) => c.cmd === "hud_close")).toBe(true);
  });

  it("switches update channel, persists it via daemon API, and refreshes update status", async () => {
    localStorage.setItem("nyatunnel.autoUpdate", "off");
    let currentChannel: "stable" | "beta" = "stable";
    mockCommands({
      core_status: { state: "running", version: "v0.1.10", restarts: 0 },
      take_pending_links: [],
      "GET /v1/state": () => enrolled({ version: "v0.1.10", updateChannel: currentChannel }),
      "GET /v1/logs": { lines: [] },
      "GET /v1/update": () =>
        currentChannel === "beta"
          ? {
              current: "0.1.10",
              latest: "0.1.11-beta.2",
              newer: true,
              channel: "beta",
              url: "https://github.com/stevennight/nyatunnel-client/releases/tag/v0.1.11-beta.2"
            }
          : {
              current: "0.1.10",
              latest: "0.1.10",
              newer: false,
              channel: "stable",
              url: "https://github.com/stevennight/nyatunnel-client/releases/tag/v0.1.10"
            },
      "POST /v1/update/channel": (args: Record<string, unknown>) => {
        const body = args.body as { channel: "stable" | "beta" };
        currentChannel = body.channel;
        return { channel: currentChannel };
      },
      autostart_status: false,
      install_update: "nsis"
    });
    render(
      <ToastProvider>
        <App />
      </ToastProvider>
    );

    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "设置" }));
    const select = screen.getByLabelText("更新通道") as HTMLSelectElement;
    expect(select.value).toBe("stable");
    expect(screen.queryByTestId("update-available")).toBeNull();

    // Switch to beta -> saves channel and refreshes update check, showing the beta release.
    await user.selectOptions(select, "beta");
    expect(await screen.findByTestId("update-available")).toHaveTextContent("发现新版本 0.1.11-beta.2");
    expect(select.value).toBe("beta");
    expect(coreCalls().some((c) => c.key === "POST /v1/update/channel" && (c.body as { channel?: string })?.channel === "beta")).toBe(true);

    // Switch back to stable -> clears beta update and reports up-to-date.
    await user.selectOptions(select, "stable");
    await waitFor(() => expect(screen.queryByTestId("update-available")).toBeNull());
    expect(await screen.findByText("已是最新版本")).toBeInTheDocument();
    expect(select.value).toBe("stable");
  });

  it("defaults the update channel selector to beta on prerelease builds when unset", async () => {
    localStorage.setItem("nyatunnel.autoUpdate", "off");
    start(enrolled({ version: "v0.1.11-beta.1" }), "nsis", {
      current: "0.1.11-beta.1",
      latest: "0.1.11-beta.1",
      newer: false,
      url: ""
    });
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "设置" }));
    expect((screen.getByLabelText("更新通道") as HTMLSelectElement).value).toBe("beta");
  });
});
