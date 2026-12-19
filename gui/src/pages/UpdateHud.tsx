import { useEffect, useRef, useState } from "react";
import { invoke } from "@tauri-apps/api/core";

export interface HudStatus {
  from: string;
  to: string;
  progress: number;
  step: string;
  done: boolean;
  ok: boolean;
}

const INITIAL: HudStatus = {
  from: "",
  to: "",
  progress: 5,
  step: "正在准备更新…",
  done: false,
  ok: true,
};

const POLL_MS = 150;
const SUCCESS_CLOSE_MS = 900;
const ERROR_CLOSE_MS = 15_000;
const STALE_TIMEOUT_MS = 180_000;

/**
 * Minimal floating progress window rendered when nyatunnel-gui is launched outside the app bundle
 * with `--update-hud`. Polls the updater's status file so progress remains visible across main app
 * exit and relaunch.
 */
export function UpdateHud() {
  const [status, setStatus] = useState<HudStatus>(INITIAL);
  const lastRaw = useRef("");
  const lastChange = useRef(Date.now());
  const finished = useRef(false);

  const closeHud = () => {
    void invoke("hud_close").catch(() => window.close());
  };

  useEffect(() => {
    let closeTimer: ReturnType<typeof setTimeout> | undefined;
    let alive = true;

    async function poll() {
      if (!alive || finished.current) return;
      try {
        const next = await invoke<HudStatus>("hud_status");
        if (!alive || finished.current) return;
        const raw = JSON.stringify(next);
        if (raw !== lastRaw.current) {
          lastRaw.current = raw;
          lastChange.current = Date.now();
          setStatus(next);
        }
        if (next.done) {
          finished.current = true;
          closeTimer = setTimeout(closeHud, next.ok ? SUCCESS_CLOSE_MS : ERROR_CLOSE_MS);
          return;
        }
      } catch {
        // Ignore transient IPC errors while closing.
      }
      if (Date.now() - lastChange.current > STALE_TIMEOUT_MS) {
        finished.current = true;
        closeHud();
      }
    }

    void poll();
    const interval = setInterval(() => void poll(), POLL_MS);
    return () => {
      alive = false;
      clearInterval(interval);
      if (closeTimer) clearTimeout(closeTimer);
    };
  }, []);

  const pct = Math.max(0, Math.min(100, status.done && status.ok ? 100 : status.progress));
  const versionText =
    status.from && status.to
      ? `${status.from} → ${status.to}`
      : status.to
        ? `目标版本 ${status.to}`
        : "正在安装新版本";
  const stateClass = status.done ? (status.ok ? "ok" : "bad") : "";

  return (
    <div className="hud" data-tauri-drag-region>
      <div className="hud-top" data-tauri-drag-region>
        <img className="hud-icon" src="/logo.svg" alt="" draggable={false} data-tauri-drag-region />
        <div className="hud-head" data-tauri-drag-region>
          <div className="hud-title" data-tauri-drag-region>正在更新 NyaTunnel</div>
          <div className="hud-ver mono" data-tauri-drag-region>{versionText}</div>
        </div>
      </div>
      <div className="hud-bar" role="progressbar" aria-valuenow={pct} aria-valuemin={0} aria-valuemax={100}>
        <div className={`hud-fill ${stateClass}`} style={{ width: `${pct}%` }} />
      </div>
      <div className="hud-foot">
        <div className={`hud-step ${stateClass}`} title={status.step}>{status.step}</div>
        {status.done && !status.ok && (
          <button className="btn sm" type="button" onClick={closeHud}>关闭</button>
        )}
      </div>
    </div>
  );
}
