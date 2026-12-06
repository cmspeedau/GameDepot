//! Live launch of an installed release against a running GameDepot server. Ignored by
//! default.
//!
//! Run with:
//!   GAMEDEPOT_TEST_URL=http://localhost:4000 \
//!   GAMEDEPOT_TEST_TOKEN=<bearer token> \
//!   GAMEDEPOT_TEST_GAME_ID=<game uuid> \
//!   GAMEDEPOT_TEST_VERSION_ID=<published version uuid> \
//!   cargo test --test live_launch -- --ignored --nocapture
//!
//! Every other launch test hands `build_command` a hand-written spec. This is the only one
//! that exercises the whole chain on a real machine: the mode bits recorded in the manifest
//! survive install, the exec bit install restores is what actually makes the file
//! spawnable, the recipe an admin saved on the server becomes a spec, and the working
//! directory and environment the game reads are the ones the server sent.
//!
//! The fixture game is a shell script that writes what it observed into
//! `launch-proof.txt`, so the assertions are about the process the game really ran in, not
//! about the arguments we think were passed.
//!
//! Not covered: `commands::launch_installed` itself, which needs a running Tauri app and a
//! keyring. Its parts are covered here, and the two calls it makes when a game exits are
//! made below the same way it makes them.

use app_lib::api::{ApiClient, HttpApiClient};
use app_lib::download::SystemSleeper;
use app_lib::installer::Installer;
use app_lib::launch;
use app_lib::prefix;
use app_lib::store::Store;
use std::sync::Arc;
use std::time::Instant;

#[tokio::test]
#[ignore]
async fn live_launch_installed_game() {
    let url = std::env::var("GAMEDEPOT_TEST_URL").expect("GAMEDEPOT_TEST_URL");
    let token = std::env::var("GAMEDEPOT_TEST_TOKEN").expect("GAMEDEPOT_TEST_TOKEN");
    let game = std::env::var("GAMEDEPOT_TEST_GAME_ID").expect("GAMEDEPOT_TEST_GAME_ID");
    let version_id =
        std::env::var("GAMEDEPOT_TEST_VERSION_ID").expect("GAMEDEPOT_TEST_VERSION_ID");

    let client = HttpApiClient::new(url, Some(token)).expect("client");

    // Install for real, over HTTP, into a throwaway directory.
    let tag = std::process::id();
    let cache = std::env::temp_dir().join(format!("gd-live-launch-cache-{tag}"));
    let dest = std::env::temp_dir().join(format!("gd-live-launch-dest-{tag}"));
    let _ = std::fs::remove_dir_all(&cache);
    let _ = std::fs::remove_dir_all(&dest);

    let installer = Installer {
        client: Arc::new(client.clone()),
        store: Arc::new(Store::in_memory().expect("store")),
        cache_dir: cache.clone(),
        concurrency: 4,
        max_attempts: 3,
        sleeper: Arc::new(SystemSleeper),
    };
    let report = installer
        .install_version(&game, &version_id, &dest)
        .await
        .expect("install");
    println!("installed {} files, {} bytes", report.files.len(), report.bytes);
    assert!(!report.files.is_empty(), "nothing installed");

    // Without this the spawn below is a permission error, and it is the one link between
    // the manifest's mode and a game that can actually start.
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let mode = std::fs::metadata(dest.join("game.sh"))
            .expect("game.sh missing after install")
            .permissions()
            .mode();
        assert!(mode & 0o111 != 0, "game.sh lost its exec bit: {:o}", mode & 0o777);
        println!("exec bit survived install: {:o}", mode & 0o777);
    }

    // The recipe is the server's, not the test's: this is what an admin configured.
    let recipe = client.recipe(&game).await.expect("recipe");
    assert_eq!(recipe.profile.runner, "direct", "runner = {:?}", recipe.profile.runner);
    assert_eq!(recipe.profile.exe, "game.sh", "exe = {:?}", recipe.profile.exe);
    println!(
        "recipe from server: runner={} exe={} env={:?}",
        recipe.profile.runner, recipe.profile.exe, recipe.profile.env
    );

    let prefix = prefix::prefix_path(&game, "default").expect("prefix path");
    let spec = launch::recipe_launch_spec(&recipe.profile, &dest, &game, None, None, prefix)
        .expect("launch spec from the server recipe");

    let proof = dest.join("launch-proof.txt");
    let _ = std::fs::remove_file(&proof);

    let started = Instant::now();
    let output = tokio::task::spawn_blocking(move || {
        launch::build_command(&spec)
            .stdin(std::process::Stdio::null())
            .output()
    })
    .await
    .expect("join")
    .expect("spawn the installed game");
    let elapsed = started.elapsed();

    assert!(output.status.success(), "game exited with {:?}", output.status.code());
    println!(
        "launched, exit {:?} after {:.2}s",
        output.status.code(),
        elapsed.as_secs_f64()
    );

    // The script slept for a second, so a short elapsed time means it never ran.
    assert!(
        elapsed.as_millis() >= 900,
        "returned in {} ms, the game did not actually run",
        elapsed.as_millis()
    );

    let observed = std::fs::read_to_string(&proof).expect("the game wrote no proof file");
    println!("proof:\n{}", observed.trim());
    assert!(
        observed.contains(&format!("cwd={}", dest.display())),
        "working directory was not the install dir: {observed}"
    );
    assert!(
        observed.contains("marker=hello-from-recipe"),
        "the recipe's environment did not reach the process: {observed}"
    );

    // What launch_installed reports when a game exits.
    let compat = if output.status.success() { "works" } else { "broken" };
    client
        .record_compatibility(&game, compat)
        .await
        .expect("record compatibility");
    let seconds = elapsed.as_secs().max(1);
    client.post_playtime(&game, seconds).await.expect("post playtime");
    println!("reported compatibility={compat} playtime={seconds}s");

    let _ = std::fs::remove_dir_all(&dest);
    let _ = std::fs::remove_dir_all(&cache);
}
