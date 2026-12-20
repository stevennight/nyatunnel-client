//! NyaTunnel desktop shell: tray, single instance, deep links, autostart, and a token-holding
//! proxy to the bundled Go core. All tunnel logic lives in the core.

mod sidecar;
mod update;

use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use serde_json::Value;
use tauri::menu::{Menu, MenuItem};
use tauri::tray::{MouseButton, MouseButtonState, TrayIconBuilder, TrayIconEvent};
use tauri::{AppHandle, Emitter, Manager, RunEvent, State, WindowEvent};
use tauri_plugin_autostart::ManagerExt as _;
use tauri_plugin_deep_link::DeepLinkExt;

use crate::sidecar::{Core, CoreError, CoreStatus};

const AUTOSTART_ARG: &str = "--autostart";
const MAX_PENDING_LINKS: usize = 8;

/// Deep links waiting for the web view. They are only parsed and shown there; nothing here acts
/// on them.
#[derive(Default)]
struct PendingLinks {
    urls: Mutex<Vec<String>>,
    last: Mutex<Option<(String, Instant)>>,
}

fn queue_links(app: &AppHandle, urls: Vec<String>) {
    let links = app.state::<PendingLinks>();
    let mut added = Vec::new();
    for url in urls {
        if !url.to_ascii_lowercase().starts_with("nyatunnel://") || url.len() > 2048 {
            continue;
        }
        // macOS can report the launch URL both via get_current() and an open-url event.
        {
            let mut last = links.last.lock().unwrap();
            if matches!(&*last, Some((u, t)) if *u == url && t.elapsed() < Duration::from_secs(2)) {
                continue;
            }
            *last = Some((url.clone(), Instant::now()));
        }
        let mut q = links.urls.lock().unwrap();
        if q.len() >= MAX_PENDING_LINKS {
            q.remove(0);
        }
        q.push(url.clone());
        added.push(url);
    }
    if !added.is_empty() {
        show_main(app);
        let _ = app.emit("deep-link", added);
    }
}

fn show_main(app: &AppHandle) {
    #[cfg(target_os = "macos")]
    let _ = app.set_activation_policy(tauri::ActivationPolicy::Regular);
    if let Some(w) = app.get_webview_window("main") {
        let _ = w.show();
        let _ = w.unminimize();
        let _ = w.set_focus();
    }
}

fn hide_main(app: &AppHandle) {
    if let Some(w) = app.get_webview_window("main") {
        let _ = w.hide();
    }
    #[cfg(target_os = "macos")]
    let _ = app.set_activation_policy(tauri::ActivationPolicy::Accessory);
}

#[tauri::command]
async fn core(
    core: State<'_, Arc<Core>>,
    method: String,
    path: String,
    body: Option<Value>,
) -> Result<Value, CoreError> {
    core.request(&method, &path, body).await
}

#[tauri::command]
fn core_status(core: State<'_, Arc<Core>>) -> CoreStatus {
    core.status()
}

#[tauri::command]
fn take_pending_links(links: State<'_, PendingLinks>) -> Vec<String> {
    std::mem::take(&mut *links.urls.lock().unwrap())
}

#[tauri::command]
fn autostart_status(app: AppHandle) -> Result<bool, String> {
    app.autolaunch().is_enabled().map_err(|e| e.to_string())
}

#[tauri::command]
fn autostart_set(app: AppHandle, enabled: bool) -> Result<bool, String> {
    let al = app.autolaunch();
    if enabled { al.enable() } else { al.disable() }.map_err(|e| e.to_string())?;
    al.is_enabled().map_err(|e| e.to_string())
}

/// Downloads (through the core, which verifies SHA256SUMS) and installs the latest release.
/// Windows / macOS (.app): a detached updater installs silently, restarts the app and rolls back
/// on failure, so the app exits here.
/// Linux AppImage: the file is swapped and the new version started. Otherwise (deb, or macOS when
/// running outside a writable `.app`) the package is opened for the user. Returns the installer kind.
#[tauri::command]
async fn install_update(
    app: AppHandle,
    core: State<'_, Arc<Core>>,
    target_version: Option<String>,
) -> Result<String, CoreError> {
    let from = app.package_info().version.to_string();
    let initial_to = target_version.unwrap_or_default();
    update::launch_hud(&from, &initial_to);

    let app_image = std::env::var_os("APPIMAGE").is_some();
    let info = match core
        .request_timeout(
            "POST",
            "/v1/update/download",
            Some(serde_json::json!({ "appImage": app_image })),
            Duration::from_secs(15 * 60),
        )
        .await
    {
        Ok(v) => v,
        Err(e) => {
            update::write_status(
                &from,
                &initial_to,
                100,
                format!("下载失败：{}", e.message),
                true,
                false,
            );
            return Err(e);
        }
    };
    let kind = info
        .get("kind")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_string();
    let path = info.get("path").and_then(Value::as_str).unwrap_or_default();
    let to = info
        .get("version")
        .and_then(Value::as_str)
        .unwrap_or(&initial_to)
        .to_string();
    let installer = match update::validate(path, &kind) {
        Ok(p) => p,
        Err(e) => {
            update::write_status(&from, &to, 100, format!("安装包校验失败：{e}"), true, false);
            return Err(CoreError::new("update_invalid", e));
        }
    };
    update::write_status(&from, &to, 10, "下载完成，正在准备安装…", false, true);
    match kind.as_str() {
        "nsis" => {
            // The updater waits for this process to exit, so it is started before the core stops:
            // if it cannot start, nothing has been interrupted.
            if let Err(e) = update::launch_updater(&installer, &from, &to) {
                sidecar::log::warn(&e);
                update::write_status(&from, &to, 100, e.clone(), true, false);
                return Err(CoreError::new("update_failed", e));
            }
            let supervisor = core.inner().clone();
            let _ = tauri::async_runtime::spawn_blocking(move || supervisor.shutdown()).await;
            app.exit(0);
        }
        "dmg" => match update::launch_macos_updater(&installer, &from, &to) {
            Ok(true) => {
                let supervisor = core.inner().clone();
                let _ = tauri::async_runtime::spawn_blocking(move || supervisor.shutdown()).await;
                app.exit(0);
                return Ok("dmg-auto".into());
            }
            Ok(false) => {
                use tauri_plugin_opener::OpenerExt;
                if let Err(e) = app.opener().open_path(installer.to_string_lossy(), None::<&str>) {
                    let msg = format!("无法打开安装包：{e}");
                    update::write_status(&from, &to, 100, msg.clone(), true, false);
                    return Err(CoreError::new("update_failed", msg));
                }
                update::write_status(&from, &to, 100, "已打开安装包，请按提示完成安装", true, true);
            }
            Err(e) => {
                sidecar::log::warn(&e);
                update::write_status(&from, &to, 100, e.clone(), true, false);
                return Err(CoreError::new("update_failed", e));
            }
        },
        "appimage" => {
            // Stop the core first so its executable can be replaced.
            update::write_status(&from, &to, 60, "正在替换 AppImage…", false, true);
            let supervisor = core.inner().clone();
            let _ = tauri::async_runtime::spawn_blocking(move || supervisor.shutdown()).await;
            if let Err(e) = update::replace_appimage(&installer) {
                sidecar::log::warn(&e);
                update::write_status(&from, &to, 100, e.clone(), true, false);
                return Err(CoreError::new("update_failed", e));
            }
            update::write_status(&from, &to, 100, format!("已更新到 {}", to.trim_start_matches('v')), true, true);
            app.exit(0);
        }
        _ => {
            use tauri_plugin_opener::OpenerExt;
            if let Err(e) = app.opener().open_path(installer.to_string_lossy(), None::<&str>) {
                let msg = format!("无法打开安装包：{e}");
                update::write_status(&from, &to, 100, msg.clone(), true, false);
                return Err(CoreError::new("update_failed", msg));
            }
            update::write_status(&from, &to, 100, "已打开安装包，请按提示完成安装", true, true);
        }
    }
    Ok(kind)
}

#[tauri::command]
fn quit_app(app: AppHandle) {
    app.exit(0);
}

fn build_tray(app: &tauri::App) -> tauri::Result<()> {
    let show = MenuItem::with_id(app, "show", "显示窗口", true, None::<&str>)?;
    let quit = MenuItem::with_id(app, "quit", "退出", true, None::<&str>)?;
    let menu = Menu::with_items(app, &[&show, &quit])?;
    let mut tray = TrayIconBuilder::with_id("main")
        .tooltip("NyaTunnel")
        .menu(&menu)
        .show_menu_on_left_click(false)
        .on_menu_event(|app, event| match event.id().as_ref() {
            "show" => show_main(app),
            "quit" => app.exit(0),
            _ => {}
        })
        .on_tray_icon_event(|tray, event| {
            if let TrayIconEvent::Click {
                button: MouseButton::Left,
                button_state: MouseButtonState::Up,
                ..
            } = event
            {
                show_main(tray.app_handle());
            }
        });
    if let Some(icon) = app.default_window_icon() {
        tray = tray.icon(icon.clone());
    }
    tray.build(app)?;
    Ok(())
}

#[tauri::command]
fn hud_status(hud: State<'_, update::HudLaunchArgs>) -> update::HudStatus {
    update::read_status(&hud.status_path, &hud.from, &hud.to)
}

#[tauri::command]
fn hud_close(app: AppHandle) {
    app.exit(0);
}

fn run_update_hud(hud: update::HudLaunchArgs, context: tauri::Context) {
    let app = tauri::Builder::default()
        .manage(hud)
        .invoke_handler(tauri::generate_handler![hud_status, hud_close])
        .setup(|app| {
            #[cfg(target_os = "macos")]
            app.set_activation_policy(tauri::ActivationPolicy::Accessory);

            if let Some(main_win) = app.get_webview_window("main") {
                let _ = main_win.destroy();
            }

            let _ = tauri::WebviewWindowBuilder::new(
                app,
                "update-hud",
                tauri::WebviewUrl::App("index.html?updateHud=1".into()),
            )
            .title("正在更新 NyaTunnel")
            .inner_size(396.0, 140.0)
            .resizable(false)
            .decorations(false)
            .always_on_top(true)
            .skip_taskbar(true)
            .center()
            .visible(true)
            .shadow(true)
            .build()?;

            Ok(())
        })
        .build(context)
        .expect("error while building NyaTunnel update HUD");

    app.run(|_app, event| {
        if let RunEvent::Exit = event {
            update::cleanup_hud_self();
        }
    });
}

pub fn run() {
    let context = tauri::generate_context!();
    if let Some(hud) = update::parse_hud_args() {
        run_update_hud(hud, context);
        return;
    }
    if update::is_update_in_progress() {
        eprintln!("[nyatunnel-gui] update in progress; exiting so the updater can launch the new version");
        return;
    }
    let supervisor = Core::new();
    let app = tauri::Builder::default()
        // Must be first: a second launch (e.g. a clicked nyatunnel:// link on Windows/Linux)
        // hands its arguments to this instance and exits.
        .plugin(tauri_plugin_single_instance::init(|app, _args, _cwd| {
            show_main(app)
        }))
        .plugin(tauri_plugin_deep_link::init())
        .plugin(tauri_plugin_shell::init())
        .plugin(
            tauri_plugin_opener::Builder::new()
                .open_js_links_on_click(false)
                .build(),
        )
        .plugin(
            tauri_plugin_autostart::Builder::new()
                .arg(AUTOSTART_ARG)
                .build(),
        )
        .manage(supervisor.clone())
        .manage(PendingLinks::default())
        .invoke_handler(tauri::generate_handler![
            core,
            core_status,
            take_pending_links,
            autostart_status,
            autostart_set,
            install_update,
            quit_app
        ])
        .on_window_event(|window, event| {
            // Closing the window keeps the tunnels running in the tray.
            if let WindowEvent::CloseRequested { api, .. } = event {
                if window.label() == "main" {
                    api.prevent_close();
                    hide_main(window.app_handle());
                }
            }
        })
        .setup(move |app| {
            let handle = app.handle().clone();

            #[cfg(any(windows, target_os = "linux"))]
            if let Err(e) = app.deep_link().register_all() {
                eprintln!("[nyatunnel-gui] cannot register nyatunnel:// handler: {e}");
            }
            let h = handle.clone();
            app.deep_link().on_open_url(move |event| {
                queue_links(
                    &h,
                    event.urls().into_iter().map(|u| u.to_string()).collect(),
                );
            });
            if let Ok(Some(urls)) = app.deep_link().get_current() {
                queue_links(&handle, urls.into_iter().map(|u| u.to_string()).collect());
            }

            build_tray(app)?;

            let autostarted = std::env::args().any(|a| a == AUTOSTART_ARG);
            if !autostarted {
                show_main(&handle);
            } else {
                #[cfg(target_os = "macos")]
                {
                    let main_visible = app
                        .get_webview_window("main")
                        .and_then(|w| w.is_visible().ok())
                        .unwrap_or(false);
                    if !main_visible {
                        app.set_activation_policy(tauri::ActivationPolicy::Accessory);
                    }
                }
            }

            tauri::async_runtime::spawn(supervisor.clone().supervise(handle));
            Ok(())
        })
        .build(context)
        .expect("error while building NyaTunnel");

    app.run(|app, event| match event {
        RunEvent::Exit => app.state::<Arc<Core>>().shutdown(),
        #[cfg(target_os = "macos")]
        RunEvent::Reopen { .. } => show_main(app),
        _ => {}
    });
}
