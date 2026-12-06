package metadata

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	gogCatalogURL = "https://catalog.gog.com/v1/catalog"
	gogProductURL = "https://api.gog.com/products/"

	gogMaxSearchBytes  = 2 << 20
	gogMaxProductBytes = 1 << 20
	gogMaxResults      = 10

	// A search result is kept only long enough for the operator to click one of it.
	gogCacheTTL   = 30 * time.Minute
	gogCacheBound = 256
)

// gogIDPattern guards the product endpoint: GOG product codes are decimal, so a value
// pasted into the lookup form cannot smuggle a path or query into the request.
var gogIDPattern = regexp.MustCompile(`^[0-9]{1,20}$`)

// GOG reads the public storefront APIs and needs no key and no account, which is why it can
// be offered next to Steam without asking the operator for credentials. It is a different
// shape of source though, and the difference is the reason for the cache below.
type GOG struct {
	catalogURL string
	productURL string
	client     *http.Client

	mu    sync.Mutex
	found map[string]cachedGame
}

type cachedGame struct {
	game Game
	at   time.Time
}

// NewGOG builds a provider with a per-request timeout. A non-positive timeout becomes five
// seconds so a misconfiguration cannot hang a request forever.
func NewGOG(timeout time.Duration) *GOG {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &GOG{
		catalogURL: gogCatalogURL,
		productURL: gogProductURL,
		client:     &http.Client{Timeout: timeout},
		found:      map[string]cachedGame{},
	}
}

func (g *GOG) Name() string { return "gog" }

// gogProduct is the catalog's view of a product, which is the only place GOG publishes the
// fields a catalog entry wants without a login.
type gogProduct struct {
	ID            string `json:"id"`
	Slug          string `json:"slug"`
	Title         string `json:"title"`
	ProductType   string `json:"productType"`
	Developers    []string
	Publishers    []string
	Genres        []struct{ Name string }
	ReleaseDate   string `json:"releaseDate"`
	CoverVertical string `json:"coverVertical"`
	CoverSquare   string `json:"coverHorizontal"`

	// GalaxyBackgroundImage is the wide key-art JPEG. The field name is GOG's own, from
	// the Galaxy client's asset set.
	GalaxyBackgroundImage string `json:"galaxyBackgroundImage"`
	StoreLink             string `json:"storeLink"`
}

// Search asks the storefront catalog for a term.
//
// The whole page is fetched and then ranked by how well each title matches the query,
// because GOG's own ordering is popularity-led: searching "witcher 2" answers twenty games
// with The Witcher 2 itself dead last, behind a dozen witch-themed puzzle titles. Someone
// choosing from ten rows needs the titles that actually contain what they typed first.
// Games only: the catalog also answers movies, which cannot be installed.
func (g *GOG) Search(ctx context.Context, query string) ([]Candidate, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	u := g.catalogURL + "?page=1&pageSize=100&query=" + url.QueryEscape(q)
	body, err := g.get(ctx, u, gogMaxSearchBytes)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Products []gogProduct `json:"products"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("metadata: gog catalog: %w", err)
	}

	out := make([]Candidate, 0, len(payload.Products))
	for _, p := range rankGOG(payload.Products, q) {
		id := strings.TrimSpace(p.ID)
		title := strings.TrimSpace(p.Title)
		if id == "" || title == "" {
			continue
		}
		game := normalizeGOG(p)
		g.remember(id, game)
		out = append(out, Candidate{ID: id, Title: title, Detail: &game})
		if len(out) == gogMaxResults {
			break
		}
	}
	return out, nil
}

// rankGOG orders products by title relevance, dropping non-games. Ties keep the upstream
// order, so ranking can only promote a row, never scramble one that is already well placed.
func rankGOG(in []gogProduct, query string) []gogProduct {
	tokens := strings.Fields(strings.ToLower(query))
	type ranked struct {
		product gogProduct
		score   int
		order   int
	}
	list := make([]ranked, 0, len(in))
	for i, p := range in {
		if p.ProductType != "" && p.ProductType != "game" {
			continue
		}
		norm := strings.ToLower(gogTitleKey(p.Title))
		score := 0
		for _, token := range tokens {
			if strings.Contains(norm, token) {
				score++
			}
		}
		// Every token present and adjacent is the row the operator meant: "witcher 2"
		// matches "The Witcher 2: Assassins" whole, not one word at a time.
		if score == len(tokens) && strings.Contains(norm, strings.ToLower(gogTitleKey(query))) {
			score += len(tokens)
		}
		list = append(list, ranked{product: p, score: score, order: i})
	}
	sort.SliceStable(list, func(a, b int) bool {
		if list[a].score != list[b].score {
			return list[a].score > list[b].score
		}
		return list[a].order < list[b].order
	})
	out := make([]gogProduct, 0, len(list))
	for _, item := range list {
		out = append(out, item.product)
	}
	return out
}

// gogTitleKey strips the punctuation storefront titles carry (™, colons, dashes, tildes) so
// token comparison is about the words and not the decoration.
func gogTitleKey(in string) string {
	var b strings.Builder
	for _, r := range in {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else {
			b.WriteRune(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// normalizeGOG turns a catalog row into the shared shape. The catalog publishes no blurb,
// so Summary and Description stay empty and whatever the row already has survives an apply.
//
// The cover prefers the wide key-art JPEG over the storefront hero PNG: both are the same
// artwork at the same 1600x740-ish shape, but the hero is a 2 MB PNG for a slot the client
// renders about 460x215, and the only thing the hero adds is the title wordmark, which the
// library draws itself. The hero and then the portrait box art follow as fallbacks, since
// not every product carries a background image.
func normalizeGOG(p gogProduct) Game {
	cover := p.GalaxyBackgroundImage
	if cover == "" {
		cover = p.CoverSquare
	}
	if cover == "" {
		cover = p.CoverVertical
	}
	return Game{
		Title:      strings.TrimSpace(p.Title),
		Developers: cleanNames(p.Developers),
		Publishers: cleanNames(p.Publishers),
		Genres:     gogGenreNames(p.Genres),
		ReleasedAt: gogReleaseDate(p.ReleaseDate),
		CoverURL:   cover,
		StoreURL:   strings.TrimSpace(p.StoreLink),
	}
}

func gogGenreNames(in []struct{ Name string }) []string {
	out := make([]string, 0, len(in))
	for _, genre := range in {
		if name := strings.TrimSpace(genre.Name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// gogReleaseDate parses the storefront's dotted form. Anything unparseable is treated as
// absent rather than guessed, because a wrong year on a catalog row is worse than none.
func gogReleaseDate(raw string) *time.Time {
	for _, layout := range []string{"2006.01.02", "2006-01-02"} {
		if t, err := time.Parse(layout, strings.TrimSpace(raw)); err == nil {
			return &t
		}
	}
	return nil
}

// Fetch resolves one product id.
//
// GOG publishes its rich fields only inside catalog search results: the public
// /products/{id} record carries a title, a slug and images, and the detail endpoints that
// do have developers and genres answer with the storefront's HTML unless a logged-in token
// is attached. So a fetch that follows a search on this instance reads the cached row, and
// anything else falls back to those basics rather than failing.
func (g *GOG) Fetch(ctx context.Context, id string) (Game, error) {
	productID := strings.TrimSpace(id)
	if !gogIDPattern.MatchString(productID) {
		return Game{}, fmt.Errorf("metadata: %q is not a GOG product id", id)
	}
	if cached, ok := g.recall(productID); ok {
		return cached, nil
	}

	u := g.productURL + productID + "?lang=en-US&mediaType=json"
	body, err := g.get(ctx, u, gogMaxProductBytes)
	if err != nil {
		return Game{}, err
	}
	var payload struct {
		Title       string
		Slug        string
		ReleaseDate string `json:"release_date"`
		Images      map[string]string
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return Game{}, fmt.Errorf("metadata: gog product %s: %w", productID, err)
	}
	// GOG answers a known-bad id with an empty object rather than a 404, so the title is
	// what says whether anything is there.
	if strings.TrimSpace(payload.Title) == "" {
		return Game{}, ErrNotFound
	}

	game := Game{
		Title:      strings.TrimSpace(payload.Title),
		ReleasedAt: gogReleaseDate(payload.ReleaseDate),
		StoreURL:   "https://www.gog.com/game/" + url.PathEscape(payload.Slug),
	}
	// The by-id record names its art differently and carries no hero cover. "background" is
	// the wide key-art JPEG; "logo" and the icon set are a 100x60 wordmark and 128x128
	// squares, which would be stretched badly into a banner slot, so they are not offered.
	for _, key := range []string{"background", "coverHorizontal", "boxArt"} {
		if image := gogImage(payload.Images[key]); image != "" {
			game.CoverURL = image
			break
		}
	}
	return game, nil
}

// gogImage turns the protocol-relative URLs the product API returns into https ones, since
// the cover importer only accepts https.
func gogImage(raw string) string {
	raw = strings.TrimSpace(raw)
	switch {
	case strings.HasPrefix(raw, "https://"):
		return raw
	case strings.HasPrefix(raw, "//"):
		return "https:" + raw
	default:
		return ""
	}
}

func (g *GOG) get(ctx context.Context, rawURL string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	// GOG serves the storefront's HTML to a default Go user agent, which arrives here as a
	// JSON parse error rather than a useful message.
	req.Header.Set("User-Agent", "GameDepot/1.0 (+https://github.com/cmspeedau/GameDepot)")
	req.Header.Set("Accept", "application/json")
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("metadata: gog answered %s", resp.Status)
	}
	body, err := readLimited(resp.Body, limit)
	if err != nil {
		return nil, err
	}
	return body, nil
}

// remember keeps a searched row so the apply that follows it can still reach the fields the
// catalog only returns inside a search. Bounded and dated: it is a bridge across two
// requests, not a store.
func (g *GOG) remember(id string, game Game) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.found) >= gogCacheBound {
		g.found = map[string]cachedGame{}
	}
	g.found[id] = cachedGame{game: game, at: time.Now()}
}

func (g *GOG) recall(id string) (Game, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	entry, ok := g.found[id]
	if !ok || time.Since(entry.at) > gogCacheTTL {
		return Game{}, false
	}
	return entry.game, true
}
