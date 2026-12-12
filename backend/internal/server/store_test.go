package server

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/cmspeedau/gamedepot/internal/config"
	db "github.com/cmspeedau/gamedepot/internal/database/db"
	"github.com/cmspeedau/gamedepot/internal/secrets"
	"github.com/cmspeedau/gamedepot/internal/store"
)

func secretsTestKey() string {
	// A fixed 32-byte key; tests here only need the box to be usable, not secret.
	return strings.Repeat("ab", 32)
}

func testConfig() config.Config {
	return config.Config{
		DatabaseURL: "postgres://x/y",
		ExternalURL: "http://localhost:4000",
		Port:        "4000",
		LogLevel:    "error",
	}
}

// TestStoreTemplatesRender keeps the store pages honest: a template typo would only
// surface as a blank dashboard otherwise, and ADR-0003 requires pages to be rendered in
// tests because html/template is not type checked.
func TestStoreTemplatesRender(t *testing.T) {
	s := New(testConfig(), nil)

	games := []store.Game{
		{ID: "1711765822", Title: "Timberborn", Platforms: []string{"macos", "windows"}},
		{ID: "1207658695", Title: "Hades & the Escape", Platforms: []string{"linux", "windows"}},
		{ID: "100", Title: "Windows Only", Platforms: nil},
	}
	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "stores_library.html", map[string]any{
		"Games": games,
		"CSRF":  "token-abc",
	}); err != nil {
		t.Fatalf("stores_library.html: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"Timberborn",
		"Hades &amp; the Escape", // escaping is the template's job, not the caller's
		"value=\"1711765822\"",
		"/dashboard/stores/gog/ingest",
		"name=\"_csrf\" value=\"token-abc\"",
		`value="macos"`, `value="windows"`, // each title offers only what GOG reports
		`<option value="linux" disabled>`, // Linux is visible but not selectable (ADR-0010)
		"no Linux depot builds",           // and the fragment explains why
		"name=\"force\"",                  // and the re-download override the runbook describes
	} {
		if !strings.Contains(out, want) {
			t.Errorf("library fragment missing %q", want)
		}
	}

	// A title GOG reports for Windows only must not be offered platforms it lacks.
	windowsOnly := out[strings.Index(out, "Windows Only"):]
	if strings.Contains(windowsOnly, `value="macos"`) || strings.Contains(windowsOnly, `value="linux"`) {
		t.Error("a windows-only title offered platforms GOG does not report for it")
	}

	// The empty and error branches.
	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "stores_library.html", map[string]any{
		"Error": "No GOG connection. Connect an account first.",
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "No GOG connection") {
		t.Fatalf("error branch missing: %q", buf.String())
	}

	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "stores_library.html", map[string]any{
		"Games": []store.Game{},
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "No entitled games") {
		t.Fatalf("empty branch missing: %q", buf.String())
	}
}

func TestStoresPageRendersWithConnections(t *testing.T) {
	s := New(testConfig(), nil)
	id := uuid.New()
	rows := []storeView{{
		ID: id.String(), Provider: "gog", Account: "player@example",
		Status: "active", ExpiresAt: "2026-11-18 21:30", UpdatedAt: "2026-11-18 09:30",
	}}
	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "stores.html", map[string]any{
		"Title":            "Store connections",
		"Connections":      rows,
		"AuthorizeURL":     "https://auth.gog.com/auth?client_id=1",
		"EpicAuthorizeURL": "https://www.epicgames.com/id/login?redirectUrl=x",
		"CSRF":             "tok",
	}); err != nil {
		t.Fatalf("stores.html: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"player@example",
		"active",
		"/dashboard/stores/connection/" + id.String() + "/disconnect",
		"https://auth.gog.com/auth?client_id=1",
		"on_login_success",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stores page missing %q", want)
		}
	}

	// A connection flagged for re-auth says so, in amber rather than as a success.
	buf.Reset()
	rows[0].NeedsReauth = true
	rows[0].Status = "error"
	if err := s.templates.ExecuteTemplate(&buf, "stores.html", map[string]any{
		"Connections": rows, "AuthorizeURL": "https://auth.gog.com/auth",
		"EpicAuthorizeURL": "https://www.epicgames.com/id/login",
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "needs sign-in") {
		t.Fatal("a flagged connection must show it needs signing in")
	}
}

func TestMaskConnectionNeverLeaksTokens(t *testing.T) {
	row := db.StoreConnection{
		ID:           pgtype.UUID{Bytes: uuid.New(), Valid: true},
		Provider:     "gog",
		AccountLabel: pgtype.Text{String: "GOG account", Valid: true},
		AccountID:    pgtype.Text{String: "990022", Valid: true},
		AccessToken:  "enc:v1:aaa:bbb:ccc",
		RefreshToken: pgtype.Text{String: "enc:v1:ddd:eee:fff", Valid: true},
		ExpiresAt:    pgtype.Timestamptz{Time: time.Now(), Valid: true},
		Status:       "active",
		UpdatedAt:    pgtype.Timestamptz{Time: time.Now(), Valid: true},
	}
	view := maskConnection(row)
	if view.Account != "GOG account" {
		t.Fatalf("account = %q", view.Account)
	}
	if strings.Contains(view.Account, "enc:v1") {
		t.Fatal("a sealed value reached the view")
	}
	if view.NeedsReauth {
		t.Fatal("an active connection must not ask for re-auth")
	}
}

// TestStoresPageUnconfiguredRenders covers the state left behind by removing
// GAMEDEPOT_STORE: a missing credential key is now the only disabled case, and the page
// used to answer it with a bare 503 string. It should say what to set, and withhold the
// forms that could only fail.
func TestStoresPageUnconfiguredRenders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "stores.html", gin.H{
		"Title": "Store connections", "Unconfigured": true, "CSRF": "token-abc",
	}); err != nil {
		t.Fatalf("stores.html unconfigured: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"No credential key configured",
		"GAMEDEPOT_CREDENTIAL_KEY",
		"openssl rand -hex 32",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("unconfigured stores page missing %q", want)
		}
	}
	// The connect forms and the auto-loading library fragments would only fail, so the
	// gated region has to stay closed.
	for _, absent := range []string{
		"/dashboard/stores/gog/connect",
		"/dashboard/stores/epic/connect",
		"/dashboard/stores/ubisoft/connect",
		"/dashboard/stores/gog/library",
	} {
		if strings.Contains(out, absent) {
			t.Errorf("unconfigured page still offers %q", absent)
		}
	}

	// With a key present the same template must show the real surface, which also proves
	// the conditional closes where intended rather than swallowing the page.
	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "stores.html", gin.H{
		"Title": "Store connections", "Unconfigured": false, "CSRF": "token-abc",
		"Connections": nil, "AuthorizeURL": "https://auth.gog.com/auth?x=1",
		"EpicAuthorizeURL": "https://www.epicgames.com/id/login?redirectUrl=x",
	}); err != nil {
		t.Fatalf("stores.html configured: %v", err)
	}
	out = buf.String()
	for _, want := range []string{
		"/dashboard/stores/gog/connect",
		"https://auth.gog.com/auth?x=1",
		"Catalog discovery",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("configured stores page missing %q", want)
		}
	}
	if strings.Contains(out, "No credential key configured") {
		t.Error("a configured instance must not show the missing-key notice")
	}
}

// A wrong code must stay retryable and an expired challenge must not linger: Ubisoft's
// ticket survives a bad attempt, and the entry holds a bearer credential that, outliving its
// usefulness, would sit in memory with no owner.
func TestPendingChallengesAreRetryableAndExpire(t *testing.T) {
	p := &pendingChallenges{}
	p.put("user-1", "ticket-a", "email")

	got, ok := p.get("user-1")
	if !ok || got.ticket != "ticket-a" || got.method != "email" {
		t.Fatalf("get = %+v,%v", got, ok)
	}
	// Reading does not consume it, so a mistyped code can be resent.
	if _, ok := p.get("user-1"); !ok {
		t.Fatal("get consumed the challenge; a wrong code would be unrecoverable")
	}
	if _, ok := p.get("user-2"); ok {
		t.Error("another user read a challenge they were not issued")
	}

	p.clear("user-1")
	if _, ok := p.get("user-1"); ok {
		t.Fatal("clear left the challenge in place")
	}

	p.put("user-3", "ticket-c", "sms")
	p.mu.Lock()
	p.entries["user-3"] = ubiChallenge{ticket: "ticket-c", method: "sms",
		created: time.Now().Add(-ubiChallengeTTL - time.Minute)}
	p.mu.Unlock()
	if _, ok := p.get("user-3"); ok {
		t.Error("a challenge older than the TTL must be refused")
	}
	p.mu.Lock()
	_, still := p.entries["user-3"]
	p.mu.Unlock()
	if still {
		t.Error("an expired challenge must be dropped when read, not kept forever")
	}
}

// TestStoresPageShowsTheCodeFormOnlyWhenPending guards the half of ADR-0011's interactive
// step the operator actually sees: without the form the challenge is a dead end again, and
// with it always visible the page asks for a code nobody is waiting for.
func TestStoresPageShowsTheCodeFormOnlyWhenPending(t *testing.T) {
	s := New(testConfig(), nil)
	render := func(pending bool) string {
		var buf bytes.Buffer
		if err := s.templates.ExecuteTemplate(&buf, "stores.html", gin.H{
			"Title": "Store connections", "AuthorizeURL": "https://auth.gog.com/auth?x=1",
			"EpicAuthorizeURL": "https://www.epicgames.com/id/login",
			"CSRF":             "tok", "UbisoftPending2FA": pending,
		}); err != nil {
			t.Fatalf("pending=%v: %v", pending, err)
		}
		return buf.String()
	}

	on := render(true)
	for _, want := range []string{"/dashboard/stores/ubisoft/2fa", `name="code"`, "Submit code"} {
		if !strings.Contains(on, want) {
			t.Errorf("pending form missing %q", want)
		}
	}
	// The ticket never reaches the page; only the route and the code field do.
	if strings.Contains(on, "ticket-a") || strings.Contains(on, "TwoFactorTicket") {
		t.Error("a challenge ticket was rendered into the page")
	}

	off := render(false)
	if strings.Contains(off, "/dashboard/stores/ubisoft/2fa") {
		t.Error("the code form renders with no challenge pending")
	}
	if !strings.Contains(off, `/dashboard/stores/ubisoft/connect`) {
		t.Error("the connect form disappeared")
	}
}

// TestUbisoftFragmentOffersRealIngest pins the copy to the behaviour. The fragment used to
// say "downloads no files" and label the button Register; the handler now acquires over the
// demux route, so a page still claiming otherwise would talk operators out of a working
// feature — and the absent force box was justified by a sentence that is no longer true.
func TestUbisoftFragmentOffersRealIngest(t *testing.T) {
	s := New(testConfig(), nil)
	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "stores_ubisoft.html", gin.H{
		"Games": []store.Game{
			{ID: "space-1", Title: "Rayman Legends"},
			{ID: "space-2", Title: "Some Other Game", Platforms: []string{"windows", "linux"}},
		},
		"CSRF": "tok",
	}); err != nil {
		t.Fatalf("stores_ubisoft.html: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"Rayman Legends", "Ingest", `name="force"`,
		`action="/dashboard/stores/ubisoft/ingest"`,
		"store_client",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("ubisoft fragment missing %q", want)
		}
	}
	for _, gone := range []string{"downloads no files", ">Register<", "descoped from v1"} {
		if strings.Contains(out, gone) {
			t.Errorf("ubisoft fragment still says %q, which the handler no longer does", gone)
		}
	}
	// A title with no platform data still offers windows, the handler's default.
	if !strings.Contains(out, `<option value="windows">windows</option>`) {
		t.Error("a title with no platforms should default the select to windows")
	}
}

func TestEpicLibraryFragmentRenders(t *testing.T) {
	s := New(testConfig(), nil)
	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "stores_epic.html", map[string]any{
		"Games": []store.Game{
			{ID: "ns-one/item-hash", Title: "Some Racing Game", Platforms: []string{"macos", "windows"}},
			{ID: "ns-two/other", Title: "Platformer"},
		},
		"CSRF": "token-abc",
	}); err != nil {
		t.Fatalf("stores_epic.html: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"Some Racing Game",
		"ns-one/item-hash",
		"2 product(s)",
		"Epic builds are acquired",
		`action="/dashboard/stores/epic/ingest"`,
		`name="_csrf" value="token-abc"`,
		`name="product_id" value="ns-one/item-hash"`,
		`<option value="macos">`,
		"Ingest",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("epic fragment missing %q", want)
		}
	}

	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "stores_epic.html", map[string]any{
		"Error": "No Epic connection. Connect an account first.",
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "No Epic connection") {
		t.Fatal("the error branch must render")
	}
	if strings.Contains(buf.String(), "<form") {
		t.Fatal("the error branch must not offer an ingest form")
	}
}

func TestStoresReady(t *testing.T) {
	box, err := secrets.NewBox(secretsTestKey())
	if err != nil {
		t.Fatal(err)
	}
	// A credential key is the only condition. There used to be a GAMEDEPOT_STORE flag on
	// top of it, which meant an operator could supply a valid key and still be told the
	// surface was off by a variable they had never heard of.
	tests := []struct {
		name string
		box  *secrets.Box
		want bool
	}{
		{"no key", nil, false},
		{"with a key", box, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{cfg: config.Config{}, secrets: tc.box}
			if got := s.storesReady(); got != tc.want {
				t.Fatalf("storesReady() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestProviderFragmentsPostToTheirOwnIngest guards a wiring mistake the UI cannot show:
// the three library fragments look near-identical, so a copy-paste leaves a Ubisoft row
// posting to the GOG handler — and every click still answers 302 with a plausible flash.
// Ubisoft did exactly this until the fragments were cross-checked against the routes.
func TestProviderFragmentsPostToTheirOwnIngest(t *testing.T) {
	s := New(testConfig(), nil)
	games := []store.Game{{ID: "p1", Title: "Some Title", Platforms: []string{"windows"}}}
	want := map[string]string{
		"stores_library.html": "/dashboard/stores/gog/ingest",
		"stores_epic.html":    "/dashboard/stores/epic/ingest",
		"stores_ubisoft.html": "/dashboard/stores/ubisoft/ingest",
	}
	for tmpl, action := range want {
		var buf bytes.Buffer
		if err := s.templates.ExecuteTemplate(&buf, tmpl, gin.H{"Games": games, "CSRF": "t"}); err != nil {
			t.Fatalf("%s: %v", tmpl, err)
		}
		out := buf.String()
		if !strings.Contains(out, `action="`+action+`"`) {
			t.Errorf("%s does not post to %s", tmpl, action)
		}
		for _, other := range want {
			if other != action && strings.Contains(out, `action="`+other+`"`) {
				t.Errorf("%s posts to another provider's ingest endpoint (%s)", tmpl, other)
			}
		}
	}
}

// TestUbisoftLibraryRendersItsOwnFragment checks the other half of the same bug: the form
// was right and the render call was wrong, so no fragment-content test would notice.
// Reading the source is deliberate — the pairing of handler to template is the contract,
// and reaching it live would need a real Ubisoft credential no CI job can be handed.
func TestUbisoftLibraryRendersItsOwnFragment(t *testing.T) {
	src, err := os.ReadFile("store.go")
	if err != nil {
		t.Fatalf("read store.go: %v", err)
	}
	body := functionBody(string(src), "func (s *Server) handleUbisoftLibrary")
	if body == "" {
		t.Fatal("handleUbisoftLibrary not found in store.go")
	}
	if got := strings.Count(body, "stores_ubisoft.html"); got != 3 {
		t.Errorf("handleUbisoftLibrary renders stores_ubisoft.html %d times, want 3 (no connection, fetch failed, success)", got)
	}
	if strings.Contains(body, "stores_library.html") {
		t.Error("handleUbisoftLibrary still renders the GOG fragment, whose form posts to gog/ingest")
	}
}

// functionBody returns one function's text, from its signature to the next top-level func.
func functionBody(src, signature string) string {
	i := strings.Index(src, signature)
	if i < 0 {
		return ""
	}
	rest := src[i+len(signature):]
	if j := strings.Index(rest, "\nfunc "); j >= 0 {
		return rest[:j]
	}
	return rest
}

// TestEpicClientTokensCarryTheAccountID pins a wiring omission that raised no error
// anywhere. The Epic client was assembled from the access and refresh tokens only, so the
// entitlements endpoint was skipped as unavailable and the library quietly listed fewer
// games than the account owns. That endpoint cannot derive the account id from a bearer
// token, so whoever builds the client has to carry it.
func TestEpicClientTokensCarryTheAccountID(t *testing.T) {
	tk := epicClientTokens("access-one", "refresh-one", "account-123", 3600)
	if tk.AccountID != "account-123" {
		t.Errorf("AccountID = %q, want it carried through to the client", tk.AccountID)
	}
	if tk.AccessToken != "access-one" || tk.RefreshToken != "refresh-one" {
		t.Errorf("tokens = %+v, want both secrets carried", tk)
	}
	if tk.ExpiresIn != 3600 {
		t.Errorf("ExpiresIn = %d, want 3600", tk.ExpiresIn)
	}
	// The renewed path must not lose it either: the refresh response is not where the
	// stored value comes from.
	if got := epicClientTokens("a", "r", "account-123", 0).AccountID; got != "account-123" {
		t.Errorf("renewed client AccountID = %q, want it kept", got)
	}
}

func TestLibraryCacheExpires(t *testing.T) {
	c := &libraryCache{}
	if _, ok := c.get("epic"); ok {
		t.Fatal("an empty cache must miss")
	}
	at := c.put("epic", []store.Game{{ID: "crab/1", Title: "Satisfactory"}})
	got, ok := c.get("epic")
	if !ok || len(got.games) != 1 || !got.fetchedAt.Equal(at) {
		t.Fatalf("cache = %+v, want the entry just stored", got)
	}
	// Age it by hand rather than sleeping four hours.
	c.mu.Lock()
	c.entries["epic"] = cachedLibrary{games: got.games, fetchedAt: time.Now().Add(-storeLibraryTTL - time.Minute)}
	c.mu.Unlock()
	if _, ok := c.get("epic"); ok {
		t.Error("an entry older than the TTL must miss")
	}
}

func TestResolveStoreLibraryFetchesOnceThenServesCache(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	calls := 0
	fetch := func(context.Context) ([]store.Game, error) {
		calls++
		return []store.Game{{ID: "crab/1", Title: "Satisfactory"}}, nil
	}
	request := func(query string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("GET", "/dashboard/stores/epic/library"+query, nil)
		return c
	}
	const acct = "account-one"

	if _, _, fromCache, err := s.resolveStoreLibrary(request(""), "epic", acct, fetch); err != nil || fromCache {
		t.Fatalf("first call: fromCache=%v err=%v, want a live fetch", fromCache, err)
	}
	games, _, fromCache, err := s.resolveStoreLibrary(request(""), "epic", acct, fetch)
	if err != nil || !fromCache || len(games) != 1 {
		t.Fatalf("second call: fromCache=%v err=%v games=%d", fromCache, err, len(games))
	}
	if calls != 1 {
		t.Errorf("the provider was asked %d times, want 1", calls)
	}
	// Re-resolve is the operator's way past the cache.
	if _, _, fc, err := s.resolveStoreLibrary(request("?refresh=1"), "epic", acct, fetch); err != nil || fc {
		t.Fatalf("refresh call: fromCache=%v err=%v, want a live fetch", fc, err)
	}
	if calls != 2 {
		t.Errorf("refresh did not re-fetch: calls = %d", calls)
	}
}

// TestStoreLibraryCacheIsPerAccount is the reason the key is not the provider alone.
// An instance can hold several connections for one provider and picks "the newest active
// connection", so a provider-only key would serve one account's library to another.
func TestStoreLibraryCacheIsPerAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	request := func() *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("GET", "/dashboard/stores/epic/library", nil)
		return c
	}
	// Each account's fetch returns a different single title, so a shared key is visible.
	first := func(context.Context) ([]store.Game, error) {
		return []store.Game{{ID: "ns/a", Title: "Account One Game"}}, nil
	}
	second := func(context.Context) ([]store.Game, error) {
		return []store.Game{{ID: "ns/b", Title: "Account Two Game"}}, nil
	}

	if _, _, fc, err := s.resolveStoreLibrary(request(), "epic", "account-one", first); err != nil || fc {
		t.Fatalf("account one: fromCache=%v err=%v", fc, err)
	}
	games, _, fc, err := s.resolveStoreLibrary(request(), "epic", "account-two", second)
	if err != nil {
		t.Fatal(err)
	}
	if fc {
		t.Error("a second account must not be served the first account's cached library")
	}
	if len(games) != 1 || games[0].Title != "Account Two Game" {
		t.Errorf("games = %+v, want account two's own list", games)
	}
}

func TestResolveStoreLibraryKeepsTheCacheOnFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/dashboard/stores/epic/library", nil)
	if _, _, _, err := s.resolveStoreLibrary(c, "epic", "account-one",
		func(context.Context) ([]store.Game, error) {
			return []store.Game{{ID: "crab/1"}}, nil
		}); err != nil {
		t.Fatal(err)
	}

	// A provider outage on an explicit re-resolve must surface the error without
	// discarding the last good list: an empty library is the wrong answer to give.
	r, _ := gin.CreateTestContext(httptest.NewRecorder())
	r.Request = httptest.NewRequest("GET", "/dashboard/stores/epic/library?refresh=1", nil)
	if _, _, _, err := s.resolveStoreLibrary(r, "epic", "account-one",
		func(context.Context) ([]store.Game, error) {
			return nil, errors.New("boom")
		}); err == nil {
		t.Error("the failure must reach the caller")
	}

	games, _, fromCache, err := s.resolveStoreLibrary(c, "epic", "account-one",
		func(context.Context) ([]store.Game, error) {
			t.Error("the cached list should have served this call")
			return nil, nil
		})
	if err != nil || !fromCache || len(games) != 1 {
		t.Errorf("after a failed refresh: fromCache=%v err=%v games=%d", fromCache, err, len(games))
	}
}

func TestStoreRefreshHeaderLabelsTheList(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)
	games := []store.Game{{ID: "crab/1", Title: "Satisfactory"}}

	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "stores_epic.html", gin.H{
		"Games": games, "CSRF": "t", "Provider": "epic",
		"FetchedAt": time.Now(), "FromCache": true,
	}); err != nil {
		t.Fatalf("cached header: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"Cached list, resolved", "Re-resolve",
		`hx-get="/dashboard/stores/epic/library?refresh=1"`,
		`hx-target="#epic-library"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("cached list header missing %q", want)
		}
	}

	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "stores_epic.html", gin.H{
		"Games": games, "CSRF": "t", "Provider": "epic",
		"FetchedAt": time.Now(), "FromCache": false,
	}); err != nil {
		t.Fatalf("fresh header: %v", err)
	}
	if strings.Contains(buf.String(), "Cached list") {
		t.Error("a freshly resolved list must not claim to be cached")
	}
}
