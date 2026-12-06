package server

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	db "github.com/cmspeedau/gamedepot/internal/database/db"
	"github.com/cmspeedau/gamedepot/internal/metadata"
)

// TestGameMetadataFragmentRenders keeps the lookup results fragment honest: ADR-0003
// requires pages to be rendered in tests because html/template is not type checked, and
// a broken fragment would only show as an empty panel on the game page.
func TestGameMetadataFragmentRenders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)
	gameID := uuid.New()

	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "game_metadata_results.html", gin.H{
		"GameID":   gameID.String(),
		"Query":    "Timberborn",
		"Provider": "steam",
		"Hits": []metadata.Candidate{
			{ID: "1073980", Title: "Timberborn"},
			{ID: "1073981", Title: "Timberborn - Soundtrack"},
		},
		"CSRF": "token-abc",
	}); err != nil {
		t.Fatalf("game_metadata_results.html: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"Timberborn",
		"1073980",
		"2 match(es)",
		`action="/dashboard/games/` + gameID.String() + `/metadata/apply"`,
		`name="_csrf" value="token-abc"`,
		`name="id" value="1073980"`,
		"Apply",
		"stays editable",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metadata fragment missing %q", want)
		}
	}

	// A failed lookup says so and offers nothing to apply.
	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "game_metadata_results.html", gin.H{
		"GameID":   gameID.String(),
		"Query":    "Timberborn",
		"Provider": "steam",
		"Error":    "Lookup failed: steam answered 503",
	}); err != nil {
		t.Fatalf("error branch: %v", err)
	}
	if !strings.Contains(buf.String(), "Lookup failed") {
		t.Error("the failure branch must render the reason")
	}
	if strings.Contains(buf.String(), "<form") {
		t.Error("the failure branch must not offer an apply form")
	}

	// No match still points the operator at manual entry rather than an error.
	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "game_metadata_results.html", gin.H{
		"GameID":   gameID.String(),
		"Query":    "Nothing Known",
		"Provider": "steam",
	}); err != nil {
		t.Fatalf("empty branch: %v", err)
	}
	if !strings.Contains(buf.String(), "No steam match") {
		t.Error("an empty result set must say so")
	}
	if !strings.Contains(buf.String(), "by hand") {
		t.Error("an empty result set must point at manual entry")
	}

	// An empty query is idle, not an error.
	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "game_metadata_results.html", gin.H{
		"GameID":   gameID.String(),
		"Provider": "steam",
	}); err != nil {
		t.Fatalf("idle branch: %v", err)
	}
	if strings.Contains(buf.String(), "match(") {
		t.Error("an empty query must not claim matches")
	}
}

func gamePageData(provider string) gin.H {
	developer := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	tag := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	released, _ := time.Parse("2006-01-02", "2023-09-19")
	return gin.H{
		"Title": "Timberborn",
		"Game": db.Game{
			ID:               pgtype.UUID{Bytes: uuid.New(), Valid: true},
			Slug:             "timberborn",
			Name:             "Timberborn",
			Summary:          "A post-apocalyptic sandbox",
			ReleasedAt:       pgtype.Timestamptz{Time: released, Valid: true},
			MetadataProvider: provider,
			MetadataID:       "1073980",
		},
		"Versions":         []db.GameVersion{},
		"VersionLaunches":  []any{},
		"Companies":        []db.ListCompaniesForGameRow{{ID: developer, Name: "Syntax Error", Role: "developer"}},
		"Tags":             []db.Tag{{ID: tag, Slug: "survival", Name: "Survival"}},
		"AllCompanies":     []db.Company{{ID: developer, Name: "Syntax Error"}},
		"AllTags":          []db.Tag{{ID: tag, Slug: "survival", Name: "Survival"}},
		"DeveloperIDs":     map[string]bool{uuid.UUID(developer.Bytes).String(): true},
		"PublisherIDs":     map[string]bool{},
		"TagIDs":           map[string]bool{uuid.UUID(tag.Bytes).String(): true},
		"MetadataProvider": provider,
		"Recipe":           db.RunnerRecipe{},
		"RecipeProfile":    RunnerProfile{},
		"CSRF":             "token-abc",
	}
}

// TestGamePageMetadataPanelRenders covers both states of the game page: with a provider
// the lookup panel is wired to the search route, and without one the page says manual
// entry is available instead of offering a box that cannot work.
func TestGamePageMetadataPanelRenders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	var buf bytes.Buffer
	data := gamePageData("steam")
	if err := s.templates.ExecuteTemplate(&buf, "game.html", data); err != nil {
		t.Fatalf("game.html with a provider: %v", err)
	}
	out := buf.String()
	gameID := uuid.UUID(data["Game"].(db.Game).ID.Bytes).String()
	for _, want := range []string{
		`hx-get="/dashboard/games/` + gameID + `/metadata/search"`,
		`hx-target="#game-metadata-results"`,
		`hx-include="closest .metadata-lookup"`,
		`<span class="font-medium">steam</span>`,
		"From",
		"1073980",
		`name="released_at"`,
		`value="2023-09-19"`,
		`name="developers"`,
		`name="publishers"`,
		`name="tags"`,
		"Syntax Error",
		"Survival",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("game.html missing %q", want)
		}
	}
	// One configured source is not a choice worth a control.
	if strings.Contains(out, `<select name="p"`) {
		t.Error("a single provider must not render a source picker")
	}
	// The already-linked company and tag must come back selected, or saving the page
	// would silently drop them.
	if !strings.Contains(out, `value="`+uuid.UUID(data["AllCompanies"].([]db.Company)[0].ID.Bytes).String()+`" selected`) {
		t.Error("a linked developer must render selected")
	}

	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "game.html", gamePageData("")); err != nil {
		t.Fatalf("game.html without a provider: %v", err)
	}
	out = buf.String()
	if strings.Contains(out, "metadata/search") {
		t.Error("without a provider the page must not offer a lookup")
	}
	if !strings.Contains(out, "No metadata provider is configured") {
		t.Error("without a provider the page must explain the manual path")
	}
	if !strings.Contains(out, "Hand-entered") {
		t.Error("a game with no provenance must read as hand-entered")
	}
	// Manual entry stays available either way.
	for _, want := range []string{`name="released_at"`, `name="developers"`, `name="tags"`} {
		if !strings.Contains(out, want) {
			t.Errorf("manual fields missing without a provider: %q", want)
		}
	}
}

// TestCreateModeFragmentRenders covers the same fragment driven from the create page,
// where there is no game to apply onto: it must post a new entry instead, and carry the
// typed query so a match with no title still produces a nameable row.
func TestCreateModeFragmentRenders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "game_metadata_results.html", gin.H{
		"Query":    "Timberborn",
		"Create":   true,
		"Provider": "steam",
		"Hits": []metadata.Candidate{
			{ID: "1062090", Title: "Timberborn"},
		},
		"CSRF": "token-abc",
	}); err != nil {
		t.Fatalf("create-mode fragment: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		`action="/dashboard/games/from-metadata"`,
		`name="query" value="Timberborn"`,
		`name="id" value="1062090"`,
		"Create",
		"Creating copies",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("create-mode fragment missing %q", want)
		}
	}
	if strings.Contains(out, "metadata/apply") {
		t.Error("create mode must not point at the apply route")
	}

	// Apply mode stays the default and must not lose its game id.
	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "game_metadata_results.html", gin.H{
		"GameID":   "8d75ac0f-5950-4eb2-af9a-926e9e17baa1",
		"Query":    "Timberborn",
		"Provider": "steam",
		"Hits":     []metadata.Candidate{{ID: "1062090", Title: "Timberborn"}},
		"CSRF":     "token-abc",
	}); err != nil {
		t.Fatalf("apply-mode fragment: %v", err)
	}
	out = buf.String()
	if !strings.Contains(out, `action="/dashboard/games/8d75ac0f-5950-4eb2-af9a-926e9e17baa1/metadata/apply"`) {
		t.Error("apply mode must post to the game's apply route")
	}
	if !strings.Contains(out, ">Apply<") || strings.Contains(out, "from-metadata") {
		t.Error("apply mode must offer Apply, not Create")
	}
}

// TestGameFormPageMetadataPanelRenders covers the create page, the other half of looking a
// title up when a game is created rather than only afterwards.
func TestGameFormPageMetadataPanelRenders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "game_form.html", gin.H{
		"Title": "New game", "MetadataProvider": "steam", "CSRF": "token-abc",
	}); err != nil {
		t.Fatalf("game_form.html: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		`hx-get="/dashboard/metadata/search"`,
		`hx-target="#game-metadata-results"`,
		"Add from a storefront",
		"Or enter the details by hand",
		`action="/dashboard/games"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("create page missing %q", want)
		}
	}

	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "game_form.html", gin.H{
		"Title": "New game", "MetadataProvider": "", "CSRF": "token-abc",
	}); err != nil {
		t.Fatalf("create page without a provider: %v", err)
	}
	out = buf.String()
	if strings.Contains(out, "metadata/search") {
		t.Error("without a provider the create page must not offer a lookup")
	}
	// The hand-entry form is the fallback, so it has to stay the whole page.
	if !strings.Contains(out, `action="/dashboard/games"`) || !strings.Contains(out, `name="name"`) {
		t.Error("manual creation must still work with no provider configured")
	}
}

// TestMultipleProvidersAreSelectable covers the choice itself: with two sources enabled the
// page offers both, and a candidate row has to carry the source it came from or the apply
// would silently re-read the match from a different one.
func TestMultipleProvidersAreSelectable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)
	s.providers = []metadata.Provider{metadata.NewSteam(time.Second), metadata.NewGOG(time.Second)}
	s.metadata = s.providers[0]

	if got := s.providerNames(); len(got) != 2 || got[0] != "steam" || got[1] != "gog" {
		t.Fatalf("provider names = %v, want steam then gog", got)
	}
	// An unknown source falls back to the default rather than failing a stale page.
	if p := s.metadataProvider("discord"); p == nil || p.Name() != "steam" {
		t.Errorf("unknown provider resolved to %v, want the default", p)
	}
	if p := s.metadataProvider("gog"); p == nil || p.Name() != "gog" {
		t.Errorf("gog resolved to %v", p)
	}

	data := gamePageData("steam")
	data["Providers"] = s.providerNames()
	data["MetadataChoices"] = true
	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "game.html", data); err != nil {
		t.Fatalf("game.html with two providers: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		`<select name="p"`,
		`<option value="steam">`,
		`<option value="gog">`,
		"one of these sources",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("two-provider game page missing %q", want)
		}
	}

	// A candidate row records which source produced it.
	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "game_metadata_results.html", gin.H{
		"GameID":   "8d75ac0f-5950-4eb2-af9a-926e9e17baa1",
		"Query":    "witcher",
		"Provider": "gog",
		"Hits":     []metadata.Candidate{{ID: "1207658930", Title: "The Witcher 2"}},
		"CSRF":     "token-abc",
	}); err != nil {
		t.Fatalf("candidate fragment: %v", err)
	}
	if !strings.Contains(buf.String(), `name="provider" value="gog"`) {
		t.Error("a candidate must carry its source into the apply, or apply re-reads from the default")
	}
}
