//! Installing an update that the core downloaded and verified (SHA256SUMS of the GitHub release).
//!
//! The installer path comes from the core, never from the web view, and is only accepted when it
//! is a NyaTunnel installer inside the core's update directory.

use std::path::{Path, PathBuf};
use std::time::{Duration, SystemTime};

/// The directory the core downloads installers into (`update.UpdateDir()` on the Go side).
fn update_dir() -> PathBuf {
    std::env::temp_dir().join("NyaTunnel-update")
}

/// Lock file held by the unattended updater while replacing application files.
fn update_lock_path() -> PathBuf {
    update_dir().join("updating.lock")
}

/// Progress file polled by the detached update HUD window.
pub fn update_status_path() -> PathBuf {
    update_dir().join("update-status.json")
}

#[derive(Clone, Debug, serde::Serialize, serde::Deserialize, PartialEq, Eq)]
pub struct HudStatus {
    pub from: String,
    pub to: String,
    pub progress: u8,
    pub step: String,
    #[serde(default)]
    pub done: bool,
    #[serde(default = "default_ok")]
    pub ok: bool,
}

fn default_ok() -> bool {
    true
}

#[derive(Clone, Debug)]
pub struct HudLaunchArgs {
    pub status_path: PathBuf,
    pub from: String,
    pub to: String,
}

fn clean_ver(v: &str) -> String {
    v.trim().trim_start_matches('v').to_string()
}

/// Parses `--update-hud <status_path> [--from <from>] [--to <to>]` from process arguments.
pub fn parse_hud_args() -> Option<HudLaunchArgs> {
    parse_hud_args_from(std::env::args().collect())
}

fn parse_hud_args_from(args: Vec<String>) -> Option<HudLaunchArgs> {
    let arg_value = |flag: &str| -> Option<String> {
        let idx = args.iter().position(|a| a == flag)?;
        args.get(idx + 1).cloned()
    };
    let status_path = PathBuf::from(arg_value("--update-hud")?);
    let from = clean_ver(&arg_value("--from").unwrap_or_default());
    let to = clean_ver(&arg_value("--to").unwrap_or_default());
    Some(HudLaunchArgs {
        status_path,
        from,
        to,
    })
}

/// Atomically writes `status` to the shared `update-status.json` file.
pub fn write_status(from: &str, to: &str, progress: u8, step: impl Into<String>, done: bool, ok: bool) {
    let dir = update_dir();
    if std::fs::create_dir_all(&dir).is_err() {
        return;
    }
    let st = HudStatus {
        from: clean_ver(from),
        to: clean_ver(to),
        progress: progress.min(100),
        step: step.into(),
        done,
        ok,
    };
    let Ok(bytes) = serde_json::to_vec(&st) else {
        return;
    };
    let dst = update_status_path();
    let tmp = dir.join("update-status.json.tmp");
    if std::fs::write(&tmp, bytes).is_ok() {
        let _ = std::fs::rename(&tmp, &dst);
    }
}

/// Reads the latest HUD progress snapshot, falling back to the initial arguments if not yet written.
pub fn read_status(path: &Path, fallback_from: &str, fallback_to: &str) -> HudStatus {
    if let Ok(bytes) = std::fs::read(path) {
        if let Ok(mut st) = serde_json::from_slice::<HudStatus>(&bytes) {
            if st.from.is_empty() {
                st.from = clean_ver(fallback_from);
            }
            if st.to.is_empty() {
                st.to = clean_ver(fallback_to);
            }
            return st;
        }
    }
    HudStatus {
        from: clean_ver(fallback_from),
        to: clean_ver(fallback_to),
        progress: 5,
        step: "正在准备更新…".into(),
        done: false,
        ok: true,
    }
}

/// Copies the current GUI executable outside the app bundle / install directory and spawns it in
/// detached `--update-hud` mode so the progress window stays visible across app exit and relaunch.
pub fn launch_hud(from: &str, to: &str) {
    write_status(from, to, 5, "正在下载并校验安装包…", false, true);
    let status_path = update_status_path();
    let from_c = clean_ver(from);
    let to_c = clean_ver(to);
    if let Err(e) = spawn_detached_hud(&status_path, &from_c, &to_c) {
        eprintln!("[nyatunnel-gui] unable to launch update HUD: {e}");
    }
}

#[cfg(target_os = "macos")]
fn spawn_detached_hud(status_path: &Path, from: &str, to: &str) -> Result<(), String> {
    use std::os::unix::fs::PermissionsExt;
    use std::os::unix::process::CommandExt;
    use std::process::Stdio;

    let exe = std::env::current_exe().map_err(|e| e.to_string())?;
    let helper_app = update_dir().join("NyaTunnelUpdater.app");
    let contents = helper_app.join("Contents");
    let macos_dir = contents.join("MacOS");
    let hud_bin = macos_dir.join("nyatunnel-update-hud");

    let _ = std::fs::remove_dir_all(&helper_app);
    std::fs::create_dir_all(&macos_dir).map_err(|e| e.to_string())?;
    std::fs::copy(&exe, &hud_bin).map_err(|e| e.to_string())?;
    std::fs::set_permissions(&hud_bin, std::fs::Permissions::from_mode(0o755))
        .map_err(|e| e.to_string())?;

    let plist = r#"<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleExecutable</key>
  <string>nyatunnel-update-hud</string>
  <key>CFBundleIdentifier</key>
  <string>io.github.stevennight.nyatunnel.updater</string>
  <key>CFBundleName</key>
  <string>NyaTunnel Updater</string>
  <key>CFBundlePackageType</key>
  <string>APPL</string>
  <key>LSUIElement</key>
  <true/>
  <key>NSHighResolutionCapable</key>
  <true/>
</dict>
</plist>
"#;
    std::fs::write(contents.join("Info.plist"), plist).map_err(|e| e.to_string())?;
    let _ = std::process::Command::new("xattr")
        .args(["-dr", "com.apple.quarantine"])
        .arg(&helper_app)
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .status();

    std::process::Command::new(&hud_bin)
        .arg("--update-hud")
        .arg(status_path)
        .args(["--from", from, "--to", to])
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .process_group(0)
        .spawn()
        .map(|_| ())
        .map_err(|e| e.to_string())
}

#[cfg(windows)]
fn spawn_detached_hud(status_path: &Path, from: &str, to: &str) -> Result<(), String> {
    use std::os::windows::process::CommandExt;
    const CREATE_NEW_PROCESS_GROUP: u32 = 0x0000_0200;
    const CREATE_BREAKAWAY_FROM_JOB: u32 = 0x0100_0000;

    let exe = std::env::current_exe().map_err(|e| e.to_string())?;
    let dir = update_dir();
    std::fs::create_dir_all(&dir).map_err(|e| e.to_string())?;
    let hud_bin = dir.join("nyatunnel-update-hud.exe");
    std::fs::copy(&exe, &hud_bin).map_err(|e| e.to_string())?;
    let webview_dir = dir.join("hud-webview2");

    let spawn = |flags: u32| {
        std::process::Command::new(&hud_bin)
            .arg("--update-hud")
            .arg(status_path)
            .args(["--from", from, "--to", to])
            .env("WEBVIEW2_USER_DATA_FOLDER", &webview_dir)
            .creation_flags(flags)
            .spawn()
    };
    spawn(CREATE_NEW_PROCESS_GROUP | CREATE_BREAKAWAY_FROM_JOB)
        .or_else(|_| spawn(CREATE_NEW_PROCESS_GROUP))
        .map(|_| ())
        .map_err(|e| e.to_string())
}

#[cfg(all(unix, not(target_os = "macos")))]
fn spawn_detached_hud(status_path: &Path, from: &str, to: &str) -> Result<(), String> {
    use std::os::unix::fs::PermissionsExt;
    use std::os::unix::process::CommandExt;
    use std::process::Stdio;

    let exe = std::env::current_exe().map_err(|e| e.to_string())?;
    let dir = update_dir();
    std::fs::create_dir_all(&dir).map_err(|e| e.to_string())?;
    let hud_bin = dir.join("nyatunnel-update-hud");
    std::fs::copy(&exe, &hud_bin).map_err(|e| e.to_string())?;
    std::fs::set_permissions(&hud_bin, std::fs::Permissions::from_mode(0o755))
        .map_err(|e| e.to_string())?;

    std::process::Command::new(&hud_bin)
        .arg("--update-hud")
        .arg(status_path)
        .args(["--from", from, "--to", to])
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .process_group(0)
        .spawn()
        .map(|_| ())
        .map_err(|e| e.to_string())
}

/// Removes the staged HUD helper binary/bundle when the HUD exits (best-effort, Unix only).
pub fn cleanup_hud_self() {
    #[cfg(target_os = "macos")]
    {
        let helper_app = update_dir().join("NyaTunnelUpdater.app");
        if let Ok(exe) = std::env::current_exe() {
            if exe.starts_with(&helper_app) {
                let _ = std::fs::remove_dir_all(&helper_app);
            }
        }
    }
    #[cfg(all(unix, not(target_os = "macos")))]
    {
        let hud_bin = update_dir().join("nyatunnel-update-hud");
        if let Ok(exe) = std::env::current_exe() {
            if exe == hud_bin {
                let _ = std::fs::remove_file(&hud_bin);
            }
        }
    }
}

fn write_update_lock(pid: u32) {
    let dir = update_dir();
    let _ = std::fs::create_dir_all(&dir);
    let _ = std::fs::write(update_lock_path(), pid.to_string());
}

/// Reports whether an unattended update is currently replacing this app's files.
///
/// Called at startup before acquiring the single-instance lock or opening the database: if the
/// user manually clicks the app icon during an update, exiting immediately avoids fighting the
/// updater for file locks or the single-instance lock, and the updater will launch the new
/// version moments later.
pub fn is_update_in_progress() -> bool {
    lock_is_active(&update_lock_path())
}

fn lock_is_active(path: &Path) -> bool {
    let Ok(meta) = std::fs::metadata(path) else {
        return false;
    };
    if let Ok(modified) = meta.modified() {
        if let Ok(age) = SystemTime::now().duration_since(modified) {
            if age > Duration::from_secs(180) {
                return false;
            }
        }
    }
    let Ok(text) = std::fs::read_to_string(path) else {
        return false;
    };
    let Ok(pid) = text.trim().parse::<u32>() else {
        return false;
    };
    pid_is_alive(pid)
}

#[cfg(unix)]
fn pid_is_alive(pid: u32) -> bool {
    extern "C" {
        fn kill(pid: i32, sig: i32) -> i32;
    }
    if pid == 0 || pid > i32::MAX as u32 {
        return false;
    }
    // SAFETY: kill(pid, 0) only checks process existence without sending a signal.
    let rc = unsafe { kill(pid as i32, 0) };
    if rc == 0 {
        return true;
    }
    // EPERM (1 on macOS/Linux) means the process exists even if owned by another user.
    std::io::Error::last_os_error().raw_os_error() == Some(1)
}

#[cfg(windows)]
fn pid_is_alive(pid: u32) -> bool {
    const SYNCHRONIZE: u32 = 0x0010_0000;
    const WAIT_TIMEOUT: u32 = 0x0000_0102;
    extern "system" {
        fn OpenProcess(
            desired_access: u32,
            inherit_handle: i32,
            process_id: u32,
        ) -> *mut std::ffi::c_void;
        fn WaitForSingleObject(handle: *mut std::ffi::c_void, millis: u32) -> u32;
        fn CloseHandle(handle: *mut std::ffi::c_void) -> i32;
    }
    if pid == 0 {
        return false;
    }
    // SAFETY: Standard Win32 handle lifecycle to query whether pid is still running.
    unsafe {
        let h = OpenProcess(SYNCHRONIZE, 0, pid);
        if h.is_null() {
            return false;
        }
        let alive = WaitForSingleObject(h, 0) == WAIT_TIMEOUT;
        CloseHandle(h);
        alive
    }
}

#[cfg(not(any(unix, windows)))]
fn pid_is_alive(_pid: u32) -> bool {
    false
}

/// Checks that `path` is a downloaded installer of `kind` and returns its canonical form.
pub fn validate(path: &str, kind: &str) -> Result<PathBuf, String> {
    let ext = match kind {
        "nsis" => "exe",
        "dmg" => "dmg",
        "appimage" => "AppImage",
        "deb" => "deb",
        _ => return Err(format!("未知的安装包类型 {kind}")),
    };
    let file = Path::new(path)
        .canonicalize()
        .map_err(|e| format!("找不到安装包：{e}"))?;
    let dir = update_dir()
        .canonicalize()
        .map_err(|e| format!("找不到更新目录：{e}"))?;
    let name = file
        .file_name()
        .and_then(|n| n.to_str())
        .unwrap_or_default();
    let ext_ok = file.extension().and_then(|e| e.to_str()) == Some(ext);
    if file.parent() != Some(dir.as_path()) || !name.starts_with("NyaTunnel_") || !ext_ok {
        return Err("安装包路径不可信，已拒绝".into());
    }
    Ok(file)
}

/// Hands a Windows update to the unattended updater (`nyatunnel update apply --mode gui`): a copy
/// of the bundled core started detached from outside the install directory. Once this app has
/// exited it installs silently, starts the new version in the tray and checks that it runs (and
/// reconnects, if it was connected); otherwise it restores the old files and starts the old
/// version. The machine is never left without a running tunnel client.
#[cfg(windows)]
pub fn launch_updater(installer: &Path, from: &str, to: &str) -> Result<(), String> {
    use std::os::windows::process::CommandExt;
    const DETACHED_PROCESS: u32 = 0x0000_0008;
    const CREATE_NEW_PROCESS_GROUP: u32 = 0x0000_0200;
    const CREATE_NO_WINDOW: u32 = 0x0800_0000;
    const CREATE_BREAKAWAY_FROM_JOB: u32 = 0x0100_0000;

    let exe = std::env::current_exe().map_err(|e| format!("找不到程序位置：{e}"))?;
    let app_dir = exe.parent().ok_or("找不到安装目录")?;
    // The updater stops and backs up everything in this directory: only accept an installation.
    if !app_dir.join("uninstall.exe").is_file() {
        return Err("当前不是安装版（找不到 uninstall.exe），请从发布页下载安装包更新".into());
    }
    let app = exe
        .file_name()
        .and_then(|n| n.to_str())
        .ok_or("程序文件名无效")?;
    let updater = update_dir().join("nyatunnel-updater.exe");
    std::fs::copy(app_dir.join("nyatunnel.exe"), &updater)
        .map_err(|e| format!("无法准备更新程序（可能已有更新在进行）：{e}"))?;

    let spawn = |flags: u32| {
        std::process::Command::new(&updater)
            .args(["update", "apply", "--mode", "gui", "--installer"])
            .arg(installer)
            .arg("--app-dir")
            .arg(app_dir)
            .args(["--app", app, "--from", from, "--to", to, "--wait-pid"])
            .arg(std::process::id().to_string())
            .creation_flags(flags)
            .spawn()
    };
    let base = DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP | CREATE_NO_WINDOW;
    // Break away from any job object so the updater survives this app exiting.
    spawn(base | CREATE_BREAKAWAY_FROM_JOB)
        .or_else(|_| spawn(base))
        .map(|child| write_update_lock(child.id()))
        .map_err(|e| format!("无法启动更新程序：{e}"))
}

#[cfg(not(windows))]
pub fn launch_updater(_installer: &Path, _from: &str, _to: &str) -> Result<(), String> {
    Err("此平台不使用 Windows 安装程序".into())
}

/// Finds the enclosing `.app` bundle for an executable running from `<App>.app/Contents/MacOS/<bin>`.
#[cfg(any(target_os = "macos", test))]
fn find_macos_app_bundle(exe: &Path) -> Option<PathBuf> {
    let macos_dir = exe.parent()?;
    if macos_dir.file_name()?.to_str()? != "MacOS" {
        return None;
    }
    let contents_dir = macos_dir.parent()?;
    if contents_dir.file_name()?.to_str()? != "Contents" {
        return None;
    }
    let app_dir = contents_dir.parent()?;
    if app_dir.extension().and_then(|e| e.to_str()) != Some("app") {
        return None;
    }
    Some(app_dir.to_path_buf())
}

/// Hands a macOS `.dmg` update to the unattended updater (`nyatunnel update apply --mode gui`)
/// when the app runs from a writable `.app` bundle (e.g. `/Applications/NyaTunnel.app`).
/// Returns `Ok(true)` when the updater was launched (caller should exit), or `Ok(false)` when
/// in-place replacement is not possible (e.g. running from a read-only DMG or dev build) so the
/// caller can fall back to opening the DMG for the user.
#[cfg(target_os = "macos")]
pub fn launch_macos_updater(installer: &Path, from: &str, to: &str) -> Result<bool, String> {
    use std::os::unix::fs::PermissionsExt;
    use std::os::unix::process::CommandExt;
    use std::process::Stdio;

    let exe = std::env::current_exe().map_err(|e| format!("找不到程序位置：{e}"))?;
    let Some(app_bundle) = find_macos_app_bundle(&exe) else {
        return Ok(false);
    };
    let Some(parent) = app_bundle.parent() else {
        return Ok(false);
    };
    let sidecar = app_bundle.join("Contents").join("MacOS").join("nyatunnel");
    if !sidecar.is_file() {
        return Ok(false);
    }

    // Probe write access in the bundle's parent directory (fails on read-only DMG volumes or
    // root-owned locations the current user cannot replace).
    let probe = parent.join(format!(".nyatunnel-update-probe-{}", std::process::id()));
    match std::fs::OpenOptions::new()
        .write(true)
        .create_new(true)
        .open(&probe)
    {
        Ok(_) => {
            let _ = std::fs::remove_file(&probe);
        }
        Err(_) => return Ok(false),
    }

    let app_name = app_bundle
        .file_name()
        .and_then(|n| n.to_str())
        .ok_or("程序包名称无效")?;
    let updater = update_dir().join("nyatunnel-updater");
    std::fs::copy(&sidecar, &updater)
        .map_err(|e| format!("无法准备更新程序（可能已有更新在进行）：{e}"))?;
    std::fs::set_permissions(&updater, std::fs::Permissions::from_mode(0o755))
        .map_err(|e| format!("无法设置更新程序权限：{e}"))?;

    std::process::Command::new(&updater)
        .args(["update", "apply", "--mode", "gui", "--installer"])
        .arg(installer)
        .arg("--app-dir")
        .arg(&app_bundle)
        .args(["--app", app_name, "--from", from, "--to", to, "--wait-pid"])
        .arg(std::process::id().to_string())
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .process_group(0)
        .spawn()
        .map(|child| {
            write_update_lock(child.id());
            true
        })
        .map_err(|e| format!("无法启动更新程序：{e}"))
}

#[cfg(not(target_os = "macos"))]
pub fn launch_macos_updater(_installer: &Path, _from: &str, _to: &str) -> Result<bool, String> {
    Ok(false)
}

/// Replaces the running AppImage ($APPIMAGE) with the downloaded one and starts it.
#[cfg(target_os = "linux")]
pub fn replace_appimage(downloaded: &Path) -> Result<(), String> {
    use std::os::unix::fs::PermissionsExt;
    let target = std::env::var_os("APPIMAGE").ok_or("当前不是以 AppImage 方式运行")?;
    let target = PathBuf::from(target);
    let tmp = target.with_extension("AppImage.new");
    std::fs::copy(downloaded, &tmp).map_err(|e| format!("无法写入新版本：{e}"))?;
    std::fs::set_permissions(&tmp, std::fs::Permissions::from_mode(0o755))
        .map_err(|e| e.to_string())?;
    std::fs::rename(&tmp, &target).map_err(|e| format!("无法替换旧版本：{e}"))?;
    std::process::Command::new(&target)
        .spawn()
        .map(|_| ())
        .map_err(|e| format!("无法启动新版本：{e}"))
}

#[cfg(not(target_os = "linux"))]
pub fn replace_appimage(_downloaded: &Path) -> Result<(), String> {
    Err("此平台不使用 AppImage".into())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn accepts_only_installers_in_the_update_dir() {
        let dir = update_dir();
        std::fs::create_dir_all(&dir).unwrap();
        let good = dir.join("NyaTunnel_9.9.9_windows_x64.exe");
        std::fs::write(&good, b"x").unwrap();
        assert!(validate(good.to_str().unwrap(), "nsis").is_ok());
        assert!(
            validate(good.to_str().unwrap(), "dmg").is_err(),
            "kind must match the extension"
        );

        let renamed = dir.join("evil.exe");
        std::fs::write(&renamed, b"x").unwrap();
        assert!(validate(renamed.to_str().unwrap(), "nsis").is_err());

        let outside = std::env::temp_dir().join("NyaTunnel_9.9.9_windows_x64.exe");
        std::fs::write(&outside, b"x").unwrap();
        assert!(validate(outside.to_str().unwrap(), "nsis").is_err());

        let sneaky = dir.join("..").join("NyaTunnel_9.9.9_windows_x64.exe");
        assert!(validate(sneaky.to_str().unwrap(), "nsis").is_err());

        for p in [good, renamed, outside] {
            let _ = std::fs::remove_file(p);
        }
    }

    #[test]
    fn finds_app_bundle_from_macos_exe_path() {
        let exe = Path::new("/Applications/NyaTunnel.app/Contents/MacOS/nyatunnel-gui");
        assert_eq!(
            find_macos_app_bundle(exe),
            Some(PathBuf::from("/Applications/NyaTunnel.app"))
        );
        assert_eq!(
            find_macos_app_bundle(Path::new("/usr/local/bin/nyatunnel-gui")),
            None
        );
    }

    #[test]
    fn detects_active_and_stale_update_locks() {
        let dir = update_dir();
        std::fs::create_dir_all(&dir).unwrap();
        let lock = dir.join(format!("test-lock-{}.lock", std::process::id()));
        let _ = std::fs::remove_file(&lock);
        assert!(!lock_is_active(&lock));

        // Current process PID is alive -> active.
        std::fs::write(&lock, std::process::id().to_string()).unwrap();
        assert!(lock_is_active(&lock));

        // Invalid / dead PID -> not active.
        std::fs::write(&lock, "not-a-pid").unwrap();
        assert!(!lock_is_active(&lock));
        std::fs::write(&lock, "99999999").unwrap();
        assert!(!lock_is_active(&lock));

        let _ = std::fs::remove_file(&lock);
    }

    #[test]
    fn parses_hud_args_and_reads_status() {
        let parsed = parse_hud_args_from(vec![
            "nyatunnel-update-hud".into(),
            "--update-hud".into(),
            "/tmp/status.json".into(),
            "--from".into(),
            "v0.1.8".into(),
            "--to".into(),
            "v0.1.9".into(),
        ])
        .unwrap();
        assert_eq!(parsed.status_path, PathBuf::from("/tmp/status.json"));
        assert_eq!(parsed.from, "0.1.8");
        assert_eq!(parsed.to, "0.1.9");
        assert!(parse_hud_args_from(vec!["nyatunnel-gui".into()]).is_none());

        let dir = update_dir();
        std::fs::create_dir_all(&dir).unwrap();
        let st_file = dir.join(format!("test-status-{}.json", std::process::id()));
        std::fs::write(
            &st_file,
            r#"{"from":"0.1.8","to":"0.1.9","progress":75,"step":"正在启动新版本…","done":false,"ok":true}"#,
        )
        .unwrap();
        let st = read_status(&st_file, "0.1.8", "0.1.9");
        assert_eq!(st.progress, 75);
        assert_eq!(st.step, "正在启动新版本…");
        assert!(!st.done);
        assert!(st.ok);
        let _ = std::fs::remove_file(&st_file);
    }
}
