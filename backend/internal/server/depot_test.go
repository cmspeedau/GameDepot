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
	"github.com/cmspeedau/gamedepot/internal/tasks"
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

// TestReleasesPageRenders covers the page the verify route has redirected to since it was
// written and that did not exist — an integrity check appeared to work, then landed on a
// 404 — and the byte formatter the list depends on.
func TestReleasesPageRenders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	gameID := uuid.New()
	digest := strings.Repeat("ab", 32)
	rows := []releaseView{
		{
			ID: uuid.NewString(), GameID: gameID.String(), Digest: digest,
			GameName: "Timberborn", GameSlug: "timberborn", VersionName: "1.2.0",
			VersionPlatform: "linux", Size: 10_486_063, Files: 3, Objects: 5,
			PublishedAt: "2026-12-07T06:41:00Z", PublishedBy: "admin",
		},
		{
			ID: uuid.NewString(), GameID: uuid.NewString(), Digest: strings.Repeat("cd", 32),
			GameName: "Small Thing", VersionName: "1.0", VersionPlatform: "windows",
			Size: 940, Files: 1, Objects: 1, PublishedAt: "2026-12-06T23:10:00Z",
		},
	}

	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "releases.html", gin.H{
		"Title": "Releases", "Releases": rows, "Page": 1, "Pages": 3, "Total": 42,
		"Search": "tim", "Prev": 0, "Next": 2, "CSRF": "token-abc",
	}); err != nil {
		t.Fatalf("releases.html: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		// The row links the game, not the release id — the first draft got this wrong.
		`href="/dashboard/games/` + gameID.String() + `"`,
		"Timberborn",
		"1.2.0",
		"linux",
		"10 MB",
		"940 B",
		`action="/dashboard/releases/` + digest + `/verify"`,
		`name="_csrf" value="token-abc"`,
		"42 releases",
		"page 1 of 3",
		"Publish release",
		"—", // a release with no publisher falls back to a dash, not an empty cell
	} {
		if !strings.Contains(out, want) {
			t.Errorf("releases page missing %q", want)
		}
	}
	// The digest is truncated for reading but the full value stays reachable.
	if strings.Count(out, digest) < 2 {
		t.Error("the full digest must remain in the markup, not only the truncated form")
	}
	// Page 1 must not offer a backwards link to page 0.
	if strings.Contains(out, "page=0") {
		t.Error("page 1 must not link backwards")
	}
	if !strings.Contains(out, "q=tim") {
		t.Error("pagination must keep the active search")
	}

	// Empty, with and without a search, says different things.
	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "releases.html", gin.H{
		"Title": "Releases", "Releases": []releaseView{}, "Page": 1, "Pages": 0,
		"Total": 0, "Prev": 0, "Next": 0, "CSRF": "t",
	}); err != nil {
		t.Fatalf("empty releases: %v", err)
	}
	if !strings.Contains(buf.String(), "Nothing published yet") {
		t.Error("an empty depot must say so and point at Publish")
	}
}

func TestTasksPageRenders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	rows := []taskRow{
		{ID: uuid.NewString(), Kind: "ingest", Target: "gog:1001:windows", State: "running",
			Running: true, Pct: 42, Updated: "7 Dec 2026, 19:12", Ago: "just now"},
		{ID: uuid.NewString(), Kind: "publish", State: "failed", Failed: true, Pct: 30,
			Updated: "7 Dec 2026, 18:02", Ago: "1 h ago"},
		{ID: uuid.NewString(), Kind: "integrity", State: "done", Done: true, Pct: 100,
			Updated: "7 Dec 2026, 17:00", Ago: "2 h ago"},
	}
	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "tasks.html", gin.H{
		"Title": "Tasks", "Tasks": rows, "CSRF": "token-abc",
	}); err != nil {
		t.Fatalf("tasks.html: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"ingest", "gog:1001:windows", "running", "failed", "done", "width: 42%", "just now",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("tasks page missing %q", want)
		}
	}
	if !strings.Contains(out, `href="/dashboard/tasks/`) {
		t.Error("a task row must link to its own page")
	}
	// The list is in-memory only, so the page has to say that rather than let an
	// operator read an empty table as "nothing ever ran".
	if !strings.Contains(out, "restart clears this list") {
		t.Error("the task list must state that a restart clears it")
	}

	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "tasks.html", gin.H{
		"Title": "Tasks", "Tasks": []taskRow{}, "CSRF": "t",
	}); err != nil {
		t.Fatalf("empty tasks: %v", err)
	}
	if !strings.Contains(buf.String(), "Nothing is running") {
		t.Error("an empty task list must say so and name what would appear")
	}
}

// TestTaskPageLinksBackToTheList covers the dead end that prompted the list: the
// redirect that lands on a task page offered no way out.
func TestTaskPageLinksBackToTheList(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "task.html", gin.H{
		"Title": "Task", "CSRF": "t", "Running": true,
		"Task": tasks.View{ID: uuid.New(), Kind: "ingest", State: tasks.StateRunning},
	}); err != nil {
		t.Fatalf("task.html: %v", err)
	}
	if !strings.Contains(buf.String(), `href="/dashboard/tasks"`) {
		t.Error("a task page must link back to the list")
	}
}

// TestTaskPollingStopsWhenThereIsNothingLeftToPoll covers both ways the page asked
// forever: a finished task with nothing left to report, and a task the process no longer
// has. The second was measured at 101 requests against 404s in one browser tab, because
// htmx does not swap on an error status and so never drops the trigger.
func TestTaskPollingStopsWhenThereIsNothingLeftToPoll(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "task.html", gin.H{
		"Title": "Task", "CSRF": "t", "Running": false,
		"Task": tasks.View{ID: uuid.New(), Kind: "ingest", State: tasks.StateDone, Progress: 1},
	}); err != nil {
		t.Fatalf("finished task: %v", err)
	}
	if strings.Contains(buf.String(), "hx-get") {
		t.Error("a finished task must not keep polling")
	}

	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "task.html", gin.H{
		"Title": "Task", "CSRF": "t", "Running": true,
		"Task": tasks.View{ID: uuid.New(), Kind: "ingest", State: tasks.StateRunning},
	}); err != nil {
		t.Fatalf("running task: %v", err)
	}
	if !strings.Contains(buf.String(), `hx-trigger="every 2s"`) {
		t.Error("a running task must poll")
	}

	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "task_gone", gin.H{"TaskID": "e0c484ff-1"}); err != nil {
		t.Fatalf("task_gone: %v", err)
	}
	out := buf.String()
	if strings.Contains(out, "hx-get") {
		t.Error("the task-gone fragment must not restart the poll")
	}
	for _, want := range []string{"Task no longer tracked", "e0c484ff-1", `/dashboard/tasks`} {
		if !strings.Contains(out, want) {
			t.Errorf("task-gone fragment missing %q", want)
		}
	}
}

func TestEtaReadsTheProgress(t *testing.T) {
	running := func(p float64, age time.Duration) tasks.View {
		return tasks.View{State: tasks.StateRunning, Progress: p, CreatedAt: time.Now().Add(-age)}
	}
	if got := eta(running(0.5, 10*time.Minute)); got != "10 min left" {
		t.Errorf("half done in 10 min = %q, want %q", got, "10 min left")
	}
	if got := eta(running(0.25, 2*time.Minute)); got != "6 min left" {
		t.Errorf("quarter done in 2 min = %q, want %q", got, "6 min left")
	}
	// A countdown must not print "0 min left", which is what the playtime formatter
	// deliberately does for sub-minute spans.
	if got := eta(running(0.999, 10*time.Minute)); got != "under a minute left" {
		t.Errorf("nearly finished = %q, want %q", got, "under a minute left")
	}
	for name, v := range map[string]tasks.View{
		"no progress yet": {State: tasks.StateRunning, Progress: 0, CreatedAt: time.Now()},
		"finished":        {State: tasks.StateDone, Progress: 1, CreatedAt: time.Now()},
		"failed":          {State: tasks.StateFailed, Progress: 0.4, CreatedAt: time.Now()},
		"queued":          {State: tasks.StateQueued, Progress: 0.1, CreatedAt: time.Now()},
	} {
		if got := eta(v); got != "" {
			t.Errorf("eta(%s) = %q, want empty rather than a guess", name, got)
		}
	}
}

func TestTaskPageShowsFilesAndEta(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	view := tasks.View{
		ID: uuid.New(), Kind: "ingest", State: tasks.StateRunning, Progress: 0.5,
		// Half done after ten minutes, so the estimate has something real to divide.
		CreatedAt: time.Now().Add(-10 * time.Minute),
		FilesDone: 745, BytesDone: 1 << 30,
		Recent: []tasks.CompletedFile{
			{Path: "Timberborn_Data/Resources/tuanche.dat", Size: 1048576},
			{Path: "Timberborn.exe", Size: 3200},
		},
	}
	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "task.html", gin.H{
		"Title": "Task", "CSRF": "t", "Running": true, "Eta": eta(view), "Task": view,
	}); err != nil {
		t.Fatalf("task page: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"Files downloaded", "Timberborn.exe", "tuanche.dat", "1 MB", "3 kB",
		"745 file(s) complete", "estimated 10 min left",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("task page missing %q", want)
		}
	}
	// The tail is not the whole tree, and the page must not imply it is.
	if !strings.Contains(out, "rolling tail") {
		t.Error("the file list must say it is a tail, not the full tree")
	}
}

func TestTasksListShowsFilesAndRemaining(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	rows := []taskRow{{
		ID: uuid.NewString(), Kind: "ingest", Target: "gog:1711765822:windows",
		State: "running", Running: true, Pct: 50, Eta: "10 min left", Files: 745,
		Updated: "7 Dec 2026, 19:53", Ago: "just now",
	}}
	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "tasks.html", gin.H{
		"Title": "Tasks", "Tasks": rows, "CSRF": "t",
	}); err != nil {
		t.Fatalf("tasks list: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"Files", "Remaining", "745", "10 min left"} {
		if !strings.Contains(out, want) {
			t.Errorf("task list missing %q", want)
		}
	}
	// A finished or unreported task shows a dash, never a zero that reads as no files.
	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "tasks.html", gin.H{
		"Title": "Tasks", "Tasks": []taskRow{{ID: "x", Kind: "publish", State: "done", Done: true, Pct: 100}},
	}); err != nil {
		t.Fatalf("done task row: %v", err)
	}
	if strings.Contains(buf.String(), ">0<") {
		t.Error("a task with no file reports must show a dash, not 0")
	}
}
