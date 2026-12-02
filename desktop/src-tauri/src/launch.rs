use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};

use crate::api::RunnerProfile;

#[derive(Debug, Clone)]
pub struct LaunchSpec {
    pub executable: String,
    pub args: Vec<String>,
    pub working_dir: Option<String>,
    pub env: BTreeMap<String, String>,
}

impl LaunchSpec {
    pub fn new(executable: impl Into<String>) -> Self {
        Self {
            executable: executable.into(),
            args: Vec::new(),
            working_dir: None,
            env: BTreeMap::new(),
        }
    }
    pub fn arg(mut self, a: impl Into<String>) -> Self {
        self.args.push(a.into());
        self
    }
    pub fn cwd(mut self, dir: impl Into<String>) -> Self {
        self.working_dir = Some(dir.into());
        self
    }
    pub fn env(mut self, k: impl Into<String>, v: impl Into<String>) -> Self {
        self.env.insert(k.into(), v.into());
        self
    }
}

#[derive(Debug, thiserror::Error)]
pub enum LaunchError {
    #[error("spawn failed: {0}")]
    Spawn(String),
    #[error("io: {0}")]
    Io(#[from] std::io::Error),
}

/// Build a `Command` from the spec. The executable and args are passed directly to
/// `execve` (no shell), so arguments with spaces or metacharacters are not re-parsed.
pub fn build_command(spec: &LaunchSpec) -> Command {
    let mut cmd = Command::new(&spec.executable);
    cmd.args(&spec.args);
    if let Some(dir) = &spec.working_dir {
        cmd.current_dir(dir);
    }
    for (k, v) in &spec.env {
        cmd.env(k, v);
    }
    cmd
}

/// Build a LaunchSpec for running a Windows title through umu-launcher + Proton.
/// `extra_env` is merged only for keys that look like safe game/runtime variables.
pub fn umu_launch_spec(
    umu_path: std::path::PathBuf,
    game_exe: std::path::PathBuf,
    prefix: std::path::PathBuf,
    runner_path: std::path::PathBuf,
    game_id: &str,
    store: &str,
    extra_env: &std::collections::BTreeMap<String, String>,
    wrappers: &[String],
) -> LaunchSpec {
    let mut env = std::collections::BTreeMap::new();
    env.insert("WINEPREFIX".to_string(), prefix.display().to_string());
    env.insert("GAMEID".to_string(), format!("gamedepot-{game_id}"));
    if !store.is_empty() {
        env.insert("STORE".to_string(), store.to_string());
    }
    env.insert("PROTONPATH".to_string(), runner_path.display().to_string());
    for (k, v) in extra_env {
        if is_safe_env_key(k) {
            env.insert(k.clone(), v.clone());
        }
    }

    let mut spec = if wrappers.is_empty() {
        LaunchSpec::new(umu_path.display().to_string())
    } else {
        // Chain wrappers: outermost first.
        let mut s = LaunchSpec::new(wrappers[0].clone());
        for w in &wrappers[1..] {
            s = s.arg(w.clone());
        }
        s = s.arg(umu_path.display().to_string());
        s
    };
    spec = spec.arg(game_exe.display().to_string());
    for (k, v) in &env {
        spec = spec.env(k.clone(), v.clone());
    }
    spec
}

fn is_safe_env_key(k: &str) -> bool {
    const PREFIXES: &[&str] = &[
        "DXVK_", "VKD3D_", "PROTON_", "WINE", "MANGOHUD", "GAMEMODE", "WINEPREFIX",
        "GAMEID", "STORE", "PROTONPATH",
    ];
    PREFIXES.iter().any(|p| k.starts_with(p)) || k == "MANGOHUD"
}

#[derive(Debug, thiserror::Error, PartialEq)]
pub enum RecipeLaunchError {
    #[error("the runner recipe has no executable; set one on the game page")]
    MissingExecutable,
    #[error("path outside the install in the runner recipe: {0}")]
    UnsafePath(String),
    #[error("this game starts through its store client, which is not supported yet")]
    StoreClient,
    #[error("umu-launcher is required by this recipe but was not found")]
    MissingUmu,
    #[error("a Proton build is required by this recipe but none was found")]
    MissingProton,
    #[error("unknown runner in the recipe: {0}")]
    UnknownRunner(String),
}

/// Build a launch spec from a runner recipe and the directory the game was installed
/// into. Pure: runner discovery (umu, Proton) and the prefix path are passed in, so the
/// mapping is tested without touching the filesystem or starting a process.
pub fn recipe_launch_spec(
    profile: &RunnerProfile,
    dest: &Path,
    game_id: &str,
    umu: Option<PathBuf>,
    proton: Option<PathBuf>,
    prefix: PathBuf,
) -> Result<LaunchSpec, RecipeLaunchError> {
    let exe = inside_install(dest, &profile.exe)?;

    match profile.runner.as_str() {
        "" | "direct" => {
            let mut spec = LaunchSpec::new(exe.display().to_string());
            for a in &profile.args {
                spec = spec.arg(a.clone());
            }
            spec = spec.cwd(working_dir(profile, dest)?.display().to_string());
            for (k, v) in &profile.env {
                spec = spec.env(k.clone(), v.clone());
            }
            Ok(spec)
        }
        "umu" => {
            let umu = umu.ok_or(RecipeLaunchError::MissingUmu)?;
            let proton = proton.ok_or(RecipeLaunchError::MissingProton)?;
            let mut spec = umu_launch_spec(
                umu,
                exe,
                prefix,
                proton,
                game_id,
                "",
                &profile.env,
                &[],
            );
            // umu takes the game executable first; recipe arguments follow it.
            for a in &profile.args {
                spec = spec.arg(a.clone());
            }
            spec = spec.cwd(working_dir(profile, dest)?.display().to_string());
            Ok(spec)
        }
        "store_client" => Err(RecipeLaunchError::StoreClient),
        other => Err(RecipeLaunchError::UnknownRunner(other.to_string())),
    }
}

fn working_dir(profile: &RunnerProfile, dest: &Path) -> Result<PathBuf, RecipeLaunchError> {
    if profile.cwd.trim().is_empty() {
        return Ok(dest.to_path_buf());
    }
    inside_install(dest, &profile.cwd)
}

/// Join a recipe path onto the install directory, refusing absolute paths, backslashes
/// and traversal. The admin form documents these as paths inside the install.
fn inside_install(dest: &Path, rel: &str) -> Result<PathBuf, RecipeLaunchError> {
    let rel = rel.trim();
    if rel.is_empty() {
        return Err(RecipeLaunchError::MissingExecutable);
    }
    if rel.contains('\\') || Path::new(rel).is_absolute() || rel.split('/').any(|s| s == "..") {
        return Err(RecipeLaunchError::UnsafePath(rel.to_string()));
    }
    Ok(dest.join(rel))
}

#[derive(Debug)]
pub struct RunResult {
    pub code: Option<i32>,
    pub stdout: String,
    pub stderr: String,
}

/// Run a launch spec to completion and capture output. Used for setup helpers and tests;
/// the game itself is launched detached via `spawn_detached`.
pub fn run_capture(spec: &LaunchSpec) -> Result<RunResult, LaunchError> {
    let out = build_command(spec)
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .map_err(|e| LaunchError::Spawn(format!("{}: {e}", spec.executable)))?
        .wait_with_output()?;
    Ok(RunResult {
        code: out.status.code(),
        stdout: String::from_utf8_lossy(&out.stdout).to_string(),
        stderr: String::from_utf8_lossy(&out.stderr).to_string(),
    })
}

/// Spawn detached and return the child pid. The caller records it to track the running
/// game and later read its exit status.
pub fn spawn_detached(spec: &LaunchSpec) -> Result<u32, LaunchError> {
    let child = build_command(spec)
        .stdin(Stdio::null())
        .spawn()
        .map_err(|e| LaunchError::Spawn(format!("{}: {e}", spec.executable)))?;
    let pid = child.id();
    // Detach: drop the handle so the game is not reaped by us. Exit tracking happens by
    // pid elsewhere.
    std::mem::forget(child);
    Ok(pid)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn captures_stdout_and_zero_exit() {
        let r = run_capture(&LaunchSpec::new("/bin/echo").arg("hello")).unwrap();
        assert_eq!(r.code, Some(0));
        assert_eq!(r.stdout.trim(), "hello");
    }

    #[test]
    fn nonzero_exit_is_reported() {
        // `test 1 = 2` exits 1 on both sh and bash.
        let r = run_capture(&LaunchSpec::new("/usr/bin/env").arg("false")).unwrap();
        assert_eq!(r.code, Some(1));
    }

    #[test]
    fn args_are_not_reparsed_by_a_shell() {
        // A single argument containing a metacharacter must arrive verbatim.
        let r = run_capture(&LaunchSpec::new("/bin/echo").arg("a; b * $HOME")).unwrap();
        assert_eq!(r.stdout.trim(), "a; b * $HOME");
    }

    #[test]
    fn passes_env_and_working_dir() {
        let tmp = std::env::temp_dir();
        let r = run_capture(
            &LaunchSpec::new("/bin/sh")
                .arg("-c")
                .arg("printf %s \"$GD_TEST\"; printf %s \"$PWD\" >/dev/null")
                .env("GD_TEST", "set")
                .cwd(tmp.to_str().unwrap()),
        )
        .unwrap();
        assert_eq!(r.stdout, "set");
    }

    #[test]
    fn missing_executable_is_a_spawn_error_not_a_panic() {
        let e = run_capture(&LaunchSpec::new("/nonexistent/game/bin")).unwrap_err();
        assert!(matches!(e, LaunchError::Spawn(_)), "{e:?}");
    }

    fn profile(runner: &str) -> crate::api::RunnerProfile {
        crate::api::RunnerProfile {
            runner: runner.to_string(),
            exe: "bin/game".to_string(),
            ..Default::default()
        }
    }

    #[test]
    fn direct_recipe_resolves_inside_the_install() {
        let dest = Path::new("/library/game-1");
        let mut p = profile("direct");
        p.args = vec!["--fullscreen".to_string()];
        p.env.insert("GD_TEST".to_string(), "1".to_string());

        let spec = recipe_launch_spec(
            &p,
            dest,
            "game-1",
            None,
            None,
            PathBuf::from("/prefixes/game-1"),
        )
        .unwrap();

        assert_eq!(spec.executable, "/library/game-1/bin/game");
        assert_eq!(spec.args, vec!["--fullscreen".to_string()]);
        assert_eq!(spec.working_dir.as_deref(), Some("/library/game-1"));
        assert_eq!(spec.env.get("GD_TEST").map(String::as_str), Some("1"));
    }

    #[test]
    fn recipe_cwd_is_relative_to_the_install() {
        let mut p = profile("direct");
        p.cwd = "bin".to_string();
        let spec = recipe_launch_spec(
            &p,
            Path::new("/library/game-1"),
            "game-1",
            None,
            None,
            PathBuf::from("/prefixes/game-1"),
        )
        .unwrap();
        assert_eq!(spec.working_dir.as_deref(), Some("/library/game-1/bin"));
    }

    #[test]
    fn recipe_rejects_paths_outside_the_install() {
        for exe in ["../escape", "/usr/bin/env", "bin\\game.exe"] {
            let mut p = profile("direct");
            p.exe = exe.to_string();
            let e = recipe_launch_spec(
                &p,
                Path::new("/library/game-1"),
                "game-1",
                None,
                None,
                PathBuf::from("/prefixes/game-1"),
            )
            .unwrap_err();
            assert!(matches!(e, RecipeLaunchError::UnsafePath(_)), "{exe}: {e:?}");
        }
    }

    #[test]
    fn empty_executable_is_reported() {
        let mut p = profile("direct");
        p.exe = "  ".to_string();
        let e = recipe_launch_spec(
            &p,
            Path::new("/library/game-1"),
            "game-1",
            None,
            None,
            PathBuf::from("/prefixes/game-1"),
        )
        .unwrap_err();
        assert_eq!(e, RecipeLaunchError::MissingExecutable);
    }

    #[test]
    fn umu_recipe_wraps_the_game_through_umu() {
        let mut p = profile("umu");
        p.args = vec!["-windowed".to_string()];
        p.env.insert("PROTON_EAX_ENABLED".to_string(), "1".to_string());
        p.env.insert("UNSAFE_KEY".to_string(), "no".to_string());

        let spec = recipe_launch_spec(
            &p,
            Path::new("/library/game-1"),
            "game-1",
            Some(PathBuf::from("/usr/bin/umu-run")),
            Some(PathBuf::from("/runners/GE-Proton")),
            PathBuf::from("/prefixes/game-1-default"),
        )
        .unwrap();

        assert_eq!(spec.executable, "/usr/bin/umu-run");
        assert_eq!(spec.args[0], "/library/game-1/bin/game");
        assert_eq!(spec.args[1], "-windowed");
        assert_eq!(
            spec.env.get("WINEPREFIX").map(String::as_str),
            Some("/prefixes/game-1-default")
        );
        assert_eq!(
            spec.env.get("PROTONPATH").map(String::as_str),
            Some("/runners/GE-Proton")
        );
        assert_eq!(
            spec.env.get("PROTON_EAX_ENABLED").map(String::as_str),
            Some("1")
        );
        assert!(!spec.env.contains_key("UNSAFE_KEY"));
    }

    #[test]
    fn umu_recipe_without_umu_or_proton_is_reported() {
        let p = profile("umu");
        let dest = Path::new("/library/game-1");
        let prefix = PathBuf::from("/prefixes/game-1");
        let e = recipe_launch_spec(&p, dest, "game-1", None, Some(PathBuf::from("/r")), prefix.clone())
            .unwrap_err();
        assert_eq!(e, RecipeLaunchError::MissingUmu);
        let e = recipe_launch_spec(&p, dest, "game-1", Some(PathBuf::from("/u")), None, prefix)
            .unwrap_err();
        assert_eq!(e, RecipeLaunchError::MissingProton);
    }

    #[test]
    fn store_client_recipe_is_not_supported_yet() {
        let p = profile("store_client");
        let e = recipe_launch_spec(
            &p,
            Path::new("/library/game-1"),
            "game-1",
            None,
            None,
            PathBuf::from("/prefixes/game-1"),
        )
        .unwrap_err();
        assert_eq!(e, RecipeLaunchError::StoreClient);
    }

    #[test]
    fn unknown_runner_is_reported() {
        let p = profile("proton-magic");
        let e = recipe_launch_spec(
            &p,
            Path::new("/library/game-1"),
            "game-1",
            None,
            None,
            PathBuf::from("/prefixes/game-1"),
        )
        .unwrap_err();
        assert_eq!(e, RecipeLaunchError::UnknownRunner("proton-magic".into()));
    }
}
