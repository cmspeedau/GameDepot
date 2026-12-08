use serde::{Deserialize, Serialize};
use std::path::PathBuf;

/// Persistent desktop settings. Stored as JSON in the platform config directory.
/// `server_url` and the bearer token are separate: the token lives in the OS keyring
/// (see `auth`), never in this file.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Settings {
    /// Instance origin, e.g. `https://games.example` (no trailing slash).
    pub server_url: String,
    /// Where assembled game files are written.
    pub download_dir: PathBuf,
    /// Concurrent object downloads.
    pub concurrency: usize,
    /// `dark` or `light`.
    pub theme: String,
    /// The Proton/GE build this device launches Windows games with, by directory name or
    /// path. Empty means "the first one discovery found", which is deliberately not a
    /// guess the user has to live with silently: the settings screen shows what is
    /// installed and lets them pick.
    pub runner: String,
}

impl Default for Settings {
    fn default() -> Self {
        // The home directory, not the XDG download directory: installs are a library the
        // user browses and a runner executes, not files that get filed away and forgotten,
        // and ~/Downloads is the first thing a cleaner deletes. Decided 2026-12-08.
        let download_dir = dirs::home_dir()
            .map(|h| h.join("GameDepot"))
            .unwrap_or_else(|| PathBuf::from("GameDepot"));
        Settings {
            server_url: String::new(),
            download_dir,
            concurrency: 4,
            theme: "dark".to_string(),
            runner: String::new(),
        }
    }
}

impl Settings {
    /// Normalize the server URL: trim whitespace and any trailing slashes. Returns an
    /// error for a value that is not an http(s) origin.
    pub fn normalized_server_url(&self) -> Result<String, String> {
        let s = self.server_url.trim().trim_end_matches('/');
        if !(s.starts_with("http://") || s.starts_with("https://")) {
            return Err("server URL must start with http:// or https://".into());
        }
        Ok(s.to_string())
    }
}

#[derive(Debug, thiserror::Error)]
pub enum ConfigError {
    #[error("io: {0}")]
    Io(#[from] std::io::Error),
    #[error("json: {0}")]
    Json(#[from] serde_json::Error),
}

/// Load settings from a path, falling back to defaults when the file is absent.
pub fn load(path: &std::path::Path) -> Settings {
    match std::fs::read(path) {
        Ok(bytes) => serde_json::from_slice(&bytes).unwrap_or_default(),
        Err(_) => Settings::default(),
    }
}

/// Write settings, creating the parent directory when needed.
pub fn save(path: &std::path::Path, s: &Settings) -> Result<(), ConfigError> {
    if let Some(parent) = path.parent() {
        std::fs::create_dir_all(parent)?;
    }
    let pretty = serde_json::to_vec_pretty(s)?;
    std::fs::write(path, pretty)?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn round_trips_through_disk() {
        let dir = std::env::temp_dir().join(format!("gd-config-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("settings.json");
        let s = Settings {
            server_url: "https://games.example".into(),
            download_dir: PathBuf::from("/library"),
            concurrency: 8,
            theme: "light".into(),
            runner: "Proton-CachyOS Latest".into(),
        };
        save(&path, &s).unwrap();
        let back = load(&path);
        assert_eq!(s, back);
        std::fs::remove_dir_all(&dir).ok();
    }

    /// The default install root is `~/GameDepot`. It used to be `~/Downloads/GameDepot`,
    /// because the code asked for the download directory first — a place users clear and
    /// cleaners delete, holding the library a runner executes from.
    /// `#[serde(default)]` is what makes a partial settings payload destructive: an omitted
    /// field is not left alone, it is replaced by its default. The settings screen used to
    /// send `{serverUrl}` alone, so saving the server URL reset the install directory,
    /// concurrency, theme and runner with no error anywhere. Pinned here so any caller that
    /// tempts the same mistake reads it as a documented hazard rather than a surprise.
    #[test]
    fn a_partial_payload_resets_the_fields_it_omits() {
        let s: Settings = serde_json::from_str(r#"{"serverUrl":"http://h:4000"}"#).unwrap();
        assert_eq!(s.server_url, "http://h:4000");
        assert_eq!(s.concurrency, Settings::default().concurrency);
        assert_eq!(s.theme, Settings::default().theme);
        assert_eq!(s.runner, "");
        assert_eq!(s.download_dir, Settings::default().download_dir);
    }

    #[test]
    fn defaults_to_home_not_downloads() {
        let s = Settings::default();
        let home = dirs::home_dir().expect("no home directory in this test environment");
        assert_eq!(
            s.download_dir,
            home.join("GameDepot"),
            "installs must live under the home directory"
        );
        if let Some(downloads) = dirs::download_dir() {
            assert!(
                !s.download_dir.starts_with(&downloads),
                "the library must not default inside {:?}",
                downloads
            );
        }
    }

    #[test]
    fn missing_file_gives_defaults_and_bad_json_falls_back() {
        let dir = std::env::temp_dir().join(format!("gd-config-missing-{}", std::process::id()));
        let s = load(&dir.join("nope.json"));
        assert_eq!(s.concurrency, 4);
        assert_eq!(s.theme, "dark");

        std::fs::create_dir_all(&dir).unwrap();
        let bad = dir.join("settings.json");
        std::fs::write(&bad, b"{ not json").unwrap();
        assert_eq!(load(&bad), Settings::default());
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn normalizes_server_url() {
        let mut s = Settings::default();
        s.server_url = "  https://games.example/// ".into();
        assert_eq!(s.normalized_server_url().unwrap(), "https://games.example");
        s.server_url = "games.example".into();
        assert!(s.normalized_server_url().is_err());
    }
}
