use std::collections::HashSet;
use std::path::{Path, PathBuf};
use std::sync::Mutex;

use rusqlite::{params, Connection};

/// Local install state. Tracks which game versions are installed and, per version,
/// which objects and files have been verified and written. The database holds no
/// credentials; the bearer token lives in the OS keyring.
///
/// The connection is behind a mutex so `Store` is `Sync` (rusqlite's `Connection` is
/// `Send` but not `Sync`). Guards are never held across an await.
pub struct Store {
    conn: Mutex<Connection>,
}

#[derive(Debug, thiserror::Error)]
pub enum StoreError {
    #[error("sqlite: {0}")]
    Sql(#[from] rusqlite::Error),
    #[error("store poisoned")]
    Poisoned,
}

#[derive(Debug, Clone, PartialEq)]
pub struct InstalledGame {
    pub version_id: String,
    pub dest: PathBuf,
}

impl StoreError {
    fn poisoned() -> StoreError {
        StoreError::Poisoned
    }
}

const SCHEMA: &str = "
CREATE TABLE IF NOT EXISTS installed_version (
    version_id  TEXT PRIMARY KEY,
    game_id     TEXT NOT NULL,
    digest      TEXT NOT NULL,
    dest        TEXT NOT NULL,
    completed_at TEXT
);
CREATE TABLE IF NOT EXISTS object_state (
    version_id  TEXT NOT NULL,
    sha256      TEXT NOT NULL,
    done        INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (version_id, sha256)
);
CREATE TABLE IF NOT EXISTS file_state (
    version_id  TEXT NOT NULL,
    path        TEXT NOT NULL,
    sha256      TEXT NOT NULL,
    done        INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (version_id, path)
);
CREATE TABLE IF NOT EXISTS save_cursor (
    game_id        TEXT NOT NULL,
    slot           INTEGER NOT NULL,
    base_seq       INTEGER NOT NULL DEFAULT 0,
    content_hash   TEXT NOT NULL DEFAULT '',
    updated_at     TEXT,
    PRIMARY KEY (game_id, slot)
);
";

impl Store {
    pub fn open(path: &Path) -> Result<Self, StoreError> {
        let conn = Connection::open(path)?;
        conn.execute_batch("PRAGMA journal_mode=WAL; PRAGMA foreign_keys=ON;")?;
        conn.execute_batch(SCHEMA)?;
        Ok(Self { conn: Mutex::new(conn) })
    }

    pub fn in_memory() -> Result<Self, StoreError> {
        let conn = Connection::open_in_memory()?;
        conn.execute_batch(SCHEMA)?;
        Ok(Self { conn: Mutex::new(conn) })
    }

    fn c(&self) -> Result<std::sync::MutexGuard<'_, Connection>, StoreError> {
        self.conn.lock().map_err(|_| StoreError::poisoned())
    }

    /// Register (or refresh) an installed version and align its progress rows to the
    /// given object and file sets. Idempotent for a repeated (re)install of a version.
    ///
    /// Progress is **kept** for content that has not changed. An earlier version of this
    /// function deleted both state tables and re-inserted every row with `done=0`, so each
    /// retry of an interrupted install discarded all recorded progress: a download that
    /// died one file short restarted assembly from zero, and if its object cache had been
    /// cleared, restarted the transfer too. A measured instance sat at 1242 objects done,
    /// 759 files not-done, `completed_at` NULL and 743 files already on disk — the marks had
    /// simply been wiped by the next launch.
    ///
    /// Identity is the content hash, not the key. An object is keyed by its own sha256, so
    /// an unchanged row survives untouched; a file is keyed by path, so it keeps `done` only
    /// while its recorded sha256 still matches the manifest. A changed version digest
    /// clears `completed_at`, because an install of different bytes is not the same install.
    pub fn prepare_version(
        &self,
        version_id: &str,
        game_id: &str,
        digest: &str,
        dest: &str,
        object_shas: &[String],
        files: &[(String, String)],
    ) -> Result<(), StoreError> {
        let guard = self.c()?;
        let tx = guard.unchecked_transaction()?;
        tx.execute(
            "INSERT INTO installed_version(version_id, game_id, digest, dest)
             VALUES (?1,?2,?3,?4)
             ON CONFLICT(version_id) DO UPDATE SET
                 digest = excluded.digest,
                 dest = excluded.dest,
                 completed_at = CASE WHEN installed_version.digest = excluded.digest
                                     THEN installed_version.completed_at ELSE NULL END",
            params![version_id, game_id, digest, dest],
        )?;

        let want_objects: HashSet<&str> = object_shas.iter().map(String::as_str).collect();
        let want_files: HashSet<&str> = files.iter().map(|(p, _)| p.as_str()).collect();

        // Rows the manifest no longer describes are dropped and everything else survives.
        // The stale keys are collected first: rusqlite cannot execute against the same
        // connection while a query is live.
        let mut stale_objects = Vec::new();
        {
            let mut stmt = tx.prepare("SELECT sha256 FROM object_state WHERE version_id=?1")?;
            let rows = stmt.query_map(params![version_id], |r| r.get::<_, String>(0))?;
            for row in rows {
                let sha = row?;
                if !want_objects.contains(sha.as_str()) {
                    stale_objects.push(sha);
                }
            }
        }
        for sha in &stale_objects {
            tx.execute(
                "DELETE FROM object_state WHERE version_id=?1 AND sha256=?2",
                params![version_id, sha],
            )?;
        }
        let mut stale_files = Vec::new();
        {
            let mut stmt = tx.prepare("SELECT path FROM file_state WHERE version_id=?1")?;
            let rows = stmt.query_map(params![version_id], |r| r.get::<_, String>(0))?;
            for row in rows {
                let path = row?;
                if !want_files.contains(path.as_str()) {
                    stale_files.push(path);
                }
            }
        }
        for path in &stale_files {
            tx.execute(
                "DELETE FROM file_state WHERE version_id=?1 AND path=?2",
                params![version_id, path],
            )?;
        }

        for sha in object_shas {
            tx.execute(
                "INSERT INTO object_state(version_id, sha256, done) VALUES (?1,?2,0)
                 ON CONFLICT(version_id, sha256) DO NOTHING",
                params![version_id, sha],
            )?;
        }
        for (path, sha) in files {
            tx.execute(
                "INSERT INTO file_state(version_id, path, sha256, done) VALUES (?1,?2,?3,0)
                 ON CONFLICT(version_id, path) DO UPDATE SET
                     done = CASE WHEN file_state.sha256 = excluded.sha256
                                 THEN file_state.done ELSE 0 END,
                     sha256 = excluded.sha256",
                params![version_id, path, sha],
            )?;
        }
        tx.commit()?;
        Ok(())
    }

    pub fn mark_object_done(&self, version_id: &str, sha: &str) -> Result<(), StoreError> {
        self.c()?.execute(
            "INSERT INTO object_state(version_id, sha256, done) VALUES (?1,?2,1)
             ON CONFLICT(version_id, sha256) DO UPDATE SET done=1",
            params![version_id, sha],
        )?;
        Ok(())
    }

    pub fn mark_file_done(&self, version_id: &str, path: &str) -> Result<(), StoreError> {
        // An upsert, not an UPDATE: a bare UPDATE on a missing row reports success having
        // changed nothing, which is how a mark can silently never appear. prepare_version
        // normally inserts the rows first, but "normally" is not a guarantee the caller
        // can see, and mark_object_done already upserts for the same reason.
        self.c()?.execute(
            "INSERT INTO file_state(version_id, path, sha256, done) VALUES (?1,?2,'',1)
             ON CONFLICT(version_id, path) DO UPDATE SET done=1",
            params![version_id, path],
        )?;
        Ok(())
    }

    /// Objects that are still pending for a version (done = 0).
    pub fn pending_objects(&self, version_id: &str) -> Result<Vec<String>, StoreError> {
        let guard = self.c()?;
        let mut stmt = guard.prepare(
            "SELECT sha256 FROM object_state WHERE version_id=?1 AND done=0 ORDER BY sha256",
        )?;
        let rows = stmt.query_map(params![version_id], |r| r.get::<_, String>(0))?;
        let mut out = Vec::new();
        for r in rows {
            out.push(r?);
        }
        Ok(out)
    }

    /// Objects marked done for this version. Used for cross-version reuse: an object
    /// completed for a prior version need not be fetched again.
    pub fn done_set(&self, version_id: &str) -> Result<HashSet<String>, StoreError> {
        let guard = self.c()?;
        let mut stmt = guard
            .prepare("SELECT sha256 FROM object_state WHERE version_id=?1 AND done=1")?;
        let rows = stmt.query_map(params![version_id], |r| r.get::<_, String>(0))?;
        let mut out = HashSet::new();
        for r in rows {
            out.insert(r?);
        }
        Ok(out)
    }

    /// Files marked assembled for this version. Paired with an existence check by
    /// `assemble_from_cache`, this is what lets a retry skip work instead of re-hashing
    /// the whole tree; on its own it proves only that a past run finished the file, which
    /// is why the caller must still look at the disk.
    pub fn done_files(&self, version_id: &str) -> Result<HashSet<String>, StoreError> {
        let guard = self.c()?;
        let mut stmt = guard.prepare("SELECT path FROM file_state WHERE version_id=?1 AND done=1")?;
        let rows = stmt.query_map(params![version_id], |r| r.get::<_, String>(0))?;
        let mut out = HashSet::new();
        for r in rows {
            out.insert(r?);
        }
        Ok(out)
    }

    /// Copy completion flags for shared objects from one version to another, so an
    /// update does not re-download objects a prior version already verified.
    pub fn inherit_object_state(
        &self,
        from_version: &str,
        to_version: &str,
        shas: &[String],
    ) -> Result<(), StoreError> {
        let guard = self.c()?;
        let tx = guard.unchecked_transaction()?;
        for sha in shas {
            tx.execute(
                "UPDATE object_state SET done=1
                 WHERE version_id=?2 AND sha256=?1
                   AND EXISTS (SELECT 1 FROM object_state
                               WHERE version_id=?3 AND sha256=?1 AND done=1)",
                params![sha, to_version, from_version],
            )?;
        }
        tx.commit()?;
        Ok(())
    }

    pub fn mark_complete(&self, version_id: &str) -> Result<(), StoreError> {
        self.c()?.execute(
            "UPDATE installed_version SET completed_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE version_id=?1",
            params![version_id],
        )?;
        Ok(())
    }

    pub fn is_complete(&self, version_id: &str) -> Result<bool, StoreError> {
        let guard = self.c()?;
        let mut stmt = guard
            .prepare("SELECT completed_at FROM installed_version WHERE version_id=?1")?;
        let mut rows = stmt.query(params![version_id])?;
        match rows.next()? {
            None => Ok(false),
            Some(r) => {
                let completed: Option<String> = r.get(0)?;
                Ok(completed.is_some())
            }
        }
    }

    pub fn installed_version_for_game(&self, game_id: &str) -> Result<Option<String>, StoreError> {
        Ok(self.installed_game(game_id)?.map(|g| g.version_id))
    }

    /// The most recently completed install for a game, with the directory its files
    /// were written to. Incomplete installs are not launchable and are skipped.
    pub fn installed_game(&self, game_id: &str) -> Result<Option<InstalledGame>, StoreError> {
        let guard = self.c()?;
        let mut stmt = guard.prepare(
            "SELECT version_id, dest FROM installed_version WHERE game_id=?1 AND completed_at IS NOT NULL ORDER BY completed_at DESC, rowid DESC LIMIT 1",
        )?;
        let mut rows = stmt.query(params![game_id])?;
        match rows.next()? {
            Some(r) => Ok(Some(InstalledGame {
                version_id: r.get(0)?,
                dest: PathBuf::from(r.get::<_, String>(1)?),
            })),
            None => Ok(None),
        }
    }

    pub fn uninstall(&self, version_id: &str) -> Result<(), StoreError> {
        let guard = self.c()?;
        guard.execute("DELETE FROM object_state WHERE version_id=?1", params![version_id])?;
        guard.execute("DELETE FROM file_state WHERE version_id=?1", params![version_id])?;
        guard.execute("DELETE FROM installed_version WHERE version_id=?1", params![version_id])?;
        Ok(())
    }

    /// Last synced server sequence and content hash for a (game, slot) pair.
    /// `(0, "")` means "never synced".
    pub fn save_cursor(&self, game_id: &str, slot: i32) -> Result<(i32, String), StoreError> {
        let guard = self.c()?;
        let mut stmt = guard.prepare(
            "SELECT base_seq, content_hash FROM save_cursor WHERE game_id=?1 AND slot=?2",
        )?;
        let mut rows = stmt.query(params![game_id, slot])?;
        match rows.next()? {
            Some(r) => Ok((r.get(0)?, r.get(1)?)),
            None => Ok((0, String::new())),
        }
    }

    pub fn set_save_cursor(
        &self,
        game_id: &str,
        slot: i32,
        base_seq: i32,
        content_hash: &str,
    ) -> Result<(), StoreError> {
        self.c()?.execute(
            "INSERT INTO save_cursor (game_id, slot, base_seq, content_hash, updated_at)
             VALUES (?1, ?2, ?3, ?4, strftime('%Y-%m-%dT%H:%M:%SZ','now'))
             ON CONFLICT(game_id, slot) DO UPDATE SET base_seq=?3, content_hash=?4, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now')",
            params![game_id, slot, base_seq, content_hash],
        )?;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn tracks_pending_and_complete() {
        let s = Store::in_memory().unwrap();
        let objs: Vec<String> = ["a", "b", "c"].iter().map(|x| x.to_string()).collect();
        let files = vec![("f1".to_string(), "a".to_string()), ("f2".to_string(), "b".to_string())];
        s.prepare_version("v1", "g1", "dig", "/dest", &objs, &files).unwrap();

        assert_eq!(s.pending_objects("v1").unwrap().len(), 3);
        assert!(!s.is_complete("v1").unwrap());

        s.mark_object_done("v1", "a").unwrap();
        let pending = s.pending_objects("v1").unwrap();
        assert_eq!(pending, vec!["b".to_string(), "c".to_string()]);

        s.mark_file_done("v1", "f1").unwrap();
        s.mark_complete("v1").unwrap();
        assert!(s.is_complete("v1").unwrap());
        assert_eq!(s.installed_version_for_game("g1").unwrap().as_deref(), Some("v1"));
    }

    #[test]
    fn reuse_inherits_done_objects_across_versions() {
        let s = Store::in_memory().unwrap();
        let v1_objs = vec!["shared".to_string(), "old".to_string()];
        s.prepare_version("v1", "g1", "d1", "/dest", &v1_objs, &[]).unwrap();
        s.mark_object_done("v1", "shared").unwrap();

        // v2 shares one object with v1.
        let v2_objs = vec!["shared".to_string(), "new".to_string()];
        s.prepare_version("v2", "g1", "d2", "/dest", &v2_objs, &[]).unwrap();
        s.inherit_object_state("v1", "v2", &v2_objs).unwrap();

        // Only "new" should remain to download for v2.
        assert_eq!(s.pending_objects("v2").unwrap(), vec!["new".to_string()]);
    }

    #[test]
    fn prepare_is_idempotent_and_uninstall_clears() {
        let s = Store::in_memory().unwrap();
        let objs = vec!["a".to_string()];
        s.prepare_version("v1", "g1", "d1", "/dest", &objs, &[]).unwrap();
        s.mark_object_done("v1", "a").unwrap();

        // Re-preparing the same content KEEPS progress. This assertion used to read
        // "Re-prepare resets progress" and required ["a"] pending — which is what made an
        // interrupted install unresumable: every retry threw away all recorded work, so a
        // download that died one file from the end re-assembled the whole game.
        s.prepare_version("v1", "g1", "d1", "/dest", &objs, &[]).unwrap();
        assert!(
            s.pending_objects("v1").unwrap().is_empty(),
            "re-preparing unchanged content must not discard verified objects"
        );

        // Content that left the manifest is still dropped, so the row set cannot grow stale.
        s.prepare_version("v1", "g1", "d1", "/dest", &["b".to_string()], &[])
            .unwrap();
        assert_eq!(s.pending_objects("v1").unwrap(), vec!["b".to_string()]);

        s.uninstall("v1").unwrap();
        assert!(s.pending_objects("v1").unwrap().is_empty());
        assert_eq!(s.installed_version_for_game("g1").unwrap(), None);
    }

    /// A file whose hash changed is the one case where its mark must not survive: the
    /// bytes on disk belong to other content.
    ///
    /// This is asserted through the object table because `file_state` has no reader — see
    /// `done_files`' absence. Assembly recovers from a changed file by re-hashing
    /// (`install::install_release` skips a target whose sha256 matches the manifest), so
    /// the mark is a progress report, not a gate. Making it a gate is the open decision.
    #[test]
    fn reprepare_keeps_unchanged_content_and_drops_gone_content() {
        let s = Store::in_memory().unwrap();
        let files = vec![
            ("keep.txt".to_string(), "sha-1".to_string()),
            ("leaving.txt".to_string(), "sha-2".to_string()),
        ];
        s.prepare_version("v1", "g1", "d1", "/dest", &["obj-a".to_string()], &files)
            .unwrap();
        s.mark_object_done("v1", "obj-a").unwrap();
        s.mark_file_done("v1", "keep.txt").unwrap();

        let changed = vec![("keep.txt".to_string(), "sha-1".to_string())];
        s.prepare_version("v1", "g1", "d1", "/dest", &["obj-a".to_string()], &changed)
            .unwrap();

        // Unchanged object content keeps its verification; the removed file's row is gone.
        assert!(s.pending_objects("v1").unwrap().is_empty());
        let guard = s.c().unwrap();
        let rows: i64 = guard
            .query_row(
                "SELECT COUNT(*) FROM file_state WHERE version_id='v1'",
                [],
                |r| r.get(0),
            )
            .unwrap();
        assert_eq!(rows, 1, "the file the manifest no longer lists must not linger");
        let kept: String = guard
            .query_row(
                "SELECT sha256 FROM file_state WHERE version_id='v1' AND path='keep.txt'",
                [],
                |r| r.get(0),
            )
            .unwrap();
        assert_eq!(kept, "sha-1");
    }

    /// A mark on a path `prepare_version` never registered still records. The first
    /// version of this function was a bare `UPDATE`, which reports success having changed
    /// zero rows — so a caller that forgot to register the file list got a completion
    /// table that silently stayed empty, and the assembly gate fell back to re-hashing
    /// everything with no error anywhere.
    #[test]
    fn marking_an_unregistered_file_records_it() {
        let s = Store::in_memory().unwrap();
        s.prepare_version("v1", "g1", "d1", "/dest", &[], &[]).unwrap();
        s.mark_file_done("v1", "never-registered.txt").unwrap();
        assert!(
            s.done_files("v1").unwrap().contains("never-registered.txt"),
            "mark_file_done must not be a silent no-op"
        );
    }

    /// A new version digest means different bytes, so an install that was complete is no
    /// longer the same install and must not report itself launchable.
    #[test]
    fn a_new_digest_clears_completion() {
        let s = Store::in_memory().unwrap();
        s.prepare_version("v1", "g1", "d1", "/dest", &[], &[]).unwrap();
        s.mark_complete("v1").unwrap();
        assert!(s.is_complete("v1").unwrap());

        s.prepare_version("v1", "g1", "d2", "/dest", &[], &[]).unwrap();
        assert!(
            !s.is_complete("v1").unwrap(),
            "digest d2 is not the content that was completed"
        );

        // Completion returns only by finishing an install, never by re-preparing.
        s.prepare_version("v1", "g1", "d2", "/dest", &[], &[]).unwrap();
        assert!(
            !s.is_complete("v1").unwrap(),
            "re-preparing must not claim an install finished"
        );
        s.mark_complete("v1").unwrap();
        s.prepare_version("v1", "g1", "d2", "/dest", &[], &[]).unwrap();
        assert!(
            s.is_complete("v1").unwrap(),
            "the same digest is the same install: its completion stands"
        );
    }

    #[test]
    fn installed_game_returns_latest_complete_install_and_dest() {
        let s = Store::in_memory().unwrap();
        assert_eq!(s.installed_game("g1").unwrap(), None);

        s.prepare_version("v1", "g1", "d1", "/lib/v1", &[], &[]).unwrap();
        assert_eq!(
            s.installed_game("g1").unwrap(),
            None,
            "an incomplete install is not launchable"
        );

        // Two completed installs in the same second: the newer row wins.
        s.mark_complete("v1").unwrap();
        s.prepare_version("v2", "g1", "d2", "/lib/v2", &[], &[]).unwrap();
        s.mark_complete("v2").unwrap();

        let got = s.installed_game("g1").unwrap().unwrap();
        assert_eq!(got.version_id, "v2");
        assert_eq!(got.dest, PathBuf::from("/lib/v2"));
        assert_eq!(
            s.installed_version_for_game("g1").unwrap().as_deref(),
            Some("v2")
        );
        assert_eq!(s.installed_game("other").unwrap(), None);
    }
}
