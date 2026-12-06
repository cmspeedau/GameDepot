package metadata

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// gogCatalog is a trimmed real catalog answer: a game, a movie the provider must drop, and
// a row with nothing useful in it. GOG writes dates with dots and returns protocol-relative
// image URLs from the product endpoint but absolute ones from the catalog, so both shapes
// appear here.
const gogCatalog = `{"currentlyShownProductCount":3,"products":[
	{"id":"1207658930","slug":"the_witcher_2","title":"The Witcher 2: Assassins of Kings Enhanced Edition",
	 "productType":"game","developers":["CD PROJEKT RED"],"publishers":["CD PROJEKT RED"],
	 "genres":[{"name":"Role-playing","slug":"rpg"},{"name":"Action","slug":"action"},{"name":"","slug":"empty"}],
	 "releaseDate":"2012.04.17","coverVertical":"https://images.gog-statics.com/v.jpg",
	 "coverHorizontal":"https://images.gog-statics.com/h.png","logo":"https://images.gog-statics.com/watermark.png",
	 "galaxyBackgroundImage":"https://images.gog-statics.com/wide.jpg","storeLink":"https://www.gog.com/en/game/the_witcher_2"},
	{"id":"1873288224","title":"The Witcher 3: Wild Hunt","productType":"game",
	 "developers":["  "],"publishers":null,"genres":[],"releaseDate":"not a date","coverVertical":"",
	 "coverHorizontal":"https://images.gog-statics.com/h3.png"},
	{"id":"1903214552","title":"Witcher Cartography","productType":"movie"},
	{"id":"","title":"No Id","productType":"game"}]}`

const gogProductJSON = `{"id":1207658930,"title":"The Witcher 2: Assassins of Kings Enhanced Edition",
	"slug":"the_witcher_2","release_date":null,
	"images":{"background":"//images-1.gog-statics.com/bg.jpg","logo":"//images-1.gog-statics.com/logo.png"}}`

func gogForTest(t *testing.T, catalog, product string) *GOG {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/catalog":
			fmt.Fprint(w, catalog)
		case "/products/1207658930":
			fmt.Fprint(w, product)
		case "/products/999999999":
			http.NotFound(w, r)
		case "/products/888888888":
			fmt.Fprint(w, `{}`) // GOG answers an unknown code with an empty object, not a 404
		default:
			t.Errorf("unexpected request for %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	g := NewGOG(2 * time.Second)
	g.catalogURL = srv.URL + "/catalog"
	g.productURL = srv.URL + "/products/"
	g.client = srv.Client()
	return g
}

func TestGOGSearchKeepsGamesAndCarriesDetail(t *testing.T) {
	g := gogForTest(t, gogCatalog, "")
	hits, err := g.Search(context.Background(), "witcher")
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("hits = %d, want the two games only (%+v)", len(hits), hits)
	}
	first := hits[0]
	if first.ID != "1207658930" || !strings.HasPrefix(first.Title, "The Witcher 2") {
		t.Fatalf("first hit = %+v", first)
	}
	if first.Detail == nil {
		t.Fatal("a catalog row carries its detail, and dropping it loses the only public copy of it")
	}
	d := *first.Detail
	if d.Title != "The Witcher 2: Assassins of Kings Enhanced Edition" {
		t.Errorf("title = %q", d.Title)
	}
	if strings.Join(d.Developers, ",") != "CD PROJEKT RED" || strings.Join(d.Publishers, ",") != "CD PROJEKT RED" {
		t.Errorf("developers/publishers = %v / %v", d.Developers, d.Publishers)
	}
	if len(d.Genres) != 2 {
		t.Errorf("genres = %v, want the two named ones", d.Genres)
	}
	if d.ReleasedAt == nil || d.ReleasedAt.Year() != 2012 || d.ReleasedAt.Month() != time.April {
		t.Errorf("released = %v, want 2012-04-17 parsed from the dotted form", d.ReleasedAt)
	}
	if d.CoverURL != "https://images.gog-statics.com/wide.jpg" {
		t.Errorf("cover = %q, want the wide key-art JPEG rather than the 2 MB hero PNG", d.CoverURL)
	}
	if d.StoreURL != "https://www.gog.com/en/game/the_witcher_2" {
		t.Errorf("store url = %q", d.StoreURL)
	}
	// The second row has blank developers, no genres and an unparseable date: all three
	// must come back empty rather than invented.
	second := *hits[1].Detail
	if len(second.Developers) != 0 || len(second.Genres) != 0 || second.ReleasedAt != nil {
		t.Errorf("empty fields were filled in: %+v", second)
	}
	// With no background image the hero is still better than nothing.
	if second.CoverURL != "https://images.gog-statics.com/h3.png" {
		t.Errorf("fallback cover = %q, want the hero when the background is absent", second.CoverURL)
	}
}

func TestGOGSearchEmptyQuerySkipsRequest(t *testing.T) {
	g := gogForTest(t, gogCatalog, "")
	hits, err := g.Search(context.Background(), "   ")
	if err != nil || hits != nil {
		t.Fatalf("hits = %v, err = %v, want nothing and no request", hits, err)
	}
}

// TestGOGSearchRanksTitleMatchesFirst guards the ranking against the one production behaviour
// that makes the catalog unusable as a lookup: GOG sorts by popularity, so a specific search
// returns the right title last.
func TestGOGSearchRanksTitleMatchesFirst(t *testing.T) {
	const body = `{"products":[
		{"id":"1","title":"Witch's Puzzle Game","productType":"game"},
		{"id":"2","title":"Reigns: The Witcher","productType":"game"},
		{"id":"3","title":"Butcher","productType":"game"},
		{"id":"1207658930","title":"The Witcher 2: Assassins of Kings Enhanced Edition","productType":"game"},
		{"id":"4","title":"The Witcher 3: Wild Hunt","productType":"game"}]}`
	g := gogForTest(t, body, "")
	hits, err := g.Search(context.Background(), "witcher 2")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 5 {
		t.Fatalf("hits = %d, want all five games", len(hits))
	}
	if hits[0].ID != "1207658930" {
		t.Errorf("first hit = %s (%q), want the title that contains the whole query", hits[0].ID, hits[0].Title)
	}
	// Non-games are dropped rather than ranked.
	for _, h := range hits {
		if h.ID == "movie" {
			t.Error("a movie reached the candidate list")
		}
	}
}

// TestGOGFetchUsesSearchedRow is the point of the cache: the fields GOG publishes only
// inside a catalog search must still be there when the operator clicks the result.
func TestGOGFetchUsesSearchedRow(t *testing.T) {
	g := gogForTest(t, gogCatalog, "")
	if _, err := g.Search(context.Background(), "witcher"); err != nil {
		t.Fatal(err)
	}
	game, err := g.Fetch(context.Background(), "1207658930")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(game.Genres) != 2 || len(game.Developers) != 1 {
		t.Fatalf("fetched game lost the searched detail: %+v", game)
	}
	if game.Summary != "" || game.Description != "" {
		t.Error("the catalog publishes no blurb, so neither field may be invented")
	}
}

func TestGOGFetchBasicsFromProductEndpoint(t *testing.T) {
	g := gogForTest(t, `{"products":[]}`, gogProductJSON)
	game, err := g.Fetch(context.Background(), "1207658930")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if game.Title == "" {
		t.Error("title missing")
	}
	if game.CoverURL != "https://images-1.gog-statics.com/bg.jpg" {
		t.Errorf("cover = %q, want the protocol-relative background upgraded to https, not the 100x60 logo", game.CoverURL)
	}
	if game.StoreURL != "https://www.gog.com/game/the_witcher_2" {
		t.Errorf("store url = %q", game.StoreURL)
	}
	if game.ReleasedAt != nil {
		t.Errorf("released = %v, want absent for a null release_date", game.ReleasedAt)
	}
}

func TestGOGFetchRejectsBadIDBeforeRequest(t *testing.T) {
	g := gogForTest(t, "", "")
	// Anything that is not decimal must fail here, not reach the URL builder.
	for _, bad := range []string{"", "  ", "../secrets", "1 OR 1=1", "12;drop"} {
		if _, err := g.Fetch(context.Background(), bad); err == nil {
			t.Errorf("Fetch(%q) succeeded, want a shape error", bad)
		}
	}
}

func TestGOGFetchUnknownProductIsNotFound(t *testing.T) {
	g := gogForTest(t, "", `{}`)
	if _, err := g.Fetch(context.Background(), "888888888"); !errors.Is(err, ErrNotFound) {
		t.Errorf("an empty product object = %v, want ErrNotFound", err)
	}
	// A 404 is the same answer, not a transport failure.
	if _, err := g.Fetch(context.Background(), "999999999"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a 404 = %v, want ErrNotFound", err)
	}
}

func TestGOGCacheIsBounded(t *testing.T) {
	g := gogForTest(t, gogCatalog, "")
	for i := 0; i < gogCacheBound+5; i++ {
		g.remember(fmt.Sprintf("%d", i), Game{Title: "x"})
	}
	g.mu.Lock()
	size := len(g.found)
	g.mu.Unlock()
	if size > gogCacheBound {
		t.Fatalf("cache grew to %d entries, bound is %d", size, gogCacheBound)
	}
}

func TestGOGImageAcceptsOnlyAbsoluteURLs(t *testing.T) {
	for in, want := range map[string]string{
		"https://images.gog-statics.com/a.jpg": "https://images.gog-statics.com/a.jpg",
		"//images.gog-statics.com/a.jpg":       "https://images.gog-statics.com/a.jpg",
		"http://images.gog-statics.com/a.jpg":  "",
		"":                                     "",
		"javascript:alert(1)":                  "",
	} {
		if got := gogImage(in); got != want {
			t.Errorf("gogImage(%q) = %q, want %q", in, got, want)
		}
	}
}
