package epic

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/cmspeedau/gamedepot/internal/store"
)

func TestAuthorizeURLWrapsTheRedirectAPI(t *testing.T) {
	raw := AuthorizeURL()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := u.Scheme + "://" + u.Host + u.Path; got != "https://www.epicgames.com/id/login" {
		t.Fatalf("login endpoint = %q", got)
	}
	target, err := url.Parse(u.Query().Get("redirectUrl"))
	if err != nil {
		t.Fatalf("redirectUrl is not a URL: %v", err)
	}
	if got := target.Scheme + "://" + target.Host + target.Path; got != "https://www.epicgames.com/id/api/redirect" {
		t.Fatalf("redirect target = %q", got)
	}
	if target.Query().Get("clientId") != clientID || target.Query().Get("responseType") != "code" {
		t.Fatalf("redirect params = %q", target.RawQuery)
	}
}

func TestExtractAuthCodeShapes(t *testing.T) {
	t.Run("bare code", func(t *testing.T) {
		got, err := ExtractAuthCode("  xyz-789 ")
		if err != nil || got != "xyz-789" {
			t.Fatalf("%q, %v", got, err)
		}
	})
	t.Run("redirect url", func(t *testing.T) {
		got, err := ExtractAuthCode("https://www.epicgames.com/id/api/redirect?code=abc-123&state=x")
		if err != nil || got != "abc-123" {
			t.Fatalf("%q, %v", got, err)
		}
	})
	t.Run("json body", func(t *testing.T) {
		got, err := ExtractAuthCode(`{"code":"from-json","state":""}`)
		if err != nil || got != "from-json" {
			t.Fatalf("%q, %v", got, err)
		}
	})
	t.Run("json body reporting an error", func(t *testing.T) {
		_, err := ExtractAuthCode(`{"error":"invalid_request","correlationId":"c-1"}`)
		if err == nil {
			t.Fatal("want an error rather than sending junk to Epic as a code")
		}
		var cfgErr *store.ConfigError
		if !errors.As(err, &cfgErr) {
			t.Fatalf("err = %T %v", err, err)
		}
		if !strings.Contains(err.Error(), "c-1") {
			t.Fatalf("the correlation id should survive: %v", err)
		}
	})
	t.Run("empty", func(t *testing.T) {
		if _, err := ExtractAuthCode("   "); err == nil {
			t.Fatal("want an error")
		}
	})
}

// capturedRequest keeps what the test needs to assert after the handler has consumed
// the body, which a cloned request would not.
type capturedRequest struct {
	method string
	header http.Header
	form   url.Values
}

func tokenStub(t *testing.T, status int, body any, seen *capturedRequest) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			seen.method = r.Method
			seen.header = r.Header.Clone()
			_ = r.ParseForm() // PostForm is only filled once the body is parsed
			seen.form = r.PostForm
			if seen.form == nil {
				seen.form = url.Values{}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}))
}

func TestExchangeCodeSendsBasicAuthAndForm(t *testing.T) {
	got := &capturedRequest{}
	srv := tokenStub(t, 200, map[string]any{
		"access_token": "at", "refresh_token": "rt", "expires_in": 7200, "account_id": "acc-1",
	}, got)
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.OAuthURL = srv.URL
	tokens, err := ExchangeCode(context.Background(), cfg, `{"code":"the-code"}`)
	if err != nil {
		t.Fatal(err)
	}
	if tokens.AccountID != "acc-1" || tokens.RefreshToken != "rt" {
		t.Fatalf("tokens = %+v", tokens)
	}
	if got.method != http.MethodPost {
		t.Errorf("method = %s", got.method)
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte(clientID+":"+clientSecret))
	if got.header.Get("Authorization") != want {
		t.Errorf("authorization = %q", got.header.Get("Authorization"))
	}
	form := got.form
	if form.Get("grant_type") != "authorization_code" || form.Get("code") != "the-code" || form.Get("token_type") != "eg1" {
		t.Errorf("form = %q", form.Encode())
	}
}

func TestEpicErrorBodyIsPassedThrough(t *testing.T) {
	srv := tokenStub(t, http.StatusForbidden, map[string]any{
		"errorCode":        "errors.com.epicgames.account.oauth.authorization_pending",
		"errorMessage":     "The request is not ready because it is pending",
		"correctiveAction": "exchange_code",
		"continuationUrl":  "https://www.epicgames.com/id/api/device",
	}, nil)
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.OAuthURL = srv.URL
	_, err := ExchangeCode(context.Background(), cfg, "code-1")
	if err == nil {
		t.Fatal("want the Epic error")
	}
	for _, want := range []string{
		"errors.com.epicgames.account.oauth.authorization_pending",
		"exchange_code",
		"https://www.epicgames.com/id/api/device",
		"403",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lost %q: %v", want, err)
		}
	}
}

func TestRefreshRotatesAndRequiresToken(t *testing.T) {
	srv := tokenStub(t, 200, map[string]any{
		"access_token": "at2", "refresh_token": "rt2", "expires_in": 3600,
	}, nil)
	defer srv.Close()

	c := NewClient(Config{OAuthURL: srv.URL, HTTPClient: srv.Client()}, Tokens{RefreshToken: "rt"})
	tokens, err := c.Refresh(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if tokens.RefreshToken != "rt2" {
		t.Fatal("the rotated refresh token must reach the caller for storage")
	}

	bare := NewClient(Config{OAuthURL: srv.URL}, Tokens{})
	if _, err := bare.Refresh(context.Background()); err == nil {
		t.Fatal("a refresh without a stored token must fail")
	}
}

// libraryStub serves the library, catalog, assets, manifest and chunk services from one
// test server.
type libraryStub struct {
	server    *httptest.Server
	pages     []map[string]any // library pages, served in order
	catalog   map[string]any   // namespace -> catalog body
	asset     any              // launcher assets body
	assetStat int
	calls     []string
	auth      string
	manifest  []byte // binary build manifest served under /manifest/
	chunk     []byte // content served under /chunk/
	// entitlements is served only when set, so the tests that stub just the library
	// keep exercising exactly the code path they always did.
	entitlements []map[string]any
	accountID    string
	// ownedAssets is the launcher's installable list, served at the base assets path.
	// Epic answers it with a bare array; the wrapped form is also accepted, so both are
	// exercised by passing either shape here.
	ownedAssets any
	// assetsByPlatform serves a distinct list per platform (keyed by the path segment,
	// e.g. "Windows"), which is what the library now builds its game list and its
	// per-title platforms from. A platform absent here answers an empty list.
	assetsByPlatform map[string]any
	// chunksByGuid serves a distinct chunk body per GUID (Epic's upper-case hex form) from
	// the CDN-shaped /Builds/ tree, for tests where one file spans several chunks.
	chunksByGuid map[string][]byte
	// observeChunkRequest, when set, runs on every chunk served from the CDN-shaped tree.
	// It exists so a test can sample the process heap at the moment the assembly is
	// largest, which is the only way to tell a streamed writer from a buffered one.
	observeChunkRequest func()
}

func newLibraryStub(t *testing.T, s *libraryStub) {
	mux := http.NewServeMux()
	mux.HandleFunc("/library/api/public/items", func(w http.ResponseWriter, r *http.Request) {
		s.calls = append(s.calls, r.URL.Path+"?"+r.URL.RawQuery)
		if !s.checkAuth(w, r) {
			return
		}
		page := 0
		if c := r.URL.Query().Get("cursor"); c != "" {
			page = atoiSafe(c)
		}
		if page >= len(s.pages) {
			writeJSON(w, map[string]any{"records": []any{}})
			return
		}
		writeJSON(w, s.pages[page])
	})
	mux.HandleFunc("/entitlement/api/account/", func(w http.ResponseWriter, r *http.Request) {
		s.calls = append(s.calls, r.URL.Path+"?"+r.URL.RawQuery)
		if !s.checkAuth(w, r) {
			return
		}
		if s.entitlements == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		// One page of rows is enough for these tests; a second page is served empty so a
		// paging bug cannot loop.
		if atoiSafe(r.URL.Query().Get("start")) > 0 {
			writeJSON(w, []map[string]any{})
			return
		}
		writeJSON(w, s.entitlements)
	})
	mux.HandleFunc("/catalog/api/shared/namespace/", func(w http.ResponseWriter, r *http.Request) {
		// The query is recorded as well as the path: Epic's catalog service is
		// locale-gated, so which parameters went out is the thing under test.
		s.calls = append(s.calls, r.URL.Path+"?"+r.URL.RawQuery)
		if !s.checkAuth(w, r) {
			return
		}
		ns := strings.TrimPrefix(r.URL.Path, "/catalog/api/shared/namespace/")
		ns = strings.TrimSuffix(ns, "/bulk/items")
		body, ok := s.catalog[ns]
		if !ok {
			// An empty object, which is what the endpoint sends when it knows none of
			// the ids. An {elements: []} body here would now be a shape error.
			writeJSON(w, map[string]any{})
			return
		}
		writeJSON(w, body)
	})
	// The owned-asset list. Registered on the base path; the more specific v2/platform
	// pattern below still wins for build queries.
	mux.HandleFunc("/launcher/api/public/assets/", func(w http.ResponseWriter, r *http.Request) {
		s.calls = append(s.calls, r.URL.Path+"?"+r.URL.RawQuery)
		if !s.checkAuth(w, r) {
			return
		}
		// Per-platform lists take precedence: which platforms a title appears on is
		// itself under test now that the library is built from these rows.
		if s.assetsByPlatform != nil {
			platform := strings.TrimPrefix(r.URL.Path, "/launcher/api/public/assets/")
			if body, ok := s.assetsByPlatform[platform]; ok {
				writeJSON(w, body)
				return
			}
			writeJSON(w, []any{})
			return
		}
		if s.ownedAssets == nil {
			writeJSON(w, map[string]any{"elements": []any{}})
			return
		}
		writeJSON(w, s.ownedAssets)
	})
	mux.HandleFunc("/launcher/api/public/assets/v2/platform/", func(w http.ResponseWriter, r *http.Request) {
		s.calls = append(s.calls, r.URL.Path+"?"+r.URL.RawQuery)
		if !s.checkAuth(w, r) {
			return
		}
		if s.assetStat != 0 && s.assetStat != http.StatusOK {
			w.WriteHeader(s.assetStat)
			return
		}
		writeJSON(w, s.asset)
	})
	mux.HandleFunc("/manifest/", func(w http.ResponseWriter, r *http.Request) {
		if len(s.manifest) == 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write(s.manifest)
	})
	mux.HandleFunc("/chunk/", func(w http.ResponseWriter, r *http.Request) {
		w.Write(s.chunk)
	})
	// A tree shaped like Epic's real CDN: one build's manifest and its chunks sit under
	// the same directory, distinguished only by extension. Nothing in this handler is
	// registered as a chunk base, so a request that lands here can only have come from a
	// base derived from the manifest URI.
	mux.HandleFunc("/Builds/", func(w http.ResponseWriter, r *http.Request) {
		s.calls = append(s.calls, r.URL.Path)
		switch {
		case strings.HasSuffix(r.URL.Path, ".manifest"):
			w.Write(s.manifest)
		case strings.HasSuffix(r.URL.Path, ".chunk"):
			if s.observeChunkRequest != nil {
				s.observeChunkRequest()
			}
			// A build's chunks are distinct objects, so a test that needs two
			// different bodies serves them by the GUID in the name.
			if s.chunksByGuid != nil {
				for _, seg := range strings.Split(r.URL.Path, "/") {
					name := strings.TrimSuffix(seg, ".chunk")
					if i := strings.Index(name, "_"); i >= 0 {
						if body, ok := s.chunksByGuid[strings.ToUpper(name[i+1:])]; ok {
							w.Write(body)
							return
						}
					}
				}
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Write(s.chunk)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	srv := httptest.NewServer(mux)
	s.server = srv
	t.Cleanup(srv.Close)
}

func (s *libraryStub) checkAuth(w http.ResponseWriter, r *http.Request) bool {
	if s.auth != "" && r.Header.Get("Authorization") != s.auth {
		w.WriteHeader(http.StatusUnauthorized)
		return false
	}
	return true
}

func (s *libraryStub) client() *Client {
	cfg := Config{
		LibraryURL: s.server.URL + "/library/api/public/items",
		CatalogURL: s.server.URL + "/catalog/api/shared/namespace",
		AssetsURL:  s.server.URL + "/launcher/api/public/assets/v2/platform",
		// The base is the same service one level up, which is where the owned-asset
		// list lives. Left unset here it would be filled from the production defaults.
		AssetsBaseURL: s.server.URL + "/launcher/api/public/assets",
		OAuthURL:      s.server.URL + "/token",
		HTTPClient:    s.server.Client(),
	}
	tokens := Tokens{AccessToken: "test-token"}
	// Only wired when a test asks for it, so the library-only tests keep taking exactly
	// the path they took before the entitlement union existed.
	if s.entitlements != nil {
		cfg.EntitlementsURL = s.server.URL + "/entitlement/api/account"
		tokens.AccountID = s.accountID
		if tokens.AccountID == "" {
			tokens.AccountID = "account-under-test"
		}
	}
	return NewClient(cfg, tokens)
}

func atoiSafe(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return n
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func readDirNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func TestLibraryPagesCursorsAndFilters(t *testing.T) {
	s := &libraryStub{
		auth: "Bearer test-token",
		pages: []map[string]any{
			{"records": []any{
				map[string]any{"namespace": "ns1", "catalogItemId": "item-hash-1", "appName": "appA", "sandboxName": "Sandbox A", "platform": "Windows"},
				map[string]any{"namespace": "ue", "catalogItemId": "freebie-hash", "appName": "freebie", "sandboxName": "UE 5.3"},
				map[string]any{"namespace": "ns2", "catalogItemId": "launcher", "appName": "EpicGamesLauncher"},
				map[string]any{"namespace": "ns3", "catalogItemId": "engine", "appName": "UE_5.4"},
			}, "responseMetadata": map[string]any{"nextCursor": "1"}},
			{"records": []any{
				// duplicate of page 1's first product under another platform record
				map[string]any{"namespace": "ns1", "catalogItemId": "item-hash-1", "appName": "appA", "sandboxName": "Sandbox A", "platform": "Mac"},
				map[string]any{"namespace": "ns4", "catalogItemId": "fab-item", "appName": "fabApp", "sandboxName": "fab-listing-live"},
				map[string]any{"namespace": "ns5", "catalogItemId": "item-2", "appName": "appB", "sandboxName": "Second Sandbox", "platform": "Linux"},
			}},
		},
		// The bulk endpoint answers with an object keyed by item id, so the fixtures
		// must be that shape. Written as {elements: [...]}, every test passed against a
		// parser that could never read a real response.
		catalog: map[string]any{
			"ns1": map[string]any{
				"item-hash-1": map[string]any{"title": "Real Title", "appName": "appA"},
			},
		},
	}
	newLibraryStub(t, s)

	games, err := s.client().Library(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(games) != 2 {
		t.Fatalf("games = %+v, want the two real products (runtime, fab and duplicates dropped)", games)
	}
	byID := map[string]string{}
	for _, g := range games {
		byID[g.ID] = g.Title
	}
	// Catalog title wins over the sandbox name; the sandbox name wins when no catalog row.
	if byID["ns1/item-hash-1"] != "Real Title" {
		t.Errorf("catalog title not used: %v", byID)
	}
	if byID["ns5/item-2"] != "Second Sandbox" {
		t.Errorf("sandbox name not used as the fallback: %v", byID)
	}
	for _, bad := range []string{"ue/freebie-hash", "ns2/launcher", "ns3/engine", "ns4/fab-item"} {
		if _, ok := byID[bad]; ok {
			t.Errorf("%s must not be listed as a game", bad)
		}
	}
	// Platforms come from every record for the product, canonical and sorted, so the
	// dashboard offers choices the account actually owns.
	platforms := map[string]string{}
	for _, g := range games {
		platforms[g.ID] = strings.Join(g.Platforms, ",")
	}
	if got := platforms["ns1/item-hash-1"]; got != "macos,windows" {
		t.Errorf("ns1 platforms = %q, want macos,windows", got)
	}
	if got := platforms["ns5/item-2"]; got != "linux" {
		t.Errorf("ns5 platforms = %q, want linux", got)
	}
	// Both pages were fetched, the second by cursor.
	if len(s.calls) < 2 || !strings.Contains(strings.Join(s.calls, " "), "cursor=1") {
		t.Errorf("library calls = %v", s.calls)
	}
}

func TestLibrarySurvivesCatalogFailure(t *testing.T) {
	s := &libraryStub{
		auth: "Bearer test-token",
		pages: []map[string]any{{"records": []any{
			map[string]any{"namespace": "ns1", "catalogItemId": "i1", "appName": "appA", "sandboxName": "Sandbox A"},
		}}},
		catalog: nil, // no handler data: the bulk call answers empty elements
	}
	newLibraryStub(t, s)
	games, err := s.client().Library(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(games) != 1 || games[0].Title != "Sandbox A" {
		t.Fatalf("games = %+v, want the sandbox name fallback", games)
	}
}

func TestDeadTokenSurfacesAsReauth(t *testing.T) {
	s := &libraryStub{auth: "Bearer other", pages: nil}
	newLibraryStub(t, s)
	_, err := s.client().Library(context.Background())
	if !errors.Is(err, store.ErrReauth) {
		t.Fatalf("err = %v, want store.ErrReauth", err)
	}
}

func TestAssetResolutionAndNotFound(t *testing.T) {
	s := &libraryStub{
		auth: "Bearer test-token",
		asset: map[string]any{"elements": []any{map[string]any{
			"label": "1.5", "buildVersion": "b15", "manifestLocation": "https://cdn/Manifest_15",
			"chunkBaseDurls": []string{"https://cdn.example/base"},
		}}},
	}
	newLibraryStub(t, s)

	info, err := s.client().Asset(context.Background(), "Windows", "ns1", "item1", "appA")
	if err != nil {
		t.Fatal(err)
	}
	if info == nil || info.BuildVersion != "b15" || info.ManifestLocation != "https://cdn/Manifest_15" {
		t.Fatalf("asset = %+v", info)
	}
	// Platform, namespace, item, app and label are all path segments in Epic's API;
	// none of them are query parameters.
	got := s.calls[len(s.calls)-1]
	for _, want := range []string{"/platform/Windows/", "/namespace/ns1", "/catalogItem/item1", "/app/appA", "/label/Live"} {
		if !strings.Contains(got, want) {
			t.Errorf("asset call %q missing %q", got, want)
		}
	}

	s.assetStat = http.StatusNotFound
	missing, err := s.client().Asset(context.Background(), "Linux", "ns1", "item1", "appA")
	if err != nil || missing != nil {
		t.Fatalf("a 404 must read as 'no build', got %+v / %v", missing, err)
	}
}

func TestLatestBuildUsesAsset(t *testing.T) {
	s := &libraryStub{
		auth:  "Bearer test-token",
		asset: map[string]any{"elements": []any{map[string]any{"label": "v9", "buildVersion": "b9"}}},
		// The install name has to come from somewhere, and the asset list is where Epic
		// publishes it alongside the item id the build path is keyed on.
		ownedAssets: []any{
			map[string]any{"appName": "AppOne", "namespace": "ns1", "catalogItemId": "item1"},
		},
	}
	newLibraryStub(t, s)
	info, err := s.client().LatestBuild(context.Background(), "ns1/item1", "macos")
	if err != nil {
		t.Fatal(err)
	}
	if info.ID != "b9" || info.VersionName != "v9" {
		t.Fatalf("info = %+v", info)
	}
	if !strings.Contains(s.calls[len(s.calls)-1], "/platform/Mac/") {
		t.Errorf("macos must map to Epic's Mac platform: %q", s.calls[len(s.calls)-1])
	}
}

// TestManifestURLsComeFromTheCurrentResponseShape is the shape Epic serves today, read from
// legendary's get_cdn_urls: the build element carries hash, meta.chunkBaseUrls and a
// manifests list of URIs each signed through queryParams — and no manifestLocation at all.
// A real Satisfactory ingest cleared the triple, got a build back, and then died on
// "resolved build carries no manifest location" because only the older field was read.
func TestManifestURLsComeFromTheCurrentResponseShape(t *testing.T) {
	asset := &AssetInfo{
		BuildVersion: "523335.628",
		Manifests: []assetManifest{{
			URI: "https://cdn.example.com/Manifest_523335.bin",
			QueryParams: []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			}{{Name: "X-Amz-Signature", Value: "deadbeef"}, {Name: "aws-token", Value: "t-1"}},
		}, {
			URI: "https://backup.example.com/Manifest_523335.bin",
		}},
	}
	asset.resolveManifestURLs()

	want := "https://cdn.example.com/Manifest_523335.bin?X-Amz-Signature=deadbeef&aws-token=t-1"
	if asset.ManifestLocation != want {
		t.Errorf("manifest location = %q, want the first URI with its signature appended: %q",
			asset.ManifestLocation, want)
	}
	if len(asset.manifestURLs) != 2 {
		t.Fatalf("manifest URLs = %v, want both mirrors offered", asset.manifestURLs)
	}
	// Manifest URIs are mirrors of the manifest, not chunk hosts. Treating a manifest's
	// directory as a chunk base makes the ingest request chunks where they are not and it
	// reads back as a size mismatch, because the path serves the manifest instead.
	if len(asset.ChunkBaseDURLs) != 0 {
		t.Errorf("chunk bases = %v, want none: chunks come from meta.chunkBaseUrls", asset.ChunkBaseDURLs)
	}
}

// TestChunkBasesComeFromTheBuildMeta pins where the current response shape puts the CDN
// mirrors for chunks: on the build element's meta, not on the manifest URIs.
func TestChunkBasesComeFromTheBuildMeta(t *testing.T) {
	asset := &AssetInfo{
		Meta: struct {
			ChunkBaseURLs []string `json:"chunkBaseUrls"`
		}{ChunkBaseURLs: []string{"https://cdn.example.com/"}},
	}
	got := epicChunkBases(asset)
	if len(got) != 1 || got[0] != "https://cdn.example.com" {
		t.Errorf("chunk bases = %v, want the meta entry with its trailing slash removed", got)
	}
}

// TestOlderFlatManifestLocationStillResolves keeps the shape the project read before this:
// Epic serves both, and a build that names its location outright must not be second-guessed
// because the newer field is absent.
func TestOlderFlatManifestLocationStillResolves(t *testing.T) {
	asset := &AssetInfo{ManifestLocation: "https://cdn.example.com/Manifest_15.bin"}
	asset.resolveManifestURLs()
	if asset.ManifestLocation != "https://cdn.example.com/Manifest_15.bin" {
		t.Errorf("manifest location = %q, want the value Epic sent untouched", asset.ManifestLocation)
	}
}

// TestAcquireFollowsEveryManifestURIEpicOffers covers the retry legendary does: the first
// mirror can be unreachable while the next serves the same bytes, so one failure is not the
// build's failure.
func TestAcquireFollowsEveryManifestURIEpicOffers(t *testing.T) {
	chunkBody := []byte("epic chunk payload")
	s := &libraryStub{
		auth:  "Bearer test-token",
		asset: map[string]any{"elements": []any{map[string]any{"buildVersion": "b1"}}},
		ownedAssets: []any{
			map[string]any{"appName": "AppOne", "namespace": "ns1", "catalogItemId": "item1"},
		},
	}
	newLibraryStub(t, s)
	// The first URI points at a path this stub does not serve, so it answers 404; the
	// second is the manifest handler.
	s.asset = map[string]any{"elements": []any{map[string]any{
		"buildVersion": "4226454", "label": "Live-Windows", "hash": "bld-hash",
		"manifests": []any{
			map[string]any{"uri": s.server.URL + "/gone/Manifest_1.bin"},
			map[string]any{"uri": s.server.URL + "/manifest/Manifest_1.bin",
				"queryParams": []any{map[string]any{"name": "sig", "value": "abc"}}},
		},
		"meta": map[string]any{"chunkBaseUrls": []any{s.server.URL + "/chunk/"}},
	}}}
	// Epic serves a chunk as a container with its own header and a zlib payload, not as
	// the file bytes themselves.
	s.chunk = epicChunkContainer([4]uint32{0x11223344, 0x55667788, 0x99aabbcc, 0xddeeff00}, chunkBody)
	m := EpicManifestMeta{
		DataVersion: 0, FeatureLevel: 17, AppName: "AppOne", BuildVersion: "4226454",
		LaunchExe: "Game/App.exe",
	}
	files := []EpicManifestFile{{
		Path: "Game/App.exe", Sha1: hexSHA1(make([]byte, 20)), Flags: epicUnixExecutable,
		ChunkParts: []EpicManifestChunkPart{{
			Guid:   [4]uint32{0x11223344, 0x55667788, 0x99aabbcc, 0xddeeff00},
			Offset: 0, Size: uint32(len(chunkBody)), FileOffset: 0}},
		FileSize: int64(len(chunkBody)),
	}}
	s.manifest = epicManifest(m, files)

	result, err := s.client().Acquire(context.Background(), "ns1/item1", store.AcquireOptions{
		StagingDir: t.TempDir(), Platform: "windows",
	})
	if err != nil {
		t.Fatalf("the second manifest URI must be tried after the first fails: %v", err)
	}
	if result.Files != 1 {
		t.Fatalf("result = %+v", result)
	}
}

// TestChunksComeFromTheManifestTree is the requirement the live failure exposed: Epic serves
// a build's chunks from the same directory as its manifest, and the build response carries no
// separate chunk host at all. legendary derives base_urls from the manifest URIs
// (manifest['uri'].rpartition('/')[0]) and requests base_url + '/' + chunk.path. A request
// that lands under /Builds/ here can only have come from that derivation, because nothing in
// this response names a chunk mirror.
func TestChunksComeFromTheManifestTree(t *testing.T) {
	chunkBody := []byte("epic chunk payload")
	guid := [4]uint32{0x11223344, 0x55667788, 0x99aabbcc, 0xddeeff00}
	s := &libraryStub{
		auth:  "Bearer test-token",
		asset: map[string]any{"elements": []any{map[string]any{"buildVersion": "b1"}}},
		ownedAssets: []any{
			map[string]any{"appName": "AppOne", "namespace": "ns1", "catalogItemId": "item1"},
		},
	}
	newLibraryStub(t, s)
	s.asset = map[string]any{"elements": []any{map[string]any{
		"buildVersion": "4226454", "label": "Live-Windows",
		"manifests": []any{map[string]any{
			"uri": s.server.URL + "/Builds/Org/o-TEST/Crab/default/build.manifest",
			"queryParams": []any{
				map[string]any{"name": "f_token", "value": "1796686831_deadbeef"},
			},
		}},
		// Deliberately no meta.chunkBaseUrls, no chunkBaseDurls, no distributionPoint.
	}}}
	s.chunk = epicChunkContainer(guid, chunkBody)
	m := EpicManifestMeta{
		DataVersion: 0, FeatureLevel: 17, AppName: "AppOne", BuildVersion: "4226454",
		LaunchExe: "Game/App.exe",
	}
	s.manifest = epicManifest(m, []EpicManifestFile{{
		Path: "Game/App.exe", Sha1: hexSHA1(make([]byte, 20)), Flags: epicUnixExecutable,
		ChunkParts: []EpicManifestChunkPart{{
			Guid: guid, Offset: 0, Size: uint32(len(chunkBody)), FileOffset: 0}},
		FileSize: int64(len(chunkBody)),
	}})

	result, err := s.client().Acquire(context.Background(), "ns1/item1", store.AcquireOptions{
		StagingDir: t.TempDir(), Platform: "windows",
	})
	if err != nil {
		t.Fatalf("the manifest's own tree must serve the chunks: %v", err)
	}
	if result.Files != 1 {
		t.Fatalf("result = %+v", result)
	}
	var chunkPath string
	for _, c := range s.calls {
		if strings.HasSuffix(c, ".chunk") {
			chunkPath = c
		}
	}
	if chunkPath == "" {
		t.Fatalf("no chunk request was made; calls = %v", s.calls)
	}
	if !strings.HasPrefix(chunkPath, "/Builds/Org/o-TEST/Crab/default/ChunksV4/") {
		t.Errorf("chunk request %q, want it under the manifest's tree in Epic's chunk directory", chunkPath)
	}
	// The signed token travels on the manifest request only, never onto the chunk URL.
	for _, c := range s.calls {
		if strings.Contains(c, "f_token") && !strings.HasSuffix(c, ".manifest") {
			t.Errorf("signed token reached a non-manifest request: %q", c)
		}
	}
}

// TestAcquireReportsEachFileAsItCompletes is the task page's other half. Epic called neither
// OnFile nor OnProgress, so a 42 GB download showed 0 %, 0 bytes and no file list for an
// hour — and because bytesDone only moves inside RecordFile, the page was not merely quiet,
// it was wrong. Two files here share one chunk, which also pins the duplication count a
// cache decision needs: two requests for one distinct chunk.
func TestAcquireReportsEachFileAsItCompletes(t *testing.T) {
	guid := [4]uint32{0xAA, 0xBB, 0xCC, 0xDD}
	body := []byte("AAAABBBB")
	s := &libraryStub{
		auth:  "Bearer test-token",
		asset: map[string]any{"elements": []any{map[string]any{"buildVersion": "b1"}}},
		ownedAssets: []any{
			map[string]any{"appName": "AppOne", "namespace": "ns1", "catalogItemId": "item1"},
		},
	}
	newLibraryStub(t, s)
	s.asset = map[string]any{"elements": []any{map[string]any{
		"buildVersion": "315f5d1", "label": "Live-Windows",
		"manifests": []any{map[string]any{
			"uri": s.server.URL + "/Builds/Org/o-TEST/Crab/default/build.manifest",
		}},
	}}}
	s.chunk = epicChunkContainer(guid, body)
	s.manifest = epicManifest(
		EpicManifestMeta{AppName: "AppOne", BuildVersion: "315f5d1", LaunchExe: "a.txt"},
		[]EpicManifestFile{
			{Path: "a.txt", Sha1: hexSHA1(make([]byte, 20)),
				ChunkParts: []EpicManifestChunkPart{{Guid: guid, Offset: 0, Size: 4}},
				FileSize:   4},
			{Path: "sub/b.txt", Sha1: hexSHA1(make([]byte, 20)),
				ChunkParts: []EpicManifestChunkPart{{Guid: guid, Offset: 4, Size: 4}},
				FileSize:   4},
		})

	var files []string
	var sizes []int64
	var lastDone, lastTotal int64
	progressCalls := 0
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	defer slog.SetDefault(prev)
	result, err := s.client().Acquire(context.Background(), "ns1/item1", store.AcquireOptions{
		StagingDir: t.TempDir(), Platform: "windows",
		OnFile: func(path string, size int64) {
			files = append(files, path)
			sizes = append(sizes, size)
		},
		OnProgress: func(done, total int64) {
			progressCalls++
			lastDone, lastTotal = done, total
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Files != 2 || result.TotalSize != 8 {
		t.Fatalf("result = %+v, want two files and 8 bytes", result)
	}
	// Paths arrive relative to the version directory, as the contract states, in write
	// order — the task page lists them in that order.
	if len(files) != 2 || files[0] != "a.txt" || files[1] != "sub/b.txt" {
		t.Errorf("OnFile paths = %v, want [a.txt sub/b.txt]", files)
	}
	if len(sizes) != 2 || sizes[0] != 4 || sizes[1] != 4 {
		t.Errorf("OnFile sizes = %v, want 4 and 4", sizes)
	}
	if progressCalls != 2 || lastDone != 8 || lastTotal != 8 {
		t.Errorf("OnProgress = %d calls, last %d/%d, want 2 calls ending 8/8",
			progressCalls, lastDone, lastTotal)
	}
	// The number the chunk-cache decision needs, stated before the transfer so a
	// cancelled run reports it too: two parts fetched for one distinct chunk means half
	// the requests were repeats.
	for _, want := range []string{"chunk_requests=2", "chunk_unique=1", "bytes=8"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log missing %q, want the run's cost reported:\n%s", want, logs.String())
		}
	}
}

// TestWriteEpicFileStreamsEveryPartInOrder is the streaming rewrite's guard. Epic stores
// neither a file's length nor its part offsets: parseEpicFiles derives FileOffset by
// accumulating part sizes and FileSize as their sum, exactly as legendary does
// (fm.file_size = sum(c.size for c in chunk_parts)). A file is therefore always a
// contiguous run of extents with no holes, and the property the buffered writer had — the
// concatenation of the parts, in manifest order, is the file — is the one the streamed
// writer must keep. Three parts from three distinct chunks is the smallest case that shows
// ordering, and the byte count is what a truncated write would break.
func TestWriteEpicFileStreamsEveryPartInOrder(t *testing.T) {
	guidA := [4]uint32{0xA1, 0, 0, 0}
	guidB := [4]uint32{0xB2, 0, 0, 0}
	guidC := [4]uint32{0xC3, 0, 0, 0}
	s := &libraryStub{
		auth:  "Bearer test-token",
		asset: map[string]any{"elements": []any{map[string]any{"buildVersion": "b1"}}},
		ownedAssets: []any{
			map[string]any{"appName": "AppOne", "namespace": "ns1", "catalogItemId": "item1"},
		},
		chunksByGuid: map[string][]byte{
			guidHexUpper(guidA): epicChunkContainer(guidA, []byte("first-block")),
			guidHexUpper(guidB): epicChunkContainer(guidB, []byte("second-block!")),
			guidHexUpper(guidC): epicChunkContainer(guidC, []byte("third-chunk!!")),
		},
	}
	newLibraryStub(t, s)
	s.asset = map[string]any{"elements": []any{map[string]any{
		"buildVersion": "b1", "label": "Live-Windows",
		"manifests": []any{map[string]any{
			"uri": s.server.URL + "/Builds/Org/o-TEST/Crab/default/build.manifest",
		}},
	}}}
	parts := []EpicManifestChunkPart{
		{Guid: guidA, Size: uint32(len("first-block"))},
		{Guid: guidB, Size: uint32(len("second-block!"))},
		{Guid: guidC, Size: uint32(len("third-chunk!!"))},
	}
	s.manifest = epicManifest(EpicManifestMeta{AppName: "AppOne", BuildVersion: "b1"},
		[]EpicManifestFile{{Path: "a/b/game.pak", Sha1: hexSHA1(make([]byte, 20)), ChunkParts: parts}})

	dir := t.TempDir()
	result, err := s.client().Acquire(context.Background(), "ns1/item1", store.AcquireOptions{
		StagingDir: dir, Platform: "windows",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "first-block" + "second-block!" + "third-chunk!!"
	if result.TotalSize != int64(len(want)) {
		t.Fatalf("total = %d, want %d: the file's size is the sum of its parts",
			result.TotalSize, len(want))
	}
	got, err := os.ReadFile(filepath.Join(dir, "b1", "a/b/game.pak"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("file = %q, want the parts concatenated in manifest order %q", got, want)
	}
}

// TestEpicFileAssemblyDoesNotHoldTheWholeFileInMemory is the guard for the streaming
// rewrite. Behaviour is identical either way — the concatenation of parts is the file — so
// no correctness test can tell them apart; only peak memory can.
//
// The file here is 32 MiB across 32 parts of one shared 1 MiB chunk. A buffered writer
// holds the 32 MiB assembly live until the last part lands, so the heap is high at every
// chunk request; a streaming writer holds one inflated chunk and writes it straight through.
// Sampling inside the handler is what makes that visible: it runs in this same process, at
// the moment the assembly is at its fullest.
//
// This is not a micro-benchmark with a threshold picked to pass. The live Satisfactory build
// put an 8.06 GB .ucas into RAM and drove a 14.87 GiB host into 5.3 GiB of swap, which is
// what makes large titles impossible on ordinary homelab boxes.
func TestEpicFileAssemblyDoesNotHoldTheWholeFileInMemory(t *testing.T) {
	guid := [4]uint32{0x5E, 0, 0, 0}
	block := make([]byte, 1024*1024)
	for i := range block {
		block[i] = byte(i)
	}
	s := &libraryStub{
		auth:  "Bearer test-token",
		asset: map[string]any{"elements": []any{map[string]any{"buildVersion": "b1"}}},
		ownedAssets: []any{
			map[string]any{"appName": "AppOne", "namespace": "ns1", "catalogItemId": "item1"},
		},
		chunksByGuid: map[string][]byte{guidHexUpper(guid): epicChunkContainer(guid, block)},
	}
	newLibraryStub(t, s)
	s.asset = map[string]any{"elements": []any{map[string]any{
		"buildVersion": "b1", "label": "Live-Windows",
		"manifests": []any{map[string]any{
			"uri": s.server.URL + "/Builds/Org/o-TEST/Crab/default/build.manifest",
		}},
	}}}
	const parts = 32
	chunkParts := make([]EpicManifestChunkPart, parts)
	for i := range chunkParts {
		chunkParts[i] = EpicManifestChunkPart{Guid: guid, Size: uint32(len(block))}
	}
	s.manifest = epicManifest(EpicManifestMeta{AppName: "AppOne", BuildVersion: "b1"},
		[]EpicManifestFile{{Path: "huge.pak", Sha1: hexSHA1(make([]byte, 20)), ChunkParts: chunkParts}})

	var before runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	peak := uint64(0)
	restore := s.observeChunkRequest
	s.observeChunkRequest = func() {
		var now runtime.MemStats
		runtime.ReadMemStats(&now)
		if now.HeapAlloc > peak {
			peak = now.HeapAlloc
		}
	}
	defer func() { s.observeChunkRequest = restore }()

	dir := t.TempDir()
	if _, err := s.client().Acquire(context.Background(), "ns1/item1", store.AcquireOptions{
		StagingDir: dir, Platform: "windows",
	}); err != nil {
		t.Fatal(err)
	}
	// The file is 32 MiB; a buffered assembly is live above the baseline for most of the
	// run. Allow generous headroom for the test binary itself and still catch the
	// regression: streaming stays within a couple of chunks of the baseline.
	if over := int64(peak) - int64(before.HeapAlloc); over > 12*1024*1024 {
		t.Errorf("heap rose by %d MiB while assembling a %d MiB file; the file is being buffered in memory",
			over/(1024*1024), parts)
	}
	if info, err := os.Stat(filepath.Join(dir, "b1", "huge.pak")); err != nil {
		t.Fatal(err)
	} else if info.Size() != int64(parts)*int64(len(block)) {
		t.Errorf("file is %d bytes, want %d", info.Size(), int64(parts)*int64(len(block)))
	}
}

// TestAcquireToleratesNilCallbacks keeps the contract honest: the provider may be called
// without progress reporting at all, and must not panic.
func TestAcquireToleratesNilCallbacks(t *testing.T) {
	guid := [4]uint32{1, 2, 3, 4}
	s := &libraryStub{
		auth:  "Bearer test-token",
		asset: map[string]any{"elements": []any{map[string]any{"buildVersion": "b1"}}},
		ownedAssets: []any{
			map[string]any{"appName": "AppOne", "namespace": "ns1", "catalogItemId": "item1"},
		},
	}
	newLibraryStub(t, s)
	s.asset = map[string]any{"elements": []any{map[string]any{
		"buildVersion": "b9", "label": "Live-Windows",
		// The /Builds/ tree, not /manifest/: the manifest's own directory is tried as a
		// chunk mirror, and a stub that serves the manifest from it hands back bytes
		// whose magic is the manifest's — a real CDN 404s there.
		"manifests": []any{map[string]any{
			"uri": s.server.URL + "/Builds/Org/o-TEST/Crab/default/build.manifest",
		}},
	}}}
	s.chunk = epicChunkContainer(guid, []byte("payload"))
	s.manifest = epicManifest(EpicManifestMeta{AppName: "AppOne", BuildVersion: "b9"},
		[]EpicManifestFile{{Path: "f.bin", Sha1: hexSHA1(make([]byte, 20)),
			ChunkParts: []EpicManifestChunkPart{{Guid: guid, Size: 6}}, FileSize: 6}})

	result, err := s.client().Acquire(context.Background(), "ns1/item1", store.AcquireOptions{
		StagingDir: t.TempDir(), Platform: "windows",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Files != 1 {
		t.Fatalf("result = %+v", result)
	}
}

// TestWriteEpicFileTakesTheChunkExtentNotTheChunk is the failure a real Satisfactory file
// produced once the URL was right: "chunk C9AEAD… is 1048576 bytes, manifest declared 20370".
// Epic pads every chunk to 1 MiB and shares it between files, so a part names an extent
// inside the chunk — an offset and a length — and the assembled file is that slice. The
// project copied from the chunk's start and rejected any chunk larger than the part, which
// is both the wrong bytes and a false error on every padded chunk.
func TestWriteEpicFileTakesTheChunkExtentNotTheChunk(t *testing.T) {
	guid := [4]uint32{0x0C0ADEAD, 0x144D2B19, 0x93C84938, 0x0B7CE91B}
	const offset, length = 100, 50
	// A padded chunk: 1 MiB of filler with the file's bytes at the part's own offset.
	body := make([]byte, 1024*1024)
	for i := range body {
		body[i] = 'x'
	}
	copy(body[offset:offset+length], []byte("CommunityResources/CustomVersions.json-contents!"))

	s := &libraryStub{
		auth:  "Bearer test-token",
		asset: map[string]any{"elements": []any{map[string]any{"buildVersion": "b1"}}},
		ownedAssets: []any{
			map[string]any{"appName": "AppOne", "namespace": "ns1", "catalogItemId": "item1"},
		},
	}
	newLibraryStub(t, s)
	s.asset = map[string]any{"elements": []any{map[string]any{
		"buildVersion": "523335.628", "label": "Live-Windows",
		"manifests": []any{map[string]any{
			"uri": s.server.URL + "/Builds/Org/o-TEST/Crab/default/build.manifest",
		}},
	}}}
	s.chunk = epicChunkContainer(guid, body)
	s.manifest = epicManifest(
		EpicManifestMeta{AppName: "AppOne", BuildVersion: "523335.628", LaunchExe: "Game/App.exe"},
		[]EpicManifestFile{{
			Path: "Game/Content/CommunityResources/CustomVersions.json",
			Sha1: hexSHA1(make([]byte, 20)),
			ChunkParts: []EpicManifestChunkPart{{
				Guid: guid, Offset: offset, Size: length, FileOffset: 0}},
			FileSize: length,
		}})

	dir := t.TempDir()
	result, err := s.client().Acquire(context.Background(), "ns1/item1", store.AcquireOptions{
		StagingDir: dir, Platform: "windows",
	})
	if err != nil {
		t.Fatalf("a padded chunk must not fail the ingest: %v", err)
	}
	if result.Files != 1 || result.TotalSize != length {
		t.Fatalf("result = %+v, want one file of %d bytes", result, length)
	}
	got, err := os.ReadFile(filepath.Join(dir, "523335.628",
		"Game/Content/CommunityResources/CustomVersions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(body[offset:offset+length]) {
		t.Errorf("file = %q, want the chunk's extent at offset %d, not its first bytes", got, offset)
	}
}

// TestAcquireReportsNoManifestWithTheFieldsEpicSent keeps the failure informative now that
// the triple itself is accepted: the answer must say what the build element did carry, not
// just that something was missing.
func TestAcquireReportsNoManifestWithTheFieldsEpicSent(t *testing.T) {
	s := &libraryStub{
		auth:  "Bearer test-token",
		asset: map[string]any{"elements": []any{map[string]any{"buildVersion": "b1", "appName": "AppOne"}}},
		ownedAssets: []any{
			map[string]any{"appName": "AppOne", "namespace": "ns1", "catalogItemId": "item1"},
		},
	}
	newLibraryStub(t, s)

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(prev)

	_, err := s.client().Acquire(context.Background(), "ns1/item1", store.AcquireOptions{
		StagingDir: t.TempDir(), Platform: "windows",
	})
	if err == nil {
		t.Fatal("a build with no manifest anywhere must not acquire")
	}
	if !strings.Contains(err.Error(), "no manifest location") {
		t.Errorf("err = %v", err)
	}
	for _, want := range []string{"element_fields", "buildVersion"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log missing %q, want the field names Epic sent:\n%s", want, logs.String())
		}
	}
	// Names only: a manifest URI is signed, so its value in a log is a credential.
	if strings.Contains(logs.String(), "uri=") {
		t.Errorf("log carries a manifest URI value:\n%s", logs.String())
	}
}

// TestManifestErrorDropsTheSignedQuery guards the credential rule on a field this project
// only just started reading. Epic signs every manifest URI it hands out — the live token
// sits in the query as ?f_token=… — so an error that interpolates the whole URL writes a
// download-granting credential into the log and onto the task page. The host and file name
// stay, because they say which CDN served it.
func TestManifestErrorDropsTheSignedQuery(t *testing.T) {
	s := &libraryStub{
		auth: "Bearer test-token",
		ownedAssets: []any{
			map[string]any{"appName": "AppOne", "namespace": "ns1", "catalogItemId": "item1"},
		},
		asset:    map[string]any{"elements": []any{map[string]any{"buildVersion": "b1"}}},
		manifest: []byte("this is not an epic manifest"),
	}
	newLibraryStub(t, s)
	s.asset = map[string]any{"elements": []any{map[string]any{
		"buildVersion": "b1",
		"manifests": []any{map[string]any{
			"uri": s.server.URL + "/manifest/build.bin",
			"queryParams": []any{
				map[string]any{"name": "f_token", "value": "1796686831_deadbeefcafe"},
			},
		}},
	}}}

	_, err := s.client().Acquire(context.Background(), "ns1/item1", store.AcquireOptions{
		StagingDir: t.TempDir(), Platform: "windows",
	})
	if err == nil {
		t.Fatal("a body that fails the magic check must not acquire")
	}
	msg := err.Error()
	for _, secret := range []string{"f_token", "1796686831_deadbeefcafe"} {
		if strings.Contains(msg, secret) {
			t.Errorf("error leaks the signed query (%q): %s", secret, msg)
		}
	}
	// Still identifiable as a location, just not as a credential.
	if !strings.Contains(msg, "/manifest/build.bin") {
		t.Errorf("error %q should still name the manifest path", msg)
	}
}

func TestAcquireFetchesDecodesAndStagesEpicBuild(t *testing.T) {
	chunkBody := []byte("epic chunk payload")
	s := &libraryStub{
		auth:  "Bearer test-token",
		asset: map[string]any{"elements": []any{map[string]any{"buildVersion": "b1", "label": "v1"}}},
		ownedAssets: []any{
			map[string]any{"appName": "AppOne", "namespace": "ns1", "catalogItemId": "item1"},
		},
	}
	newLibraryStub(t, s)
	s.asset = map[string]any{"elements": []any{map[string]any{
		"buildVersion": "4226454", "label": "v1",
		"manifestLocation":  s.server.URL + "/manifest/build.bin",
		"distributionPoint": s.server.URL + "/chunk/",
	}}}
	// Epic serves a chunk as a container with its own header and a zlib payload, not as
	// the file bytes themselves.
	s.chunk = epicChunkContainer([4]uint32{0x11223344, 0x55667788, 0x99aabbcc, 0xddeeff00}, chunkBody)
	m := EpicManifestMeta{
		DataVersion:   0,
		FeatureLevel:  17,
		AppName:       "Hitman",
		BuildVersion:  "4226454",
		LaunchExe:     "Retail/HITMAN.exe",
		LaunchCommand: "",
	}
	files := []EpicManifestFile{{
		Path:       "Retail/HITMAN.exe",
		Symlink:    "",
		Sha1:       hexSHA1(make([]byte, 20)),
		Flags:      epicUnixExecutable,
		ChunkParts: []EpicManifestChunkPart{{Guid: [4]uint32{0x11223344, 0x55667788, 0x99aabbcc, 0xddeeff00}, Offset: 0, Size: uint32(len(chunkBody)), FileOffset: 0}},
		FileSize:   int64(len(chunkBody)),
	}}
	s.manifest = epicManifest(m, files)

	dir := t.TempDir()
	result, err := s.client().Acquire(context.Background(), "ns1/item1", store.AcquireOptions{
		StagingDir: dir, Platform: "windows",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Files != 1 || result.TotalSize != int64(len(chunkBody)) {
		t.Fatalf("result = %+v", result)
	}
	if result.BuildID != "4226454" || result.VersionName != "4226454" {
		t.Fatalf("result identity = %+v", result)
	}
	if len(result.Launches) != 1 || result.Launches[0].Exe != "Retail/HITMAN.exe" {
		t.Fatalf("launches = %+v", result.Launches)
	}
	got, err := os.ReadFile(filepath.Join(dir, "4226454", "Retail", "HITMAN.exe"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(chunkBody) {
		t.Fatalf("staged file = %q, want %q", got, chunkBody)
	}
}

func TestAcquireRefusesWhenManifestCannotBeDecoded(t *testing.T) {
	s := &libraryStub{
		auth:  "Bearer test-token",
		asset: map[string]any{"elements": []any{map[string]any{"buildVersion": "b1", "manifestLocation": "https://cdn.example/Manifest_15"}}},
		ownedAssets: []any{
			map[string]any{"appName": "AppOne", "namespace": "ns1", "catalogItemId": "item1"},
		},
	}
	newLibraryStub(t, s)

	dir := t.TempDir()
	_, err := s.client().Acquire(context.Background(), "ns1/item1", store.AcquireOptions{
		StagingDir: dir, Platform: "windows",
	})
	if err == nil {
		t.Fatal("acquisition must not silently produce nothing")
	}
	if !strings.Contains(err.Error(), "https://cdn.example/Manifest_15") {
		t.Fatalf("error should name the manifest: %v", err)
	}
	// Nothing was written into staging.
	entries, _ := readDirNames(dir)
	if len(entries) != 0 {
		t.Fatalf("staging should be empty, found %v", entries)
	}
}

func TestAcquireReportsUndecodableManifestFromServer(t *testing.T) {
	s := &libraryStub{
		auth:  "Bearer test-token",
		asset: map[string]any{"elements": []any{map[string]any{"buildVersion": "b1", "manifestLocation": "http://placeholder/Manifest_15"}}},
		ownedAssets: []any{
			map[string]any{"appName": "AppOne", "namespace": "ns1", "catalogItemId": "item1"},
		},
	}
	newLibraryStub(t, s)
	s.manifest = []byte("this is not an epic manifest")
	s.asset = map[string]any{"elements": []any{map[string]any{
		"buildVersion": "b1", "manifestLocation": s.server.URL + "/manifest/build.bin",
	}}}

	dir := t.TempDir()
	_, err := s.client().Acquire(context.Background(), "ns1/item1", store.AcquireOptions{
		StagingDir: dir, Platform: "windows",
	})
	if err == nil {
		t.Fatal("a body that fails the magic check must not acquire")
	}
	if !strings.Contains(err.Error(), "magic") {
		t.Fatalf("err = %v, want the magic mismatch surfaced", err)
	}
}

func TestAcquireAndLatestBuildValidateProductID(t *testing.T) {
	c := NewClient(DefaultConfig(), Tokens{AccessToken: "t"})
	for _, bad := range []string{"", "no-slash", "/only-item", "ns-only/", "ns/../item", "ns/item/extra", "ns /item"} {
		if _, err := c.Acquire(context.Background(), bad, store.AcquireOptions{}); err == nil {
			t.Errorf("Acquire(%q) accepted a malformed product id", bad)
		}
		if _, err := c.LatestBuild(context.Background(), bad, "windows"); err == nil {
			t.Errorf("LatestBuild(%q) accepted a malformed product id", bad)
		}
	}
	for _, good := range []string{"ns1/item", "abcdef/0123", "a.b-c/d_e-f"} {
		if !ValidProductID(good) {
			t.Errorf("ValidProductID(%q) rejected a valid id", good)
		}
	}
}

func TestPlatformName(t *testing.T) {
	cases := map[string]string{"windows": "Windows", "": "Windows", "linux": "Linux", "macos": "Mac", "mac": "Mac", "solaris": "Windows"}
	for in, want := range cases {
		if got := platformName(in); got != want {
			t.Errorf("platformName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIsRuntimeAndFabFilter(t *testing.T) {
	runtime := [][2]string{{"EpicGamesLauncher", "ns"}, {"UE_5.4", "ns"}, {"anything", "ue"}}
	for _, c := range runtime {
		if !isRuntime(c[0], c[1]) {
			t.Errorf("isRuntime(%q, %q) = false", c[0], c[1])
		}
	}
	if isRuntime("appA", "ns1") {
		t.Error("a normal app must not be filtered as runtime")
	}
	if !fabListing.MatchString("FAB-LISTING-live") {
		t.Error("the fab filter must be case-insensitive")
	}
	if fabListing.MatchString("Timberborn") {
		t.Error("a real title must not match the fab filter")
	}
}

func TestProviderContract(t *testing.T) {
	var p store.Provider = NewClient(DefaultConfig(), Tokens{})
	if p.Name() != "epic" {
		t.Fatalf("name = %q", p.Name())
	}
	var _ store.Provider = (*Client)(nil)
}

// TestBuildQueryUsesTheLibraryRecordAppName is the fix. Epic's library records carry the
// install appName (Subnautica's is "Jaguar"), and that is the only value the launcher
// assets endpoint accepts. The catalog service cannot supply it: it indexes the
// entitlement item id, while a library record's catalogItemId is the *launcher* item id,
// so looking the catalog up by the id we hold answers 200 with zero elements for every
// namespace on a real account.
func TestBuildQueryUsesTheLibraryRecordAppName(t *testing.T) {
	const item = "3257e06c28764231acd93049f3774ed6"
	s := &libraryStub{
		auth: "Bearer test-token",
		pages: []map[string]any{{"records": []any{
			map[string]any{"namespace": "jaguar", "catalogItemId": item,
				"appName": "Jaguar", "sandboxName": "Subnautica", "platform": []string{"Windows"}},
		}}},
		asset: map[string]any{"elements": []any{
			map[string]any{"buildVersion": "83031", "label": "Live-Windows"},
		}},
	}
	newLibraryStub(t, s)

	info, err := s.client().LatestBuild(context.Background(), "jaguar/"+item, "windows")
	if err != nil {
		t.Fatalf("the install name must come from the record: %v", err)
	}
	if info.ID != "83031" {
		t.Fatalf("build = %+v", info)
	}
	var query string
	for _, c := range s.calls {
		if strings.Contains(c, "/assets/v2/platform/") {
			query = c
		}
	}
	if !strings.Contains(query, "/app/Jaguar/") {
		t.Errorf("assets query %q must use the record's install name", query)
	}
	if strings.Contains(query, "/app/"+item) {
		t.Errorf("assets query %q still sends the launcher item id as the install name", query)
	}
}

// TestBuildQueryUsesTheCatalogAppName pins the defect that made a real Subnautica ingest
// fail with "no build". Epic's launcher assets endpoint keys on the install appName; a
// product id is namespace/catalogItemId and does not carry one, so the query went out with
// the catalog item id in that slot and Epic answered 404.
func TestBuildQueryUsesTheCatalogAppName(t *testing.T) {
	const item = "3257e06c28764231acd93049f3774ed6"
	s := &libraryStub{
		auth: "Bearer test-token",
		catalog: map[string]any{"jaguar": map[string]any{
			item: map[string]any{"title": "Subnautica", "appName": "Subnautica"},
		}},
		asset: map[string]any{"elements": []any{
			map[string]any{"buildVersion": "4226454", "label": "1.0"},
		}},
	}
	newLibraryStub(t, s)

	info, err := s.client().LatestBuild(context.Background(), "jaguar/"+item, "windows")
	if err != nil {
		t.Fatal(err)
	}
	if info.ID != "4226454" {
		t.Fatalf("build = %+v", info)
	}
	var query string
	for _, c := range s.calls {
		if strings.Contains(c, "/assets/v2/platform/") {
			query = c
		}
	}
	if query == "" {
		t.Fatal("no assets query was recorded")
	}
	// The documented assets path carries all five segments: platform, namespace, catalog
	// item, app and label. The install name belongs in the app segment and the item id
	// keeps its own, rather than standing in for the name.
	for _, want := range []string{
		"/assets/v2/platform/Windows/namespace/jaguar",
		"/catalogItem/" + item,
		"/app/Subnautica",
		"/label/Live",
	} {
		if !strings.Contains(query, want) {
			t.Errorf("assets path %q missing %q", query, want)
		}
	}
	if strings.Contains(query, "?appName=") {
		t.Errorf("assets path %q still sends query parameters; the endpoint documents none", query)
	}
}

// TestBuildQueryRefusesWhenNothingCanResolveIt is the rule that cost a 403: Epic's path
// requires an app segment, and an id is never an install name. Asking with the item id in
// that segment only produced not_entitled for a game the account demonstrably owns, so the
// resolver now refuses and says so instead of reporting "no build".
func TestBuildQueryRefusesWhenNothingCanResolveIt(t *testing.T) {
	const item = "abcdef0123456789"
	s := &libraryStub{
		auth:      "Bearer test-token",
		assetStat: http.StatusNotFound,
	}
	newLibraryStub(t, s)

	_, err := s.client().LatestBuild(context.Background(), "ns9/"+item, "windows")
	if err == nil {
		t.Fatal("an unresolvable install name must be reported")
	}
	if msg := err.Error(); !strings.Contains(msg, "name unresolved for ns9/"+item) {
		t.Errorf("error should name the product it could not resolve, got %q", msg)
	}
	var queries []string
	for _, c := range s.calls {
		if strings.Contains(c, "/assets/v2/platform/") {
			queries = append(queries, c)
		}
	}
	// Nothing may be asked at all. Sending the item id in the app segment is the guess
	// that produced a misleading not_entitled.
	if len(queries) != 0 {
		t.Errorf("assets queries = %v, want none: an unresolved name must not be asked about", queries)
	}
}

// TestOwnedAssetsSupplyTheInstallName covers the route that can name an entitled-only
// product. Neither the launcher library nor the catalog yields an install name for
// Satisfactory; the launcher's own asset list returns appName, namespace and catalog item
// id together, which is the only thing the assets path can be built from.
func TestOwnedAssetsSupplyTheInstallName(t *testing.T) {
	const (
		entitlement = "484f450430e34071b52833ac63e670d2"
		assetItem   = "b915dfe8dcf74770841c82a4162dc954"
	)
	s := &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		// The measured catalog shape: a title, an itemType, no install name anywhere.
		catalog: map[string]any{"crab": map[string]any{
			entitlement: map[string]any{"id": entitlement, "title": "Satisfactory",
				"itemType": "DURABLE", "releaseInfo": []any{}},
		}},
		ownedAssets: map[string]any{"elements": []any{
			map[string]any{"appName": "CrabEA", "namespace": "crab",
				"catalogItemId": assetItem, "label": "Live"},
		}},
	}
	newLibraryStub(t, s)

	name, source := s.client().resolveAppName(context.Background(), "windows", "crab", assetItem)
	if name != "CrabEA" {
		t.Errorf("resolveAppName = %q (%s), want CrabEA", name, source)
	}
	if source != "owned assets" {
		t.Errorf("source = %q, want owned assets", source)
	}
	// The entitlement id is a different value and must not resolve through this route.
	if n, src := s.client().resolveAppName(context.Background(), "windows", "crab", entitlement); n == "CrabEA" {
		t.Errorf("the entitlement id should not match an asset entry keyed by %q (got %s)", assetItem, src)
	}
}

// TestOwnedAssetsAcceptsTheBareArrayShape pins the shape that cost a real ingest. Epic
// answers this endpoint with a top-level array; reading it as {elements: [...]} failed the
// decode, discarded 729 KB of the mapping, and the assets query then went out with an item
// id in the app segment, which Epic correctly refused as not_entitled.
func TestOwnedAssetsAcceptsTheBareArrayShape(t *testing.T) {
	s := &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		ownedAssets: []any{
			map[string]any{"appName": "CrabEA", "namespace": "crab",
				"catalogItemId": "b915dfe8dcf74770841c82a4162dc954", "label": "Live"},
		},
	}
	newLibraryStub(t, s)

	assets, err := s.client().OwnedAssets(context.Background(), "windows")
	if err != nil {
		t.Fatalf("a bare array is the documented answer: %v", err)
	}
	if len(assets) != 1 || assets[0].AppName != "CrabEA" {
		t.Fatalf("assets = %+v", assets)
	}
	name, source := s.client().resolveAppName(context.Background(), "windows", "crab",
		"b915dfe8dcf74770841c82a4162dc954")
	if name != "CrabEA" || source != "owned assets" {
		t.Errorf("resolveAppName = %q (%s), want CrabEA from owned assets", name, source)
	}
}

// TestOwnedAssetsReportTheNamespaceCandidates is what makes the remaining id question
// answerable from one log line: when nothing matches, say whether the namespace is absent
// or present under a different item id.
func TestOwnedAssetsReportTheNamespaceCandidates(t *testing.T) {
	s := &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		ownedAssets: []any{
			map[string]any{"appName": "CrabEA", "namespace": "crab", "catalogItemId": "asset-id"},
		},
	}
	newLibraryStub(t, s)

	records, err := s.client().OwnedAssets(context.Background(), "windows")
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %+v err = %v", records, err)
	}
	// The entitlement id and the asset id differ, so this must not resolve, and the
	// caller is expected to log the candidate rather than invent a name.
	if name, src := s.client().resolveAppName(context.Background(), "windows", "crab", "entitlement-id"); name == "CrabEA" {
		t.Errorf("an unmatched item id resolved anyway via %s", src)
	}
}

// TestEntitlementIdResolvesToTheAssetTriple is the Satisfactory case, built from the
// values measured on the operator's account: the library page offers crab/484f4504…,
// the launcher asset list holds crab/b915dfe8… as CrabEA, and Epic refused the first with
// not_entitled. The catalog item for the entitlement id carries applicationId, which is
// the only link between them, so following it is what makes the product ingestable.
func TestEntitlementIdResolvesToTheAssetTriple(t *testing.T) {
	const (
		entitlement = "484f450430e34071b52833ac63e670d2"
		assetItem   = "b915dfe8dcf74770841c82a4162dc954"
	)
	s := &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		ownedAssets: []any{
			map[string]any{"appName": "CrabEA", "namespace": "crab", "catalogItemId": assetItem},
			map[string]any{"appName": "CrabTest", "namespace": "crab",
				"catalogItemId": "ef4a63daa7d4420e91420a72050be89d"},
		},
		// The entitlement item's catalog entry: a title, no releaseInfo, but an
		// applicationId that names the install app.
		catalog: map[string]any{"crab": map[string]any{
			entitlement: map[string]any{"title": "Satisfactory", "itemType": "DURABLE",
				"releaseInfo": []any{}, "applicationId": "CrabEA"},
		}},
		asset: map[string]any{"elements": []any{
			map[string]any{"buildVersion": "523335.628", "label": "Live-Windows"},
		}},
	}
	newLibraryStub(t, s)

	target, source, err := s.client().resolveInstallTarget(context.Background(), "windows", "crab", entitlement)
	if err != nil {
		t.Fatalf("the applicationId hint should link the entitlement id to its asset: %v", err)
	}
	if target.AppName != "CrabEA" || target.CatalogItemID != assetItem {
		t.Errorf("target = %+v, want CrabEA with item %s", target, assetItem)
	}
	if !strings.Contains(source, "catalog hint") {
		t.Errorf("source = %q, want the catalog hint to be named", source)
	}

	// And the build query must be addressed with that triple, not the entitlement id.
	if _, err := s.client().LatestBuild(context.Background(), "crab/"+entitlement, "windows"); err != nil {
		t.Fatalf("build: %v", err)
	}
	var asked string
	for _, c := range s.calls {
		if strings.Contains(c, "/assets/v2/platform/") {
			asked = c
		}
	}
	for _, want := range []string{"/catalogItem/" + assetItem, "/app/CrabEA/", "/label/Live"} {
		if !strings.Contains(asked, want) {
			t.Errorf("assets request %q missing %q", asked, want)
		}
	}
	if strings.Contains(asked, entitlement) {
		t.Errorf("assets request %q still sends the entitlement id", asked)
	}
}

// TestAmbiguousHintIsNotGuessed covers the case the Satisfactory namespace actually has:
// two apps in one namespace. A hint that matches exactly one is used; a hint that matches
// several must not resolve to whichever came first.
func TestAmbiguousHintIsNotGuessed(t *testing.T) {
	s := &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		ownedAssets: []any{
			map[string]any{"appName": "SameName", "namespace": "dup", "catalogItemId": "first"},
			map[string]any{"appName": "SameName", "namespace": "dup", "catalogItemId": "second"},
		},
		catalog: map[string]any{"dup": map[string]any{
			"ent1": map[string]any{"title": "Dup", "applicationId": "SameName"},
		}},
	}
	newLibraryStub(t, s)

	// The namespace has assets and no name distinguishes them, so the resolver must
	// refuse rather than guess: reporting the candidates is what a real run needs, and
	// pairing the requested id with either app name is the known-bad triple.
	target, _, err := s.client().resolveInstallTarget(context.Background(), "windows", "dup", "ent1")
	if err == nil {
		t.Fatalf("an ambiguous namespace resolved to %+v, want a refusal", target)
	}
	if !strings.Contains(err.Error(), "name unresolved for dup/ent1") {
		t.Errorf("err = %q, want it to name the namespace and item it could not resolve", err)
	}
	for _, want := range []string{"SameName=first", "SameName=second"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %q, want the candidates reported, missing %q", err, want)
		}
	}
}

// TestCatalogHintsSurviveObjectCustomAttributes is the decode bug that emptied
// names_tried on a live ingest. Epic sent crab's entitlement item with customAttributes as
// an object rather than an array; the item was declared in one struct, so the unexpected
// shape failed the whole decode and applicationId — the field that could have named the
// install — went missing with it. One field's shape may not hide the others.
func TestCatalogHintsSurviveObjectCustomAttributes(t *testing.T) {
	const item = "484f450430e34071b52833ac63e670d2"
	s := &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		catalog: map[string]any{"crab": map[string]any{
			item: map[string]any{
				"id": item, "title": "SatisfactoryEarlyAccessAudience",
				"applicationId": "CrabEA",
				// The object form, as measured live: keyed by attribute name, each value a
				// wrapper. A bare scalar also occurs, so both are covered here.
				"customAttributes": map[string]any{
					"appName": map[string]any{"type": "STRING", "value": "CrabEA"},
					"canRun":  "true",
					"numeric": 17,
					"absent":  nil,
				},
			},
		}},
	}
	newLibraryStub(t, s)

	hints := s.client().catalogAppHints(context.Background(), "crab", item)
	if len(hints) == 0 {
		t.Fatal("no hints: the object-shaped customAttributes hid applicationId again")
	}
	if hints[0] != "CrabEA" {
		t.Errorf("hints = %v, want applicationId first", hints)
	}
	// The appName attribute is a hint too, and it must not be the JSON text of a wrapper.
	if !containsString(hints, "CrabEA") {
		t.Errorf("hints = %v, want the appName attribute value", hints)
	}
	for _, h := range hints {
		if strings.Contains(h, "{") || strings.Contains(h, "\"value\"") {
			t.Errorf("hint %q is a wrapper object, not its value", h)
		}
	}
}

// TestCatalogHintsReadTheArrayFormKeepsWorking pins the other shape, because Epic uses both
// on the same endpoint and only one of them was measured live.
func TestCatalogHintsReadTheArrayFormKeepsWorking(t *testing.T) {
	const item = "item-array-attr"
	s := &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		catalog: map[string]any{"crab": map[string]any{
			item: map[string]any{
				"id": item, "title": "Some Game",
				"customAttributes": []any{
					map[string]any{"key": "appName", "value": "SomeApp"},
					map[string]any{"key": "unrelated", "value": "x"},
				},
			},
		}},
	}
	newLibraryStub(t, s)

	hints := s.client().catalogAppHints(context.Background(), "crab", item)
	if !containsString(hints, "SomeApp") {
		t.Errorf("hints = %v, want the array form's appName", hints)
	}
	if containsString(hints, "x") {
		t.Errorf("hints = %v, want only appName/appId attributes read", hints)
	}
}

// TestEntitlementLinksToItsAssetByTitle is the Satisfactory case as the live account
// actually presents it. The entitlement row carries no install name and the launcher asset
// row carries no title, and the catalog item for the entitlement id has no usable appName:
// the only field measured on both sides of the join is the title, and crab's two apps
// differ precisely there ("Satisfactory" against "Satisfactory Experimental").
func TestEntitlementLinksToItsAssetByTitle(t *testing.T) {
	const (
		entitlement = "484f450430e34071b52833ac63e670d2"
		assetItem   = "b915dfe8dcf74770841c82a4162dc954"
		testItem    = "ef4a63daa7d4420e91420a72050be89d"
	)
	s := &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		ownedAssets: []any{
			map[string]any{"appName": "CrabEA", "namespace": "crab", "catalogItemId": assetItem},
			map[string]any{"appName": "CrabTest", "namespace": "crab", "catalogItemId": testItem},
		},
		// The measured catalog: titles only. applicationId is present as a field but is
		// not an install name, and releaseInfo is an empty array, so nothing here names
		// the app directly.
		catalog: map[string]any{"crab": map[string]any{
			entitlement: map[string]any{"id": entitlement, "title": "Satisfactory",
				"itemType": "DURABLE", "releaseInfo": []any{}, "applicationId": assetItem},
			assetItem: map[string]any{"id": assetItem, "title": "Satisfactory",
				"itemType": "DURABLE", "releaseInfo": []any{}},
			testItem: map[string]any{"id": testItem, "title": "Satisfactory Experimental",
				"itemType": "DURABLE", "releaseInfo": []any{}},
		}},
		asset: map[string]any{"elements": []any{
			map[string]any{"buildVersion": "523335.628", "label": "Live-Windows"},
		}},
	}
	newLibraryStub(t, s)

	target, source, err := s.client().resolveInstallTarget(context.Background(), "windows", "crab", entitlement)
	if err != nil {
		t.Fatalf("the shared title should link the entitlement to CrabEA: %v", err)
	}
	if target.Namespace != "crab" || target.CatalogItemID != assetItem || target.AppName != "CrabEA" {
		t.Errorf("target = %+v, want crab/%s as CrabEA", target, assetItem)
	}
	if !strings.Contains(source, "catalog title") {
		t.Errorf("source = %q, want the title join named", source)
	}
	// The experimental branch must not be reachable from the base game's entitlement.
	if target.CatalogItemID == testItem || target.AppName == "CrabTest" {
		t.Errorf("target = %+v, want the release build rather than the experimental one", target)
	}

	if _, err := s.client().LatestBuild(context.Background(), "crab/"+entitlement, "windows"); err != nil {
		t.Fatalf("build: %v", err)
	}
	var asked string
	for _, c := range s.calls {
		if strings.Contains(c, "/assets/v2/platform/") {
			asked = c
		}
	}
	for _, want := range []string{"/catalogItem/" + assetItem, "/app/CrabEA/", "/label/Live"} {
		if !strings.Contains(asked, want) {
			t.Errorf("assets request %q missing %q", asked, want)
		}
	}
	if strings.Contains(asked, entitlement) {
		t.Errorf("assets request %q still sends the entitlement id", asked)
	}
}

// TestTitleJoinRefusesWhenNoCandidateSharesIt keeps the title route from becoming the
// guess the name route was refused for: an entitlement whose title matches nothing in the
// namespace stays unresolved, and the report has to show the titles the candidates carry.
func TestTitleJoinRefusesWhenNoCandidateSharesIt(t *testing.T) {
	const entitlement = "484f450430e34071b52833ac63e670d2"
	s := &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		ownedAssets: []any{
			map[string]any{"appName": "CrabEA", "namespace": "crab", "catalogItemId": "aaa"},
			map[string]any{"appName": "CrabTest", "namespace": "crab", "catalogItemId": "bbb"},
		},
		catalog: map[string]any{"crab": map[string]any{
			entitlement: map[string]any{"id": entitlement, "title": "Satisfactory Dedicated Server"},
			"aaa":       map[string]any{"id": "aaa", "title": "Satisfactory"},
			"bbb":       map[string]any{"id": "bbb", "title": "Satisfactory Experimental"},
		}},
	}
	newLibraryStub(t, s)

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(prev)

	_, _, err := s.client().resolveInstallTarget(context.Background(), "windows", "crab", entitlement)
	if err == nil {
		t.Fatal("an entitlement title no asset shares must stay unresolved")
	}
	for _, want := range []string{"Satisfactory Dedicated Server", `CrabEA=\"Satisfactory\"`, `CrabTest=\"Satisfactory Experimental\"`} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log missing %q, want the candidate titles reported:\n%s", want, logs.String())
		}
	}
}

// TestInstallNameIsNotMatchedAcrossNamespaces is the namespace-first rule on its own.
// Epic reuses short app names, and the asset list covers every namespace the account has,
// so matching a name without first narrowing to the namespace would resolve one product
// to another namespace's item id — a triple Epic refuses.
func TestInstallNameIsNotMatchedAcrossNamespaces(t *testing.T) {
	const (
		entitlement = "484f450430e34071b52833ac63e670d2"
		assetItem   = "b915dfe8dcf74770841c82a4162dc954"
	)
	s := &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		ownedAssets: []any{
			map[string]any{"appName": "CrabEA", "namespace": "crab", "catalogItemId": assetItem},
			// The same install name under a different namespace, which is not this game.
			map[string]any{"appName": "CrabEA", "namespace": "elsewhere", "catalogItemId": "other"},
		},
		catalog: map[string]any{"crab": map[string]any{
			entitlement: map[string]any{"title": "Satisfactory", "applicationId": "CrabEA"},
		}},
		asset: map[string]any{"elements": []any{
			map[string]any{"buildVersion": "523335.628", "label": "Live-Windows"},
		}},
	}
	newLibraryStub(t, s)

	target, _, err := s.client().resolveInstallTarget(context.Background(), "windows", "crab", entitlement)
	if err != nil {
		t.Fatalf("the namespace holds exactly one CrabEA: %v", err)
	}
	if target.Namespace != "crab" || target.CatalogItemID != assetItem {
		t.Errorf("target = %+v, want crab/%s and not another namespace's asset", target, assetItem)
	}
}

// TestNamespaceAssetsAreNarrowedByTheLibraryRecordName covers the namespace-first rule
// when the catalog supplies no hint at all: the launcher library record carries the
// install name, and matching it against the namespace's assets is what yields the asset's
// item id rather than the entitlement id the library page shows.
func TestNamespaceAssetsAreNarrowedByTheLibraryRecordName(t *testing.T) {
	const (
		entitlement = "484f450430e34071b52833ac63e670d2"
		assetItem   = "b915dfe8dcf74770841c82a4162dc954"
	)
	s := &libraryStub{
		auth: "Bearer test-token",
		// The library record for the same product, keyed on the entitlement id and
		// carrying the install name. No catalog applicationId to link them.
		pages: []map[string]any{{"records": []any{
			map[string]any{"namespace": "crab", "catalogItemId": entitlement,
				"appName": "CrabEA", "platform": []string{"Windows"}},
		}}},
		ownedAssets: []any{
			map[string]any{"appName": "CrabEA", "namespace": "crab", "catalogItemId": assetItem},
			map[string]any{"appName": "CrabTest", "namespace": "crab",
				"catalogItemId": "ef4a63daa7d4420e91420a72050be89d"},
		},
		catalog: map[string]any{"crab": map[string]any{
			entitlement: map[string]any{"title": "Satisfactory", "itemType": "DURABLE"},
		}},
		asset: map[string]any{"elements": []any{
			map[string]any{"buildVersion": "523335.628", "label": "Live-Windows"},
		}},
	}
	newLibraryStub(t, s)

	target, source, err := s.client().resolveInstallTarget(context.Background(), "windows", "crab", entitlement)
	if err != nil {
		t.Fatalf("the library record's name should narrow the namespace: %v", err)
	}
	if target.AppName != "CrabEA" || target.CatalogItemID != assetItem {
		t.Errorf("target = %+v, want CrabEA with the asset item id %s", target, assetItem)
	}
	if !strings.Contains(source, "library record") {
		t.Errorf("source = %q, want the library record named as the source", source)
	}
	if target.CatalogItemID == entitlement {
		t.Error("the entitlement id was sent as the catalog item id")
	}
}

// TestEntitlementIdIsNeverTheAppName is the rule that produced the 403: an asset list that
// does not cover this namespace must not fall back to asking with the entitlement id in
// the app segment. It has to come back as "name unresolved" and say which namespaces the
// list does hold.
func TestEntitlementIdIsNeverTheAppName(t *testing.T) {
	const entitlement = "484f450430e34071b52833ac63e670d2"
	s := &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		ownedAssets: []any{
			map[string]any{"appName": "Jaguar", "namespace": "jaguar", "catalogItemId": "3257e06c"},
		},
		catalog: map[string]any{"crab": map[string]any{
			entitlement: map[string]any{"title": "Satisfactory", "itemType": "DURABLE"},
		}},
	}
	newLibraryStub(t, s)

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(prev)

	_, _, err := s.client().resolveInstallTarget(context.Background(), "windows", "crab", entitlement)
	if err == nil {
		t.Fatal("a namespace the asset list does not hold must resolve to nothing")
	}
	if !strings.Contains(err.Error(), "name unresolved") {
		t.Errorf("err = %q, want it reported as an unresolved name", err)
	}
	if strings.Contains(err.Error(), entitlement) && strings.Contains(err.Error(), "app") {
		t.Errorf("err = %q, must not present the entitlement id as an app name", err)
	}
	// The diagnostic that decides the next change: the namespaces the list does hold.
	if !strings.Contains(logs.String(), "jaguar") {
		t.Errorf("log missing the namespaces the asset list holds: %s", logs.String())
	}
}

// TestCatalogQuerySendsCountryAndLocale pins the parameters the live-verified client
// sends. It is not the reason titles were missing, which was the response shape; the
// namespace here is the measured one (crab, not the fern this test once invented).
func TestCatalogQuerySendsCountryAndLocale(t *testing.T) {
	s := &libraryStub{
		auth: "Bearer test-token",
		pages: []map[string]any{{"records": []any{
			map[string]any{"namespace": "crab", "catalogItemId": "item-crab",
				"sandboxName": "Crab", "appName": "CrabEA", "platform": []string{"Windows"}},
		}}},
		catalog: map[string]any{"crab": map[string]any{
			"item-crab": map[string]any{"title": "Satisfactory", "appName": "CrabEA"},
		}},
	}
	newLibraryStub(t, s)

	games, err := s.client().Library(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(games) != 1 {
		t.Fatalf("games = %+v", games)
	}
	// The catalog title must win, or the library shows "Crab" where a player is looking
	// for the game they own.
	if games[0].Title != "Satisfactory" {
		t.Errorf("title = %q, want the catalog title Satisfactory", games[0].Title)
	}
	var query string
	for _, c := range s.calls {
		if strings.Contains(c, "/bulk/items") {
			query = c
		}
	}
	if query == "" {
		t.Fatal("no catalog call was recorded")
	}
	// includeDLCDetails and includeMainGameDetails are what make mainGameItem appear, and
	// mainGameItem is the only field that separates a base game from an add-on. Asking
	// without them and then reporting dropped_dlc=0 reads as "this account owns no DLC".
	for _, want := range []string{"country=US", "locale=en-US", "allow_unpublished=true",
		"allow_free=true", "id=item-crab", "includeDLCDetails=true", "includeMainGameDetails=true"} {
		if !strings.Contains(query, want) {
			t.Errorf("catalog query %q missing %q", query, want)
		}
	}
}

// TestLibraryAddsEntitledProductsTheLauncherOmits is the coverage fix, and the shapes are
// the measured ones. Epic's launcher library did not list Satisfactory on this account;
// the entitlement service carries it as a single AUDIENCE row whose entitlementName is a
// bare hash. The install name CrabEA and the fact that it is a game both come from the
// catalog item, which is why the predicate is the item's itemType and not the
// entitlement's type.
func TestLibraryAddsEntitledProductsTheLauncherOmits(t *testing.T) {
	// This test is about coverage and duplicates, not the type policy, so the wallpaper
	// grant is excluded explicitly here; TestUnrecognisedItemTypesAreKept covers the
	// default, which is to keep anything not named.
	defer func() { catalogNonGameItemTypes = map[string]bool{} }()
	catalogNonGameItemTypes = map[string]bool{"object": true}

	s := &libraryStub{
		auth: "Bearer test-token",
		pages: []map[string]any{{"records": []any{
			map[string]any{"namespace": "jaguar", "catalogItemId": "3257e06c28764231acd93049f3774ed6",
				"appName": "Jaguar", "sandboxName": "Subnautica", "platform": []string{"Windows"}},
		}}},
		entitlements: []map[string]any{
			// The real Satisfactory grant: AUDIENCE, machine-named, and a game.
			{"entitlementName": "484f450430e34071b52833ac63e670d2", "namespace": "crab",
				"catalogItemId": "484f450430e34071b52833ac63e670d2", "entitlementType": "AUDIENCE"},
			{"entitlementName": "8d4b4b7d0000000000000000000000crab", "namespace": "crab",
				"catalogItemId": "8d4b4b7d0000000000000000000000crab", "entitlementType": "AUDIENCE"},
			// Same namespace, not a playable product.
			{"entitlementName": "d7c07d000000000000000000000000crab", "namespace": "crab",
				"catalogItemId": "d7c07d000000000000000000000000crab", "entitlementType": "ADDON"},
			// Subnautica's own grant, in the entitlement id space and typed EXECUTABLE.
			// It resolves to the same install name the launcher record already carries, so
			// it must not produce a second row.
			{"entitlementName": "7e5369e3011744fabe5408c6af531063", "namespace": "jaguar",
				"catalogItemId": "7e5369e3011744fabe5408c6af531063", "entitlementType": "EXECUTABLE"},
			// Epic's own machinery, which no catalog answer should rescue.
			{"entitlementName": "UE_5.4", "namespace": "ue",
				"catalogItemId": "11111111111111111111111111111111", "entitlementType": "EXECUTABLE"},
		},
		catalog: map[string]any{
			"crab": map[string]any{
				"484f450430e34071b52833ac63e670d2": map[string]any{
					"title": "Satisfactory", "appName": "CrabEA", "itemType": "GAME"},
				"8d4b4b7d0000000000000000000000crab": map[string]any{
					"title": "Satisfactory Experimental", "appName": "CrabTest", "itemType": "GAME"},
				"d7c07d000000000000000000000000crab": map[string]any{
					"title": "Satisfactory Wallpaper", "appName": "CrabWallpaper", "itemType": "OBJECT"},
			},
			"jaguar": map[string]any{
				"7e5369e3011744fabe5408c6af531063": map[string]any{
					"title": "Subnautica", "appName": "Jaguar", "itemType": "GAME"},
			},
			"ue": map[string]any{
				"11111111111111111111111111111111": map[string]any{
					"title": "Unreal Engine 5.4", "appName": "UE_5.4", "itemType": "GAME"},
			},
		},
	}
	newLibraryStub(t, s)

	games, err := s.client().Library(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]string{}
	for _, g := range games {
		byID[g.ID] = g.Title
	}
	want := map[string]string{
		"jaguar/3257e06c28764231acd93049f3774ed6": "Subnautica",
		"crab/484f450430e34071b52833ac63e670d2":   "Satisfactory",
		"crab/8d4b4b7d0000000000000000000000crab": "Satisfactory Experimental",
	}
	if len(games) != len(want) {
		t.Fatalf("games = %+v, want the three above", games)
	}
	for id, title := range want {
		if byID[id] != title {
			t.Errorf("row %s = %q, want %q", id, byID[id], title)
		}
	}
	// A wallpaper grant, an engine row and Subnautica's second identity must all be absent.
	for _, bad := range []string{
		"ue/11111111111111111111111111111111",     // runtime namespace
		"jaguar/7e5369e3011744fabe5408c6af531063", // same install name twice
	} {
		if _, ok := byID[bad]; ok {
			t.Errorf("%s must not be listed", bad)
		}
	}
	// An entitlement-sourced product has no launcher platform list. The page reads that
	// as "any platform", so it must stay empty rather than be invented.
	for _, g := range games {
		if strings.HasPrefix(g.ID, "crab/") && len(g.Platforms) != 0 {
			t.Errorf("%s platforms = %v, want none reported", g.ID, g.Platforms)
		}
	}
}

// unrecognisedTypeStub owns one entitled product whose catalog item reports an itemType
// Epic has not been observed sending for a game, so the two tests below differ only in the
// deny-list.
func unrecognisedTypeStub() *libraryStub {
	return &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		entitlements: []map[string]any{
			{"entitlementName": "SomeWallpaper", "namespace": "nsx",
				"catalogItemId": "item-x", "entitlementType": "ADDON"},
		},
		catalog: map[string]any{"nsx": map[string]any{
			"item-x": map[string]any{"title": "Some Wallpaper", "appName": "SomeWallpaper",
				"itemType": "WALLPAPER"},
		}},
	}
}

// TestUnrecognisedItemTypesAreKept states the deliberate default, and why it is a default.
// Requiring itemType == "GAME" hid every entitled game on a real account: all 113
// candidates came back with a different value and were dropped. Anything not explicitly
// excluded is therefore kept, because an extra row is visible and one line fixes it, while
// a missing game reads as an empty library and costs an evening of guessing.
func TestUnrecognisedItemTypesAreKept(t *testing.T) {
	s := unrecognisedTypeStub()
	newLibraryStub(t, s)

	games, err := s.client().Library(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(games) != 1 || games[0].ID != "nsx/item-x" {
		t.Fatalf("games = %+v, want the unrecognised type kept", games)
	}
	if games[0].Title != "Some Wallpaper" {
		t.Errorf("title = %q, want the catalog title", games[0].Title)
	}
}

// TestDeniedItemTypeIsExcluded covers the other half of the same rule: once Epic's
// vocabulary is read out of the item_types field on the assembled line, adding it to the
// deny-list actually takes effect.
func TestDeniedItemTypeIsExcluded(t *testing.T) {
	defer func() { catalogNonGameItemTypes = map[string]bool{} }()
	catalogNonGameItemTypes = map[string]bool{"wallpaper": true}

	s := unrecognisedTypeStub()
	newLibraryStub(t, s)

	games, err := s.client().Library(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(games) != 0 {
		t.Errorf("games = %+v, want the denied type excluded", games)
	}
}

func TestIsNonGameItemNormalisesSpelling(t *testing.T) {
	defer func() { catalogNonGameItemTypes = map[string]bool{} }()
	catalogNonGameItemTypes = map[string]bool{"wallpaper": true}

	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"wallpaper", true},
		{"WALLPAPER", true},
		{" Wallpaper ", true},
		{"Wall paper", true},
		{"GAME", false},
		{"", false},
	} {
		if got := isNonGameItem(tc.in); got != tc.want {
			t.Errorf("isNonGameItem(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestInstallNameComesFromReleaseInfo uses the field list measured from the operator's own
// account for Satisfactory's catalog item, not a convenient invention: there is no appName
// field at all, and the install name is expected inside releaseInfo. A fixture written
// with appName present would have passed against the old code and proved nothing, which is
// precisely how this bug survived four theories.
func TestInstallNameComesFromReleaseInfo(t *testing.T) {
	const item = "484f450430e34071b52833ac63e670d2"
	s := &libraryStub{
		auth: "Bearer test-token",
		// No launcher library rows: this is the entitlement-only case.
		pages: []map[string]any{{"records": []any{}}},
		entitlements: []map[string]any{
			{"entitlementName": item, "namespace": "crab", "catalogItemId": item,
				"entitlementType": "AUDIENCE"},
		},
		catalog: map[string]any{"crab": map[string]any{
			item: map[string]any{
				"id": item, "namespace": "crab", "title": "Satisfactory",
				"itemType": "DURABLE", "entitlementName": item,
				"developer": "Coffee Stain Studios", "keyImages": []any{},
				"releaseInfo": []any{
					map[string]any{"appName": "CrabEA", "platform": "Windows"},
				},
			},
		}},
		asset: map[string]any{"elements": []any{
			map[string]any{"buildVersion": "523335.628", "label": "Live-Windows"},
		}},
	}
	newLibraryStub(t, s)

	games, err := s.client().Library(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(games) != 1 || games[0].Title != "Satisfactory" {
		t.Fatalf("games = %+v, want Satisfactory", games)
	}

	info, err := s.client().LatestBuild(context.Background(), "crab/"+item, "windows")
	if err != nil {
		t.Fatalf("the install name should resolve from releaseInfo: %v", err)
	}
	if info.ID != "523335.628" {
		t.Fatalf("build = %+v", info)
	}
	var query string
	for _, c := range s.calls {
		if strings.Contains(c, "/assets/v2/platform/") {
			query = c
		}
	}
	if !strings.Contains(query, "/app/CrabEA/") {
		t.Errorf("assets query %q must carry the install name from releaseInfo", query)
	}
	if strings.Contains(query, "/app="+item) || strings.Contains(query, "/app/"+item) {
		t.Errorf("assets query %q still sends the entitlement id as the install name", query)
	}
}

// TestInstallNameRefusesWhenReleaseInfoIsNameless covers the state that produced the 403:
// releaseInfo missing must not invent a name, and the item id must never be placed in the
// app segment as a stand-in for one.
func TestInstallNameRefusesWhenReleaseInfoIsNameless(t *testing.T) {
	const item = "484f450430e34071b52833ac63e670d2"
	s := &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		catalog: map[string]any{"crab": map[string]any{
			item: map[string]any{"id": item, "title": "Satisfactory", "itemType": "DURABLE"},
		}},
		assetStat: http.StatusNotFound,
	}
	newLibraryStub(t, s)

	_, err := s.client().LatestBuild(context.Background(), "crab/"+item, "windows")
	if err == nil {
		t.Fatal("a nameless item must still fail, not guess")
	}
	msg := err.Error()
	if !strings.Contains(msg, "name unresolved for crab/"+item) {
		t.Errorf("error should name the product it could not name, got %q", msg)
	}
	for _, c := range s.calls {
		if strings.Contains(c, "/assets/v2/platform/") {
			t.Errorf("a nameless item still asked Epic with %q; the id must not be used as an app name", c)
		}
	}
}

// TestLibraryListsInstallableGamesFromTheAssetList is the model legendary actually uses:
// get_game_and_dlc_list builds its list from the launcher asset rows, titles them from the
// catalog, and never consults entitlements for the list at all. Measured on the operator's
// account, crab's two assets are two games — Satisfactory and Satisfactory Experimental —
// and the namespace's one AUDIENCE entitlement is neither, so it must not appear as a third
// row that no Epic response can make ingestable.
func TestLibraryListsInstallableGamesFromTheAssetList(t *testing.T) {
	const (
		entitlement = "484f450430e34071b52833ac63e670d2"
		assetItem   = "b915dfe8dcf74770841c82a4162dc954"
		testItem    = "ef4a63daa7d4420e91420a72050be89d"
	)
	s := &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		entitlements: []map[string]any{{
			"id": "2963ca792d8944bc9df15dc364078d65", "entitlementName": entitlement,
			"catalogItemId": entitlement, "namespace": "crab", "entitlementType": "AUDIENCE",
		}},
		assetsByPlatform: map[string]any{"Windows": []any{
			map[string]any{"appName": "CrabEA", "namespace": "crab", "catalogItemId": assetItem,
				"buildVersion": "523335.628", "labelName": "Live-Windows"},
			map[string]any{"appName": "CrabTest", "namespace": "crab", "catalogItemId": testItem,
				"buildVersion": "523335.628", "labelName": "Live-Windows"},
		}},
		catalog: map[string]any{"crab": map[string]any{
			// The measured row for the entitlement id: it resolves, and its title is the
			// internal offer name. Without this entry the row would be dropped as a
			// catalog miss and the test would pass without exercising the skip.
			entitlement: map[string]any{"title": "SatisfactoryEarlyAccessAudience",
				"itemType": "DURABLE"},
			assetItem: map[string]any{"id": assetItem, "title": "Satisfactory",
				"itemType": "DURABLE"},
			testItem: map[string]any{"productName": "Satisfactory Experimental",
				"itemType": "DURABLE"},
		}},
	}
	newLibraryStub(t, s)

	games, err := s.client().Library(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]string{}
	for _, g := range games {
		byID[g.ID] = g.Title
	}
	if len(games) != 2 {
		t.Fatalf("games = %+v, want the two installable titles and nothing else", games)
	}
	if byID["crab/"+assetItem] != "Satisfactory" {
		t.Errorf("games = %v, want crab/%s titled Satisfactory", byID, assetItem)
	}
	if byID["crab/"+testItem] != "Satisfactory Experimental" {
		t.Errorf("games = %v, want the experimental build listed as its own game", byID)
	}
	if _, ok := byID["crab/"+entitlement]; ok {
		t.Errorf("the AUDIENCE grant is listed as a third game: %v", byID)
	}
}

// TestLibraryPlatformsComeFromTheAssetLists pins the other half of legendary's rule, which
// filters its list by "platform in app_assets": a title is offered where it has a build and
// nowhere else. Before this, platforms came only from library records, which omit entitled
// games entirely — so an installable title either inherited another row's platforms or fell
// back to being offered all three.
func TestLibraryPlatformsComeFromTheAssetLists(t *testing.T) {
	s := &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		entitlements: []map[string]any{{
			"entitlementName": "e1", "catalogItemId": "e1", "namespace": "nsa",
		}},
		assetsByPlatform: map[string]any{
			"Windows": []any{
				map[string]any{"appName": "Both", "namespace": "nsa", "catalogItemId": "i-both"},
				map[string]any{"appName": "WinOnly", "namespace": "nsa", "catalogItemId": "i-win"},
			},
			"Mac": []any{
				map[string]any{"appName": "Both", "namespace": "nsa", "catalogItemId": "i-both"},
			},
		},
		catalog: map[string]any{"nsa": map[string]any{
			"i-both": map[string]any{"title": "Both Platforms", "itemType": "DURABLE"},
			"i-win":  map[string]any{"title": "Windows Only", "itemType": "DURABLE"},
		}},
	}
	newLibraryStub(t, s)

	games, err := s.client().Library(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"nsa/i-both": "macos,windows",
		"nsa/i-win":  "windows",
	}
	got := map[string]string{}
	for _, g := range games {
		got[g.ID] = strings.Join(g.Platforms, ",")
	}
	for id, platforms := range want {
		if got[id] != platforms {
			t.Errorf("%s platforms = %q, want %q (all games: %v)", id, got[id], platforms, got)
		}
	}
}

// TestLibraryExcludesDLCAndMods matches legendary's split, which files an item with a
// mainGameItem under its base game and drops anything categorised as mods. GameDepot has no
// DLC grouping to file them under, so both must simply not present as games: an add-on has
// no build of its own, and offering Ingest on one is how a task fails with no build.
func TestLibraryExcludesDLCAndMods(t *testing.T) {
	s := &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		entitlements: []map[string]any{{
			"entitlementName": "e1", "catalogItemId": "e1", "namespace": "nsa",
		}},
		assetsByPlatform: map[string]any{"Windows": []any{
			map[string]any{"appName": "Base", "namespace": "nsa", "catalogItemId": "i-base"},
			map[string]any{"appName": "Pack", "namespace": "nsa", "catalogItemId": "i-dlc"},
			map[string]any{"appName": "Mod", "namespace": "nsa", "catalogItemId": "i-mods"},
		}},
		catalog: map[string]any{"nsa": map[string]any{
			"i-base": map[string]any{"title": "Base Game", "itemType": "DURABLE"},
			"i-dlc": map[string]any{"title": "Base Game - Pack", "itemType": "DURABLE",
				"mainGameItem": map[string]any{"id": "i-base"}},
			"i-mods": map[string]any{"title": "Base Game - Mods", "itemType": "DURABLE",
				"categories": []any{
					map[string]any{"path": "mods", "name": "Mods"},
					map[string]any{"path": "games", "name": "Games"},
				}},
		}},
	}
	newLibraryStub(t, s)

	games, err := s.client().Library(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(games) != 1 || games[0].ID != "nsa/i-base" {
		t.Fatalf("games = %+v, want only the base game", games)
	}
	for _, g := range games {
		if g.Title == "Base Game - Pack" || g.Title == "Base Game - Mods" {
			t.Errorf("%q listed as a game; DLC and mods are not", g.Title)
		}
	}
}

// TestIngestOfAnAssetListedTitleNeedsNoResolution is the point of the whole change. The
// product id the page now offers came from the same list the build query is keyed on, so
// the triple is known without joining anything, and the entitlement id never enters the
// request.
func TestIngestOfAnAssetListedTitleNeedsNoResolution(t *testing.T) {
	const assetItem = "b915dfe8dcf74770841c82a4162dc954"
	s := &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		entitlements: []map[string]any{{
			"entitlementName": "484f450430e34071b52833ac63e670d2",
			"catalogItemId":   "484f450430e34071b52833ac63e670d2",
			"namespace":       "crab", "entitlementType": "AUDIENCE",
		}},
		assetsByPlatform: map[string]any{"Windows": []any{
			map[string]any{"appName": "CrabEA", "namespace": "crab", "catalogItemId": assetItem},
		}},
		catalog: map[string]any{"crab": map[string]any{
			assetItem: map[string]any{"title": "Satisfactory", "itemType": "DURABLE"},
		}},
		asset: map[string]any{"elements": []any{
			map[string]any{"buildVersion": "523335.628", "label": "Live-Windows"},
		}},
	}
	newLibraryStub(t, s)

	info, err := s.client().LatestBuild(context.Background(), "crab/"+assetItem, "windows")
	if err != nil {
		t.Fatalf("an asset-listed title must ingest directly: %v", err)
	}
	if info.ID != "523335.628" {
		t.Fatalf("info = %+v", info)
	}
	var asked string
	for _, c := range s.calls {
		if strings.Contains(c, "/assets/v2/platform/") {
			asked = c
		}
	}
	for _, want := range []string{"/namespace/crab/", "/catalogItem/" + assetItem, "/app/CrabEA/", "/label/Live"} {
		if !strings.Contains(asked, want) {
			t.Errorf("assets request %q missing %q", asked, want)
		}
	}
	if strings.Contains(asked, "484f4504") {
		t.Errorf("assets request %q still carries the entitlement id", asked)
	}
}

// TestAssetRowWithoutACatalogEntryStillLists is why the null-row drop had to learn about
// installable rows. The catalog is where a title comes from, and legendary warns and titles
// an app "Unknown" rather than losing it — a launcher asset row is Epic's own statement that
// this account can install this app, and a catalog miss says nothing about ownership. Under
// the entitlement path the same absence dropped the row outright.
func TestAssetRowWithoutACatalogEntryStillLists(t *testing.T) {
	s := &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		entitlements: []map[string]any{{
			"entitlementName": "e1", "catalogItemId": "e1", "namespace": "nsa",
		}},
		assetsByPlatform: map[string]any{"Windows": []any{
			map[string]any{"appName": "MysteryApp", "namespace": "nsa", "catalogItemId": "i-unknown"},
		}},
		// The namespace answers for a different item, so this row has no catalog entry.
		catalog: map[string]any{"nsa": map[string]any{
			"other": map[string]any{"title": "Other", "itemType": "DURABLE"},
		}},
	}
	newLibraryStub(t, s)

	games, err := s.client().Library(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(games) != 1 || games[0].ID != "nsa/i-unknown" {
		t.Fatalf("games = %+v, want the installable row listed despite the catalog miss", games)
	}
	// Named by its install name, which is the only thing Epic did supply.
	if games[0].Title != "MysteryApp" {
		t.Errorf("title = %q, want the install name as the fallback", games[0].Title)
	}
}

// TestOneBadItemDoesNotSinkItsNamespace is the rule the two regressions today both broke.
// Epic varies field shapes per item, so a single item this code cannot parse must cost
// that item alone. Decoding the whole response in one statement meant one unexpected
// value took every title in the namespace with it, and the log made it look like the
// catalog had no items at all.
func TestOneBadItemDoesNotSinkItsNamespace(t *testing.T) {
	s := &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		entitlements: []map[string]any{
			{"entitlementName": "GoodOne", "namespace": "nsb", "catalogItemId": "item-good",
				"entitlementType": "EXECUTABLE"},
			{"entitlementName": "OtherOne", "namespace": "nsb", "catalogItemId": "item-other",
				"entitlementType": "EXECUTABLE"},
			{"entitlementName": "BadOne", "namespace": "nsb", "catalogItemId": "item-bad",
				"entitlementType": "EXECUTABLE"},
		},
		catalog: map[string]any{"nsb": map[string]any{
			"item-good": map[string]any{"id": "item-good", "title": "Good Game",
				"itemType": "DURABLE", "appName": "GoodOne"},
			"item-other": map[string]any{"id": "item-other", "title": "Other Game",
				"itemType": "DURABLE", "appName": "OtherOne"},
			// appName as a number: this item cannot decode, and must be the only loss.
			"item-bad": map[string]any{"id": "item-bad", "title": "Bad Game",
				"itemType": "DURABLE", "appName": 12345},
		}},
	}
	newLibraryStub(t, s)

	games, err := s.client().Library(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	titles := map[string]bool{}
	for _, g := range games {
		titles[g.Title] = true
	}
	for _, want := range []string{"Good Game", "Other Game"} {
		if !titles[want] {
			t.Errorf("%q lost: an undecodable sibling took it down. games = %+v", want, games)
		}
	}
	// The bad item is still listed, under the name the entitlement carries rather than a
	// catalog title we could not read. Ownership is known; only the description failed.
	if len(games) != 3 {
		t.Fatalf("games = %+v, want all three entitlements present", games)
	}
	if titles["BadOne"] != true {
		t.Errorf("the undecodable item should be listed by its entitlement name, got %+v", games)
	}
	if titles["Bad Game"] {
		t.Error("an item that failed to decode cannot supply a catalog title")
	}
}

// TestLibraryAcceptsPlatformAsArrayOrString pins the provider shape that broke the page.
// Epic sends `platform` as an array on real records; a plain string field rejected the
// whole response, so the operator saw an error instead of a library. Both forms must work,
// because the account's own records mix them.
func TestLibraryAcceptsPlatformAsArrayOrString(t *testing.T) {
	s := &libraryStub{
		auth: "Bearer test-token",
		pages: []map[string]any{
			{"records": []any{
				map[string]any{"namespace": "ns1", "catalogItemId": "i1", "appName": "appA",
					"sandboxName": "Array Platforms", "platform": []string{"Windows", "Mac"}},
				map[string]any{"namespace": "ns2", "catalogItemId": "i2", "appName": "appB",
					"sandboxName": "String Platform", "platform": "Linux"},
			}, "responseMetadata": map[string]any{"nextCursor": ""}},
		},
	}
	newLibraryStub(t, s)

	games, err := s.client().Library(context.Background())
	if err != nil {
		t.Fatalf("a platform array must decode: %v", err)
	}
	if len(games) != 2 {
		t.Fatalf("games = %+v, want both records", games)
	}
	platforms := map[string]string{}
	for _, g := range games {
		platforms[g.ID] = strings.Join(g.Platforms, ",")
	}
	// One record carrying two platforms must yield both, canonical and sorted, exactly as
	// two records carrying one each did before.
	if got := platforms["ns1/i1"]; got != "macos,windows" {
		t.Errorf("array record platforms = %q, want macos,windows", got)
	}
	if got := platforms["ns2/i2"]; got != "linux" {
		t.Errorf("string record platforms = %q, want linux", got)
	}
}

// TestLibraryDecodeFailureNamesTheField keeps the diagnostic honest for the next mismatch.
// A number is neither form the field accepts, so it must still fail loudly, name what it
// expected, list the top-level keys, and never repeat the body: this endpoint sits behind
// a session and the same file exchanges access and refresh tokens.
func TestLibraryDecodeFailureNamesTheField(t *testing.T) {
	s := &libraryStub{
		auth: "Bearer test-token",
		pages: []map[string]any{
			{
				"records": []any{
					map[string]any{"namespace": "ns1", "catalogItemId": "i1", "platform": 12},
				},
				"responseMetadata": map[string]any{"nextCursor": ""},
				"secret":           "super-secret-session-value",
			},
		},
	}
	newLibraryStub(t, s)

	_, err := s.client().Library(context.Background())
	if err == nil {
		t.Fatal("a numeric platform must not decode silently")
	}
	msg := err.Error()
	for _, want := range []string{"library returned an unexpected response", "string or an array of strings", "JSON", "keys: records"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not mention %q", msg, want)
		}
	}
	if strings.Contains(msg, "super-secret-session-value") {
		t.Errorf("the error repeated the response body: %q", msg)
	}
}

// TestArrayPlatformInReleaseInfoDoesNotSinkTheNamespace guards the regression this file's
// own author introduced: reading releaseInfo with platform declared as a string made two
// whole namespaces fail to decode on a live account, because Epic sends that field as an
// array on some items. The same shape difference already broke LibraryRecord.platform.
//
// A namespace whose answer cannot be parsed loses every title in it, so the correct
// behaviour is to ignore a field this project does not read rather than declare it.
func TestArrayPlatformInReleaseInfoDoesNotSinkTheNamespace(t *testing.T) {
	s := &libraryStub{
		auth:  "Bearer test-token",
		pages: []map[string]any{{"records": []any{}}},
		entitlements: []map[string]any{
			{"entitlementName": "ArrayedItem", "namespace": "nsa", "catalogItemId": "item-array",
				"entitlementType": "EXECUTABLE"},
			{"entitlementName": "StringedItem", "namespace": "nsa", "catalogItemId": "item-string",
				"entitlementType": "EXECUTABLE"},
		},
		catalog: map[string]any{"nsa": map[string]any{
			// platform as an array, the shape that broke the decode.
			"item-array": map[string]any{
				"id": "item-array", "title": "Arrayed Game", "itemType": "DURABLE",
				"releaseInfo": []any{
					map[string]any{"appName": "ArrayedItem", "platform": []string{"Windows", "Mac"}},
				},
			},
			// platform as a string, the other shape.
			"item-string": map[string]any{
				"id": "item-string", "title": "Stringed Game", "itemType": "DURABLE",
				"releaseInfo": []any{
					map[string]any{"appName": "StringedItem", "platform": "Windows"},
				},
			},
		}},
	}
	newLibraryStub(t, s)

	games, err := s.client().Library(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	titles := map[string]bool{}
	for _, g := range games {
		titles[g.Title] = true
	}
	// Both must survive in one namespace. Losing the second because the first has an
	// unusual field shape is the bug.
	for _, want := range []string{"Arrayed Game", "Stringed Game"} {
		if !titles[want] {
			t.Errorf("%q missing from %+v", want, games)
		}
	}

	// And the array-shaped item still yields its install name.
	name, source := s.client().resolveAppName(context.Background(), "windows", "nsa", "item-array")
	if name != "ArrayedItem" {
		t.Errorf("resolveAppName = %q (%s), want ArrayedItem from releaseInfo", name, source)
	}
}

func TestDescribeReleasesCoversTheShapesSeen(t *testing.T) {
	cases := []struct {
		name string
		json string
		want string
	}{
		{"empty array", `[]`, "empty array"},
		{"object not array", `{"appName":"X"}`, "not an array (JSON)"},
		{"named entries", `[{"appName":"X","platform":"Windows"}]`,
			"array of 1, entry fields appName,platform"},
		{"array platform", `[{"appName":"X","platform":["Windows"]}]`,
			"array of 1, entry fields appName,platform"},
		{"no appName", `[{"platform":"Windows"}]`, "array of 1, entry fields platform"},
	}
	for _, tc := range cases {
		got := describeReleases(json.RawMessage(tc.json))
		if got != tc.want {
			t.Errorf("describeReleases(%s) = %q, want %q", tc.name, got, tc.want)
		}
	}
}
