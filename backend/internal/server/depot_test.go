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
)

// TestLibrariesPageRenders keeps the scan surface honest (ADR-0003): the page is the only
// way into the scan route, so a broken link or an unreachable detection list would leave
// version detection undiscoverable.
func TestLibrariesPageRenders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	libraryID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	key := uuid.UUID(libraryID.Bytes).String()
	seen, _ := time.Parse("2006-01-02 15:04", "2026-12-06 09:15")
	detection := db.ListLibraryDetectionsRow{
		LibraryID: libraryID, GameID: pgtype.UUID{Bytes: uuid.New(), Valid: true},
		VersionID:   pgtype.UUID{Bytes: uuid.New(), Valid: true},
		Executable:  "Game.app/Contents/MacOS/Game",
		Path:        "/library/Game.app/Contents/MacOS/Game",
		Size:        4096,
		LastSeenAt:  pgtype.Timestamptz{Time: seen, Valid: true},
		LibraryName: "Steam library", GameName: "Timberborn", VersionName: "1.0",
	}

	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "libraries.html", gin.H{
		"Title": "Libraries",
		"Libraries": []db.Library{
			{ID: libraryID, Name: "Steam library", Path: "/library", Kind: "directory"},
			{ID: pgtype.UUID{Bytes: uuid.New(), Valid: true}, Name: "Empty", Path: "/empty", Kind: "directory"},
		},
		"Detections": map[string][]db.ListLibraryDetectionsRow{key: {detection}},
		"Scanning":   true,
		"CSRF":       "token-abc",
	}); err != nil {
		t.Fatalf("libraries.html: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		`href="/dashboard/libraries/` + key + `/scan"`,
		"Scan now",
		"Steam library",
		"/library",
		"Timberborn",
		"1.0",
		"/library/Game.app/Contents/MacOS/Game",
		"seen 2026-12-06 09:15",
		"No catalog version detected here yet",
		"Scans also run automatically",
		`name="_csrf" value="token-abc"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("libraries page missing %q", want)
		}
	}

	// With the schedule off the page has to say how to turn it on, because the interval
	// defaults to off and an operator who finds nothing listed needs to know why.
	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "libraries.html", gin.H{
		"Title":      "Libraries",
		"Libraries":  []db.Library{{ID: libraryID, Name: "Steam library", Path: "/library", Kind: "directory"}},
		"Detections": map[string][]db.ListLibraryDetectionsRow{},
		"Scanning":   false,
		"CSRF":       "token-abc",
	}); err != nil {
		t.Fatalf("scan off: %v", err)
	}
	out = buf.String()
	if !strings.Contains(out, "Automatic scanning is off") || !strings.Contains(out, "GAMEDEPOT_SCAN_INTERVAL") {
		t.Error("an unscheduled instance must be told how to schedule scans")
	}
	if strings.Contains(out, "seen 2026-12-06") {
		t.Error("detections for another library must not leak into this one")
	}
	// The scan link stays available even with nothing found yet.
	if !strings.Contains(out, "Scan now") {
		t.Error("the on-demand scan must stay reachable")
	}
}
