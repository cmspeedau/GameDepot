package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

// TestDepotObjectRangeResponse covers the depot object route at the HTTP level, which the
// parseRange table cannot reach: the status codes, the two headers that make a range
// legal, and the one header that must never appear on a response.
func TestDepotObjectRangeResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := testConfig()
	dir := t.TempDir()
	cfg.DataDir = dir
	s := New(cfg, nil)

	body := make([]byte, 120)
	for i := range body {
		body[i] = byte(i)
	}
	sum := sha256.Sum256(body)
	shaHex := hex.EncodeToString(sum[:])
	path := filepath.Join(dir, "depot", "objects", shaHex[:2], shaHex)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}

	serve := func(rangeHeader string) *httptest.ResponseRecorder {
		r := gin.New()
		r.GET("/api/v1/depot/objects/:sha256", s.handleDepotObject)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/depot/objects/"+shaHex, nil)
		if rangeHeader != "" {
			req.Header.Set("Range", rangeHeader)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	full := serve("")
	if full.Code != http.StatusOK {
		t.Fatalf("whole read status = %d, want 200", full.Code)
	}
	if full.Body.Len() != len(body) {
		t.Errorf("whole read returned %d bytes, want %d", full.Body.Len(), len(body))
	}
	if full.Header().Get("Accept-Ranges") != "bytes" {
		t.Error("a depot object must advertise range support")
	}
	if v := full.Header().Get("Content-Range"); v != "" {
		t.Errorf("a whole-object read must not carry Content-Range, got %q", v)
	}

	partial := serve("bytes=10-19")
	if partial.Code != http.StatusPartialContent {
		t.Fatalf("range status = %d, want 206", partial.Code)
	}
	if !bytes.Equal(partial.Body.Bytes(), body[10:20]) {
		t.Errorf("range body = %q, want the 10 bytes at offset 10", partial.Body.String())
	}
	if v := partial.Header().Get("Content-Range"); v != "bytes 10-19/120" {
		t.Errorf("Content-Range = %q, want %q", v, "bytes 10-19/120")
	}
	// Range is a request header. Echoing it on the response is a conformance error, and
	// an intermediary that honours it can read the body as a partial of a partial.
	if v := partial.Header().Get("Range"); v != "" {
		t.Errorf("Range must not appear on the response, got %q", v)
	}

	unsat := serve("bytes=500-600")
	if unsat.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("unsatisfiable status = %d, want 416", unsat.Code)
	}
	if v := unsat.Header().Get("Content-Range"); v != "bytes */120" {
		t.Errorf("416 Content-Range = %q, want the unsatisfied-range form", v)
	}

	// An object the depot does not have is a 404, not an empty 200.
	{
		r := gin.New()
		r.GET("/api/v1/depot/objects/:sha256", s.handleDepotObject)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
			"/api/v1/depot/objects/"+strings.Repeat("0", 64), nil))
		if w.Code != http.StatusNotFound {
			t.Errorf("absent object status = %d, want 404", w.Code)
		}
	}
}
