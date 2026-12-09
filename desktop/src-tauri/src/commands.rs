use std::sync::Arc;

use tauri::State;

use crate::api::{ApiClient, DetectedInstall, LibraryItem, Me, PairingClaim, PairingInitiate, RunnerRecipe};
use crate::auth;
use crate::config::Settings;
use crate::download::SystemSleeper;
use crate::install::InstallReport;
use crate::installer::Installer;
use crate::prefix;
use crate::runner;
use crate::state::AppState;

fn e<E: std::fmt::Display>(err: E) -> String {
    err.to_string()
}

#[tauri::command]
pub async fn settings_get(state: State<'_, AppState>) -> Result<Settings, String> {
    Ok(state.settings())
}

#[tauri::command]
pub async fn settings_set(
    state: State<'_, AppState>,
    settings: Settings,
) -> Result<(), String> {
    state.save_settings(&settings)
}

#[tauri::command]
pub async fn pair_initiate(
    state: State<'_, AppState>,
    name: String,
    platform: String,
) -> Result<PairingInitiate, String> {
    let client = state.client()?;
    client.initiate_pairing(&name, &platform).await.map_err(e)
}

#[tauri::command]
pub async fn pair_complete(
    state: State<'_, AppState>,
    code: String,
) -> Result<PairingClaim, String> {
    let client = state.client()?;
    auth::complete(&client, &*state.tokens, &code).await.map_err(e)
}

#[tauri::command]
pub async fn sign_out(state: State<'_, AppState>) -> Result<(), String> {
    state.tokens.clear().map_err(e)
}

#[tauri::command]
pub async fn signed_in(state: State<'_, AppState>) -> Result<Option<Me>, String> {
    let client = state.client()?;
    match client.me().await {
        Ok(me) => Ok(Some(me)),
        Err(crate::api::ApiError::Api { status: 401, .. }) => Ok(None),
        Err(other) => Err(e(other)),
    }
}

#[tauri::command]
pub async fn library_list(state: State<'_, AppState>) -> Result<Vec<LibraryItem>, String> {
    state.client()?.library().await.map_err(e)
}

/// What the server's library scans found on its disk. Read-only context for the library
/// view: a detection says the instance has these files somewhere, not that this device can
/// launch them, so it must never be merged into install state.
#[tauri::command]
pub async fn library_detections(state: State<'_, AppState>) -> Result<Vec<DetectedInstall>, String> {
    state.client()?.library_detections().await.map_err(e)
}

#[tauri::command]
pub async fn install_version(
    state: State<'_, AppState>,
    game_id: String,
    version_id: String,
) -> Result<InstallReport, String> {
    install(&state, &game_id, &version_id).await
}

/// Install the newest published version of a game. v1 treats the newest release as
/// the one to play; a platform picker arrives with the library filters.
#[tauri::command]
pub async fn install_game(
    state: State<'_, AppState>,
    game_id: String,
) -> Result<InstallReport, String> {
    let versions = state.client()?.game_versions(&game_id).await.map_err(e)?;
    let latest = versions
        .into_iter()
        .max_by(|a, b| a.released_at.cmp(&b.released_at).then(a.id.cmp(&b.id)))
        .ok_or_else(|| "no versions have been published for this game".to_string())?;
    install(&state, &game_id, &latest.id).await
}

async fn install(
    state: &AppState,
    game_id: &str,
    version_id: &str,
) -> Result<InstallReport, String> {
    let settings = state.settings();
    let root = state
        .db_path
        .parent()
        .ok_or_else(|| "no state root".to_string())?;
    let dest = settings.download_dir.join(game_id);

    let installer = Installer {
        client: Arc::new(state.client()?),
        store: state.store.clone(),
        cache_dir: root.join("cache"),
        concurrency: settings.concurrency.max(1),
        max_attempts: 5,
        sleeper: Arc::new(SystemSleeper),
    };
    let report = installer
        .install_version(game_id, version_id, &dest)
        .await
        .map_err(e)?;

    // Sync the install back to the server so the library reflects it.
    if let Ok(client) = state.client() {
        let _ = client.report_install(game_id, version_id).await;
    }

    Ok(report)
}

/// Launch the installed version of a game using its runner recipe. The recipe decides
/// the executable, arguments, environment and runner (native or umu); the install
/// directory supplies the files. Compatibility and playtime are recorded when the
/// process exits, so a launch that crashes is reported as broken.
#[tauri::command]
pub async fn launch_installed(
    state: State<'_, AppState>,
    game_id: String,
) -> Result<u32, String> {
    let installed = state
        .store
        .installed_game(&game_id)
        .map_err(e)?
        .ok_or_else(|| "this game is not installed".to_string())?;

    let profile = state.client()?.recipe(&game_id).await.map_err(e)?.profile;
    let prefix = prefix::prefix_path(&game_id, "default").map_err(e)?;
    // The operator's chosen build, not whichever read_dir happened to return first. A
    // named runner that is no longer installed is an error that lists what IS installed:
    // falling back silently is how a game ends up running under a Proton nobody picked,
    // and the resulting bug report is uninterpretable.
    let builds = runner::discover_proton_builds();
    let preference = state.settings().runner.clone();
    let proton = if preference.trim().is_empty() {
        builds.first().map(|b| b.path.clone())
    } else {
        match runner::select_build(&builds, &preference) {
            Some(build) => Some(build.path.clone()),
            None => {
                let found = if builds.is_empty() {
                    "none".to_string()
                } else {
                    builds
                        .iter()
                        .map(|b| b.version.as_str())
                        .collect::<Vec<_>>()
                        .join(", ")
                };
                return Err(format!(
                    "the configured runner \"{preference}\" is not installed on this device; found: {found}"
                ));
            }
        }
    };

    let spec = crate::launch::recipe_launch_spec(
        &profile,
        &installed.dest,
        &game_id,
        runner::discover_umu(),
        proton,
        prefix,
    )
    .map_err(e)?;

    let mut child = crate::launch::build_command(&spec)
        .stdin(std::process::Stdio::null())
        .spawn()
        .map_err(|err| err.to_string())?;
    let pid = child.id();

    let started = std::time::Instant::now();
    let captured_url = state.settings().normalized_server_url().ok();
    let captured_token = state.tokens.get();
    let gid = game_id.clone();

    tauri::async_runtime::spawn(async move {
        let status = tokio::task::spawn_blocking(move || child.wait()).await;
        let seconds = started.elapsed().as_secs().clamp(1, 31_536_000);
        let compat = match status {
            Ok(Ok(s)) if s.success() => "works",
            _ => "broken",
        };
        if let (Some(url), Some(token)) = (captured_url, captured_token) {
            if let Ok(client) = crate::api::HttpApiClient::new(url, Some(token)) {
                let _ = client.record_compatibility(&gid, compat).await;
                let _ = client.post_playtime(&gid, seconds).await;
            }
        }
    });

    Ok(pid)
}

#[tauri::command]
pub async fn launch_game(
    state: State<'_, AppState>,
    game_id: Option<String>,
    executable: String,
    args: Vec<String>,
    working_dir: Option<String>,
    env: std::collections::BTreeMap<String, String>,
) -> Result<u32, String> {
    // Resolve the runner recipe (if any) and apply its profile on top of the
    // caller-supplied launch spec. A missing recipe is not an error: the game
    // simply launches with the provided defaults.
    let mut spec = crate::launch::LaunchSpec::new(executable);
    for a in args { spec = spec.arg(a); }
    if let Some(d) = working_dir { spec = spec.cwd(d); }
    for (k, v) in env { spec = spec.env(k, v); }

    // Capture recipe + connection info for the background compatibility report
    // before we move `spec` into the spawn.
    let recipe_game_id = game_id.clone();
    let captured_url = state.settings().normalized_server_url().ok();
    let captured_token = state.tokens.get();

    if let Some(gid) = game_id.clone() {
        if let Ok(client) = state.client() {
            if let Ok(recipe) = client.recipe(&gid).await {
                for a in &recipe.profile.args {
                    spec = spec.arg(a.clone());
                }
                if !recipe.profile.cwd.is_empty() {
                    spec = spec.cwd(recipe.profile.cwd.clone());
                }
                for (k, v) in &recipe.profile.env {
                    spec = spec.env(k.clone(), v.clone());
                }
            }
        }
    }

    // Spawn the game and track its exit in a background task so we can record
    // compatibility from a real attempt.
    let mut child = crate::launch::build_command(&spec)
        .stdin(std::process::Stdio::null())
        .spawn()
        .map_err(|e| e.to_string())?;
    let pid = child.id();

    if let Some(gid) = recipe_game_id {
        let url = captured_url;
        let token = captured_token;
        tauri::async_runtime::spawn(async move {
            let status = tokio::task::spawn_blocking(move || child.wait()).await;
            let compat = match status {
                Ok(Ok(s)) if s.success() => "works",
                _ => "broken",
            };
            if let (Some(u), Some(t)) = (url, token) {
                if let Ok(client) = crate::api::HttpApiClient::new(u, Some(t)) {
                    let _ = client.record_compatibility(&gid, compat).await;
                }
            }
        });
    } else {
        std::mem::forget(child);
    }

    Ok(pid)
}
#[tauri::command]
pub async fn playtime_report(
    state: State<'_, AppState>,
    game_id: String,
    seconds: u64,
) -> Result<(), String> {
    state
        .client()?
        .post_playtime(&game_id, seconds)
        .await
        .map_err(e)
}

#[tauri::command]
pub async fn playtime_start(state: State<'_, AppState>, game_id: String) -> Result<(), String> {
    state.playtime_start(&game_id);
    Ok(())
}

#[tauri::command]
pub async fn recipe_get(state: State<'_, AppState>, game_id: String) -> Result<RunnerRecipe, String> {
    let client = state.client()?;
    client.recipe(&game_id).await.map_err(e)
}

#[tauri::command]
pub async fn record_compatibility(
    state: State<'_, AppState>,
    game_id: String,
    compatibility: String,
) -> Result<(), String> {
    let client = state.client()?;
    client.record_compatibility(&game_id, &compatibility).await.map_err(e)
}

#[tauri::command]
pub async fn playtime_stop(state: State<'_, AppState>, game_id: String) -> Result<u64, String> {
    Ok(state.playtime_stop(&game_id))
}

#[derive(serde::Serialize)]
pub struct RunnerDiscovery {
    pub umu: Option<String>,
    pub builds: Vec<runner::RunnerBuild>,
}

/// Fetch a cover image's bytes for the UI.
///
/// The API's object route is bearer-authenticated and an `<img>` tag cannot send a header,
/// so the page cannot load a cover URL on its own — the library showed gradient
/// placeholders for games the instance has art for. The bytes come back through here and
/// the page turns them into a blob URL.
#[tauri::command]
pub async fn cover_get(state: State<'_, AppState>, object_id: String) -> Result<Vec<u8>, String> {
    let object_id = object_id.trim().to_string();
    if object_id.is_empty() {
        return Err("no object id".to_string());
    }
    state.client()?.cover_bytes(&object_id).await.map_err(e)
}

/// Discover this device's runners and tell the instance about them.
///
/// Reporting is separate from discovery on purpose: a device that cannot reach the server
/// still launches games with what it has locally, so the report is warned about and
/// dropped rather than returned as an error the user has to act on.
#[tauri::command]
pub async fn device_report_runners(state: State<'_, AppState>) -> Result<RunnerDiscovery, String> {
    let (umu, builds) = runner::discover();
    let chosen = state.settings().runner.clone();
    if let Ok(client) = state.client() {
        let umu_str = umu.as_ref().map(|p| p.display().to_string());
        if let Err(err) = client
            .report_runners(umu_str.as_deref(), &builds, &chosen)
            .await
        {
            eprintln!("runner report failed: {err}");
        }
    }
    Ok(RunnerDiscovery { umu: umu.map(|p| p.display().to_string()), builds })
}

#[tauri::command]
pub async fn runner_discover() -> Result<RunnerDiscovery, String> {
    let (umu, builds) = runner::discover();
    Ok(RunnerDiscovery {
        umu: umu.map(|p| p.display().to_string()),
        builds,
    })
}

#[tauri::command]
pub async fn prefix_path_for(game_id: String, profile: String) -> Result<String, String> {
    prefix::prefix_path(&game_id, &profile)
        .map(|p| p.display().to_string())
        .map_err(|err| err.to_string())
}

#[tauri::command]
pub async fn prefix_size_for(path: String) -> Result<u64, String> {
    Ok(prefix::prefix_size(std::path::Path::new(&path)))
}

#[tauri::command]
pub async fn runner_install_ge_proton() -> Result<runner::RunnerBuild, String> {
    runner::install_latest_ge_proton().await.map_err(|e| e.to_string())
}

// ---------- cloud saves ----------

use crate::api::{SaveSlot, SaveVersion};
use crate::save_sync;

/// Resolve a game's server save manifest into the local roots a sync would touch.
/// The UI calls this to show what is collected before syncing.
#[derive(serde::Serialize)]
pub struct RootInfo {
    pub label: String,
    pub path: String,
    pub recursive: bool,
    pub exists: bool,
}

#[tauri::command]
pub async fn save_roots(state: State<'_, AppState>, game_id: String) -> Result<Vec<RootInfo>, String> {
    let client = state.client()?;
    let roots = save_sync::resolve_roots(&client, &game_id).await.map_err(e)?;
    Ok(roots
        .iter()
        .map(|r| RootInfo {
            label: r.label.clone(),
            path: r.base.display().to_string(),
            recursive: r.recursive,
            exists: r.base.is_dir(),
        })
        .collect())
}

#[tauri::command]
pub async fn save_slots(
    state: State<'_, AppState>,
    game_id: Option<String>,
) -> Result<Vec<SaveSlot>, String> {
    state
        .client()?
        .list_saves(game_id.as_deref())
        .await
        .map_err(e)
}

#[tauri::command]
pub async fn save_versions(
    state: State<'_, AppState>,
    game_id: String,
    slot: i32,
) -> Result<Vec<SaveVersion>, String> {
    state.client()?.list_save_versions(&game_id, slot).await.map_err(e)
}

/// Collect this game's saves, compare with the server and push, pull or report a
/// conflict. Pulled files are written back to their roots; the local cursor is
/// updated only when the sync reached an agreement with the server.
#[tauri::command]
pub async fn save_sync_now(
    state: State<'_, AppState>,
    game_id: String,
    slot: i32,
) -> Result<save_sync::SyncSummary, String> {
    let client = state.client()?;
    let roots = save_sync::resolve_roots(&client, &game_id).await.map_err(e)?;
    save_sync::sync_game(&client, &state.store, &game_id, slot, &roots)
        .await
        .map_err(e)
}

/// Conflict resolution: overwrite local saves with the server head.
#[tauri::command]
pub async fn save_take_server(
    state: State<'_, AppState>,
    game_id: String,
    slot: i32,
) -> Result<save_sync::SyncSummary, String> {
    let client = state.client()?;
    let roots = save_sync::resolve_roots(&client, &game_id).await.map_err(e)?;
    save_sync::take_server(&client, &state.store, &game_id, slot, &roots)
        .await
        .map_err(e)
}

/// Conflict resolution: push the local set as the newest server version.
#[tauri::command]
pub async fn save_take_local(
    state: State<'_, AppState>,
    game_id: String,
    slot: i32,
) -> Result<save_sync::SyncSummary, String> {
    let client = state.client()?;
    let roots = save_sync::resolve_roots(&client, &game_id).await.map_err(e)?;
    save_sync::take_local(&client, &state.store, &game_id, slot, &roots)
        .await
        .map_err(e)
}

#[tauri::command]
pub async fn save_restore(
    state: State<'_, AppState>,
    game_id: String,
    slot: i32,
    version_id: String,
) -> Result<SaveVersion, String> {
    state
        .client()?
        .restore_save(&game_id, slot, &version_id)
        .await
        .map_err(e)
}

#[tauri::command]
pub async fn save_pin(
    state: State<'_, AppState>,
    game_id: String,
    slot: i32,
    version_id: String,
    pinned: bool,
) -> Result<(), String> {
    state
        .client()?
        .pin_save(&game_id, slot, &version_id, pinned)
        .await
        .map_err(e)
}

#[tauri::command]
pub async fn save_delete_version(
    state: State<'_, AppState>,
    game_id: String,
    slot: i32,
    version_id: String,
) -> Result<(), String> {
    state
        .client()?
        .delete_save_version(&game_id, slot, &version_id)
        .await
        .map_err(e)
}
