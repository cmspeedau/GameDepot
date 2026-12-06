package metadata_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cmspeedau/gamedepot/internal/metadata"
)

// Live check against the production Steam storefront, gated behind
// GAMEDEPOT_LIVE_METADATA=1.
//
// The unit tests in steam_test.go speak to recorded payloads served by httptest, which
// means they cannot catch the storefront changing shape under us — the id arriving as a
// string instead of a number, or header_image moving to a different key. Those are the
// failures that would make every lookup silently return empty fields rather than
// error. Neither endpoint needs an account or a key, so this is cheap to run.
//
// The app is Timberborn (1062090): a long-lived title with a developer, a publisher,
// genres and a release date.
func TestLiveSteamSearchAndFetch(t *testing.T) {
	if os.Getenv("GAMEDEPOT_LIVE_METADATA") != "1" {
		t.Skip("set GAMEDEPOT_LIVE_METADATA=1 to check against the production Steam storefront")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	const appID = "1062090"
	provider := metadata.NewSteam(10 * time.Second)
	if provider.Name() != "steam" {
		t.Fatalf("Name() = %q", provider.Name())
	}

	hits, err := provider.Search(ctx, "Timberborn")
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	var id string
	for _, h := range hits {
		if h.Title == "Timberborn" {
			id = h.ID
			break
		}
	}
	// The storefront returns bundles and DLC alongside the app; a wrong pick here means
	// the type filter stopped working.
	if id != appID {
		t.Fatalf("search resolved Timberborn to %q, want %s: %+v", id, appID, hits)
	}

	g, err := provider.Fetch(ctx, id)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if g.Title != "Timberborn" {
		t.Errorf("Title = %q", g.Title)
	}
	if strings.TrimSpace(g.Description) == "" && strings.TrimSpace(g.Summary) == "" {
		t.Error("neither summary nor description came back")
	}
	if len(g.Developers) == 0 {
		t.Error("no developers came back")
	}
	if len(g.Publishers) == 0 {
		t.Error("no publishers came back")
	}
	if len(g.Genres) == 0 {
		t.Error("no genres came back")
	}
	if g.ReleasedAt == nil || g.ReleasedAt.Year() < 2000 {
		t.Errorf("ReleasedAt = %v", g.ReleasedAt)
	}
	// The cover is fetched into the object store over https only, so a scheme change
	// here would quietly drop every imported cover.
	if !strings.HasPrefix(g.CoverURL, "https://") {
		t.Errorf("CoverURL = %q, want https", g.CoverURL)
	}
	if !strings.HasPrefix(g.StoreURL, "https://store.steampowered.com/app/") {
		t.Errorf("StoreURL = %q", g.StoreURL)
	}
	t.Logf("steam: %s (%s) dev=%v pub=%v genres=%v released=%v cover=%s",
		g.Title, id, g.Developers, g.Publishers, g.Genres, g.ReleasedAt, g.CoverURL)

	// A delisted id must read as "no such app", not as a transport failure.
	if _, err := provider.Fetch(ctx, "999999999"); !errors.Is(err, metadata.ErrNotFound) {
		t.Errorf("fetch of a missing app = %v, want ErrNotFound", err)
	}
}

// TestLiveGOGSearchAndFetch checks the storefront catalog behind the GOG metadata provider,
// gated behind GAMEDEPOT_LIVE_METADATA=1 like the Steam probe.
//
// It exists because the whole provider rests on one measured fact about GOG: the rich fields
// (developers, publishers, genres, dotted release dates, covers) are published only inside
// catalog search results, and there is no public by-id detail endpoint. The by-id endpoint
// answers a subset, an unknown code answers an empty object rather than a 404, and a slug
// derived query is not reliable enough to build on. If GOG changes any of that, this is
// where it shows up.
//
// The product is The Witcher 2 Enhanced Edition (1207658930), the same title the GOG store
// probes in internal/store/gog use.
func TestLiveGOGSearchAndFetch(t *testing.T) {
	if os.Getenv("GAMEDEPOT_LIVE_METADATA") != "1" {
		t.Skip("set GAMEDEPOT_LIVE_METADATA=1 to check against the production GOG storefront")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	const productID = "1207658930"
	provider := metadata.NewGOG(15 * time.Second)
	if provider.Name() != "gog" {
		t.Fatalf("Name() = %q", provider.Name())
	}

	hits, err := provider.Search(ctx, "witcher 2")
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("the storefront catalog answered no games")
	}
	var target *metadata.Game
	rank := -1
	for i, h := range hits {
		if h.ID == productID {
			candidate := h
			target = candidate.Detail
			rank = i
			break
		}
	}
	// GOG's own ordering puts this title last of twenty, behind witch-themed puzzle games.
	// Ranking by title match is what brings it into the list a human actually reads.
	if target == nil {
		t.Fatalf("search did not return %s among %d hits: %+v", productID, len(hits), hits)
	}
	if rank > 2 {
		t.Errorf("the exact product landed at rank %d; title ranking is not promoting it", rank)
	}
	if !strings.Contains(target.Title, "The Witcher 2") {
		t.Errorf("Title = %q", target.Title)
	}
	if len(target.Developers) == 0 {
		t.Error("no developers, which is the field this provider exists for")
	}
	if len(target.Genres) == 0 {
		t.Error("no genres")
	}
	if target.ReleasedAt == nil || target.ReleasedAt.Year() != 2011 && target.ReleasedAt.Year() != 2012 {
		t.Errorf("ReleasedAt = %v, want the 2011/2012 store date parsed from 2012.04.17", target.ReleasedAt)
	}
	if !strings.HasPrefix(target.CoverURL, "https://") {
		t.Errorf("CoverURL = %q, want https for the object importer", target.CoverURL)
	}
	// The reason the wide key-art JPEG is preferred over the storefront hero: both are the
	// same artwork, but the hero is a 2 MB PNG for a slot the client renders about 460x215.
	// A cover that big, times a whole library, is wasted disk on a homelab box.
	coverReq, err := http.NewRequestWithContext(ctx, http.MethodGet, target.CoverURL, nil)
	if err != nil {
		t.Fatalf("cover request: %v", err)
	}
	coverReq.Header.Set("User-Agent", "GameDepot/1.0")
	coverResp, err := http.DefaultClient.Do(coverReq)
	if err != nil {
		t.Fatalf("cover fetch: %v", err)
	}
	defer coverResp.Body.Close()
	coverBody, err := io.ReadAll(io.LimitReader(coverResp.Body, 16<<20))
	if err != nil {
		t.Fatalf("cover read: %v", err)
	}
	if coverResp.StatusCode != http.StatusOK {
		t.Fatalf("cover status = %s", coverResp.Status)
	}
	if len(coverBody) > 1<<20 {
		t.Errorf("cover is %d bytes, want under 1 MB", len(coverBody))
	}
	t.Logf("gog cover: %s, %d bytes", coverResp.Header.Get("Content-Type"), len(coverBody))
	if !strings.HasPrefix(target.StoreURL, "https://www.gog.com/") {
		t.Errorf("StoreURL = %q", target.StoreURL)
	}
	t.Logf("gog: %s (%s) dev=%v pub=%v genres=%v released=%v cover=%s",
		target.Title, productID, target.Developers, target.Publishers, target.Genres, target.ReleasedAt, target.CoverURL)

	// The apply that follows a search must find the same record, not a thinner one.
	fetched, err := provider.Fetch(ctx, productID)
	if err != nil {
		t.Fatalf("fetch after search: %v", err)
	}
	if len(fetched.Genres) != len(target.Genres) || len(fetched.Developers) == 0 {
		t.Errorf("fetch lost the searched detail: %+v", fetched)
	}

	// A cold provider has only the product endpoint to go on, and must still return a
	// usable row rather than an error.
	cold := metadata.NewGOG(15 * time.Second)
	basics, err := cold.Fetch(ctx, productID)
	if err != nil {
		t.Fatalf("cold fetch: %v", err)
	}
	if !strings.Contains(basics.Title, "The Witcher 2") {
		t.Errorf("cold title = %q", basics.Title)
	}
	if !strings.HasPrefix(basics.CoverURL, "https://") {
		t.Errorf("cold cover = %q, want protocol-relative upgraded to https", basics.CoverURL)
	}
	t.Logf("gog cold: title=%q cover=%q store=%q", basics.Title, basics.CoverURL, basics.StoreURL)

	// An unknown product code has to read as absent, whatever shape GOG uses to say so.
	if _, err := cold.Fetch(ctx, "999999999"); !errors.Is(err, metadata.ErrNotFound) {
		t.Errorf("unknown product = %v, want ErrNotFound", err)
	}
	// And an id that is not decimal must never reach a URL.
	if _, err := cold.Fetch(ctx, "../etc/passwd"); err == nil {
		t.Error("a non-numeric id was accepted")
	}
}
