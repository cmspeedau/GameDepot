//! Live check that the desktop can consume the server's library scan results. Ignored by
//! default.
//!
//! Run with:
//!   GAMEDEPOT_TEST_URL=http://localhost:4000 \
//!   GAMEDEPOT_TEST_TOKEN=<bearer token> \
//!   GAMEDEPOT_TEST_GAME_ID=<game uuid> \
//!   cargo test --test live_detections -- --ignored --nocapture
//!
//! It exists because a detection crosses three layers no unit test spans: the rows a scan
//! wrote, the Go handler's json tags, and this crate's serde DTO. The Go side asserts the
//! same field names against a real response in
//! backend/internal/server/live_test.go, so a rename on either end fails a test on that end,
//! and this one fails if the two drift apart.

use app_lib::api::{ApiClient, HttpApiClient};

#[tokio::test]
#[ignore]
async fn live_library_detections_decode() {
    let url = std::env::var("GAMEDEPOT_TEST_URL").expect("GAMEDEPOT_TEST_URL");
    let token = std::env::var("GAMEDEPOT_TEST_TOKEN").expect("GAMEDEPOT_TEST_TOKEN");

    let client = HttpApiClient::new(url, Some(token)).expect("client");
    let rows = client.library_detections().await.expect("detections request");
    println!("{} detection(s) served", rows.len());

    for d in &rows {
        println!(
            "{} / {} in {} -> {} ({} bytes, seen {})",
            d.game_name, d.version_name, d.library, d.path, d.size, d.last_seen_at
        );
        // The library view joins on these two ids, so an empty one makes the row unusable
        // rather than merely sparse.
        assert!(!d.game_id.is_empty(), "a detection without a game id");
        assert!(!d.version_id.is_empty(), "a detection without a version id");
        assert!(!d.path.is_empty(), "a detection without a path");
        assert!(!d.last_seen_at.is_empty(), "lastSeenAt must reach the client");
    }

    if let Ok(want) = std::env::var("GAMEDEPOT_TEST_GAME_ID") {
        assert!(
            rows.iter().any(|d| d.game_id == want),
            "the scanned game {want} was not among {} rows",
            rows.len()
        );
    }
}
