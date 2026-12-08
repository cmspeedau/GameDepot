// Package epic is the Epic Games Store adapter: sign-in, entitled-library listing,
// build resolution and binary install-manifest decoding.
//
// Like the GOG adapter this is a Go reimplementation of behaviour this project worked
// out live in its archived predecessor (ADR-0009). The parts worth knowing are recorded
// where they are used: the launcher client pair, the fact that entitlements carry no
// display names, the redirect-page JSON that users paste instead of a code, and Epic's
// error body shape with its approval link.
//
// Acquisition resolves a build through the launcher content service, downloads its
// proprietary binary install manifest, decodes it, and stages the install tree from the
// chunk extents the manifest declares. The binary layout is reverse engineered rather
// than officially specified - Epic publishes no format document - so the decoder fails
// loudly through its sentinels instead of guessing; see ParseEpicBinaryManifest.
package epic

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cmspeedau/gamedepot/internal/store"
)

const (
	// The launcher client, live-verified: identical to the pair Legendary's EPCAPI
	// authenticates with. An older public pair now answers "invalid client credentials"
	// to the same probe, so this is not a value to "modernise" without re-checking.
	clientID     = "34a02cf8f4414e29b15921876da36f9a"
	clientSecret = "daafbccc737745039dffe53d94fc76cf"

	defaultUserAgent = "GameDepot/1.0 (+https://github.com/cmspeedau/GameDepot)"

	// epicBuildLabel is the release channel the documented assets path requires. Live is
	// the published build; the launcher's own asset list is queried with it too, so the
	// two agree on what "the build" means.
	epicBuildLabel = "Live"
)

// Endpoints. Launcher hosts move; these are the ones live as of Nov 2026, overridable
// in Config for tests.
type Config struct {
	OAuthURL   string // account-public-service: token exchange and refresh
	LibraryURL string // library-service: the product records with titles
	// EntitlementsURL is the account's owned-products list, which is what Heroic and
	// legendary read. It is a different set from LibraryURL: measured on a real account,
	// the launcher library omitted Satisfactory (namespace crab, app CrabEA) while the
	// entitlements carried it, and the two id spaces differ for the same game.
	EntitlementsURL string // entitlement-service: owned products, keyed by accountId
	CatalogURL      string // catalog-service: names, in bulk per namespace
	AssetsURL       string // launcher-public-service: build manifest location + chunk bases
	// AssetsBaseURL is the same service one level up. It answers the owned-asset list,
	// which is the only endpoint that returns appName, namespace and catalogItemId
	// together, and so the only direct route from an entitlement to an install name.
	AssetsBaseURL string
	HTTPClient    *http.Client
	Timeout       time.Duration
}

func DefaultConfig() Config {
	return Config{
		OAuthURL:   "https://account-public-service-prod03.ol.epicgames.com/account/api/oauth/token",
		LibraryURL: "https://library-service.live.use1a.on.epicgames.com/library/api/public/items",
		// The host the live-verified predecessor used; legendary and Heroic read the
		// same endpoint. The path is /{accountId}/entitlements.
		EntitlementsURL: "https://entitlement-public-service-prod08.ol.epicgames.com/entitlement/api/account",
		CatalogURL:      "https://catalog-public-service-prod06.ol.epicgames.com/catalog/api/shared/namespace",
		AssetsBaseURL:   "https://launcher-public-service-prod06.ol.epicgames.com/launcher/api/public/assets",
		AssetsURL:       "https://launcher-public-service-prod06.ol.epicgames.com/launcher/api/public/assets/v2/platform",
		Timeout:         30 * time.Second,
	}
}

// Tokens is one Epic session.
type Tokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	AccountID    string `json:"account_id"`
	TokenType    string `json:"token_type"`
}

type Client struct {
	cfg    Config
	tokens Tokens
}

func NewClient(cfg Config, tokens Tokens) *Client {
	if cfg.OAuthURL == "" || cfg.LibraryURL == "" || cfg.CatalogURL == "" || cfg.AssetsURL == "" {
		d := DefaultConfig()
		if cfg.OAuthURL == "" {
			cfg.OAuthURL = d.OAuthURL
		}
		if cfg.LibraryURL == "" {
			cfg.LibraryURL = d.LibraryURL
		}
		if cfg.CatalogURL == "" {
			cfg.CatalogURL = d.CatalogURL
		}
		if cfg.AssetsURL == "" {
			cfg.AssetsURL = d.AssetsURL
		}
		// Deliberately not part of the guard above: a config that names the four
		// original hosts but not this one keeps owned-asset resolution switched off,
		// which is how the tests that stub only some endpoints stay on the path they
		// always exercised.
		if cfg.AssetsBaseURL == "" {
			cfg.AssetsBaseURL = d.AssetsBaseURL
		}
	}
	if cfg.HTTPClient == nil {
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		cfg.HTTPClient = &http.Client{Timeout: timeout}
	}
	return &Client{cfg: cfg, tokens: tokens}
}

// Name satisfies store.Provider.
func (c *Client) Name() string { return "epic" }

// AuthorizeURL is the Epic sign-in link. Epic has no registered redirect for a
// self-hosted callback under this client, so the flow ends on Epic's own redirect API
// page, which shows the code (as JSON) for the admin to copy.
func AuthorizeURL() string {
	target := "https://www.epicgames.com/id/api/redirect?clientId=" + clientID + "&responseType=code"
	return "https://www.epicgames.com/id/login?redirectUrl=" + url.QueryEscape(target)
}

// ExtractAuthCode accepts the bare code, the redirect page's URL, or the whole JSON body
// the browser shows at /id/api/redirect, which is what people actually select and copy.
// A JSON body carrying an error rather than a code is reported with its correlation id
// instead of being sent to Epic as a code.
func ExtractAuthCode(input string) (string, error) {
	trimmed := strings.TrimSpace(input)
	if strings.HasPrefix(trimmed, "{") {
		var body struct {
			Code          string `json:"code"`
			Error         string `json:"error"`
			CorrelationID string `json:"correlationId"`
		}
		if err := json.Unmarshal([]byte(trimmed), &body); err == nil {
			if body.Code != "" {
				return body.Code, nil
			}
			if body.Error != "" || body.CorrelationID != "" {
				return "", store.Configf("Epic's sign-in page reported %s instead of a code (correlationId %s); open the sign-in page again and copy the code value",
					firstNonEmpty(body.Error, "an error"), firstNonEmpty(body.CorrelationID, "unknown"))
			}
		}
	}
	if strings.Contains(trimmed, "code=") {
		if u, err := url.Parse(trimmed); err == nil {
			if code := u.Query().Get("code"); code != "" {
				return code, nil
			}
		}
	}
	if trimmed == "" {
		return "", store.Configf(`paste the code value from the Epic sign-in page (the whole page also works)`)
	}
	return trimmed, nil
}

// epicError renders Epic's error body. Epic answers failures with
// {errorCode, errorMessage} and, when a human step is required, a correctiveAction plus
// a continuationUrl; dropping those turns every refusal into a guess.
func epicError(status int, body []byte) error {
	var parsed struct {
		ErrorCode        string `json:"errorCode"`
		ErrorMessage     string `json:"errorMessage"`
		CorrectiveAction string `json:"correctiveAction"`
		ContinuationURL  string `json:"continuationUrl"`
	}
	detail := ""
	if json.Unmarshal(body, &parsed) == nil {
		parts := make([]string, 0, 2)
		for _, s := range []string{parsed.ErrorCode, parsed.ErrorMessage} {
			if s != "" {
				parts = append(parts, s)
			}
		}
		detail = strings.Join(parts, ": ")
		if parsed.CorrectiveAction != "" && parsed.ContinuationURL != "" {
			detail = fmt.Sprintf("%s (%s) - open %s to approve, then retry",
				firstNonEmpty(detail, "corrective action required"), parsed.CorrectiveAction, parsed.ContinuationURL)
		}
	}
	if detail == "" {
		detail = firstLine(body, 140)
	}
	if len(detail) > 300 {
		detail = detail[:300]
	}
	return fmt.Errorf("epic: request failed (%d): %s", status, detail)
}

func firstLine(body []byte, max int) string {
	s := strings.TrimSpace(string(body))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > max {
		s = s[:max]
	}
	return s
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (c *Client) postToken(ctx context.Context, form url.Values, label string) (Tokens, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.OAuthURL,
		strings.NewReader(form.Encode()))
	if err != nil {
		return Tokens{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Basic "+basicAuth(clientID, clientSecret))
	req.Header.Set("User-Agent", defaultUserAgent)
	resp, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		return Tokens{}, fmt.Errorf("epic: could not reach %s: %w", label, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Tokens{}, fmt.Errorf("epic: %s response unreadable", label)
	}
	if resp.StatusCode != http.StatusOK {
		return Tokens{}, epicError(resp.StatusCode, body)
	}
	var tokens Tokens
	if err := json.Unmarshal(body, &tokens); err != nil {
		// The body is never quoted: it holds access and refresh tokens whenever Epic
		// answered at all, and this error reaches both the server log and the dashboard.
		return Tokens{}, fmt.Errorf("epic: token response was not readable: %w (%d bytes, %s)",
			err, len(body), store.ResponseShape(body))
	}
	if tokens.AccessToken == "" {
		return Tokens{}, errors.New("epic: token response carried no access token")
	}
	return tokens, nil
}

func basicAuth(user, pass string) string {
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
}

// ExchangeCode trades a pasted sign-in code for a session. Codes are single use.
func ExchangeCode(ctx context.Context, cfg Config, input string) (Tokens, error) {
	code, err := ExtractAuthCode(input)
	if err != nil {
		return Tokens{}, err
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("token_type", "eg1")
	return NewClient(cfg, Tokens{}).postToken(ctx, form,
		"Epic code exchange (the code is single-use - sign in again for a fresh one)")
}

// Refresh renews a session. Epic rotates the refresh token, so the whole pair replaces
// the stored one.
func (c *Client) Refresh(ctx context.Context) (Tokens, error) {
	if c.tokens.RefreshToken == "" {
		return Tokens{}, store.Configf("an Epic refresh token is required")
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", c.tokens.RefreshToken)
	form.Set("token_type", "eg1")
	return c.postToken(ctx, form, "Epic token refresh")
}

// --- library ---

// Entitlement is one row from Epic's entitlement service.
//
// displayName is null for every row on a real account, live-verified, so this endpoint
// answers what is owned and says nothing about names; the catalog service supplies those.
// Note the id space: catalogItemId here is the *entitlement* id, which is what the catalog
// indexes, and it is a different value from the launcher item id a library record carries
// for the same game.
type Entitlement struct {
	ID              string `json:"id"`
	EntitlementName string `json:"entitlementName"`
	Namespace       string `json:"namespace"`
	CatalogItemID   string `json:"catalogItemId"`
	DisplayName     string `json:"displayName"`
	EntitlementType string `json:"entitlementType"`
}

// LibraryRecord is one product record from Epic's library service.
type LibraryRecord struct {
	Namespace     string     `json:"namespace"`
	CatalogItemID string     `json:"catalogItemId"`
	AppName       string     `json:"appName"`
	SandboxName   string     `json:"sandboxName"`
	Platforms     stringList `json:"platform"`
	RecordType    string     `json:"recordType"`
	SandboxType   string     `json:"sandboxType"`
}

// stringList accepts a JSON field that arrives either as one string or as an array of
// them. Epic does both depending on the record: the library's platform field came back as
// an array on a real account and broke the whole page, because a plain string field
// rejects it and every record on that page is lost with it.
//
// A single value is normalised to a one-element list rather than kept as a special case,
// so consumers have one shape to iterate.
type stringList []string

func (s *stringList) UnmarshalJSON(data []byte) error {
	var one string
	if err := json.Unmarshal(data, &one); err == nil {
		*s = stringList{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(data, &many); err != nil {
		return fmt.Errorf("epic: expected a string or an array of strings, got %s",
			store.ResponseShape(data))
	}
	*s = many
	return nil
}

// Item is a listable product: named, deduplicated, carrying what acquisition needs.
type Item struct {
	Namespace     string `json:"namespace"`
	CatalogItemID string `json:"catalogItemId"`
	Title         string `json:"title"`
	AppName       string `json:"appName"`
	SandboxName   string `json:"sandboxName,omitempty"`
	Platforms     []string
}

// entitlementPages bounds the ownership walk. Epic pages at 1000 and a decade of free
// giveaways stays far below this, but a misread page size must not loop forever.
const entitlementPages = 10

// entitlements lists what the account owns. It is skipped entirely when no entitlements
// endpoint is configured, which is how the tests that only stub the library keep working.
func (c *Client) entitlements(ctx context.Context) ([]Entitlement, error) {
	if c.cfg.EntitlementsURL == "" {
		return nil, nil
	}
	if strings.TrimSpace(c.tokens.AccountID) == "" {
		// Epic scopes entitlements to an account id, and it is not derivable from the
		// bearer token. A connection made before the id was captured simply gets the
		// launcher library, which is what it gets today.
		slog.WarnContext(ctx, "epic: no account id on the connection, entitlements skipped")
		return nil, nil
	}
	var out []Entitlement
	for page := 0; page < entitlementPages; page++ {
		start := page * 1000
		endpoint := fmt.Sprintf("%s/%s/entitlements?start=%d&count=1000",
			c.cfg.EntitlementsURL, url.PathEscape(c.tokens.AccountID), start)
		body, err := c.authorizedGet(ctx, endpoint, "Epic entitlements request failed")
		if err != nil {
			return nil, err
		}
		var rows []Entitlement
		if err := json.Unmarshal(body, &rows); err != nil {
			return nil, fmt.Errorf("epic: entitlements response was not readable: %w (%d bytes, %s)",
				err, len(body), store.ResponseShape(body))
		}
		out = append(out, rows...)
		if len(rows) < 1000 {
			break
		}
	}
	return out, nil
}

// catalogNonGameItemTypes are catalog item types that are certainly not a playable
// product.
//
// It is a deny-list, and it starts empty on purpose. The first version required
// itemType == "GAME"; on a real account all 113 entitled candidates came back with some
// other value, so an allow-list built on a guessed enum value hid every game instead of
// filtering anything out. The vocabulary Epic actually sends is now logged, and only
// observed non-product values belong here.
//
// The cost of an empty deny-list is a list that may include DLC, wallpapers and engine
// content. That is the honest direction to be wrong in: showing too much is visible and
// one line fixes it, while hiding a game an operator owns looks like an empty library.
var catalogNonGameItemTypes = map[string]bool{}

// isNonGameItem reports whether a catalog item type is explicitly excluded. Comparison is
// case- and space-insensitive, because exact-matching a provider enum is what caused the
// detour this replaces.
func isNonGameItem(itemType string) bool {
	key := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(itemType), " ", ""))
	return catalogNonGameItemTypes[key]
}

// epicProductIDPattern matches the <namespace>/<catalogItemId> pair acquisition needs.
var epicProductIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)

// ValidProductID guards a product id before it reaches a request query. Epic ids are
// opaque hex hashes, but the check stays shape-based so a differently shaped id is not
// rejected without evidence; it only rules out empty parts, extra separators and
// traversal.
func ValidProductID(value string) bool {
	v := strings.TrimSpace(value)
	return !strings.Contains(v, "..") && epicProductIDPattern.MatchString(v)
}

// canonicalPlatform maps Epic's platform label onto this project's key. Unknown labels
// are dropped rather than shown as the raw provider spelling.
func canonicalPlatform(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "windows":
		return "windows"
	case "mac", "macos", "osx":
		return "macos"
	case "linux":
		return "linux"
	default:
		return ""
	}
}

// platformsFor collects the platforms an account's library records cover per product,
// deduplicated and sorted. The library page uses them to offer only choices the account
// actually owns.
func platformsFor(records []LibraryRecord) map[string][]string {
	seen := map[string]map[string]bool{}
	out := map[string][]string{}
	for _, r := range records {
		key := r.Namespace + "/" + r.CatalogItemID
		for _, raw := range r.Platforms {
			p := canonicalPlatform(raw)
			if p == "" {
				continue
			}
			if seen[key] == nil {
				seen[key] = map[string]bool{}
			}
			if seen[key][p] {
				continue
			}
			seen[key][p] = true
			out[key] = append(out[key], p)
		}
	}
	for key := range out {
		sort.Strings(out[key])
	}
	return out
}

// isRuntime reports whether a record is Epic's own machinery rather than a game: the
// launcher, the UE_* engine builds, and anything in the `ue` namespace. Live-verified,
// the ue namespace holds engine builds plus dozens of hash-named freebie grants, and
// showing that wall of hex as a library is exactly what the page must not do.
func isRuntime(appName, namespace string) bool {
	return appName == "EpicGamesLauncher" || strings.HasPrefix(appName, "UE_") || namespace == "ue"
}

// fabListing matches Epic's raw Fab marketplace placeholder sandbox names
// ("fab-listing-live"), which are engine assets, not games.
var fabListing = regexp.MustCompile(`(?i)^fab-`)

func listable(items []LibraryRecord) []LibraryRecord {
	seen := map[string]bool{}
	out := make([]LibraryRecord, 0, len(items))
	for _, item := range items {
		if isRuntime(item.AppName, item.Namespace) {
			continue
		}
		if fabListing.MatchString(strings.TrimSpace(item.SandboxName)) {
			continue
		}
		key := item.Namespace + "/" + item.CatalogItemID
		if seen[key] {
			continue // one row per product, however many platform records Epic carries
		}
		seen[key] = true
		out = append(out, item)
	}
	return out
}

// Library returns the account's games.
//
// The launcher library is the spine because it carries the install appName and
// sandboxName, but it is not the whole account: entitlements answer what is owned and say
// nothing about names (live-verified: displayName is null for every row, purchased titles
// included), and on the operator's account the launcher omitted Satisfactory entirely.
// So the list is the union, and names come from the catalog service where it answers, with
// the record's own name as the free second source.
func (c *Client) Library(ctx context.Context) ([]store.Game, error) {
	records, err := c.libraryRecords(ctx)
	if err != nil {
		return nil, err
	}
	keep := listable(records)
	names, nameErr := c.catalogNames(ctx, keep)
	if nameErr != nil {
		// Names are a nicety; the products are the answer. A catalog outage must not
		// empty the library, so fall back to the record's own sandbox name.
		names = map[string]catalogName{}
	}
	games := make([]store.Game, 0, len(keep))
	platforms := platformsFor(records)
	for _, r := range keep {
		title := firstNonEmpty(names[r.CatalogItemID].Title, strings.TrimSpace(r.SandboxName),
			r.AppName, r.CatalogItemID)
		games = append(games, store.Game{
			ID:        r.Namespace + "/" + r.CatalogItemID,
			Title:     title,
			Platforms: platforms[r.Namespace+"/"+r.CatalogItemID],
		})
	}

	// The launcher library is not the whole account. Measured on a real account it did
	// not mention Satisfactory (namespace crab, install name CrabEA) while the
	// entitlement service listed it, and Heroic builds its 122-game list from
	// entitlements. Adding the entitled products the launcher omitted is what makes this
	// page complete. Their names resolve where the launcher rows' do not: the catalog
	// indexes the entitlement id, not the launcher item id.
	ents, err := c.entitlements(ctx)
	// Every stage of this decision now reports itself. Each theory about the missing
	// title tonight was argued from partial evidence and three of them were wrong; these
	// counts say which stage dropped it, in one line, without naming anything.
	var entitled, candidates, added, droppedNull, droppedNotGame, droppedDuplicate, catalogHits int
	var droppedDLC, droppedMods int
	var assetRows, coveredNamespaces int
	var candidatesList []LibraryRecord
	assetPlatforms := map[string][]string{}
	// itemTypes counts the catalog's item type values, so the enum is learned from the
	// provider instead of assumed. Keys are provider vocabulary, not account data.
	itemTypes := map[string]int{}
	if err != nil {
		// Worth a line rather than silence: the result is a shorter list than the
		// account actually has, and nothing on the page would say so.
		slog.WarnContext(ctx, "epic: entitlements unavailable, the library may be short", "err", err)
	} else if len(ents) > 0 {
		entitled = len(ents)
		// Which namespaces the account owns is the whole use an entitlement row has: it
		// carries no install name, no title, and nothing Epic sends links its item id to
		// the launcher's. The asset list does both jobs, so it is the game list.
		entitledNS := make(map[string]bool, len(ents))
		for _, e := range ents {
			if e.Namespace != "" && !isRuntime(e.EntitlementName, e.Namespace) {
				entitledNS[e.Namespace] = true
			}
		}
		rows, listPlatforms := installableGames(c.installableAssets(ctx), entitledNS)
		assetRows, assetPlatforms = len(rows), listPlatforms
		candidatesList = make([]LibraryRecord, 0, len(rows)+len(ents))
		seen := make(map[string]bool, len(games)*2)
		for _, g := range games {
			seen[g.ID] = true
		}
		for _, r := range keep {
			if r.AppName != "" {
				seen[r.Namespace+"|"+r.AppName] = true
			}
		}
		covered := make(map[string]bool, len(rows))
		assetName := make(map[string]string, len(rows))
		for _, r := range rows {
			covered[r.Namespace] = true
			assetName[r.Namespace+"/"+r.CatalogItemID] = r.AppName
			candidatesList = append(candidatesList, r)
		}
		coveredNamespaces = len(covered)
		for _, e := range ents {
			// The entitlement's own type is not the test. Satisfactory is granted as
			// AUDIENCE, and reward rows of that type number in the dozens on a real
			// account, so filtering on entitlementType drops games while keeping grants.
			// The catalog item's itemType is what says "this is a playable product".
			if isRuntime(e.EntitlementName, e.Namespace) || e.Namespace == "" || e.CatalogItemID == "" {
				continue
			}
			// A namespace the asset list covers is already accounted for. Its entitlements
			// are grants for those same installs — crab's one AUDIENCE row is Satisfactory
			// — or add-ons with no build of their own, and listing the grant as well puts
			// the game on the page twice with one of the two rows impossible to ingest.
			if covered[e.Namespace] {
				continue
			}
			if seen[e.Namespace+"/"+e.CatalogItemID] {
				continue
			}
			candidates++
			candidatesList = append(candidatesList, LibraryRecord{
				Namespace: e.Namespace, CatalogItemID: e.CatalogItemID,
				AppName: e.EntitlementName, SandboxName: e.DisplayName,
			})
		}
		if len(candidatesList) > 0 {
			// One bulk call per namespace, for both sources: it is the display title for
			// an asset row and the only name an entitlement-only row can ever get.
			info, _ := c.catalogNames(ctx, candidatesList)
			catalogHits = len(info)
			for _, cand := range candidatesList {
				item := info[cand.CatalogItemID]
				// An asset row is already an installable product — Epic's own list pairs it
				// with an install name, an item id and a build. A catalog miss must not
				// remove it, which is what this path did to entitled rows it could not
				// name. Only a row that is neither named here nor installable is Epic's
				// null entry.
				installable := assetName[cand.Namespace+"/"+cand.CatalogItemID] != ""
				if item.Title == "" && item.AppName == "" && !item.Undecodable && !installable {
					// A keyed entry with nothing in it is Epic's null row, not a product.
					// An undecodable entry is different: the entitlement proves ownership,
					// so it is listed under the name the entitlement carries.
					droppedNull++
					continue
				}
				// Record the vocabulary before deciding anything with it. Epic's item
				// types were guessed wrong once already, and the counts are the only
				// way to stop guessing.
				shown := item.ItemType
				if shown == "" {
					shown = "(absent)"
				}
				itemTypes[shown]++
				// Only an explicitly excluded type is dropped. Everything else is kept,
				// because an allow-list built on an unobserved enum value is what hid
				// all 113 entitled candidates on the first attempt.
				if isNonGameItem(item.ItemType) {
					droppedNotGame++
					continue
				}
				// DLC and mod content are not games. legendary files the first under its
				// base game and drops the second outright; this page has no grouping to
				// put DLC in, so listing it as a title would only offer an ingest of an
				// add-on with no build of its own. mainGameItem is the marker, not
				// itemType — that vocabulary is DURABLE and CONSUMABLE and says nothing
				// about being a game.
				if item.MainGameID != "" {
					droppedDLC++
					continue
				}
				if item.IsMods {
					droppedMods++
					continue
				}
				// The install name is the identity the launcher record, the asset row and
				// the catalog all agree on, so it is what stops one game listing twice.
				// An entitlement row carries no install name — its entitlementName is a
				// bare hash equal to its item id — so the catalog's is the only one it has.
				installName := firstNonEmpty(item.AppName, assetName[cand.Namespace+"/"+cand.CatalogItemID])
				if installName != "" && seen[cand.Namespace+"|"+installName] {
					droppedDuplicate++
					continue
				}
				seen[cand.Namespace+"|"+installName] = true
				seen[cand.Namespace+"/"+cand.CatalogItemID] = true
				added++
				game := store.Game{
					ID: cand.Namespace + "/" + cand.CatalogItemID,
					// The entitlement's own name is the last thing standing between an
					// undecodable catalog row and a bare hex id on the page: ownership is
					// known even when the description failed. It is never used as the
					// install name above, because it is a hash, not a name.
					Title: firstNonEmpty(item.Title, strings.TrimSpace(cand.SandboxName),
						installName, cand.AppName, cand.CatalogItemID),
				}
				// Which platforms a title can be installed on is answered by the asset
				// lists themselves, exactly as legendary filters its list by
				// "platform in app_assets". A row from any other source keeps the platforms
				// its library records reported, and a row with none offers all three.
				if ps, ok := assetPlatforms[game.ID]; ok {
					game.Platforms = ps
				} else if ps, ok := platforms[game.ID]; ok {
					game.Platforms = ps
				}
				games = append(games, game)
			}
		}
	}

	// Counts only. These say which stage dropped a title without naming anything, which
	// is the difference between one more theory and an answer. item_types is the one
	// non-count field and is still safe: it is Epic's own enum vocabulary, not account
	// data, and it is what turns the next filter from a guess into a fact.
	types := make([]string, 0, len(itemTypes))
	for value, n := range itemTypes {
		types = append(types, fmt.Sprintf("%s=%d", value, n))
	}
	sort.Strings(types)
	slog.InfoContext(ctx, "epic library assembled",
		"launcher_records", len(records),
		"launcher_listed", len(keep),
		"asset_rows", assetRows,
		"covered_namespaces", coveredNamespaces,
		"entitlements", entitled,
		"candidates", candidates,
		"catalog_resolved", catalogHits,
		"added", added,
		"dropped_null", droppedNull,
		"dropped_dlc", droppedDLC,
		"dropped_mods", droppedMods,
		"dropped_not_game", droppedNotGame,
		"dropped_duplicate", droppedDuplicate,
		"item_types", strings.Join(types, " "),
		"listed", len(games))

	return games, nil
}

func (c *Client) libraryRecords(ctx context.Context) ([]LibraryRecord, error) {
	var out []LibraryRecord
	cursor := ""
	// Generous page cap: Epic's cursors run ~450 records each and even decade-old
	// accounts sit far below 25 pages, but a looping cursor must not hang the request.
	for page := 0; page < 25; page++ {
		endpoint := c.cfg.LibraryURL
		if cursor != "" {
			endpoint += "?cursor=" + url.QueryEscape(cursor)
		}
		body, err := c.authorizedGet(ctx, endpoint, "Epic library request failed")
		if err != nil {
			return nil, err
		}
		var parsed struct {
			Records          []LibraryRecord `json:"records"`
			ResponseMetadata struct {
				NextCursor string `json:"nextCursor"`
			} `json:"responseMetadata"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			// Key names only, never values: this response is preceded by a token
			// exchange and the same rule that keeps a GOG signed URL out of the log
			// keeps an Epic session out of it. Naming the field that broke and the
			// top-level keys is what distinguishes a wrong type from a wrong endpoint.
			return nil, fmt.Errorf("epic: library returned an unexpected response: %w (%d bytes, %s, keys: %s)",
				err, len(body), store.ResponseShape(body), jsonKeys(body))
		}
		out = append(out, parsed.Records...)
		cursor = parsed.ResponseMetadata.NextCursor
		if cursor == "" {
			break
		}
	}
	return out, nil
}

// jsonKeys lists the top-level keys of a JSON object, sorted, names only. A provider
// response is never echoed into an error: the bodies that fail to decode are the ones
// carrying credentials, and this one sits behind a token exchange.
func jsonKeys(body []byte) string {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return "not a JSON object"
	}
	if len(m) == 0 {
		return "none"
	}
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

type catalogName struct {
	Title   string
	AppName string
	// ItemType is what separates a playable product from engine content, a wallpaper or a
	// reward token. Epic's entitlementType describes the grant, not the item, so this is
	// the only field that tells us whether an entitlement is a game.
	ItemType string
	// Undecodable marks an item Epic returned that this code could not parse. It is kept
	// so the caller can distinguish "the provider says nothing" from "the provider said
	// something we cannot read": the second is still an owned product.
	Undecodable bool
	// MainGameID is set when the item is downloadable content for another product. Epic
	// marks that with a mainGameItem on the catalog row and nothing else — legendary's
	// is_dlc is exactly `'mainGameItem' in metadata` — so DLC is listed under its base
	// game rather than as a game.
	MainGameID string
	// IsMods marks an item Epic's own categories list as mod content, which legendary
	// excludes from the game list outright.
	IsMods bool
}

// catalogWorkers bounds how many namespaces are looked up at once. An account with 96
// namespaces was fetched one after another, which put the library page past 40 seconds
// and had requests cancelled mid-flight, so the operator saw a half-resolved list. This
// is a ceiling, not a flood: the predecessor staggers the same calls for the same reason.
const catalogWorkers = 8

// catalogNames resolves titles and install names with one bulk call per namespace, run
// concurrently. A namespace that fails does not cancel the others: the result is a
// partial map plus the first error, and callers use the map either way.
func (c *Client) catalogNames(ctx context.Context, items []LibraryRecord) (map[string]catalogName, error) {
	byNamespace := map[string][]string{}
	for _, item := range items {
		byNamespace[item.Namespace] = append(byNamespace[item.Namespace], item.CatalogItemID)
	}
	var (
		mu       sync.Mutex
		out      = map[string]catalogName{}
		firstErr error
		wg       sync.WaitGroup
		sem      = make(chan struct{}, catalogWorkers)
	)
	for namespace, ids := range byNamespace {
		wg.Add(1)
		sem <- struct{}{}
		go func(namespace string, ids []string) {
			defer wg.Done()
			defer func() { <-sem }()
			names, err := c.catalogNamespace(ctx, namespace, ids)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			for id, n := range names {
				out[id] = n
			}
		}(namespace, ids)
	}
	wg.Wait()
	return out, firstErr
}

// catalogNamespace resolves one namespace's ids.
func (c *Client) catalogNamespace(ctx context.Context, namespace string, ids []string) (map[string]catalogName, error) {
	query := url.Values{}
	for _, id := range ids {
		query.Add("id", id)
	}
	query.Set("count", strconv.Itoa(len(ids)+10))
	query.Set("allow_unpublished", "true")
	query.Set("allow_free", "true")
	// legendary asks for the DLC and main-game details on this call. Without them the
	// catalog has no reason to include mainGameItem, which is the only field that tells a
	// base game from an add-on — so a first run that reported dropped_dlc=0 was not
	// evidence the account owns no DLC, it was evidence the question was never asked.
	query.Set("includeDLCDetails", "true")
	query.Set("includeMainGameDetails", "true")
	// country and locale are what the live-verified implementation sends. They were
	// added here under a wrong theory: the reason the catalog appeared to answer
	// nothing was the response shape parsed below, not these parameters. They stay
	// because the working client sends them and a locale-gated service is a real
	// thing, but they are not what fixed anything.
	query.Set("country", "US")
	query.Set("locale", "en-US")
	endpoint := c.cfg.CatalogURL + "/" + url.PathEscape(namespace) + "/bulk/items?" + query.Encode()
	body, err := c.authorizedGet(ctx, endpoint, "Epic catalog request failed")
	if err != nil {
		slog.WarnContext(ctx, "epic: catalog names unavailable, titles and appNames will fall back",
			"namespace", namespace, "items", len(ids), "err", err)
		return nil, err
	}
	// The bulk endpoint answers with an object keyed by item id, not an elements
	// array. Reading it as {elements: [...]} decoded cleanly, produced zero rows every
	// time, and made every namespace look like a catalog miss: no title ever came from
	// here, so every product fell back to its sandbox name, and no appName ever came
	// from here, so ingests queried the assets endpoint with an item id it 404s on.
	//
	// Decoding the whole response in one statement was the next bug: one item whose
	// releaseInfo platform arrived as an array failed the parse and silently took every
	// other title in that namespace down with it. Items are decoded one at a time, so a
	// shape this code has not seen costs that item and nothing else.
	//
	// Measured for Satisfactory, an item carries no appName field at all; its keys are
	// ageGatings, applicationId, categories, creationDate, customAttributes, description,
	// developer, developerId, endOfSupport, entitlementName, entitlementType,
	// esrbGameRatingValue, eulaIds, id, itemType, keyImages, lastModifiedDate, namespace,
	// releaseInfo, status, title, unsearchable. The predecessor read catalog.appName
	// anyway and fell back to the item id, which is the bug this replaces rather than a
	// behaviour to copy.
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(body, &parsed); err != nil {
		slog.WarnContext(ctx, "epic: catalog answer did not decode for this namespace",
			"namespace", namespace, "err", err, "bytes", len(body),
			"shape", store.ResponseShape(body))
		return nil, err
	}
	out := make(map[string]catalogName, len(parsed))
	undecoded := 0
	for id, raw := range parsed {
		var item struct {
			Title       string           `json:"title"`
			ProductName string           `json:"productName"`
			AppName     string           `json:"appName"`
			ItemType    string           `json:"itemType"`
			ReleaseInfo []catalogRelease `json:"releaseInfo"`
			// Read as raw JSON, then field by field. These two decide whether a product is
			// shown at all, so an unexpected shape must not cost the item its title the way
			// a declared struct did for releaseInfo's platform and customAttributes.
			MainGameItem json.RawMessage `json:"mainGameItem"`
			Categories   json.RawMessage `json:"categories"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			undecoded++
			slog.WarnContext(ctx, "epic: catalog item did not decode, its title and name are unknown",
				"namespace", namespace, "item", id, "err", err)
			// Recorded as undecodable rather than omitted. The entitlement says the
			// account owns this; a shape we cannot read is not evidence it does not, and
			// dropping it here is how a game disappears from a library with no trace.
			out[id] = catalogName{Undecodable: true}
			continue
		}
		// productName is the storefront name and wins; title is the older field.
		out[id] = catalogName{
			Title:      firstNonEmpty(strings.TrimSpace(item.ProductName), strings.TrimSpace(item.Title)),
			AppName:    installName(item.AppName, item.ReleaseInfo),
			ItemType:   strings.TrimSpace(item.ItemType),
			MainGameID: mainGameID(item.MainGameItem),
			IsMods:     hasModCategory(item.Categories),
		}
	}
	if undecoded > 0 {
		slog.WarnContext(ctx, "epic: catalog items skipped in this namespace",
			"namespace", namespace, "skipped", undecoded, "asked", len(ids))
	}
	if len(parsed) == 0 {
		slog.WarnContext(ctx, "epic: catalog answered with no items",
			"namespace", namespace, "asked", len(ids))
	}
	return out, nil
}

// mainGameID returns the product an item is downloadable content for, or "" when the item
// is a base game. Epic marks DLC with a mainGameItem object on the catalog row and with
// nothing else, which is the whole of legendary's is_dlc test.
//
// An unreadable shape answers "" rather than failing: the cost of guessing wrong here is
// one extra row on the library page, and the cost of dropping a game is the bug this
// project has spent two days on.
func mainGameID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var item struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return ""
	}
	return strings.TrimSpace(item.ID)
}

// hasModCategory reports whether Epic's categories list marks this item as mod content,
// which legendary keeps out of its game list entirely. The path is the stable field; the
// display name varies by locale.
func hasModCategory(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var list []struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return false
	}
	for _, c := range list {
		if strings.EqualFold(strings.TrimSpace(c.Path), "mods") {
			return true
		}
	}
	return false
}

// catalogRelease is one releaseInfo entry, reduced to the fields this project reads.
// Epic's platform here is a string on some items and an array on others; naming it would
// let an unrelated shape difference break the decode of the item, and with the old
// whole-response parse it broke the whole namespace.
type catalogRelease struct {
	AppName string `json:"appName"`
	// AppID is the spelling Epic uses in some release entries. Both are tried because
	// which one appears has not been established per item type, and guessing wrong only
	// costs the fallback.
	AppID string `json:"appId"`
}

// installName picks the launcher's app name for a catalog item: the flat field if Epic
// sends one, otherwise the first releaseInfo entry that carries it under either spelling.
func installName(flat string, releases []catalogRelease) string {
	if name := strings.TrimSpace(flat); name != "" {
		return name
	}
	for _, r := range releases {
		for _, candidate := range []string{r.AppName, r.AppID} {
			if name := strings.TrimSpace(candidate); name != "" {
				return name
			}
		}
	}
	return ""
}

func (c *Client) authorizedGet(ctx context.Context, endpoint, failure string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.tokens.AccessToken)
	req.Header.Set("User-Agent", defaultUserAgent)
	resp, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("epic: %s: %w", failure, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("epic: %w", store.ErrReauth)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, epicError(resp.StatusCode, body)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("epic: %s: response unreadable", failure)
	}
	return body, nil
}

// AssetInfo is one build's manifest location and chunk distribution bases.
//
// Epic answers the build query in two shapes. The older one carries manifestLocation,
// distributionPoint and chunkBaseDurls on the element itself; the current one carries none
// of them and puts the manifest at elements[].manifests[].uri with its signature in
// queryParams. Both are read here because a real Satisfactory ingest cleared the triple,
// returned a build, and then failed with "resolved build carries no manifest location" —
// the field the project had always used simply is not in the response any more.
type AssetInfo struct {
	Label             string   `json:"label"`
	BuildVersion      string   `json:"buildVersion"`
	AppName           string   `json:"appName"`
	CatalogItemID     string   `json:"catalogItemId"`
	Namespace         string   `json:"namespace"`
	ManifestName      string   `json:"manifestName"`
	ManifestLocation  string   `json:"manifestLocation"`
	DistributionPoint string   `json:"distributionPoint"`
	ChunkBaseDURLs    []string `json:"chunkBaseDurls"`

	// Hash, Manifests and Meta sit on the build element itself: legendary's
	// get_cdn_urls reads m_api_r['elements'][0]['manifests'][n]['uri'] and its
	// queryParams, and this project's response decode returns exactly that element.
	Hash      string          `json:"hash"`
	Manifests []assetManifest `json:"manifests"`
	Meta      struct {
		ChunkBaseURLs []string `json:"chunkBaseUrls"`
	} `json:"meta"`

	// Elements is the older nested form, kept because the bases helper reads it. It is
	// empty on the current response shape, which is why reading only it found no
	// manifest for a build that Epic had just agreed to serve.
	Elements []assetElement `json:"elements"`

	// manifestURLs is every URI the response offered, in Epic's order, after the query
	// parameters that sign each one are appended. legendary tries each in turn, because one
	// CDN host can be unreachable while the next serves the same bytes.
	manifestURLs []string
	// manifestBases is the directory each of those URIs sits under. Epic serves a build's
	// chunks from the same tree as its manifest, so these are the chunk mirrors.
	manifestBases []string
}

// assetElement is a nested build entry in the older response shape.
type assetElement struct {
	ManifestLocation string `json:"manifestLocation"`
	Hash             string `json:"hash"`
	Meta             struct {
		ChunkBaseURLs []string `json:"chunkBaseUrls"`
	} `json:"meta"`
	Manifests []assetManifest `json:"manifests"`
}

// assetManifest is one signed URI the build's binary manifest can be downloaded from.
type assetManifest struct {
	URI         string `json:"uri"`
	QueryParams []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"queryParams"`
}

// resolveManifestURLs collects every manifest URI the response offers, each with the query
// parameters that sign it appended, fills ManifestLocation when the older flat field is
// absent, and records the directory each URI sits under as a chunk mirror.
//
// Epic serves a build's chunks from the same tree as its manifest: legendary's
// get_cdn_urls returns those directories as base_urls, and its downloader requests
// base_url + '/' + chunk.path. An earlier revision of this function concluded the opposite
// from a failing test, but the failure was the test double serving the manifest at the same
// path the chunks were requested from — an artifact of the fixture, not of Epic. A mirror
// guess is only safe because decodeEpicChunk rejects anything that is not a chunk
// container, so a wrong base falls through to the next instead of writing garbage.
func (a *AssetInfo) resolveManifestURLs() {
	candidates := make([]assetManifest, 0, len(a.Manifests))
	candidates = append(candidates, a.Manifests...)
	for _, el := range a.Elements {
		candidates = append(candidates, el.Manifests...)
	}
	for _, m := range candidates {
		uri := strings.TrimSpace(m.URI)
		if uri == "" {
			continue
		}
		// The directory each manifest URI sits under is where Epic keeps the build's
		// chunks too: legendary's get_cdn_urls collects exactly these as base_urls and
		// hands one to the downloader, which requests base_url + '/' + chunk.path.
		if i := strings.LastIndex(uri, "/"); i > 0 {
			if base := uri[:i]; !containsString(a.manifestBases, base) {
				a.manifestBases = append(a.manifestBases, base)
			}
		}
		if params := manifestQuery(m); params != "" {
			if strings.Contains(uri, "?") {
				uri += "&" + params
			} else {
				uri += "?" + params
			}
		}
		if !containsString(a.manifestURLs, uri) {
			a.manifestURLs = append(a.manifestURLs, uri)
		}
	}
	if a.ManifestLocation == "" && len(a.manifestURLs) > 0 {
		a.ManifestLocation = a.manifestURLs[0]
	}
}

// manifestQuery renders an entry's queryParams as a query string. The values are part of
// the signed URL and are never logged; they travel only in the request they sign.
func manifestQuery(m assetManifest) string {
	if len(m.QueryParams) == 0 {
		return ""
	}
	q := url.Values{}
	for _, p := range m.QueryParams {
		if name := strings.TrimSpace(p.Name); name != "" {
			q.Set(name, p.Value)
		}
	}
	return q.Encode()
}

// installTarget is the triple Epic's assets endpoint validates: namespace, catalog item
// id and install app name together. A wrong value in any one of them returns
// not_entitled, which is why resolving a name is not enough on its own.
//
// Measured on the operator's account: the Epic library page shows Satisfactory as
// crab/484f450430e34071b52833ac63e670d2, which is the entitlement item id, while the
// owned-asset list holds crab/b915dfe8dcf74770841c82a4162dc954 under the install name
// CrabEA. Sending the entitlement id in both the catalogItem and app segments produced
// "epic: request failed (403): errors.com.epicgames.launcher.not_entitled".
type installTarget struct {
	Namespace     string
	CatalogItemID string
	AppName       string
}

// resolveInstallTarget finds the triple to ask Epic for, given the product id the library
// page shows. Those are often different values for the same game, so the namespace is the
// join: the asset list is filtered to it, the requested item id is matched directly inside
// it where possible, and the remaining candidates are narrowed by an install name the
// catalog or library record supplies, then by the catalog title they share with the
// requested item. Neither the entitlement id nor its hash-like entitlementName is ever used
// as an app name.
//
// Every route is reported. Guessing here cost several attempts today, and an ambiguous
// namespace is refused rather than resolved to whichever entry came first.
func (c *Client) resolveInstallTarget(ctx context.Context, platform, namespace, catalogItemID string) (installTarget, string, error) {
	assets, err := c.OwnedAssets(ctx, platformName(platform))
	if err != nil {
		slog.WarnContext(ctx, "epic: owned assets unavailable while resolving the install target",
			"namespace", namespace, "item", catalogItemID, "err", err)
	}

	// The asset list is joined on namespace first. An entitlement's item id and the
	// launcher's item id are different values for the same game, so the namespace is the
	// only reliable key and the catalogItemId is narrowed within it.
	var inNamespace []OwnedAsset
	for _, a := range assets {
		if a.Namespace == namespace && strings.TrimSpace(a.AppName) != "" {
			inNamespace = append(inNamespace, a)
		}
	}

	// 1. The requested item id is itself an asset item id. This is the whole answer for
	// everything the launcher lists, and it needs no name hint to prove it.
	for _, a := range inNamespace {
		if a.CatalogItemID == catalogItemID {
			return installTarget{namespace, catalogItemID, a.AppName}, "owned asset item id", nil
		}
	}

	// 2. Narrow the namespace's assets by an install name Epic supplies for this item. The
	// catalog's applicationId and customAttributes come first because they are the only
	// place both id spaces appear together; the library record or releaseInfo name is
	// appended because it is the other known source of the install name.
	hints := c.catalogAppHints(ctx, namespace, catalogItemID)
	resolvedName, resolvedSource := c.nameFromRecordOrCatalog(ctx, namespace, catalogItemID)
	if resolvedName != catalogItemID && !containsString(hints, resolvedName) {
		hints = append(hints, resolvedName)
	}
	for _, hint := range hints {
		var matched []OwnedAsset
		for _, a := range inNamespace {
			if a.AppName == hint {
				matched = append(matched, a)
			}
		}
		switch len(matched) {
		case 1:
			source := fmt.Sprintf("catalog hint %q", hint)
			if hint == resolvedName {
				source = fmt.Sprintf("%s name %q", resolvedSource, hint)
			}
			return installTarget{namespace, matched[0].CatalogItemID, matched[0].AppName}, source, nil
		case 0:
			continue
		default:
			slog.WarnContext(ctx, "epic: install name matched several owned assets",
				"namespace", namespace, "item", catalogItemID, "name", hint, "matches", len(matched))
		}
	}

	// 3. The namespace is absent from the asset list, so no asset row can contradict the
	// requested item id. Ask with the library record or releaseInfo name and that id,
	// which is what worked for launcher-listed products before this resolver existed.
	// resolveAppName's last resort is the requested id itself, and that must never be sent
	// as the app name, so this is where an entitlement id stops being used as one.
	if len(inNamespace) == 0 {
		if resolvedName != catalogItemID {
			return installTarget{namespace, catalogItemID, resolvedName}, resolvedSource, nil
		}
		slog.WarnContext(ctx, "epic: no owned asset matched the requested item",
			"namespace", namespace, "item", catalogItemID, "assets", len(assets),
			"asset_namespaces", sampleNamespaces(assets), "namespace_present", false)
		return installTarget{}, "", fmt.Errorf(
			"epic: name unresolved for %s/%s: the launcher asset list holds no asset in this namespace"+
				" and neither the library record nor the catalog supplied an install name"+
				" (%d assets across %d namespaces)",
			namespace, catalogItemID, len(assets), countNamespaces(assets))
	}

	// 4. The namespace holds several assets and no install name links this item to one of
	// them, so compare titles instead. This is the only join measured on both sides: the
	// entitlement row carries namespace and an item id and nothing else that names the
	// game, and the launcher asset row carries namespace, an item id and an app name.
	// The catalog is the one service that answers for both id spaces, so asking it for
	// every candidate's title is what separates Satisfactory from its experimental branch.
	if target, source, ok := c.linkAssetByTitle(ctx, namespace, catalogItemID, inNamespace); ok {
		return target, source, nil
	}

	// 5. Nothing links. Report the candidates instead of pairing the entitlement id with a
	// name from elsewhere — that combination is exactly what Epic answers with
	// not_entitled for a game the account demonstrably owns.
	candidates := make([]string, 0, 8)
	for i, a := range inNamespace {
		if i == 8 {
			break
		}
		candidates = append(candidates, fmt.Sprintf("%s=%s", a.AppName, a.CatalogItemID))
	}
	slog.WarnContext(ctx, "epic: no owned asset matched the requested item",
		"namespace", namespace, "item", catalogItemID, "assets", len(assets),
		"namespace_present", true, "candidates_for_namespace", strings.Join(candidates, " "),
		"names_tried", strings.Join(hints, " "))
	return installTarget{}, "", fmt.Errorf(
		"epic: name unresolved for %s/%s: %d asset(s) share this namespace and no known install name"+
			" matched one (candidates: %s)",
		namespace, catalogItemID, len(inNamespace), strings.Join(candidates, " "))
}

// linkAssetByTitle matches the requested item's catalog title against the titles of the
// namespace's launcher items and returns the single asset whose title is the same.
//
// Measured on the operator's account: namespace crab holds CrabEA ("Satisfactory") and
// CrabTest ("Satisfactory Experimental"), and the entitlement row for 484f4504… carries
// accountId, catalogItemId, entitlementName (equal to the item id), entitlementType
// AUDIENCE, namespace and dates — no field that names either app. The launcher asset row
// carries app_name, asset_id, build_version, catalog_item_id, label_name, namespace and no
// title. The catalog answers for both id spaces, so its title is the only value present on
// each side of the join.
//
// A title that matches nothing, or matches more than one asset, is reported and not guessed.
func (c *Client) linkAssetByTitle(ctx context.Context, namespace, catalogItemID string,
	candidates []OwnedAsset) (installTarget, string, bool) {
	if len(candidates) == 0 {
		return installTarget{}, "", false
	}
	ids := make([]string, 0, len(candidates)+1)
	ids = append(ids, catalogItemID)
	for _, a := range candidates {
		ids = append(ids, a.CatalogItemID)
	}
	names, err := c.catalogNamespace(ctx, namespace, ids)
	if err != nil {
		return installTarget{}, "", false // catalogNamespace reported the cause
	}
	want := normalizeTitle(names[catalogItemID].Title)
	if want == "" {
		slog.WarnContext(ctx, "epic: the requested item carries no catalog title to link on",
			"namespace", namespace, "item", catalogItemID, "candidates", len(candidates))
		return installTarget{}, "", false
	}
	var matched []OwnedAsset
	seen := make([]string, 0, len(candidates))
	for _, a := range candidates {
		title := names[a.CatalogItemID].Title
		seen = append(seen, fmt.Sprintf("%s=%q", a.AppName, title))
		if normalizeTitle(title) == want {
			matched = append(matched, a)
		}
	}
	switch len(matched) {
	case 1:
		return installTarget{namespace, matched[0].CatalogItemID, matched[0].AppName},
			fmt.Sprintf("catalog title %q", names[catalogItemID].Title), true
	case 0:
		slog.WarnContext(ctx, "epic: no launcher item in the namespace carries the entitlement's title",
			"namespace", namespace, "item", catalogItemID,
			"title", names[catalogItemID].Title, "candidate_titles", strings.Join(seen, " "))
	default:
		slog.WarnContext(ctx, "epic: the entitlement title matches several launcher items",
			"namespace", namespace, "item", catalogItemID,
			"title", names[catalogItemID].Title, "matches", len(matched),
			"candidate_titles", strings.Join(seen, " "))
	}
	return installTarget{}, "", false
}

// normalizeTitle makes Epic's two spellings of one title comparable. Case and interior
// whitespace are not guaranteed to agree between the entitlement item and the launcher
// item of the same game, and a title is only usable as a join key once they are.
func normalizeTitle(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(s))), " ")
}

// countNamespaces reports how many distinct namespaces an asset list covers, which is what
// separates "the list came back empty" from "the list is full but not this namespace".
func countNamespaces(assets []OwnedAsset) int {
	seen := make(map[string]struct{}, len(assets))
	for _, a := range assets {
		seen[a.Namespace] = struct{}{}
	}
	return len(seen)
}

// sampleNamespaces lists the first few namespaces an asset list holds. The report is what
// tells an unpopulated list apart from one that simply does not cover this product.
func sampleNamespaces(assets []OwnedAsset) []string {
	seen := make([]string, 0, 8)
	for _, a := range assets {
		if len(seen) == 8 {
			break
		}
		if !containsString(seen, a.Namespace) {
			seen = append(seen, a.Namespace)
		}
	}
	return seen
}

// containsString is the membership test these resolvers need without pulling a map into
// three-line loops. Order matters here, so the lists stay slices.
func containsString(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

// catalogAppHints returns the values Epic ties to an install app name on a catalog item:
// its applicationId, plus any customAttributes entry called appName or appId.
//
// This exists because the entitlement item id the library page carries is not the id the
// launcher's asset list uses for the same game, and the catalog is the only response that
// mentions both. Values here are app names and item ids, which Epic publishes in store
// URLs; no credential is read or returned.
func (c *Client) catalogAppHints(ctx context.Context, namespace, catalogItemID string) []string {
	query := url.Values{}
	query.Set("id", catalogItemID)
	query.Set("count", "10")
	query.Set("allow_unpublished", "true")
	query.Set("allow_free", "true")
	query.Set("country", "US")
	query.Set("locale", "en-US")
	endpoint := c.cfg.CatalogURL + "/" + url.PathEscape(namespace) + "/bulk/items?" + query.Encode()
	body, err := c.authorizedGet(ctx, endpoint, "Epic catalog request failed")
	if err != nil {
		return nil
	}
	var parsed map[string]struct {
		ApplicationID    string            `json:"applicationId"`
		CustomAttributes catalogAttributes `json:"customAttributes"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		slog.WarnContext(ctx, "epic: catalog hints did not decode",
			"namespace", namespace, "item", catalogItemID, "err", err)
		return nil
	}
	item, ok := parsed[catalogItemID]
	if !ok {
		return nil
	}
	var hints []string
	if id := strings.TrimSpace(item.ApplicationID); id != "" {
		hints = append(hints, id)
	}
	for _, attr := range item.CustomAttributes {
		switch strings.ToLower(strings.TrimSpace(attr.Key)) {
		case "appname", "appid":
			if v := strings.TrimSpace(attr.Value); v != "" {
				hints = append(hints, v)
			}
		}
	}
	return hints
}

// catalogAttributes holds a catalog item's customAttributes as a flat key/value list.
//
// Epic sends this field in two shapes on the same endpoint: an array of {key, value}
// objects, and an object keyed by the attribute name whose values are either a bare scalar
// or a wrapper carrying a value. A live crab entitlement item arrived as the object form,
// which failed the array decode and took applicationId down with it — the same failure that
// a singular-versus-plural platform and a bare-versus-wrapped asset list each caused, so
// both shapes are accepted here rather than one being guessed.
type catalogAttributes []catalogAttribute

type catalogAttribute struct {
	Key   string
	Value string
}

func (a *catalogAttributes) UnmarshalJSON(body []byte) error {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" || trimmed == "null" {
		*a = nil
		return nil
	}
	// Array form: [{"key":"appName","value":"CrabEA"}, …]
	var list []struct {
		Key   string          `json:"key"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(body, &list); err == nil {
		out := make(catalogAttributes, 0, len(list))
		for _, attr := range list {
			out = append(out, catalogAttribute{Key: attr.Key, Value: attributeText(attr.Value)})
		}
		*a = out
		return nil
	}
	// Object form: {"appName":{"value":"CrabEA","type":"STRING"}, …} or {"appName":"CrabEA", …}
	var keyed map[string]json.RawMessage
	if err := json.Unmarshal(body, &keyed); err != nil {
		return fmt.Errorf("epic: customAttributes is neither an array nor an object (%s)",
			store.ResponseShape(body))
	}
	out := make(catalogAttributes, 0, len(keyed))
	for _, key := range sortedKeys(keyed) {
		var wrapper struct {
			Value json.RawMessage `json:"value"`
		}
		if err := json.Unmarshal(keyed[key], &wrapper); err == nil && len(wrapper.Value) > 0 {
			out = append(out, catalogAttribute{Key: key, Value: attributeText(wrapper.Value)})
			continue
		}
		out = append(out, catalogAttribute{Key: key, Value: attributeText(keyed[key])})
	}
	*a = out
	return nil
}

// attributeText renders an attribute value as text whatever JSON scalar it arrives as.
// Numbers and booleans are legal here, and Epic spells a boolean as "true" in the string
// form, so the JSON text is used verbatim for anything that is not already a string.
func attributeText(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	return strings.Trim(trimmed, `"`)
}

// sortedKeys keeps a decoded object's attributes in a stable order, so a hint list does not
// change between two identical responses and make a run unreproducible.
func sortedKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Asset resolves the build manifest location and chunk CDN bases for a product.
// A 404 means the app has no build for that platform, and is reported as "not found"
// rather than as an outage.
//
// The URL is the documented path form, with all five segments required:
//
//	…/assets/v2/platform/{platform}/namespace/{ns}/catalogItem/{id}/app/{appName}/label/{label}
//
// It previously sent namespace, catalogItemId and appName as query parameters on
// …/v2/platform/{platform}. That shape appears in no documentation, and no Epic ingest
// has ever succeeded on this project, so those 404s were being read as "this product has
// no build" when the likely cause was that the request never addressed a real endpoint.
func (c *Client) Asset(ctx context.Context, platform, namespace, catalogItemID, appName string) (*AssetInfo, error) {
	base := firstNonEmpty(platform, "Windows")
	endpoint := strings.TrimSuffix(c.cfg.AssetsURL, "/") + "/" +
		strings.Join([]string{
			url.PathEscape(base), "namespace", url.PathEscape(namespace),
			"catalogItem", url.PathEscape(catalogItemID),
			"app", url.PathEscape(appName), "label", epicBuildLabel,
		}, "/")
	return c.assetLookup(ctx, endpoint)
}

// OwnedAsset is one installable product as the launcher's own asset list reports it.
//
// This is the endpoint that ties an account's purchases to install names: it returns
// appName, namespace and catalogItemId together, in one request, for everything the
// launcher can install. Neither the entitlement service (ownership only, names absent:
// 0 of 122 Heroic install names appear as an entitlementName) nor the catalog (titles,
// but no appName on the measured projection) can do that.
type OwnedAsset struct {
	AppName       string `json:"appName"`
	Namespace     string `json:"namespace"`
	CatalogItemID string `json:"catalogItemId"`
	BuildVersion  string `json:"buildVersion"`
	Label         string `json:"label"`
}

// OwnedAssets lists what the account can install on one platform.
func (c *Client) OwnedAssets(ctx context.Context, platform string) ([]OwnedAsset, error) {
	if c.cfg.AssetsBaseURL == "" {
		return nil, nil
	}
	endpoint := c.cfg.AssetsBaseURL + "/" + url.PathEscape(firstNonEmpty(platform, "Windows")) +
		"?label=" + epicBuildLabel
	body, err := c.authorizedGet(ctx, endpoint, "Epic owned assets request failed")
	if err != nil {
		return nil, err
	}
	// This endpoint answers with a bare array, not an object. Declaring it as
	// {elements: [...]} failed the decode on a real account and threw away 729 KB of
	// exactly the mapping the install name resolution needs, after which the assets
	// query went out with an item id in the app segment and Epic answered
	// "not_entitled". Epic's response shapes vary per endpoint, so both forms are
	// accepted rather than guessed at: array first, wrapped second.
	var asArray []OwnedAsset
	if err := json.Unmarshal(body, &asArray); err == nil {
		return asArray, nil
	}
	var wrapped struct {
		Elements []OwnedAsset `json:"elements"`
	}
	if err := json.Unmarshal(body, &wrapped); err != nil {
		return nil, fmt.Errorf("epic: owned assets response was not readable: %w (%d bytes, %s)",
			err, len(body), store.ResponseShape(body))
	}
	return wrapped.Elements, nil
}

// installableAssets lists what the account can install on each platform Epic publishes a
// launcher catalogue for.
//
// This is Heroic's model, measured on this machine: the asset list is the game list, and
// the entitlement service only says which namespaces the account owns. Each row carries
// namespace, catalog item id and install name together — the exact triple the build query
// validates — so a game listed from here is ingestable with no resolution at all. That is
// why it replaces joining entitlement ids to install names: no Epic response supports that
// join, which three live runs and this account's own caches now agree on.
//
// A platform whose list cannot be fetched is reported and left out; the others still answer.
func (c *Client) installableAssets(ctx context.Context) map[string][]OwnedAsset {
	platforms := []string{"Windows", "Mac", "Linux"}
	out := make(map[string][]OwnedAsset, len(platforms))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, p := range platforms {
		wg.Add(1)
		go func(p string) {
			defer wg.Done()
			assets, err := c.OwnedAssets(ctx, p)
			if err != nil {
				slog.WarnContext(ctx, "epic: launcher asset list unavailable for this platform",
					"platform", p, "err", err)
				return
			}
			if len(assets) == 0 {
				slog.WarnContext(ctx, "epic: launcher asset list came back empty for this platform",
					"platform", p)
			}
			mu.Lock()
			out[p] = assets
			mu.Unlock()
		}(p)
	}
	wg.Wait()
	return out
}

// installableGames reduces per-platform asset lists to one row per installable title, with
// the platforms it appeared on.
//
// Only namespaces the account holds an entitlement in are considered, because the asset
// list is Epic's whole catalogue for a platform rather than a purchase list: on the
// measured account it holds 3046 rows across 96 namespaces while the library is a fraction
// of that. Epic's own launcher machinery is excluded by the same test the library records
// use, so the engine builds and UE_ samples cannot return as games.
//
// The first item id seen for an install name is kept, and platforms are collected in sorted
// order, so two runs over the same account produce the same rows.
func installableGames(byPlatform map[string][]OwnedAsset, entitled map[string]bool) (
	[]LibraryRecord, map[string][]string) {
	keys := make([]string, 0, len(byPlatform))
	for p := range byPlatform {
		keys = append(keys, p)
	}
	sort.Strings(keys)

	order := make([]string, 0, 128)
	rows := make(map[string]LibraryRecord, 128)
	platforms := make(map[string]map[string]bool, 128)
	for _, p := range keys {
		for _, a := range byPlatform[p] {
			name := strings.TrimSpace(a.AppName)
			if name == "" || a.CatalogItemID == "" || !entitled[a.Namespace] {
				continue
			}
			if isRuntime(name, a.Namespace) {
				continue
			}
			key := a.Namespace + "|" + name
			if _, ok := rows[key]; !ok {
				rows[key] = LibraryRecord{
					Namespace: a.Namespace, CatalogItemID: a.CatalogItemID, AppName: name,
				}
				order = append(order, key)
			}
			if platforms[key] == nil {
				platforms[key] = map[string]bool{}
			}
			if canonical := canonicalPlatform(p); canonical != "" {
				platforms[key][canonical] = true
			}
		}
	}
	out := make([]LibraryRecord, 0, len(order))
	byID := make(map[string][]string, len(order))
	for _, key := range order {
		out = append(out, rows[key])
		list := make([]string, 0, len(platforms[key]))
		for p := range platforms[key] {
			list = append(list, p)
		}
		sort.Strings(list)
		byID[rows[key].Namespace+"/"+rows[key].CatalogItemID] = list
	}
	return out, byID
}

// assetLookup performs one launcher-assets request. A 404 is nil, nil: no build for that
// platform, which is an answer rather than an outage.
func (c *Client) assetLookup(ctx context.Context, endpoint string) (*AssetInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.tokens.AccessToken)
	req.Header.Set("User-Agent", defaultUserAgent)
	resp, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("epic: launcher assets query failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, errors.New("epic: launcher assets response unreadable")
	}
	if resp.StatusCode != http.StatusOK {
		// The full request is the diagnosis. A not_entitled refusal means one of the
		// five path segments is not the triple Epic holds for this account, and without
		// the URL there is no way to tell which. The endpoint carries no credential: the
		// token is a header, and item ids and app names are public store identifiers.
		slog.WarnContext(ctx, "epic: launcher assets request refused",
			"status", resp.StatusCode, "endpoint", endpoint,
			"err", epicError(resp.StatusCode, body))
		return nil, epicError(resp.StatusCode, body)
	}
	var parsed struct {
		Elements []AssetInfo `json:"elements"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || len(parsed.Elements) == 0 {
		slog.WarnContext(ctx, "epic: launcher assets response carried no build element",
			"endpoint", endpoint, "bytes", len(body), "shape", store.ResponseShape(body),
			"err", err)
		return nil, errors.New("epic: launcher assets carried no build")
	}
	asset := &parsed.Elements[0]
	asset.resolveManifestURLs()
	if asset.ManifestLocation == "" {
		// The build was served and named, so the triple is right; what is missing is a
		// place to get the manifest from. Naming the fields Epic actually sent is the
		// difference between a shape this code has not learned and an outage.
		slog.WarnContext(ctx, "epic: launcher build offers no manifest to download",
			"endpoint", endpoint, "build", asset.BuildVersion, "label", asset.Label,
			"element_fields", jsonFieldNames(body, "elements", 0))
	}
	return asset, nil
}

// jsonFieldNames reports the key names of the object at body[field][index], falling back to
// the response's own top-level keys.
//
// Names only, never values: a manifest URI is signed, and a signed URL in a log is a
// credential that grants a download. The names are still the diagnosis, because they say
// which shape Epic sent when the one this code reads was not in it.
func jsonFieldNames(body []byte, field string, index int) []string {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return []string{"(not a JSON object)"}
	}
	var list []json.RawMessage
	if err := json.Unmarshal(top[field], &list); err == nil && index < len(list) {
		var keys map[string]json.RawMessage
		if err := json.Unmarshal(list[index], &keys); err == nil {
			return sortedKeys(keys)
		}
	}
	return sortedKeys(top)
}

// resolveBuild finds the asset entry for a product and reports the triple it asked with.
//
// The triple, not just a name, is what Epic validates: a wrong value in any segment
// returns not_entitled. Reporting the item id, the app name and where they came from is
// what separates "this product has no build for windows" from "we asked with the
// entitlement id where the asset id belongs", which previously read identically.
func (c *Client) resolveBuild(ctx context.Context, platform, namespace, catalogItemID string) (
	*AssetInfo, string, error) {

	target, source, err := c.resolveInstallTarget(ctx, platform, namespace, catalogItemID)
	if err != nil {
		return nil, "", err
	}
	asked := fmt.Sprintf("app %q item %q from %s", target.AppName, target.CatalogItemID, source)
	asset, err := c.Asset(ctx, platform, target.Namespace, target.CatalogItemID, target.AppName)
	if err != nil {
		return nil, asked, err
	}
	return asset, asked, nil
}

// resolveAppName finds the install appName that Epic's launcher assets endpoint keys on.
//
// Three sources, in the order their coverage and cost favour:
//
//  1. the account's owned asset list, which pairs appName with namespace and catalog
//     item id directly. One request, and it also answers products the library omits.
//  2. the launcher library record, which carries appName for everything it lists.
//  3. the catalog service, which indexes the entitlement item id and yields a title, and
//     on the measured projection yields no install name at all.
//
// Sources are reported in the error, because "no build" and "we could not name it" must
// never read the same way again.
//
// The three ids involved are distinct for the same game. Measured for Satisfactory:
//
//	entitlement id       484f450430e34071b52833ac63e670d2  (what the list now shows)
//	launcher item id     b915dfe8dcf74770841c82a4162dc954  (what the assets API knows)
//	install appName      CrabEA                            (what the assets query wants)
//
// Falling back to the id we hold is known to be wrong, which is why the error says so.
func (c *Client) resolveAppName(ctx context.Context, platform, namespace, catalogItemID string) (string, string) {
	// The launcher's own asset list goes first. It is a single request, it is the very
	// endpoint the build query is built from, and it is the only Epic response that
	// returns appName, namespace and catalogItemId together. Products the launcher
	// library omits still appear here, which is exactly the entitled-only case that the
	// catalog could name but not identify.
	assets, err := c.OwnedAssets(ctx, platformName(platform))
	if err != nil {
		slog.WarnContext(ctx, "epic: owned assets unavailable while resolving the install name",
			"namespace", namespace, "item", catalogItemID, "err", err)
	}
	for _, a := range assets {
		if a.Namespace == namespace && a.CatalogItemID == catalogItemID && strings.TrimSpace(a.AppName) != "" {
			return strings.TrimSpace(a.AppName), "owned assets"
		}
	}
	// Nothing matched. Whether that is because this namespace is absent from the asset
	// list, or present under a different catalog item id, decides the next change, and
	// the two are indistinguishable from the outside. App names and item ids are product
	// identifiers that appear in store URLs, not credentials, so naming them here is
	// what turns the following step from a guess into a reading.
	if len(assets) > 0 {
		var same []string
		namespaces := map[string]bool{}
		for _, a := range assets {
			namespaces[a.Namespace] = true
			if a.Namespace == namespace && len(same) < 10 {
				same = append(same, fmt.Sprintf("%s=%s", a.AppName, a.CatalogItemID))
			}
		}
		slog.WarnContext(ctx, "epic: no owned asset matched the requested item",
			"namespace", namespace, "item", catalogItemID,
			"assets", len(assets), "asset_namespaces", len(namespaces),
			"namespace_present", namespaces[namespace],
			"candidates_for_namespace", strings.Join(same, " "))
	}
	return c.nameFromRecordOrCatalog(ctx, namespace, catalogItemID)
}

// nameFromRecordOrCatalog is the second and third source of an install name: the launcher
// library record, then the catalog's releaseInfo. It is separate from resolveAppName
// because resolveInstallTarget already holds the asset list and must not fetch or report
// it twice for one ingest.
func (c *Client) nameFromRecordOrCatalog(ctx context.Context, namespace, catalogItemID string) (string, string) {
	records, err := c.libraryRecords(ctx)
	if err == nil {
		for _, r := range records {
			if r.Namespace == namespace && r.CatalogItemID == catalogItemID && strings.TrimSpace(r.AppName) != "" {
				return strings.TrimSpace(r.AppName), "library record"
			}
		}
	} else {
		slog.WarnContext(ctx, "epic: library records unavailable while resolving the install name",
			"namespace", namespace, "item", catalogItemID, "err", err)
	}
	names, err := c.catalogNames(ctx, []LibraryRecord{{Namespace: namespace, CatalogItemID: catalogItemID}})
	if err == nil {
		if name := strings.TrimSpace(names[catalogItemID].AppName); name != "" {
			return name, "catalog"
		}
		// The catalog answered this id with a title but no install name, which is the
		// state a Satisfactory ingest hit: candidates=113 catalog_resolved=113 and still
		// appName empty. Naming the fields that did come back is the difference between
		// knowing the projection lacks appName and guessing at it, so it is reported
		// rather than silently falling through.
		fields, releases := c.catalogItemFields(ctx, namespace, catalogItemID)
		slog.WarnContext(ctx, "epic: catalog entry carried no install appName",
			"namespace", namespace, "item", catalogItemID,
			"title_present", strings.TrimSpace(names[catalogItemID].Title) != "",
			"item_type", names[catalogItemID].ItemType,
			"release_info", releases,
			"fields", fields)
	} else {
		slog.WarnContext(ctx, "epic: catalog lookup failed while resolving the install name",
			"namespace", namespace, "item", catalogItemID, "err", err)
	}
	// Last resort, and it is known to be the wrong value: an entitlement id is not the
	// launcher item id the assets endpoint indexes, so this is reported as what it is.
	return catalogItemID, "fallback: entitlement item id"
}

// catalogItemFields returns the JSON field names Epic sent for one catalog item, plus a
// description of what its releaseInfo actually is.
//
// Names and shapes only, never values. Together these distinguish the cases that otherwise
// invite guessing: releaseInfo absent, an empty array, an object rather than an array, or
// an array whose entries have no appName field.
func (c *Client) catalogItemFields(ctx context.Context, namespace, catalogItemID string) (
	[]string, string) {
	endpoint := c.cfg.CatalogURL + "/" + url.PathEscape(namespace) + "/bulk/items?id=" +
		url.QueryEscape(catalogItemID) + "&count=10&allow_unpublished=true&allow_free=true&country=US&locale=en-US"
	body, err := c.authorizedGet(ctx, endpoint, "Epic catalog request failed")
	if err != nil {
		return []string{"(request failed)"}, "(unreachable)"
	}
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(body, &parsed); err != nil {
		return []string{"(not a keyed object)"}, "(unavailable)"
	}
	item, ok := parsed[catalogItemID]
	if !ok {
		return []string{"(id absent from answer)"}, "(unavailable)"
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(item, &fields); err != nil {
		return []string{"(item is not an object)"}, "(unavailable)"
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// releaseInfo is reported as a description of its shape rather than a count, because
	// "0 entries" was ambiguous between an empty array, an object, and an array whose
	// elements carry no appName. Only the element keys are named, never their values.
	releases := "(absent)"
	if raw, ok := fields["releaseInfo"]; ok {
		releases = describeReleases(raw)
	}
	return keys, releases
}

// describeReleases reports what Epic put in releaseInfo: an empty array, an object, or an
// array of N entries and the field names they carry. Field names only.
func describeReleases(raw json.RawMessage) string {
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		return fmt.Sprintf("not an array (%s)", store.ResponseShape(raw))
	}
	if len(arr) == 0 {
		return "empty array"
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(arr[0], &fields); err != nil {
		return fmt.Sprintf("array of %d, first entry not an object", len(arr))
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return fmt.Sprintf("array of %d, entry fields %s", len(arr), strings.Join(keys, ","))
}

// Acquire resolves the build an Epic product would install, downloads and decodes its
// binary install manifest, and stages the install tree under the caller's staging
// directory. Files without chunk extents are skipped, exactly like the GOG adapter skips
// directories and links.
func (c *Client) Acquire(ctx context.Context, productID string, opts store.AcquireOptions) (store.Result, error) {
	if !ValidProductID(productID) {
		return store.Result{}, store.Configf("an Epic product id is <namespace>/<catalogItemId>")
	}
	namespace, catalogItemID, _ := strings.Cut(productID, "/")
	asset, tried, err := c.resolveBuild(ctx, platformName(opts.Platform), namespace, catalogItemID)
	if err != nil {
		return store.Result{}, err
	}
	if asset == nil {
		// What was asked, not just what failed: "no build" and "could not name it well
		// enough to ask" must never read the same way again.
		return store.Result{}, fmt.Errorf("epic: no build for %s on %s (tried: %s)",
			productID, opts.Platform, tried)
	}
	if opts.StagingDir == "" {
		return store.Result{}, store.Configf("a staging directory is required")
	}
	manifestBytes, err := c.fetchEpicManifest(ctx, asset)
	if err != nil {
		return store.Result{}, err
	}
	parsed, err := ParseEpicBinaryManifest(manifestBytes)
	if err != nil {
		return store.Result{}, fmt.Errorf("epic: build %s: %w (manifest: %s)",
			asset.BuildVersion, err, manifestRef(asset.ManifestLocation))
	}
	if len(parsed.Files) == 0 {
		return store.Result{}, fmt.Errorf("epic: build %s lists no files to install", asset.BuildVersion)
	}

	versionName := firstNonEmpty(asset.BuildVersion, asset.Label)
	versionDir := filepath.Join(opts.StagingDir, versionName)
	if err := os.MkdirAll(versionDir, 0o755); err != nil {
		return store.Result{}, fmt.Errorf("epic: staging: %w", err)
	}

	bases := epicChunkBases(asset)

	// What the run will cost, stated before it starts so a cancelled or long-running
	// ingest still reports it. Every chunk part is one request, and Epic shares one padded
	// chunk between files, so the gap between parts and distinct GUIDs is exactly the
	// transfer a chunk cache would save — measured rather than argued from the format.
	var declared int64
	var parts int
	distinct := make(map[[4]uint32]bool, len(parsed.Chunks))
	for i := range parsed.Files {
		if len(parsed.Files[i].ChunkParts) == 0 {
			continue
		}
		declared += parsed.Files[i].FileSize
		for _, part := range parsed.Files[i].ChunkParts {
			parts++
			distinct[part.Guid] = true
		}
	}
	slog.InfoContext(ctx, "epic build ready to stage",
		"build", asset.BuildVersion, "files", len(parsed.Files), "bytes", declared,
		"chunk_requests", parts, "chunk_unique", len(distinct), "mirrors", len(bases))

	var (
		total   int64
		written int
	)
	for i := range parsed.Files {
		file := parsed.Files[i]
		if len(file.ChunkParts) == 0 {
			continue // directories, links and empty entries carry no bytes
		}
		n, err := c.writeEpicFile(ctx, versionDir, file, bases, parsed)
		if err != nil {
			return store.Result{}, err
		}
		total += n
		written++
		// Both callbacks, so a multi-gigabyte Epic ingest behaves like a GOG one on the
		// task page: a file list, a byte count and an ETA. Without them the page reads 0%
		// for an hour over a download running at full speed, which is worse than showing
		// nothing — bytesDone only ever moves inside RecordFile.
		if opts.OnFile != nil {
			opts.OnFile(file.Path, n)
		}
		if opts.OnProgress != nil && declared > 0 {
			opts.OnProgress(total, declared)
		}
	}
	if written == 0 {
		return store.Result{}, fmt.Errorf("epic: build %s staged no files", asset.BuildVersion)
	}

	return store.Result{
		Dir:         versionDir,
		Files:       written,
		TotalSize:   total,
		BuildID:     firstNonEmpty(asset.BuildVersion, asset.Label),
		VersionName: versionName,
		Launches:    epicLaunches(&parsed.Meta),
	}, nil
}

// epicChunkBases collects the CDN mirrors an Epic chunk may be served from, most
// specific first and with the distribution point as the documented fallback.
func epicChunkBases(asset *AssetInfo) []string {
	var bases []string
	add := func(u string) {
		u = strings.TrimRight(strings.TrimSpace(u), "/")
		if u == "" || u == "/" {
			return
		}
		for _, existing := range bases {
			if existing == u {
				return
			}
		}
		bases = append(bases, u)
	}
	// The manifest's own tree is where Epic puts a build's chunks, so it leads; the
	// build element's meta and the older flat fields follow as alternates.
	for _, u := range asset.manifestBases {
		add(u)
	}
	for _, u := range asset.ChunkBaseDURLs {
		add(u)
	}
	for _, u := range asset.Meta.ChunkBaseURLs {
		add(u)
	}
	for i := range asset.Elements {
		for _, u := range asset.Elements[i].Meta.ChunkBaseURLs {
			add(u)
		}
	}
	add(asset.DistributionPoint)
	return bases
}

// fetchEpicManifest downloads one build's binary install manifest and bounds the read
// to the same envelope the decoder accepts, so a hostile or corrupt response cannot make
// the ingest buffer without limit.
func (c *Client) fetchEpicManifest(ctx context.Context, asset *AssetInfo) ([]byte, error) {
	// Epic offers several signed manifest URIs per build and legendary tries each in
	// turn, because one CDN host can be unreachable while the next serves the same
	// bytes. The URIs are never logged: each one carries its own signature.
	targets := asset.manifestURLs
	if len(targets) == 0 && asset.ManifestLocation != "" {
		targets = []string{asset.ManifestLocation}
	}
	if len(targets) == 0 {
		return nil, errors.New("epic: resolved build carries no manifest location")
	}
	var lastErr error
	for i, target := range targets {
		body, err := c.fetchOneManifest(ctx, target)
		if err == nil {
			return body, nil
		}
		if errors.Is(err, store.ErrReauth) {
			return nil, err // every mirror answers the same way to a dead token
		}
		lastErr = err
		slog.WarnContext(ctx, "epic: manifest URL failed, trying the next one Epic offered",
			"attempt", i+1, "mirrors", len(targets), "err", err)
	}
	return nil, lastErr
}

// manifestRef describes a manifest URL safely: scheme, host and path, with the query
// dropped. Epic signs the manifest URIs it hands out — the live token sits in the query,
// as ?f_token=… — and a signed URL in a log or an error is a credential that grants the
// download to anyone who reads it. The host and file name still say which CDN served it.
func manifestRef(target string) string {
	u, err := url.Parse(target)
	if err != nil || u.Host == "" {
		return "(unreadable URL)"
	}
	return u.Scheme + "://" + u.Host + u.Path
}

// fetchOneManifest downloads the build manifest from one signed URI.
func (c *Client) fetchOneManifest(ctx context.Context, target string) ([]byte, error) {
	u, err := url.Parse(target)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("epic: manifest location is not an http(s) URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("epic: manifest request failed: %w", err)
	}
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("Authorization", "Bearer "+c.tokens.AccessToken)
	req.Header.Set("User-Agent", defaultUserAgent)
	resp, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("epic: manifest download failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("epic: %w", store.ErrReauth)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, epicError(resp.StatusCode, body)
	}
	if declared := resp.Header.Get("Content-Length"); declared != "" {
		if n, err := strconv.ParseInt(declared, 10, 64); err == nil && n > epicManifestMaxBytes {
			return nil, fmt.Errorf("epic: manifest exceeds the accepted size limit (%d bytes)", n)
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, epicManifestMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("epic: manifest response unreadable: %w", err)
	}
	if int64(len(body)) > epicManifestMaxBytes {
		return nil, fmt.Errorf("epic: manifest exceeds the accepted size limit (%d bytes)", len(body))
	}
	return body, nil
}

// downloadEpicChunk fetches one content-addressed chunk and returns its uncompressed bytes.
//
// The URL is not built from the GUID alone. Epic names each chunk file after the 64-bit hash
// the chunk data list carries, under a two-digit group directory derived from the GUID, inside
// a tree chosen by the manifest's serialisation version — so the chunk list has to be read,
// not skipped, and a lowercase hex GUID under a two-character directory matches nothing on
// Epic's CDN.
func (c *Client) downloadEpicChunk(ctx context.Context, bases []string, m *EpicBinaryManifest,
	guid [4]uint32) ([]byte, error) {

	chunk, ok := m.Chunk(guid)
	if !ok {
		return nil, fmt.Errorf("epic: chunk %s is not in the build's chunk data list", guidHexUpper(guid))
	}
	path := m.ChunkPath(chunk)
	var lastErr error
	for _, base := range bases {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		clean := strings.TrimRight(base, "/")
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, clean+"/"+path, nil)
		if err != nil {
			return nil, fmt.Errorf("epic: chunk %s request failed: %w", guidHexUpper(guid), err)
		}
		req.Header.Set("Accept", "*/*")
		req.Header.Set("Authorization", "Bearer "+c.tokens.AccessToken)
		req.Header.Set("User-Agent", defaultUserAgent)
		resp, err := c.cfg.HTTPClient.Do(req)
		if err != nil {
			lastErr = err
			continue // try the next mirror
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			lastErr = fmt.Errorf("status %d", resp.StatusCode)
			continue
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, epicChunkMaxBytes*2))
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("epic: chunk %s unreadable: %w", guidHexUpper(guid), err)
		}
		decoded, err := decodeEpicChunk(data)
		if err != nil {
			// A body that is not a chunk container is not this mirror's answer; another
			// may hold the real object, so it is remembered and the next is tried.
			lastErr = err
			continue
		}
		return decoded.Data, nil
	}
	if lastErr != nil {
		return nil, fmt.Errorf("epic: no chunk mirror served chunk %s: %w", guidHexUpper(guid), lastErr)
	}
	return nil, fmt.Errorf("epic: no chunk mirror served chunk %s", guidHexUpper(guid))
}

// writeEpicFile streams one file out of the chunk stream and moves it into the staging
// tree. The assembled bytes are verified against the declared file size and the unix
// executable flag from the manifest before the file is put in place.
//
// Each chunk is written straight into the file at its own offset rather than collected in
// a buffer first. Assembling in memory made peak resident size equal the build's largest
// single file — 8.06 GB for the live Satisfactory build, which drove a 14.87 GiB host into
// 5.3 GiB of swap and makes the ingest impossible on any 4 or 8 GB homelab box. GOG's
// writeFile has always streamed; this now matches it, and the peak is one inflated chunk.
func (c *Client) writeEpicFile(ctx context.Context, root string, file EpicManifestFile,
	bases []string, m *EpicBinaryManifest) (int64, error) {
	if len(file.ChunkParts) == 0 {
		return 0, nil
	}
	if err := unsafeEpicPath(file.Path); err != nil {
		return 0, err
	}
	// Every extent is checked before anything is written, so a manifest that lies about a
	// size fails here rather than leaving a half-built file behind.
	for _, part := range file.ChunkParts {
		if int64(part.FileOffset)+int64(part.Size) > int64(file.FileSize) {
			return 0, fmt.Errorf("epic: %s: chunk at offset %d exceeds file size %d", file.Path, part.FileOffset, file.FileSize)
		}
	}

	target := filepath.Join(root, filepath.FromSlash(file.Path))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return 0, fmt.Errorf("epic: staging: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".epic-*")
	if err != nil {
		return 0, fmt.Errorf("epic: staging: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		tmp.Close()
		os.Remove(tmpName) // no-op once the rename succeeded
	}()
	// Sparse preallocation: the extents arrive in manifest order, not sequentially, and
	// the last one defines the length, so the size is set up front and each write lands in
	// its own hole.
	if err := tmp.Truncate(file.FileSize); err != nil {
		return 0, fmt.Errorf("epic: staging: %w", err)
	}
	for _, part := range file.ChunkParts {
		chunk, err := c.downloadEpicChunk(ctx, bases, m, part.Guid)
		if err != nil {
			return 0, fmt.Errorf("epic: %s: %w", file.Path, err)
		}
		// Epic pads every chunk to 1 MiB, and a file's chunk part names only the extent
		// inside that chunk which belongs to the file. So the inflated chunk is larger
		// than part.Size by design, and the part's offset into the chunk must be
		// honoured — legendary seeks to chunk_offset and reads chunk_size bytes. Taking
		// the chunk from its start, and rejecting it for being padded, is what failed a
		// real Satisfactory file with "chunk … is 1048576 bytes, manifest declared 20370".
		start := int64(part.Offset)
		end := start + int64(part.Size)
		if end > int64(len(chunk)) {
			return 0, fmt.Errorf("epic: %s: chunk %s holds %d bytes, the part needs %d at offset %d",
				file.Path, guidHexUpper(part.Guid), len(chunk), part.Size, part.Offset)
		}
		if _, err := tmp.WriteAt(chunk[start:end], int64(part.FileOffset)); err != nil {
			return 0, fmt.Errorf("epic: %s: staging write: %w", file.Path, err)
		}
	}
	if err := tmp.Sync(); err != nil {
		return 0, fmt.Errorf("epic: staging: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return 0, fmt.Errorf("epic: staging: %w", err)
	}
	mode := os.FileMode(0o644)
	if file.Flags&epicUnixExecutable != 0 {
		mode = os.FileMode(0o755)
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		return 0, fmt.Errorf("epic: staging: %w", err)
	}
	if err := os.Rename(tmpName, target); err != nil {
		return 0, fmt.Errorf("epic: staging: %w", err)
	}
	return file.FileSize, nil
}

// epicLaunches turns the launch fields of a decoded manifest into the launch entries
// the release is seeded with. Builds that declare no executable install nothing playable.
func epicLaunches(meta *EpicManifestMeta) []store.Launch {
	if meta == nil || meta.LaunchExe == "" {
		return nil
	}
	args := []string{}
	if meta.LaunchCommand != "" {
		args = strings.Fields(meta.LaunchCommand)
	}
	return []store.Launch{{
		Name: firstNonEmpty(meta.AppName, "Play"),
		Exe:  meta.LaunchExe,
		Args: args,
	}}
}

// unsafeEpicPath validates a manifest-declared file path before it reaches the staging
// tree: relative, forward-slash separated, no traversal, no drive letters.
func unsafeEpicPath(path string) error {
	clean := filepath.ToSlash(path)
	if clean == "" || clean == "." || clean == "/" || strings.HasPrefix(clean, "/") {
		return fmt.Errorf("epic: unsafe file path %q", path)
	}
	if len(clean) >= 2 && clean[1] == ':' {
		return fmt.Errorf("epic: unsafe file path %q", path)
	}
	for _, part := range strings.Split(clean, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("epic: unsafe file path %q", path)
		}
	}
	return nil
}

// platformName maps this project's platform keys onto Epic's.
func platformName(p string) string {
	switch strings.ToLower(p) {
	case "linux":
		return "Linux"
	case "macos", "mac":
		return "Mac"
	default:
		return "Windows"
	}
}

// LatestBuild resolves the build label Epic would serve, so an update check can answer
// without decoding anything.
func (c *Client) LatestBuild(ctx context.Context, productID, platform string) (store.BuildInfo, error) {
	if !ValidProductID(productID) {
		return store.BuildInfo{}, store.Configf("an Epic product id is <namespace>/<catalogItemId>")
	}
	namespace, catalogItemID, _ := strings.Cut(productID, "/")
	asset, tried, err := c.resolveBuild(ctx, platformName(platform), namespace, catalogItemID)
	if err != nil {
		return store.BuildInfo{}, err
	}
	if asset == nil {
		return store.BuildInfo{}, fmt.Errorf("epic: no build for %s (tried: %s)", productID, tried)
	}
	return store.BuildInfo{ID: asset.BuildVersion, VersionName: asset.Label}, nil
}
