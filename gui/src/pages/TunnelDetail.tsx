import { useEffect, useState, type FormEvent } from "react";
import { api, type LocalScheme, type LogLine, type Tunnel } from "../api";
import { ConfirmDialog, copyText, useNotify } from "../components/ui";
import { LogView } from "../components/LogView";
import { openExternal } from "../open";
import { errorMessage, expiryLabel, formatLocalTarget, formatTime, isLoopback, isOpenable, isValidPort, tunnelStatus, typeLabel } from "../util";
import { ConfirmTunnelButton, lockText, PauseSwitch } from "./TunnelList";

/** Withdraws the confirmation: the device stops serving the tunnel until it is confirmed again. */
function RevokeConfirmation(props: { tunnel: Tunnel; onChanged: () => void }) {
  const t = props.tunnel;
  const notify = useNotify();
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);

  async function revoke() {
    setBusy(true);
    try {
      await api.unconfirmTunnel(t.id);
      notify(`已撤销 ${t.name} 的确认`, "ok");
      setOpen(false);
      props.onChanged();
    } catch (e) {
      notify(errorMessage(e), "bad");
    } finally {
      setBusy(false);
    }
  }

  return (
    <>
      <button className="btn sm" onClick={() => setOpen(true)}>撤销确认</button>
      {open && (
        <ConfirmDialog title={`撤销 ${t.name} 的确认`} confirmLabel="撤销" danger busy={busy} onConfirm={revoke} onCancel={() => setOpen(false)}>
          <p>本机会立即停止转发这个隧道，管理员那边会显示“等待设备确认”。需要时可以重新确认。</p>
        </ConfirmDialog>
      )}
    </>
  );
}

function LocalTargetForm(props: { tunnel: Tunnel; onChanged: () => void }) {
  const t = props.tunnel;
  const isWeb = t.type === "https";
  const notify = useNotify();
  const origScheme = (t.localScheme || "http") as LocalScheme;
  const origHttpsPort = t.localHttpsPort && t.localHttpsPort > 0 ? String(t.localHttpsPort) : "";
  const origPath = t.localPath || "";
  const origSkip = Boolean(t.localTlsSkipVerify);

  const [scheme, setScheme] = useState<LocalScheme>(origScheme);
  const [ip, setIp] = useState(t.localIp);
  const [port, setPort] = useState(String(t.localPort));
  const [httpsPort, setHttpsPort] = useState(origHttpsPort);
  const [path, setPath] = useState(origPath);
  const [skipVerify, setSkipVerify] = useState(origSkip);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  // Follow server-side changes while the form is untouched.
  useEffect(() => {
    setScheme((t.localScheme || "http") as LocalScheme);
    setIp(t.localIp);
    setPort(String(t.localPort));
    setHttpsPort(t.localHttpsPort && t.localHttpsPort > 0 ? String(t.localHttpsPort) : "");
    setPath(t.localPath || "");
    setSkipVerify(Boolean(t.localTlsSkipVerify));
  }, [t.localScheme, t.localIp, t.localPort, t.localHttpsPort, t.localPath, t.localTlsSkipVerify]);

  const portNum = port.trim() ? Number(port) : (isWeb ? (scheme === "https" ? 443 : 80) : NaN);
  const httpsPortNum = httpsPort.trim() ? Number(httpsPort) : 443;
  const ipTrim = ip.trim();
  const pathTrim = path.trim();
  const ipError = !ipTrim
    ? "请填写本地地址"
    : t.permissions.loopbackOnly && !isLoopback(ipTrim)
      ? "该隧道只允许本机回环地址"
      : "";
  const portError = (!isWeb || port.trim()) && !isValidPort(Number(port))
    ? "端口应为 1–65535"
    : isWeb && scheme === "auto" && httpsPort.trim() && !isValidPort(Number(httpsPort))
      ? "HTTPS 端口应为 1–65535"
      : isWeb && pathTrim && !pathTrim.startsWith("/")
        ? "子路径必须以 / 开头"
        : "";
  const dirty =
    ipTrim !== t.localIp ||
    portNum !== t.localPort ||
    (isWeb &&
      (scheme !== origScheme ||
        (scheme === "auto" && httpsPortNum !== (t.localHttpsPort || 443)) ||
        pathTrim !== origPath ||
        skipVerify !== origSkip));

  async function save(e: FormEvent) {
    e.preventDefault();
    if (ipError || portError || !dirty) return;
    setBusy(true);
    setError("");
    try {
      const change: Parameters<typeof api.updateTunnel>[1] = {};
      if (ipTrim !== t.localIp) change.localIp = ipTrim;
      if (portNum !== t.localPort) change.localPort = portNum;
      if (isWeb) {
        if (scheme !== origScheme) change.localScheme = scheme;
        if (scheme === "auto" && httpsPortNum !== (t.localHttpsPort || 443)) change.localHttpsPort = httpsPortNum;
        if (pathTrim !== origPath) change.localPath = pathTrim;
        if (skipVerify !== origSkip) change.localTlsSkipVerify = skipVerify;
      }
      await api.updateTunnel(t.id, change);
      notify("本地目标已更新", "ok");
      props.onChanged();
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <form className="card form" onSubmit={save} data-testid="local-edit">
      <div className="k" style={{ marginBottom: 6 }}>本地目标</div>
      {isWeb && (
        <div className="inline" style={{ marginBottom: 8 }}>
          <select className="inp" aria-label="上游协议" value={scheme} onChange={(e) => setScheme(e.target.value as LocalScheme)}>
            <option value="http">HTTP</option>
            <option value="https">HTTPS</option>
            <option value="auto">协议透传</option>
          </select>
        </div>
      )}
      <div className="inline" style={{ flexWrap: "wrap" }}>
        <input
          className="inp mono"
          aria-label="本地地址"
          value={ip}
          aria-invalid={Boolean(ipError)}
          onChange={(e) => setIp(e.target.value)}
        />
        <span>{isWeb && scheme === "auto" ? "HTTP:" : ":"}</span>
        <input
          className="inp mono"
          aria-label="本地端口"
          inputMode="numeric"
          value={port}
          placeholder={isWeb ? (scheme === "https" ? "443" : "80") : ""}
          aria-invalid={Boolean(portError)}
          onChange={(e) => setPort(e.target.value.replace(/[^\d]/g, ""))}
          style={{ width: 84 }}
        />
        {isWeb && scheme === "auto" && (
          <>
            <span>HTTPS:</span>
            <input
              className="inp mono"
              aria-label="HTTPS 端口"
              inputMode="numeric"
              value={httpsPort}
              placeholder="443"
              onChange={(e) => setHttpsPort(e.target.value.replace(/[^\d]/g, ""))}
              style={{ width: 84 }}
            />
          </>
        )}
      </div>
      {isWeb && (
        <>
          <div style={{ marginTop: 8 }}>
            <input
              className="inp mono"
              aria-label="子路径"
              value={path}
              placeholder="子路径（可选，如 /subpath）"
              onChange={(e) => setPath(e.target.value)}
              style={{ width: "100%" }}
            />
          </div>
          {(scheme === "https" || scheme === "auto") && (
            <label className="inline" style={{ marginTop: 8, fontSize: 12 }}>
              <input type="checkbox" checked={skipVerify} onChange={(e) => setSkipVerify(e.target.checked)} />
              跳过上游 TLS 证书校验
            </label>
          )}
        </>
      )}
      {t.permissions.loopbackOnly && (
        <div className="hint" style={{ marginTop: 6 }}>该隧道只允许本机回环地址（127.0.0.1、::1、localhost）。</div>
      )}
      {(ipError || portError) && <div className="err" style={{ marginTop: 6 }}>{ipError || portError}</div>}
      {error && <div className="err" style={{ marginTop: 6 }}>{error}</div>}
      <div className="inline" style={{ marginTop: 10 }}>
        <button className="btn p sm" type="submit" disabled={busy || !dirty || Boolean(ipError || portError)}>
          {busy ? "正在保存…" : "保存"}
        </button>
        {dirty && (
          <button
            type="button"
            className="btn sm"
            onClick={() => {
              setScheme(origScheme);
              setIp(t.localIp);
              setPort(String(t.localPort));
              setHttpsPort(origHttpsPort);
              setPath(origPath);
              setSkipVerify(origSkip);
            }}
          >
            还原
          </button>
        )}
      </div>
      <div className="hint" style={{ marginTop: 8 }}>修改会上报服务器并记录审计日志。</div>
    </form>
  );
}

export function TunnelDetail(props: {
  tunnel: Tunnel;
  error?: string;
  confirmed: boolean;
  logs: LogLine[];
  onBack: () => void;
  onChanged: () => void;
}) {
  const t = props.tunnel;
  const notify = useNotify();
  const status = tunnelStatus(t, props.error, props.confirmed);
  const expiry = expiryLabel(t.expiresAt);
  const lock = lockText(t);
  const related = props.logs.filter((l) => l.text.includes(t.name) || l.text.includes(t.id)).slice(-200);

  return (
    <>
      <div className="ttl">
        <h2>
          <button className="btn link" onClick={props.onBack} aria-label="返回" style={{ fontSize: 16 }}>←</button>{" "}
          {t.name} <span className={t.type === "https" ? "tag b" : "tag warn"}>{typeLabel(t.type)}</span>
        </h2>
        <div className="inline">
          <span className="hint">{status.kind === "ok" ? "运行中" : status.kind === "error" ? "异常" : status.label}</span>
          <PauseSwitch tunnel={t} onChanged={props.onChanged} />
        </div>
      </div>
      {!props.confirmed && (
        <div className="warnbox" data-testid="confirm-box">
          <div style={{ marginBottom: 8 }}>
            这个隧道还没有在本机确认，确认前不会接通。确认后，经公网入口 <b className="mono">{t.publicUrl}</b> 可以访问本机能连到的{" "}
            <b className="mono">{formatLocalTarget(t)}</b>。
          </div>
          <ConfirmTunnelButton tunnel={t} onChanged={props.onChanged} />
        </div>
      )}
      {props.confirmed && props.error && <div className="badbox">⚠ {props.error}</div>}
      <div className="grid2">
        <div className="card">
          <div className="k">公网入口（只读）</div>
          <div className="mono selectable" style={{ margin: "4px 0 6px" }}><b>{t.publicUrl}</b></div>
          <div className="inline" style={{ marginBottom: 10 }}>
            <button className="btn sm" onClick={async () => notify((await copyText(t.publicUrl)) ? "已复制公网地址" : "复制失败")}>复制</button>
            {isOpenable(t.publicUrl) && (
              <button className="btn sm" onClick={() => openExternal(t.publicUrl).catch((e) => notify(errorMessage(e), "bad"))}>在浏览器中打开</button>
            )}
          </div>
          <div className="k">访问策略（只读）</div>
          <div style={{ margin: "4px 0 10px" }}>{t.display?.accessPolicy || "无"}</div>
          <div className="k">限制（只读）</div>
          <div style={{ margin: "4px 0 10px" }}>{t.display?.limits || "无"}</div>
          <div className="k">到期</div>
          <div style={{ marginTop: 4 }}>{t.expiresAt ? `${formatTime(t.expiresAt)}（${expiry}）` : "长期"}</div>
        </div>
        {t.permissions.editLocal ? (
          <LocalTargetForm tunnel={t} onChanged={props.onChanged} />
        ) : (
          <div className="card" data-testid="local-readonly">
            <div className="k" style={{ marginBottom: 6 }}>本地目标（只读）</div>
            <div className="mono selectable"><b>{formatLocalTarget(t)}</b></div>
            <div className="hint" style={{ marginTop: 8 }}>管理员没有允许本机修改本地目标。</div>
          </div>
        )}
      </div>
      {lock && <div className="lockline" style={{ marginTop: 10 }}>🔐 {lock}</div>}
      {props.confirmed && (
        <div className="lockline" style={{ marginTop: 10 }} data-testid="confirmed-note">
          ✔ 已在本机确认当前本地目标；管理员修改类型或本地目标后需要重新确认。
          <RevokeConfirmation tunnel={t} onChanged={props.onChanged} />
        </div>
      )}
      <div className="k" style={{ margin: "14px 0 6px" }}>相关日志</div>
      <LogView lines={related} className="small" empty="暂无与此隧道相关的日志" />
    </>
  );
}
