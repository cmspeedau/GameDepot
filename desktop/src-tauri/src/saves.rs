use std::collections::HashMap;
use std::io::{Cursor, Read};
use std::path::Path;

use hex;
use sha2::{Digest, Sha256};

/// One collected save file. `key` is the path relative to the game's save root; it is
/// what the server and other devices key on, so it must be stable across machines.
#[derive(Debug, Clone, PartialEq)]
pub struct FileEntry {
    pub key: String,
    pub size: i64,
    pub sha256: String,
    pub mode: u32,
}

/// Logical identity of a save set. This MUST match Go `internal/saves.ContentHash`:
/// entries sorted by key, joined as `key\0size\0sha256\0<octal mode>\n` (mode masked to
/// 12 bits, no leading zeros), then SHA-256 hex. A mismatch would make the server see
/// every push as a change and break conflict/noop detection.
pub fn content_hash(entries: &[FileEntry]) -> String {
    let mut sorted: Vec<&FileEntry> = entries.iter().collect();
    sorted.sort_by(|a, b| a.key.cmp(&b.key));
    let mut h = Sha256::new();
    for e in sorted {
        let line = format!("{}\0{}\0{}\0{:o}\n", e.key, e.size, e.sha256, e.mode & 0o7777);
        h.update(line.as_bytes());
    }
    hex::encode(h.finalize())
}

/// Replace `{name}` placeholders from `vars`. Unknown placeholders are left intact so a
/// caller can detect that a required variable (for example `{steamid}`) was not supplied
/// rather than silently expanding to a wrong path.
pub fn expand_template(template: &str, vars: &HashMap<String, String>) -> String {
    let mut out = String::with_capacity(template.len());
    let bytes = template.as_bytes();
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'{' {
            if let Some(end) = template[i..].find('}') {
                let name = &template[i + 1..i + end];
                match vars.get(name) {
                    Some(v) => out.push_str(v),
                    None => out.push_str(&template[i..i + end + 1]),
                }
                i += end + 1;
                continue;
            }
        }
        out.push(bytes[i] as char);
        i += 1;
    }
    out
}

/// Build a `FileEntry` for one on-disk file under `key`.
pub fn entry_from_file(key: &str, path: &Path) -> Result<FileEntry, String> {
    Ok(entry_and_bytes(key, path)?.0)
}

/// Like `entry_from_file`, but also hands back the file bytes so an archive can be
/// packed without a second read.
pub fn entry_and_bytes(key: &str, path: &Path) -> Result<(FileEntry, Vec<u8>), String> {
    let mut data = Vec::new();
    std::fs::File::open(path)
        .map_err(|e| format!("open {}: {e}", path.display()))?
        .read_to_end(&mut data)
        .map_err(|e| e.to_string())?;
    let mut h = Sha256::new();
    h.update(&data);
    Ok((
        FileEntry {
            key: key.to_string(),
            size: data.len() as i64,
            sha256: hex::encode(h.finalize()),
            mode: file_mode(path),
        },
        data,
    ))
}

#[cfg(unix)]
fn file_mode(path: &Path) -> u32 {
    use std::os::unix::fs::PermissionsExt;
    std::fs::metadata(path).map(|m| m.permissions().mode() & 0o7777).unwrap_or(0o644)
}
#[cfg(not(unix))]
fn file_mode(_path: &Path) -> u32 {
    0o644
}

/// A save root is a directory on the user's machine (after template expansion) that
/// holds a game's saves. Multiple roots are merged into one save set; when there is
/// more than one, each file's key is prefixed with the root's label so the two sides
/// can place it back where it came from.
#[derive(Debug, Clone)]
pub struct SaveRoot {
    pub label: String,
    pub base: std::path::PathBuf,
    /// Walk subdirectories too. Mirrors the manifest's `recursive` flag; a false root
    /// only contributes the files directly inside `base`.
    pub recursive: bool,
}

/// Walk every root and collect its files. Symlinks are not followed, so a hostile
/// save directory cannot pull files from outside the root. Returns entries sorted by
/// key, which keeps `content_hash` reproducible.
pub fn collect_files(roots: &[SaveRoot]) -> Result<Vec<FileEntry>, String> {
    Ok(collect_items(roots)?
        .into_iter()
        .map(|(e, _)| e)
        .collect())
}

/// Same walk as `collect_files`, but also returns each file's bytes so the caller can
/// pack them into an archive without reading the files twice.
pub fn collect_items(roots: &[SaveRoot]) -> Result<Vec<(FileEntry, Vec<u8>)>, String> {
    let multi = roots.len() > 1;
    let mut out = Vec::new();
    for root in roots {
        walk_root(root, multi, &mut out)?;
    }
    out.sort_by(|a, b| a.0.key.cmp(&b.0.key));
    Ok(out)
}

fn walk_root(root: &SaveRoot, multi: bool, out: &mut Vec<(FileEntry, Vec<u8>)>) -> Result<(), String> {
    let base = &root.base;
    if !base.is_dir() {
        return Err(format!("save root is not a directory: {}", base.display()));
    }
    let mut stack: Vec<(std::path::PathBuf, String)> = vec![(base.clone(), String::new())];
    while let Some((dir, rel)) = stack.pop() {
        let rd = std::fs::read_dir(&dir).map_err(|e| format!("read_dir {}: {e}", dir.display()))?;
        for entry in rd {
            let entry = entry.map_err(|e| e.to_string())?;
            let ft = entry.file_type().map_err(|e| e.to_string())?;
            if ft.is_symlink() {
                continue // never follow symlinks
            }
            let name = entry.file_name().to_string_lossy().to_string();
            let child_rel = if rel.is_empty() { name.clone() } else { format!("{rel}/{name}") };
            let path = entry.path();
            if ft.is_dir() {
                if root.recursive {
                    stack.push((path, child_rel));
                }
            } else if ft.is_file() {
                let key = if multi {
                    format!("{}/{}", root.label, child_rel)
                } else {
                    child_rel
                };
                let (file_entry, bytes) = entry_and_bytes(&key, &path)?;
                out.push((file_entry, bytes));
            }
        }
    }
    Ok(())
}

/// Pack the given (entry, bytes) pairs into a `tar.zstd` archive. Keys are stored as the
/// tar member paths; the entry mode is applied. Content-addressed blobs already exclude
/// duplicates, so each key appears once.
pub fn build_archive(items: &[(FileEntry, Vec<u8>)]) -> Result<Vec<u8>, String> {
    let mut ar = tar::Builder::new(Vec::new());
    for (e, bytes) in items {
        let mut header = tar::Header::new_gnu();
        header.set_size(bytes.len() as u64);
        header.set_mode(e.mode as u32 & 0o7777);
        header.set_cksum();
        ar.append_data(&mut header, &e.key, Cursor::new(bytes))
            .map_err(|err| err.to_string())?;
    }
    let tar_bytes = ar.into_inner().map_err(|e| e.to_string())?;
    zstd::encode_all(Cursor::new(tar_bytes), 3).map_err(|e| e.to_string())
}

/// Read a `tar.zstd` archive back into (key, mode, bytes) for restore.
pub fn read_archive(bytes: &[u8]) -> Result<Vec<(String, u32, Vec<u8>)>, String> {
    let tar_bytes = zstd::decode_all(bytes).map_err(|e| e.to_string())?;
    let mut ar = tar::Archive::new(Cursor::new(tar_bytes));
    let mut out = Vec::new();
    for entry in ar.entries().map_err(|e| e.to_string())? {
        let mut entry = entry.map_err(|e| e.to_string())?;
        let path = entry
            .path()
            .map_err(|e| e.to_string())?
            .to_string_lossy()
            .replace('\\', "/");
        let header = entry.header();
        let mode = header.mode().unwrap_or(0o644) as u32 & 0o7777;
        let mut buf = Vec::new();
        entry.read_to_end(&mut buf).map_err(|e| e.to_string())?;
        out.push((path, mode, buf));
    }
    Ok(out)
}

/// Place pulled files back into the roots they came from. With a single root every key
/// is relative to it; with several roots the first key segment is the root label.
/// Keys that escape their root (`..`, absolute paths) are rejected and nothing is
/// written for them. Files are written atomically with the stored mode.
pub fn write_pulled(roots: &[SaveRoot], files: &[(String, u32, Vec<u8>)]) -> Result<usize, String> {
    let multi = roots.len() > 1;
    let mut written = 0;
    for (key, mode, bytes) in files {
        let (root, rel) = if multi {
            let (label, rest) = key.split_once('/').ok_or_else(|| format!("key {key} has no root label"))?;
            let root = roots
                .iter()
                .find(|r| r.label == label)
                .ok_or_else(|| format!("unknown root label {label}"))?;
            (root, rest.to_string())
        } else {
            (roots.first().ok_or("no roots")?, key.clone())
        };
        let target = safe_join(&root.base, &rel)?;
        write_atomic(&target, bytes, *mode)?;
        written += 1;
    }
    Ok(written)
}

fn safe_join(base: &Path, rel: &str) -> Result<std::path::PathBuf, String> {
    if rel.is_empty() || rel.starts_with('/') {
        return Err(format!("unsafe path {rel}"));
    }
    let mut p = base.to_path_buf();
    for seg in rel.split('/') {
        match seg {
            "" | "." => continue,
            ".." => return Err(format!("unsafe path {rel}")),
            s => p.push(s),
        }
    }
    Ok(p)
}

#[cfg(unix)]
fn write_atomic(target: &Path, bytes: &[u8], mode: u32) -> Result<(), String> {
    use std::io::Write;
    use std::os::unix::fs::PermissionsExt;
    if let Some(parent) = target.parent() {
        std::fs::create_dir_all(parent).map_err(|e| e.to_string())?;
    }
    let tmp = target.with_extension(format!("tmp-{}", std::process::id()));
    {
        let mut f = std::fs::File::create(&tmp).map_err(|e| e.to_string())?;
        f.write_all(bytes).map_err(|e| e.to_string())?;
        f.sync_all().map_err(|e| e.to_string())?;
        std::fs::set_permissions(&tmp, std::fs::Permissions::from_mode(mode & 0o7777))
            .map_err(|e| e.to_string())?;
    }
    std::fs::rename(&tmp, target).map_err(|e| e.to_string())?;
    Ok(())
}

#[cfg(not(unix))]
fn write_atomic(target: &Path, bytes: &[u8], _mode: u32) -> Result<(), String> {
    if let Some(parent) = target.parent() {
        std::fs::create_dir_all(parent).map_err(|e| e.to_string())?;
    }
    std::fs::write(target, bytes).map_err(|e| e.to_string())
}

/// A save-location template as the server stores it in a game's save manifest.
#[derive(Debug, Clone)]
pub struct SavePathTemplate {
    /// `windows`, `linux`, `macos` or `*`.
    pub platform: String,
    /// `file` or `registry`. Registry paths are not collected; v1 is file-only.
    pub kind: String,
    /// Path template with `{user}`, `{p}`, `{appdata}` placeholders and an optional
    /// trailing `/**` or `/*` glob.
    pub template: String,
    pub recursive: bool,
}

/// Expand server save-path templates into local roots.
///
/// - Only `file`-kind roots whose platform matches (`*` matches anything) are used.
/// - A trailing `/**` or `/*` is stripped; the `recursive` flag already decides the walk.
/// - `{...}` placeholders are replaced from `vars` (see `default_vars`). An unresolved
///   placeholder is an error rather than a literal directory name, so a template that
///   needs `{steamid}` fails loudly instead of silently collecting nothing.
pub fn resolve_roots(
    paths: &[SavePathTemplate],
    current_platform: &str,
    vars: &HashMap<String, String>,
) -> Result<Vec<SaveRoot>, String> {
    let mut out = Vec::new();
    for p in paths {
        if p.kind != "file" {
            continue;
        }
        if p.platform != "*" && p.platform != current_platform {
            continue;
        }
        let trimmed = p
            .template
            .strip_suffix("/**")
            .or_else(|| p.template.strip_suffix("/*"))
            .unwrap_or(&p.template);
        let expanded = expand_template(trimmed, vars);
        // A `{name}` left in the output was not in `vars`; treat it as an error rather
        // than creating a directory called "{name}".
        if let Some(start) = expanded.find('{') {
            if let Some(end) = expanded[start..].find('}') {
                return Err(format!(
                    "unresolved placeholder {{{}}} in save path `{}`",
                    &expanded[start + 1..start + end],
                    p.template
                ));
            }
        }
        let base = std::path::PathBuf::from(&expanded);
        let label = if out.is_empty() {
            "root".to_string()
        } else {
            format!("root{}", out.len() + 1)
        };
        out.push(SaveRoot {
            label,
            base,
            recursive: p.recursive,
        });
    }
    Ok(out)
}

/// The variable set a desktop supplies for template expansion: `{user}` is the home
/// directory, `{username}` the login name alone, `{p}` the game's install name,
/// `{appdata}` the platform config directory, `{prefix}` the Wine prefix a Proton launch
/// created. Anything else (for example `{steamid}`) must come from the caller.
///
/// `{prefix}` and `{username}` together are what make an imported Windows save location
/// mean something on Linux. Ludusavi's database stores
/// `<winLocalAppData>/Game/Saved` and nothing else, and the prefix tree names its user by
/// **login name**, not home path — `{user}` is the home directory, so
/// `{prefix}/drive_c/users/{user}` expands to a path containing slashes and does not exist.
/// Without `{username}` the only faithful Linux expansion is a Windows path that exists
/// nowhere, and the sync reports "collected 0 files" as though that were a result.
pub fn default_vars(
    game_name: &str,
    home: &Path,
    appdata: &Path,
    prefix: &Path,
) -> HashMap<String, String> {
    let mut vars = HashMap::new();
    vars.insert("user".to_string(), home.display().to_string());
    vars.insert("home".to_string(), home.display().to_string());
    vars.insert("username".to_string(), login_name(home));
    vars.insert("p".to_string(), game_name.to_string());
    vars.insert("name".to_string(), game_name.to_string());
    vars.insert("appdata".to_string(), appdata.display().to_string());
    vars.insert("prefix".to_string(), prefix.display().to_string());
    vars
}

/// The account name a Wine prefix writes its user tree under: USERNAME on Windows, USER
/// elsewhere, falling back to the home directory's own name — which is what a prefix
/// created by Proton uses when the environment has nothing to say.
fn login_name(home: &Path) -> String {
    for key in ["USER", "USERNAME", "LOGNAME"] {
        if let Ok(v) = std::env::var(key) {
            if !v.trim().is_empty() {
                return v;
            }
        }
    }
    home.file_name()
        .map(|s| s.to_string_lossy().to_string())
        .unwrap_or_default()
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::fs;
    use std::io::Write;

    #[test]
    fn content_hash_matches_go_vector() {
        // Golden produced by Go internal/saves.ContentHash (cross-language contract).
        let a = vec![
            FileEntry {
                key: "b.cfg".into(),
                size: 11,
                sha256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855".into(),
                mode: 0o644,
            },
            FileEntry {
                key: "a/save.dat".into(),
                size: 5,
                sha256: "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824".into(),
                mode: 0o600,
            },
        ];
        let mut b = a.clone();
        b.reverse();
        let expect = "0315f917528121b3d00b918c75fade2fc4366f0518cabadd61e3f2461e486f00";
        assert_eq!(content_hash(&a), expect);
        assert_eq!(content_hash(&b), expect, "must be order-independent");
    }

    #[test]
    fn template_expansion() {
        let mut vars = HashMap::new();
        vars.insert("user".to_string(), "/home/alice".to_string());
        vars.insert("p".to_string(), "Game".to_string());
        assert_eq!(
            expand_template("{user}/.local/share/{p}/saves", &vars),
            "/home/alice/.local/share/Game/saves"
        );
        // Unknown placeholder is left for the caller to detect.
        assert_eq!(expand_template("{steamid}/x", &vars), "{steamid}/x");
    }

    /// A save location imported from Ludusavi arrives as a Windows path with `{prefix}` in
    /// it, because that is the only honest Linux reading. If the desktop did not supply the
    /// variable, `roots_for` would see an unresolved placeholder and the sync would collect
    /// nothing while reporting success.
    #[test]
    fn default_vars_supply_the_prefix() {
        let vars = default_vars(
            "Timberborn",
            std::path::Path::new("/home/alice"),
            std::path::Path::new("/home/alice/.config"),
            std::path::Path::new("/prefixes/timberborn"),
        );
        let expanded = expand_template("{prefix}/drive_c/users/{username}/Documents/Timberborn", &vars);
        let want = format!(
            "/prefixes/timberborn/drive_c/users/{}/Documents/Timberborn",
            vars["username"]
        );
        assert_eq!(expanded, want);
        assert_eq!(
            vars.get("appdata").map(String::as_str),
            Some("/home/alice/.config")
        );
        // {user} is the home directory and must never be used for a prefix user tree:
        // interpolating it here would put "/home/alice" into the middle of the path and
        // leave a double slash where a login name belongs.
        assert!(
            !expanded.contains("//"),
            "prefix path built from a home directory: {expanded}"
        );
    }

    #[test]
    fn archive_roundtrip_preserves_content_and_mode() {
        let entries = vec![
            FileEntry {
                key: "save1.dat".into(),
                size: 5,
                sha256: hex::encode(Sha256::digest(b"hello")),
                mode: 0o640,
            },
            FileEntry {
                key: "dir/save2.dat".into(),
                size: 3,
                sha256: hex::encode(Sha256::digest(b"abc")),
                mode: 0o644,
            },
        ];
        let items = vec![
            (entries[0].clone(), b"hello".to_vec()),
            (entries[1].clone(), b"abc".to_vec()),
        ];
        let archive = build_archive(&items).unwrap();
        let back = read_archive(&archive).unwrap();
        assert_eq!(back.len(), 2);
        for (key, mode, bytes) in &back {
            let e = entries.iter().find(|e| &e.key == key).unwrap();
            assert_eq!(*mode, e.mode & 0o7777);
            assert_eq!(hex::encode(Sha256::digest(bytes)), e.sha256);
        }
    }

    #[test]
    fn entry_from_file_hashes_content() {
        let dir = std::env::temp_dir().join(format!("gd-saves-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let p = dir.join("f.bin");
        let mut f = std::fs::File::create(&p).unwrap();
        f.write_all(b"hello").unwrap();
        let e = entry_from_file("f.bin", &p).unwrap();
        assert_eq!(e.size, 5);
        assert_eq!(e.sha256, hex::encode(Sha256::digest(b"hello")));
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn collects_files_with_relative_keys() {
        let dir = std::env::temp_dir().join(format!("gd-collect-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(dir.join("sub")).unwrap();
        std::fs::write(dir.join("a.txt"), b"hello").unwrap();
        std::fs::write(dir.join("sub/b.txt"), b"world").unwrap();
        #[cfg(unix)]
        let _ = std::os::unix::fs::symlink("/etc/hostname", dir.join("link.txt"));

        let roots = vec![SaveRoot { label: "r".into(), base: dir.clone(), recursive: true }];
        let entries = collect_files(&roots).unwrap();
        assert_eq!(entries.len(), 2);
        assert_eq!(entries[0].key, "a.txt");
        assert_eq!(entries[1].key, "sub/b.txt");
        assert_eq!(entries[0].size, 5);
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn multiple_roots_namespace_keys() {
        let d1 = std::env::temp_dir().join(format!("gd-c1-{}", std::process::id()));
        let d2 = std::env::temp_dir().join(format!("gd-c2-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&d1);
        let _ = std::fs::remove_dir_all(&d2);
        std::fs::create_dir_all(&d1).unwrap();
        std::fs::create_dir_all(&d2).unwrap();
        std::fs::write(d1.join("x.txt"), b"1").unwrap();
        std::fs::write(d2.join("x.txt"), b"2").unwrap();

        let roots = vec![
            SaveRoot { label: "rootA".into(), base: d1.clone(), recursive: true },
            SaveRoot { label: "rootB".into(), base: d2.clone(), recursive: true },
        ];
        let entries = collect_files(&roots).unwrap();
        assert_eq!(entries.len(), 2);
        assert!(entries.iter().any(|e| e.key == "rootA/x.txt"));
        assert!(entries.iter().any(|e| e.key == "rootB/x.txt"));
        let a = entries.iter().find(|e| e.key == "rootA/x.txt").unwrap();
        let b = entries.iter().find(|e| e.key == "rootB/x.txt").unwrap();
        assert_ne!(a.sha256, b.sha256);
        std::fs::remove_dir_all(&d1).ok();
        std::fs::remove_dir_all(&d2).ok();
    }

    #[test]
    fn missing_root_is_an_error() {
        let roots = vec![SaveRoot { label: "x".into(), base: std::path::PathBuf::from("/no/such/dir/xyz"), recursive: true }];
        assert!(collect_files(&roots).is_err());
    }
}
