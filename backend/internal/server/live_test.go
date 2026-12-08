package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cmspeedau/gamedepot/internal/auth"
	db "github.com/cmspeedau/gamedepot/internal/database/db"
)

// TestLivePairingRotatesTheSameDevice is the guard for re-pairing. Claim used to insert a
// clients row unconditionally, so pairing the same laptop three times left three live
// devices with three tokens — and installs, detections and save cursors were attributed to
// whichever row the client happened to authenticate as. Rotation is decided against real
// rows, so only a real Postgres can see it.
//
// Run it with GAMEDEPOT_LIVE_DB=1 and DATABASE_URL pointing at a MIGRATED THROWAWAY
// database: it creates a user and cleans up, but must not be aimed at the deploy stack.
func TestLivePairingRotatesTheSameDevice(t *testing.T) {
	if os.Getenv("GAMEDEPOT_LIVE_DB") != "1" {
		t.Skip("set GAMEDEPOT_LIVE_DB=1 and DATABASE_URL to check against a real database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}

	userID := uuid.New()
	name := "rotate-probe-" + userID.String()[:8]
	if _, err := pool.Exec(ctx,
		"INSERT INTO users (id, username, display_name, password_hash) VALUES ($1,$2,$3,'x')",
		userID, name, name); err != nil {
		t.Fatalf("create user: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM clients WHERE user_id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM pairing_codes WHERE approved_by = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
	}()

	s := New(testConfig(), pool)
	handler := s.Handler()

	// approveAndClaim writes an approved code the way the dashboard would, claims it, and
	// returns what the device got.
	approveAndClaim := func() (string, string) {
		plain := strings.ToUpper(uuid.New().String()[:12])
		if _, err := pool.Exec(ctx,
			`INSERT INTO pairing_codes (code_hash, name, platform, scopes, expires_at, approved_by, approved_at)
			 VALUES ($1,'desktop','linux','{library:read}', now() + interval '10 minutes', $2, now())`,
			auth.TokenHash(plain), userID); err != nil {
			t.Fatalf("insert code: %v", err)
		}
		body, _ := json.Marshal(map[string]string{"code": plain})
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/pairing/claim", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("claim: %d %s", w.Code, w.Body.String())
		}
		var out struct {
			ClientID string `json:"clientId"`
			Token    string `json:"token"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode claim: %v (%s)", err, w.Body.String())
		}
		return out.ClientID, out.Token
	}

	var clientCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM clients WHERE user_id = $1`, userID).Scan(&clientCount); err != nil {
		t.Fatalf("count: %v", err)
	}
	if clientCount != 0 {
		t.Fatalf("the probe user already has %d clients", clientCount)
	}

	firstID, firstToken := approveAndClaim()
	if n := func() int {
		var c int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM clients WHERE user_id = $1`, userID).Scan(&c); err != nil {
			t.Fatalf("count: %v", err)
		}
		return c
	}(); n != 1 {
		t.Fatalf("after the first claim there are %d clients, want 1", n)
	}

	secondID, secondToken := approveAndClaim()
	var n int
	var stored string
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM clients WHERE user_id = $1`, userID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT encode(token_hash,'hex') FROM clients WHERE user_id = $1`, userID).Scan(&stored); err != nil {
		t.Fatalf("hash: %v", err)
	}
	if n != 1 {
		t.Errorf("re-pairing the same device left %d clients, want 1 (rotating)", n)
	}
	if secondID != firstID {
		t.Errorf("client id changed from %s to %s; the device must keep its row", firstID, secondID)
	}
	if secondToken == firstToken {
		t.Error("the token was not rotated, so the old device credential still works")
	}
	if want := hex.EncodeToString(auth.TokenHash(secondToken)); stored != want {
		t.Errorf("stored token hash %s does not match the token handed to the second claim (%s)", stored, want)
	}

	// Rotation is only correct if the superseded credential is dead.
	asToken := func(token string) int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		handler.ServeHTTP(w, req)
		return w.Code
	}
	if code := asToken(firstToken); code != http.StatusUnauthorized {
		t.Errorf("the superseded token still authenticates: %d", code)
	}
	if code := asToken(secondToken); code != http.StatusOK {
		t.Errorf("the rotated token does not work: %d", code)
	}
}

// Live check against a real Postgres, gated behind GAMEDEPOT_LIVE_DB=1 with
// DATABASE_URL pointing at a migrated database.
//
// It exists because game_companies once had PRIMARY KEY (game_id, company_id), which
// left the role column unable to hold both roles for one company. LinkGameCompany is
// ON CONFLICT DO NOTHING, so the second role disappeared without an error: every
// self-published title (developer and publisher are the same studio) lost its
// publisher on ingest. Migration 00010 widened the key; nothing in the unit suite can
// see either the bug or the fix, because they need the constraint to exist.
func TestLiveCompanyRolesPersist(t *testing.T) {
	if os.Getenv("GAMEDEPOT_LIVE_DB") != "1" {
		t.Skip("set GAMEDEPOT_LIVE_DB=1 and DATABASE_URL to check against a real database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
	q := db.New(pool)

	gameID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	companyID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	studio := "Verify Studio " + uuid.NewString()[:8]

	if _, err := q.CreateGame(ctx, db.CreateGameParams{
		ID:   gameID,
		Slug: "verify-" + uuid.NewString()[:8],
		Name: studio,
	}); err != nil {
		t.Fatalf("create game: %v", err)
	}
	if _, err := q.CreateCompany(ctx, db.CreateCompanyParams{ID: companyID, Name: studio}); err != nil {
		t.Fatalf("create company: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, "DELETE FROM games WHERE id = $1", gameID)
		_, _ = pool.Exec(ctx, "DELETE FROM companies WHERE id = $1", companyID)
	}()

	link := func(role string) {
		if err := q.LinkGameCompany(ctx, db.LinkGameCompanyParams{
			GameID: gameID, CompanyID: companyID, Role: role,
		}); err != nil {
			t.Fatalf("link %s: %v", role, err)
		}
	}
	roles := func() map[string]bool {
		rows, err := q.ListCompaniesForGame(ctx, gameID)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		got := map[string]bool{}
		for _, row := range rows {
			if row.Name != studio {
				continue
			}
			got[row.Role] = true
		}
		return got
	}

	// One studio wearing both hats must keep both.
	link("developer")
	link("publisher")
	got := roles()
	if !got["developer"] || !got["publisher"] {
		t.Fatalf("roles = %v, want both developer and publisher", got)
	}

	// Re-applying the same metadata stays idempotent.
	link("developer")
	link("publisher")
	if n := countRows(ctx, t, pool, gameID); n != 2 {
		t.Fatalf("relinking produced %d rows, want 2", n)
	}

	// A role-scoped unlink must not touch the other role — the shape the game form
	// depends on when a selection is cleared.
	if err := q.UnlinkGameCompaniesByRole(ctx, db.UnlinkGameCompaniesByRoleParams{
		GameID: gameID, Role: "publisher",
	}); err != nil {
		t.Fatalf("unlink publisher: %v", err)
	}
	got = roles()
	if !got["developer"] || got["publisher"] {
		t.Fatalf("after unlinking publisher roles = %v, want developer only", got)
	}
}

// TestLiveLibraryScanDetectsAndPrunes drives the scan against a real database and a
// real directory tree, gated with GAMEDEPOT_LIVE_DB=1.
//
// None of this is visible to a fake. Two passes over the same file must update the one
// row keyed (library_id, version_id, executable) rather than accumulate a row per scan;
// a file removed from disk must stop being reported, which depends on last_seen_at
// landing after the pass bound rather than being truncated away by it; and the walk has
// to match a launch executable relative to the library root the way the on-demand route
// promises.
func TestLiveLibraryScanDetectsAndPrunes(t *testing.T) {
	if os.Getenv("GAMEDEPOT_LIVE_DB") != "1" {
		t.Skip("set GAMEDEPOT_LIVE_DB=1 and DATABASE_URL to check against a real database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
	s := New(testConfig(), pool)

	const rel = "Game.app/Contents/MacOS/Game"
	root := t.TempDir()
	exe := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
		t.Fatal(err)
	}
	body := []byte("not a real binary, only bytes for the walk to find")
	if err := os.WriteFile(exe, body, 0o755); err != nil {
		t.Fatal(err)
	}

	suffix := uuid.NewString()[:8]
	libraryID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	gameID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	versionID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	if _, err := s.db.CreateLibrary(ctx, db.CreateLibraryParams{
		ID: libraryID, Name: "scan " + suffix, Path: root, Kind: "directory",
	}); err != nil {
		t.Fatalf("create library: %v", err)
	}
	if _, err := s.db.CreateGame(ctx, db.CreateGameParams{
		ID: gameID, Slug: "scan-" + suffix, Name: "Scan Game " + suffix,
	}); err != nil {
		t.Fatalf("create game: %v", err)
	}
	if _, err := s.db.CreateGameVersion(ctx, db.CreateGameVersionParams{
		ID: versionID, GameID: gameID, Name: "1.0", Platform: "macos",
	}); err != nil {
		t.Fatalf("create version: %v", err)
	}
	if _, err := s.db.CreateLaunch(ctx, db.CreateLaunchParams{
		ID: pgtype.UUID{Bytes: uuid.New(), Valid: true}, VersionID: versionID,
		Platform: "macos", Name: "play", Executable: rel,
		// arguments is text[] NOT NULL, and a nil slice reaches Postgres as SQL NULL
		// rather than the empty array the column default would have supplied.
		Arguments: []string{},
	}); err != nil {
		t.Fatalf("create launch: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, "DELETE FROM games WHERE id = $1", gameID)
		_, _ = pool.Exec(ctx, "DELETE FROM libraries WHERE id = $1", libraryID)
	}()

	lib, err := s.db.GetLibrary(ctx, libraryID)
	if err != nil {
		t.Fatalf("get library: %v", err)
	}
	mine := func() []db.ListLibraryDetectionsRow {
		rows, err := s.db.ListLibraryDetections(ctx)
		if err != nil {
			t.Fatalf("list detections: %v", err)
		}
		var out []db.ListLibraryDetectionsRow
		for _, r := range rows {
			if r.LibraryID == libraryID && r.VersionID == versionID {
				out = append(out, r)
			}
		}
		return out
	}

	if _, err := s.scanLibrary(ctx, lib, time.Now()); err != nil {
		t.Fatalf("first scan: %v", err)
	}
	found := mine()
	if len(found) != 1 {
		t.Fatalf("after the first scan there are %d rows, want 1", len(found))
	}
	if found[0].Path != exe {
		t.Errorf("path = %q, want %q", found[0].Path, exe)
	}
	if found[0].Size != int64(len(body)) {
		t.Errorf("size = %d, want %d", found[0].Size, len(body))
	}
	if found[0].GameName != "Scan Game "+suffix || found[0].VersionName != "1.0" {
		t.Errorf("joined names = %q / %q", found[0].GameName, found[0].VersionName)
	}
	firstSeen := found[0].FirstSeenAt

	// The device-facing route has to serve the same rows, in the shape api.rs decodes.
	served := func() []map[string]any {
		gin.SetMode(gin.TestMode)
		r := gin.New()
		r.GET("/api/v1/library/detections", s.handleLibraryDetections)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/library/detections", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("detections status = %d, want 200", w.Code)
		}
		var all []map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &all); err != nil {
			t.Fatalf("detections body is not JSON: %v (%q)", err, w.Body.String())
		}
		var out []map[string]any
		for _, d := range all {
			if d["versionId"] == uuid.UUID(versionID.Bytes).String() {
				out = append(out, d)
			}
		}
		return out
	}
	got := served()
	if len(got) != 1 {
		t.Fatalf("the route served %d detections, want 1", len(got))
	}
	if got[0]["path"] != exe || got[0]["size"] != float64(len(body)) || got[0]["library"] != "scan "+suffix {
		t.Errorf("served detection = %+v", got[0])
	}
	if got[0]["executable"] != rel {
		t.Errorf("executable = %v, want the launch path %q", got[0]["executable"], rel)
	}
	if seen, _ := got[0]["lastSeenAt"].(string); !strings.HasSuffix(seen, "Z") {
		t.Errorf("lastSeenAt = %q, want the UTC form the client parses", seen)
	}

	// A second pass over the same tree stays at one row and keeps its origin.
	time.Sleep(2 * time.Millisecond)
	if _, err := s.scanLibrary(ctx, lib, time.Now()); err != nil {
		t.Fatalf("second scan: %v", err)
	}
	again := mine()
	if len(again) != 1 {
		t.Fatalf("re-scanning produced %d rows, want 1", len(again))
	}
	if !again[0].FirstSeenAt.Time.Equal(firstSeen.Time) {
		t.Errorf("first_seen_at moved on re-scan: %v then %v", firstSeen.Time, again[0].FirstSeenAt.Time)
	}

	// Remove the file and the claim has to go with it.
	if err := os.RemoveAll(filepath.Join(root, "Game.app")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.scanLibrary(ctx, lib, time.Now()); err != nil {
		t.Fatalf("third scan: %v", err)
	}
	if left := mine(); len(left) != 0 {
		t.Fatalf("after deleting the files %d detections remain, want 0", len(left))
	}
	if left := served(); len(left) != 0 {
		t.Errorf("the route still serves %d detections after the files went, want 0", len(left))
	}

	// The scheduled entry point reports what it saw across every library.
	report, err := s.RunLibraryScan(ctx)
	if err != nil {
		t.Fatalf("scheduled scan: %v", err)
	}
	if report.Libraries == 0 || report.Scanned == 0 {
		t.Fatalf("scan report = %+v, want libraries walked", report)
	}
}

func countRows(ctx context.Context, t *testing.T, pool *pgxpool.Pool, gameID pgtype.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx,
		"select count(*) from game_companies where game_id = $1 and role in ('developer','publisher')", gameID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

// TestLiveDashboardAuthorization proves the dashboard enforces the difference between an
// administrator and a normal user, gated with GAMEDEPOT_LIVE_DB=1.
//
// Until 2026-12-07 it did not. The session group carried no admin check at all, so any
// signed-in user could delete games, publish releases, disable accounts or attach store
// credentials by posting to URLs the navigation merely hid — and handleRevokeSession
// deleted whatever session id it was handed, letting one user log another out. No unit test
// could see this: the check needs the users and sessions tables.
func TestLiveDashboardAuthorization(t *testing.T) {
	if os.Getenv("GAMEDEPOT_LIVE_DB") != "1" {
		t.Skip("set GAMEDEPOT_LIVE_DB=1 and DATABASE_URL to check against a real database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), pool)

	hash, err := auth.HashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	suffix := uuid.NewString()[:8]
	type seed struct {
		id    pgtype.UUID
		name  string
		admin bool
	}
	seeds := []seed{
		{pgtype.UUID{Bytes: uuid.New(), Valid: true}, "auth-admin-" + suffix, true},
		{pgtype.UUID{Bytes: uuid.New(), Valid: true}, "auth-player-" + suffix, false},
	}
	for _, u := range seeds {
		if _, err := s.db.CreateUser(ctx, db.CreateUserParams{
			ID: u.id, Username: u.name, DisplayName: u.name, PasswordHash: hash, Admin: u.admin,
		}); err != nil {
			t.Fatalf("create user %s: %v", u.name, err)
		}
	}
	defer func() {
		for _, u := range seeds {
			_, _ = pool.Exec(ctx, "DELETE FROM sessions WHERE user_id = $1", u.id)
			_, _ = pool.Exec(ctx, "DELETE FROM users WHERE id = $1", u.id)
		}
	}()

	type login struct {
		token, csrf string
		id          uuid.UUID
	}
	signIn := func(userID pgtype.UUID) login {
		tok, err := s.sessions.Create(ctx, uuid.UUID(userID.Bytes), false, "authorization probe")
		if err != nil {
			t.Fatalf("create session: %v", err)
		}
		sess, err := s.sessions.Get(ctx, tok)
		if err != nil {
			t.Fatalf("read session: %v", err)
		}
		return login{tok, base64.RawURLEncoding.EncodeToString(sess.CSRF), sess.ID}
	}
	admin := signIn(seeds[0].id)
	player := signIn(seeds[1].id)

	router := s.Handler()
	as := func(method, path string, l login) *httptest.ResponseRecorder {
		var body *strings.Reader
		if method == http.MethodPost {
			body = strings.NewReader("_csrf=" + url.QueryEscape(l.csrf))
		} else {
			body = strings.NewReader("")
		}
		req := httptest.NewRequest(method, path, body)
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		req.AddCookie(&http.Cookie{Name: auth.SessionCookie, Value: l.token})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// The administrator keeps the surface the navigation advertises.
	for _, path := range []string{"/dashboard", "/dashboard/games", "/dashboard/users",
		"/dashboard/libraries", "/dashboard/releases", "/dashboard/clients", "/dashboard/sessions"} {
		if w := as(http.MethodGet, path, admin); w.Code == http.StatusForbidden {
			t.Errorf("administrator blocked on %s", path)
		}
	}

	// The home page must actually render the administrator's tier. handleDashboard passes
	// Username by hand, and render() only fills IsAdmin when Username is absent — so a
	// missing key there silently drops the admin nav and cards from this page alone, at
	// 200, with nothing in the response to distinguish it from a player's home.
	if w := as(http.MethodGet, "/dashboard", admin); !strings.Contains(w.Body.String(), `class="subnav-tab"`) {
		t.Error("administrator home renders no admin tier — IsAdmin is not reaching the template")
	}
	// Discovery is an administrator's page even when no credential key is configured.
	if w := as(http.MethodGet, "/dashboard", admin); !strings.Contains(w.Body.String(), `href="/dashboard/stores"`) {
		t.Error("administrator home does not link store connections")
	}
	if w := as(http.MethodGet, "/dashboard", player); strings.Contains(w.Body.String(), `class="subnav-tab"`) {
		t.Error("player home renders an admin tier")
	}

	// A normal user is refused every route that changes the instance or reads someone
	// else's data, including the ones the nav merely hides.
	for _, path := range []string{"/dashboard/games", "/dashboard/games/new", "/dashboard/users",
		"/dashboard/invitations", "/dashboard/clients", "/dashboard/libraries", "/dashboard/releases",
		"/dashboard/releases/new", "/dashboard/companies", "/dashboard/tags", "/dashboard/collections",
		"/dashboard/stores"} {
		if w := as(http.MethodGet, path, player); w.Code != http.StatusForbidden {
			t.Errorf("GET %s as a non-admin -> %d, want 403", path, w.Code)
		}
	}

	// The user's own surface still works: home, and their own session list.
	for _, path := range []string{"/dashboard", "/dashboard/sessions"} {
		if w := as(http.MethodGet, path, player); w.Code != http.StatusOK {
			t.Errorf("GET %s as a normal user -> %d, want 200", path, w.Code)
		}
	}

	// The sharpest case: a delete that used to succeed for anyone. Create a game, try to
	// remove it as the player, and confirm the row is still there.
	gameID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	if _, err := s.db.CreateGame(ctx, db.CreateGameParams{
		ID: gameID, Slug: "auth-probe-" + suffix, Name: "Auth Probe " + suffix,
	}); err != nil {
		t.Fatalf("create game: %v", err)
	}
	defer func() { _, _ = pool.Exec(ctx, "DELETE FROM games WHERE id = $1", gameID) }()

	w := as(http.MethodPost, "/dashboard/games/"+uuid.UUID(gameID.Bytes).String()+"/delete", player)
	if w.Code != http.StatusForbidden {
		t.Errorf("non-admin delete -> %d, want 403", w.Code)
	}
	var still int
	if err := pool.QueryRow(ctx, "select count(*) from games where id = $1", gameID).Scan(&still); err != nil {
		t.Fatalf("count game: %v", err)
	}
	if still != 1 {
		t.Fatal("the non-admin delete removed the game anyway")
	}

	// Revoking a session is user-facing, so it is not admin-gated — it must be ownership
	// scoped instead. The player cannot sign the administrator out.
	w = as(http.MethodPost, "/dashboard/sessions/"+admin.id.String()+"/revoke", player)
	if w.Code == http.StatusForbidden {
		t.Error("a user must be able to reach their own revoke route (it should no-op, not 403)")
	}
	var adminSessions int
	if err := pool.QueryRow(ctx, "select count(*) from sessions where user_id = $1", seeds[0].id).Scan(&adminSessions); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if adminSessions == 0 {
		t.Fatal("the player revoked the administrator's session")
	}

	// Their own session, however, does go.
	w = as(http.MethodPost, "/dashboard/sessions/"+player.id.String()+"/revoke", player)
	if w.Code != http.StatusFound {
		t.Errorf("self revoke -> %d, want the 302 back to the sessions page", w.Code)
	}
	var playerSessions int
	if err := pool.QueryRow(ctx, "select count(*) from sessions where user_id = $1", seeds[1].id).Scan(&playerSessions); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if playerSessions != 0 {
		t.Errorf("after revoking, %d of the player's sessions remain, want 0", playerSessions)
	}
}

// TestLiveSavePathSurfaceReachesTheClient closes the loop that used to need SQL: a save
// location created through the dashboard must arrive at the endpoint the desktop reads
// before it syncs anything. Gated with GAMEDEPOT_LIVE_DB=1.
//
// It walks the whole chain over HTTP — admin session, CSRF, the create route, a paired
// client token, and GET /api/v1/saves/manifests/:gameId — because the gap was precisely
// that the read side worked and nothing could write.
func TestLiveSavePathSurfaceReachesTheClient(t *testing.T) {
	if os.Getenv("GAMEDEPOT_LIVE_DB") != "1" {
		t.Skip("set GAMEDEPOT_LIVE_DB=1 and DATABASE_URL to check against a real database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), pool)

	hash, err := auth.HashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	suffix := uuid.NewString()[:8]
	userID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	if _, err := s.db.CreateUser(ctx, db.CreateUserParams{
		ID: userID, Username: "paths-admin-" + suffix, DisplayName: "paths",
		PasswordHash: hash, Admin: true,
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	gameID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	if _, err := s.db.CreateGame(ctx, db.CreateGameParams{
		ID: gameID, Slug: "paths-" + suffix, Name: "Paths Game " + suffix,
	}); err != nil {
		t.Fatalf("create game: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, "DELETE FROM games WHERE id = $1", gameID)
		_, _ = pool.Exec(ctx, "DELETE FROM sessions WHERE user_id = $1", userID)
		_, _ = pool.Exec(ctx, "DELETE FROM users WHERE id = $1", userID)
	}()

	tok, err := s.sessions.Create(ctx, uuid.UUID(userID.Bytes), false, "save path probe")
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	sess, err := s.sessions.Get(ctx, tok)
	if err != nil {
		t.Fatalf("session read: %v", err)
	}
	csrf := base64.RawURLEncoding.EncodeToString(sess.CSRF)

	router := s.Handler()
	post := func(path, form string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: auth.SessionCookie, Value: tok})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	gamesURL := "/dashboard/games/" + uuid.UUID(gameID.Bytes).String()
	count := func() int {
		var n int
		if err := pool.QueryRow(ctx, "select count(*) from save_paths where game_id = $1", gameID).Scan(&n); err != nil {
			t.Fatalf("count save paths: %v", err)
		}
		return n
	}

	// 1. a placeholder the desktop cannot expand is refused and nothing is written.
	// urlEscape leaves spaces alone (it guards only % & #), so the flashes are matched
	// with their literal wording.
	w := post(gamesURL+"/save-paths", "_csrf="+csrf+"&platform=windows&kind=file"+
		"&template="+url.QueryEscape("{savedata}/x")+"&recursive=1")
	if loc := w.Header().Get("Location"); !strings.Contains(loc, "unknown placeholder") {
		t.Errorf("bad placeholder -> Location %q, want the unknown-placeholder flash", loc)
	}
	if n := count(); n != 0 {
		t.Fatalf("the rejected template was stored anyway: %d rows", n)
	}

	// 2. a valid template is stored through the route.
	const tmpl = "{appdata}/{p}/saves/**"
	w = post(gamesURL+"/save-paths", "_csrf="+csrf+"&platform=windows&kind=file"+
		"&template="+url.QueryEscape(tmpl)+"&recursive=1")
	if loc := w.Header().Get("Location"); !strings.Contains(loc, "save path added") {
		t.Errorf("valid template -> Location %q, want save path added", loc)
	}
	var pathID string
	if err := pool.QueryRow(ctx,
		"select id from save_paths where game_id = $1 and kind = 'file'", gameID).Scan(&pathID); err != nil {
		t.Fatalf("read back the stored path: %v", err)
	}

	// 3. the desktop's own endpoint serves it verbatim, through a real client token.
	clientToken, th, err := auth.NewToken()
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	if _, err := s.db.CreateClient(ctx, db.CreateClientParams{
		ID: pgtype.UUID{Bytes: uuid.New(), Valid: true}, UserID: userID,
		Name: "paths probe", Platform: "linux", TokenHash: th, Scopes: []string{"saves:read"},
	}); err != nil {
		t.Fatalf("create client: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, "DELETE FROM clients WHERE token_hash = $1", th)
	}()

	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/saves/manifests/"+uuid.UUID(gameID.Bytes).String(), nil)
	req.Header.Set("Authorization", "Bearer "+clientToken)
	wm := httptest.NewRecorder()
	router.ServeHTTP(wm, req)
	if wm.Code != http.StatusOK {
		t.Fatalf("manifest -> %d, body %q", wm.Code, wm.Body.String())
	}
	if !strings.Contains(wm.Body.String(), tmpl) {
		t.Errorf("manifest does not carry the stored template: %s", wm.Body.String())
	}
	t.Logf("manifest as the client sees it: %s", wm.Body.String())

	// 4. registry kind is stored but labelled, because resolve_roots skips it.
	w = post(gamesURL+"/save-paths", "_csrf="+csrf+"&platform=windows&kind=registry"+
		"&template="+url.QueryEscape(`HKCU\Software\Paths\saves`))
	if loc := w.Header().Get("Location"); !strings.Contains(loc, "file paths only") {
		t.Errorf("registry path -> Location %q, want the not-collected-yet note", loc)
	}

	// 5. removal goes through the route too.
	w = post("/dashboard/save-paths/"+pathID+"/delete", "_csrf="+csrf+"&game_id="+uuid.UUID(gameID.Bytes).String())
	if loc := w.Header().Get("Location"); !strings.Contains(loc, "save path removed") {
		t.Errorf("delete -> Location %q", loc)
	}
	if n := count(); n != 1 {
		t.Errorf("after deleting the file path, %d rows remain, want 1 (the registry one)", n)
	}
}

// TestLivePlayerSurface checks the pages a normal account is allowed to use, and the two
// authorisation boundaries they cross: changing your own password must verify the current
// one and must not be forgeable, and retiring a device must only ever touch your own.
// Gated with GAMEDEPOT_LIVE_DB=1.
func TestLivePlayerSurface(t *testing.T) {
	if os.Getenv("GAMEDEPOT_LIVE_DB") != "1" {
		t.Skip("set GAMEDEPOT_LIVE_DB=1 and DATABASE_URL to check against a real database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), pool)

	hash, err := auth.HashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	mine := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	theirs := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	for _, u := range []pgtype.UUID{mine, theirs} {
		if _, err := s.db.CreateUser(ctx, db.CreateUserParams{
			ID: u, Username: "player-" + uuid.UUID(u.Bytes).String()[:8], DisplayName: "",
			PasswordHash: hash, Admin: false,
		}); err != nil {
			t.Fatalf("create user: %v", err)
		}
	}
	defer func() {
		for _, u := range []pgtype.UUID{mine, theirs} {
			_, _ = pool.Exec(ctx, "DELETE FROM clients WHERE user_id = $1", u)
			_, _ = pool.Exec(ctx, "DELETE FROM sessions WHERE user_id = $1", u)
			_, _ = pool.Exec(ctx, "DELETE FROM users WHERE id = $1", u)
		}
	}()

	tok, err := s.sessions.Create(ctx, uuid.UUID(mine.Bytes), false, "player probe")
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	sess, err := s.sessions.Get(ctx, tok)
	if err != nil {
		t.Fatalf("read session: %v", err)
	}
	csrf := base64.RawURLEncoding.EncodeToString(sess.CSRF)

	router := s.Handler()
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookie, Value: tok})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	post := func(path, form string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("_csrf="+csrf+"&"+form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: auth.SessionCookie, Value: tok})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// The player pages open for a non-admin, and each renders its own content.
	for path, marker := range map[string]string{
		"/dashboard/library":  "Library",
		"/dashboard/activity": "Activity",
		"/dashboard/my-saves": "Cloud saves",
		"/dashboard/settings": "Paired devices",
	} {
		w := get(path)
		if w.Code != http.StatusOK {
			t.Errorf("GET %s -> %d, want 200", path, w.Code)
			continue
		}
		if !strings.Contains(w.Body.String(), marker) {
			t.Errorf("GET %s did not render %q", path, marker)
		}
	}

	// Covers are reachable with a session. An unknown id is a 404 from the handler, not a
	// 403 from the role gate, which is what proves the route is wired for players.
	if w := get("/dashboard/objects/" + uuid.NewString()); w.Code != http.StatusNotFound {
		t.Errorf("unknown object -> %d, want 404 from the handler", w.Code)
	}

	// A wrong current password changes nothing.
	before := ""
	if err := pool.QueryRow(ctx, "select password_hash from users where id = $1", mine).Scan(&before); err != nil {
		t.Fatalf("read hash: %v", err)
	}
	w := post("/dashboard/settings/password", "current=completely+wrong&new=a+brand+new+secret")
	if loc := w.Header().Get("Location"); !strings.Contains(loc, "current password is incorrect") {
		t.Errorf("wrong current password -> %q, want rejection", loc)
	}
	var after string
	if err := pool.QueryRow(ctx, "select password_hash from users where id = $1", mine).Scan(&after); err != nil {
		t.Fatalf("read hash: %v", err)
	}
	if after != before {
		t.Fatal("the password changed despite the wrong current password")
	}

	// Too short is refused before any verification work happens.
	if loc := post("/dashboard/settings/password", "current=correct horse battery&new=short").Header().Get("Location"); !strings.Contains(loc, "too short") {
		t.Errorf("short password -> %q, want the length rejection", loc)
	}

	// The real change succeeds, and every session for the account is dropped.
	w = post("/dashboard/settings/password", "current=correct horse battery&new=a+brand+new+secret")
	if loc := w.Header().Get("Location"); !strings.Contains(loc, "/signin") {
		t.Errorf("password change -> %q, want a redirect to sign in", loc)
	}
	var changed int
	if err := pool.QueryRow(ctx, "select count(*) from users where id = $1 and password_hash <> $2", mine, before).Scan(&changed); err != nil {
		t.Fatalf("compare hash: %v", err)
	}
	if changed != 1 {
		t.Error("the password hash did not change on a verified change")
	}
	var left int
	if err := pool.QueryRow(ctx, "select count(*) from sessions where user_id = $1", mine).Scan(&left); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if left != 0 {
		t.Errorf("%d sessions survived a password change, want 0", left)
	}

	// Device revoke: another account's client is untouched, and the count says so.
	// The password change above deleted this account's sessions — which is the point — so
	// every step from here runs on a fresh session.
	tok2, err := s.sessions.Create(ctx, uuid.UUID(mine.Bytes), false, "player probe 2")
	if err != nil {
		t.Fatalf("session 2: %v", err)
	}
	sess2, err := s.sessions.Get(ctx, tok2)
	if err != nil {
		t.Fatalf("read session 2: %v", err)
	}
	csrf2 := base64.RawURLEncoding.EncodeToString(sess2.CSRF)
	postAs := func(token, csrf, path, form string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("_csrf="+csrf+"&"+form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: auth.SessionCookie, Value: token})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	otherClient := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	if _, err := pool.Exec(ctx,
		"insert into clients (id, user_id, name, platform, token_hash, scopes) values ($1,$2,'victim','linux','hash-AA','{depot:read}')",
		otherClient, theirs); err != nil {
		t.Fatalf("create other client: %v", err)
	}
	w = postAs(tok2, csrf2, "/dashboard/settings/clients/"+uuid.UUID(otherClient.Bytes).String()+"/revoke", "")
	if loc := w.Header().Get("Location"); !strings.Contains(loc, "device not found") {
		t.Errorf("revoking another account's device -> %q, want device not found", loc)
	}
	var revokedAt bool
	if err := pool.QueryRow(ctx, "select revoked_at is not null from clients where id = $1", otherClient).Scan(&revokedAt); err != nil {
		t.Fatalf("read client: %v", err)
	}
	if revokedAt {
		t.Fatal("one account revoked another account's device")
	}

	myClient := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	if _, err := pool.Exec(ctx,
		"insert into clients (id, user_id, name, platform, token_hash, scopes) values ($1,$2,'mine','linux','hash-BB','{depot:read}')",
		myClient, mine); err != nil {
		t.Fatalf("create my client: %v", err)
	}
	w = postAs(tok2, csrf2, "/dashboard/settings/clients/"+uuid.UUID(myClient.Bytes).String()+"/revoke", "")
	if loc := w.Header().Get("Location"); !strings.Contains(loc, "device revoked") {
		t.Errorf("revoking my own device -> %q, want device revoked", loc)
	}
	if err := pool.QueryRow(ctx, "select revoked_at is not null from clients where id = $1", myClient).Scan(&revokedAt); err != nil {
		t.Fatalf("read client: %v", err)
	}
	if !revokedAt {
		t.Error("own device was not revoked")
	}
}

// TestLiveLaunchArgumentsRoundTripAsAnArray pins two things no unit test can see.
//
// First, launches.arguments is NOT NULL, and sqlc always names the column, so a nil Go
// slice binds as SQL NULL and the insert is rejected outright rather than taking the
// column's DEFAULT '{}'. That is how a real GOG ingest lost its primary launch option and
// kept only "Safe Mode".
//
// Second, what comes back out must serialise as [] and never as null: launchDTO has no
// omitempty, and a null where the desktop expects a sequence fails its decode before the
// game can be started. Whether pgx hands back nil or empty for an empty array is exactly
// the kind of thing only the driver and a real database can answer.
func TestLiveLaunchArgumentsRoundTripAsAnArray(t *testing.T) {
	if os.Getenv("GAMEDEPOT_LIVE_DB") != "1" {
		t.Skip("set GAMEDEPOT_LIVE_DB=1 and DATABASE_URL to check against a real database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
	q := db.New(pool)

	gameID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	versionID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	tag := uuid.NewString()[:8]
	if _, err := q.CreateGame(ctx, db.CreateGameParams{
		ID: gameID, Slug: "args-" + tag, Name: "Arguments Probe " + tag,
	}); err != nil {
		t.Fatalf("create game: %v", err)
	}
	defer q.DeleteGame(ctx, gameID)
	if _, err := q.CreateGameVersion(ctx, db.CreateGameVersionParams{
		ID: versionID, GameID: gameID, Name: "1.0", Platform: "windows",
	}); err != nil {
		t.Fatalf("create version: %v", err)
	}

	// The shape the ingest now writes: an empty, non-nil slice for a launch option that
	// declares no arguments.
	if _, err := q.CreateLaunch(ctx, db.CreateLaunchParams{
		ID: pgtype.UUID{Bytes: uuid.New(), Valid: true}, VersionID: versionID,
		Platform: "windows", Name: "Primary Option", Executable: "Game.exe",
		Arguments: []string{},
	}); err != nil {
		t.Fatalf("an empty argument list must be insertable: %v", err)
	}
	// And the shape that used to arrive: nil. This must fail, or the normalisation in
	// ingest.go is guarding a column that does not need guarding.
	_, err = q.CreateLaunch(ctx, db.CreateLaunchParams{
		ID: pgtype.UUID{Bytes: uuid.New(), Valid: true}, VersionID: versionID,
		Platform: "windows", Name: "Nil Option", Executable: "Game.exe",
		Arguments: nil,
	})
	if err == nil {
		t.Error("a nil argument slice was accepted; launches.arguments is not NOT NULL as assumed")
	}

	rows, err := q.ListLaunchesForVersion(ctx, versionID)
	if err != nil {
		t.Fatalf("list launches: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want the one empty-argument launch", len(rows))
	}
	dtos := make([]launchDTO, 0, len(rows))
	for _, l := range rows {
		dtos = append(dtos, launchDTO{
			ID: uuid.UUID(l.ID.Bytes).String(), Name: l.Name, Platform: l.Platform,
			Executable: l.Executable, Arguments: l.Arguments, WorkingDir: l.WorkingDir,
		})
	}
	blob, err := json.Marshal(dtos)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(blob), `"arguments":null`) {
		t.Errorf("the empty argument list serialised as null, which the desktop cannot decode: %s", blob)
	}
	if !strings.Contains(string(blob), `"arguments":[]`) {
		t.Errorf("want an empty JSON array, got %s", blob)
	}
}

// TestLiveDeviceRunnerReportFillsTheRecipe checks the half of the runner story that only
// exists once a device has talked to the instance. The recipe's runner id used to be a
// string an operator typed with no way to know the build exists; now a device reports what
// it has and the recipe shows it, unless someone has already named one deliberately — and
// that precedence is the part worth testing, because getting it backwards either ignores
// the operator or freezes a single machine's inventory into every recipe.
//
// Run with GAMEDEPOT_LIVE_DB=1 and DATABASE_URL at a MIGRATED THROWAWAY database that has
// migration 00012 applied.
func TestLiveDeviceRunnerReportFillsTheRecipe(t *testing.T) {
	if os.Getenv("GAMEDEPOT_LIVE_DB") != "1" {
		t.Skip("set GAMEDEPOT_LIVE_DB=1 and DATABASE_URL to check against a real database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}

	token := "probe-token-" + uuid.NewString()
	userID, clientID := uuid.New(), uuid.New()
	autoGame, typedGame := uuid.New(), uuid.New()

	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM runner_recipes WHERE game_id = ANY($1::uuid[])`, []uuid.UUID{autoGame, typedGame})
		_, _ = pool.Exec(ctx, `DELETE FROM games WHERE id = ANY($1::uuid[])`, []uuid.UUID{autoGame, typedGame})
		_, _ = pool.Exec(ctx, `DELETE FROM clients WHERE id = $1`, clientID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
	}()

	must := func(sql string, args ...any) {
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	must(`INSERT INTO users (id, username, display_name, password_hash) VALUES ($1,$2,$2,'x')`,
		userID, "runner-probe-"+userID.String()[:8])
	must(`INSERT INTO clients (id, user_id, name, platform, token_hash, scopes)
	      VALUES ($1,$2,'desktop','linux',$3,'{library:read}')`,
		clientID, userID, auth.TokenHash(token))
	for _, id := range []uuid.UUID{autoGame, typedGame} {
		must(`INSERT INTO games (id, slug, name) VALUES ($1,$2,$2)`, id, "runner-probe-"+id.String()[:8])
	}
	must(`INSERT INTO runner_recipes (id, game_id, profile, source)
	      VALUES ($1,$2,'{"runner":"umu","args":[],"env":{}}','curated')`, uuid.New(), autoGame)
	must(`INSERT INTO runner_recipes (id, game_id, profile, source)
	      VALUES ($1,$2,'{"runner":"umu","runnerId":"typed-by-operator","args":[],"env":{}}','curated')`,
		uuid.New(), typedGame)

	handler := New(testConfig(), pool).Handler()

	report, _ := json.Marshal(map[string]any{
		"umu":    "/usr/bin/umu-run",
		"chosen": "Proton-CachyOS Latest",
		"builds": []map[string]string{
			{"kind": "proton", "version": "GE-Proton11-11", "path": "/steam/GE-Proton11-11"},
			{"kind": "proton", "version": "Proton-CachyOS Latest", "path": "/steam/Proton-CachyOS Latest"},
		},
	})
	post := func(path string, body []byte, bearer bool) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		var req *http.Request
		if len(body) > 0 {
			req = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
		} else {
			req = httptest.NewRequest(http.MethodGet, path, nil)
		}
		if bearer {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		handler.ServeHTTP(w, req)
		return w
	}

	w := post("/api/v1/device/runners", report, true)
	if w.Code != http.StatusOK {
		t.Fatalf("report: %d %s", w.Code, w.Body.String())
	}
	var reported struct {
		Reported int `json:"reported"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &reported); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if reported.Reported != 3 {
		t.Errorf("reported = %d, want 3 (two proton builds plus umu-run)", reported.Reported)
	}

	recipe := func(gameID uuid.UUID) map[string]any {
		w := post("/api/v1/games/"+gameID.String()+"/recipe", nil, true)
		if w.Code != http.StatusOK {
			t.Fatalf("recipe %s: %d %s", gameID, w.Code, w.Body.String())
		}
		var out struct {
			Profile map[string]any `json:"profile"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode recipe: %v", err)
		}
		return out.Profile
	}

	if got := recipe(autoGame)["runnerId"]; got != "Proton-CachyOS Latest" {
		t.Errorf("unspecified recipe got runnerId %v, want the build the device chose", got)
	}
	if got := recipe(typedGame)["runnerId"]; got != "typed-by-operator" {
		t.Errorf("an operator's explicit runnerId was overwritten by a device report: %v", got)
	}

	// A second report replaces the first rather than accumulating, so a runner the device
	// no longer has cannot survive as a suggestion.
	report2, _ := json.Marshal(map[string]any{
		"chosen": "UMU-Proton-10.0-4",
		"builds": []map[string]string{{"kind": "proton", "version": "UMU-Proton-10.0-4", "path": "/x"}},
	})
	if w := post("/api/v1/device/runners", report2, true); w.Code != http.StatusOK {
		t.Fatalf("second report: %d %s", w.Code, w.Body.String())
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM client_runners WHERE client_id = $1`, clientID).Scan(&rows); err != nil {
		t.Fatalf("count: %v", err)
	}
	if rows != 1 {
		t.Errorf("after re-reporting there are %d runner rows, want 1 (replaced, not appended)", rows)
	}
	if got := recipe(autoGame)["runnerId"]; got != "UMU-Proton-10.0-4" {
		t.Errorf("runnerId = %v after the second report, want the newly chosen build", got)
	}
}
