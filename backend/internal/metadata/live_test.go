package metadata_test

import (
	"context"
	"errors"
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
