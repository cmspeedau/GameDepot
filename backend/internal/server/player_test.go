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

func TestLibraryPageRenders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	cover := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	rows := []libraryRow{
		{
			ID: uuid.NewString(), Name: "Timberborn", Version: "1.2.0", VersionPlatform: "windows",
			Size: 4_212_000_000, PublishedAt: "6 Dec 2026, 06:41", Provenance: "steam",
			CoverObjectID: uuid.UUID(cover.Bytes).String(), InstalledOn: []string{"desktop-linux", "steam-deck"},
			Playtime: "39 h 33 min", LastPlayed: "7 Dec 2026, 09:14", SaveSlots: 3,
			SavesUpdated: "6 Dec 2026, 22:41", Compatibility: "works",
		},
		{
			ID: uuid.NewString(), Name: "Hollowpoint", Version: "1.0.3", VersionPlatform: "linux",
			Size: 2_340_000_000, Provenance: "library", OnServer: true, ServerLibrary: "Shared drive",
			SaveSlots: 0,
		},
	}

	var buf bytes.Buffer
	data := gin.H{
		"Title": "Library", "Games": rows, "Page": 1, "Pages": 4, "Total": 87,
		"Search": "", "Prev": 0, "Next": 2, "CSRF": "token-abc",
	}
	if err := s.templates.ExecuteTemplate(&buf, "library.html", data); err != nil {
		t.Fatalf("library.html: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"Timberborn", "Hollowpoint",
		// The cover is served through the session route, not the device bearer API.
		`src="/dashboard/objects/` + uuid.UUID(cover.Bytes).String() + `"`,
		"3.9 GB", // bytes helper on 4_212_000_000
		"installed",
		"desktop-linux, steam-deck", // join over the device list
		"on server",
		// The library name sits in its own span, so the phrase is checked in pieces.
		"Detected in", "Shared drive",
		"87 titles",
		"page 1 of 4",
		`hx-get="/dashboard/library?page=2"`,
		"for looking",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("library page missing %q", want)
		}
	}
	// A title with no cover must fall back to its name rather than an empty box.
	if strings.Count(out, `<div class="aspect-[460/215] bg-zinc-950">`) != 2 {
		t.Error("both cards should render a cover slot")
	}
	// Compatibility is only shown where a device actually reported it: the second row has
	// none, and printing "untested" for every title would imply the instance has checked.
	if n := strings.Count(out, "Reported"); n != 1 {
		t.Errorf("compatibility label appears %d times, want once", n)
	}

	// The grid fragment alone is what HTMX swaps in.
	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "library_grid", data); err != nil {
		t.Fatalf("library_grid: %v", err)
	}
	if strings.Contains(buf.String(), "<!DOCTYPE html>") {
		t.Error("the fragment must not render a whole document")
	}

	// Empty, and the two different empty messages.
	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "library_grid", gin.H{
		"Games": []libraryRow{}, "Page": 1, "Pages": 0, "Total": 0, "Prev": 0, "Next": 0,
	}); err != nil {
		t.Fatalf("empty grid: %v", err)
	}
	if !strings.Contains(buf.String(), "Nothing in the catalog yet") {
		t.Error("an empty catalog must say so and point at how games arrive")
	}
	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "library_grid", gin.H{
		"Games": []libraryRow{}, "Page": 1, "Pages": 1, "Total": 0, "Search": "zzz", "Prev": 0, "Next": 0,
	}); err != nil {
		t.Fatalf("searched grid: %v", err)
	}
	if !strings.Contains(buf.String(), `No titles match &ldquo;zzz&rdquo;`) {
		t.Error("a search with no hits must say the search failed, not that the catalog is empty")
	}
}

func TestHumanDuration(t *testing.T) {
	cases := []struct {
		seconds int64
		want    string
	}{
		{0, ""},       // never played reads as absent, not "0 min"
		{-5, ""},      // a negative counter would print as nonsense
		{45, "0 min"}, // under a minute still has a unit
		{90, "1 min"},
		{3_600, "1 h"}, // no trailing "0 min"
		{3_660, "1 h 1 min"},
		{142_380, "39 h 33 min"},
		{45_800_000 / 1000, "12 h 43 min"},
	}
	for _, tc := range cases {
		if got := humanDuration(tc.seconds); got != tc.want {
			t.Errorf("humanDuration(%d) = %q, want %q", tc.seconds, got, tc.want)
		}
	}
}

func TestWhenFormatsTimestamps(t *testing.T) {
	stamp := pgtype.Timestamptz{Time: time.Date(2026, 12, 7, 9, 14, 0, 0, time.UTC), Valid: true}
	got := when(stamp)
	if !strings.Contains(got, "7 Dec 2026") || !strings.Contains(got, "09:14") {
		t.Errorf("when() = %q, want a readable date and time", got)
	}
	if strings.Contains(got, "T") || strings.Contains(got, "Z") {
		t.Errorf("when() = %q, still RFC3339 — nobody scans that in a library grid", got)
	}
	if s := when(pgtype.Timestamptz{}); s != "" {
		t.Errorf("an absent timestamp should render empty, got %q", s)
	}
}

func TestMySavesPageRenders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	head := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	rows := []saveSlotRow{
		{
			Slot: db.SaveSlot{
				ID: pgtype.UUID{Bytes: uuid.New(), Valid: true}, GameID: pgtype.UUID{Bytes: uuid.New(), Valid: true},
				SlotIndex: 0, Label: "Desert Province", HeadVersionID: head,
				UpdatedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true},
			},
			Game: "Timberborn", VersionName: "7", Versions: 7, Pinned: true,
			Files: 1, Size: 3200,
			Updated: "2026-12-07T07:55:00Z",
		},
		{
			Slot: db.SaveSlot{
				ID: pgtype.UUID{Bytes: uuid.New(), Valid: true}, GameID: pgtype.UUID{Bytes: uuid.New(), Valid: true},
				SlotIndex: 1,
			},
			Game: "Barony", Versions: 0, Updated: "",
		},
	}

	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "my_saves.html", gin.H{
		"Title": "Cloud saves", "Slots": rows, "CSRF": "token-abc",
	}); err != nil {
		t.Fatalf("my_saves.html: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"Timberborn", "Desert Province", "#0", "v7", "pinned",
		"#1", "unlabelled", "empty",
		// Files and Size describe the head version; an empty slot renders a dash rather
		// than a zero, which would read as "saved nothing".
		"Files", "Size", "3 kB",
		// The page must not imply the browser can restore a slot.
		"read-only view",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("my saves page missing %q", want)
		}
	}
	if strings.Contains(out, ">0 B<") {
		t.Error("an empty slot must not claim a zero-byte save")
	}

	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "my_saves.html", gin.H{
		"Title": "Cloud saves", "Slots": []saveSlotRow{}, "CSRF": "t",
	}); err != nil {
		t.Fatalf("empty saves: %v", err)
	}
	if !strings.Contains(buf.String(), "No save slots yet") {
		t.Error("an account with no slots must be told how one appears")
	}
	// The empty state is where the missing-save-path cause belongs: it is the one thing an
	// account can be missing that is not their fault.
	if !strings.Contains(buf.String(), "locations on the game page") {
		t.Error("the empty state must point at the owner's save locations setting")
	}
}

func TestSettingsPageRenders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	live := db.Client{
		ID: pgtype.UUID{Bytes: uuid.New(), Valid: true}, Name: "steam-deck", Platform: "linux",
		Scopes:     []string{"depot:read", "saves:read", "saves:write"},
		LastSeenAt: pgtype.Timestamptz{Time: time.Now(), Valid: true},
	}
	gone := db.Client{
		ID: pgtype.UUID{Bytes: uuid.New(), Valid: true}, Name: "old-laptop", Platform: "windows",
		RevokedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true},
	}

	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "settings.html", gin.H{
		"Title":   "Settings",
		"User":    db.User{Username: "player", DisplayName: "Player One", Admin: false},
		"Clients": []db.Client{live, gone},
		"CSRF":    "token-abc",
	}); err != nil {
		t.Fatalf("settings.html: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		`action="/dashboard/settings/profile"`,
		`value="Player One"`,
		`action="/dashboard/settings/password"`,
		`name="current"`, `name="new"`, `minlength="10"`,
		`action="/dashboard/settings/clients/` + uuid.UUID(live.ID.Bytes).String() + `/revoke"`,
		"depot:read, saves:read, saves:write",
		"seen ",
		`href="/dashboard/sessions"`,
		// A password change must say what it costs the other sessions.
		"signs out every browser session",
		"Paired devices keep working",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("settings page missing %q", want)
		}
	}
	// A revoked device must not offer revoke again.
	if strings.Contains(out, `action="/dashboard/settings/clients/`+uuid.UUID(gone.ID.Bytes).String()+`/revoke"`) {
		t.Error("a revoked device must not offer another revoke")
	}
	if !strings.Contains(out, "revoked") {
		t.Error("a revoked device must be labelled")
	}
	// A non-admin must not be told they are one.
	if strings.Contains(out, "· administrator") {
		t.Error("the admin marker leaked to a non-admin account")
	}

	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "settings.html", gin.H{
		"Title": "Settings", "User": db.User{Username: "root", DisplayName: "", Admin: true},
		"Clients": []db.Client{}, "CSRF": "t",
	}); err != nil {
		t.Fatalf("settings as admin: %v", err)
	}
	out = buf.String()
	if !strings.Contains(out, "· administrator") {
		t.Error("an administrator should see their role")
	}
	if !strings.Contains(out, "No devices paired yet") {
		t.Error("empty device list must say so")
	}
}

func TestActivityFeedRenders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	now := time.Now()
	rows := []activityRow{
		{Kind: "played", Game: "Timberborn", Detail: "39 h 33 min played",
			When: "7 Dec 2026, 09:14", Ago: "2 h ago", At: now.Add(-2 * time.Hour)},
		{Kind: "saved", Game: "Barony", Detail: "4 files · 12 MB · slot 1",
			When: "7 Dec 2026, 08:00", Ago: "3 h ago", At: now.Add(-3 * time.Hour)},
		{Kind: "installed", Game: "Satisfactory", Detail: "installed on desktop-linux",
			When: "6 Dec 2026, 21:41", Ago: "1 d ago", At: now.Add(-24 * time.Hour)},
	}

	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "activity.html", gin.H{
		"Title": "Activity", "Feed": rows, "CSRF": "t",
	}); err != nil {
		t.Fatalf("activity.html: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"Activity", "Timberborn", "39 h 33 min played",
		"Barony", "4 files · 12 MB · slot 1",
		"Satisfactory", "installed on desktop-linux",
		"2 h ago", `title="7 Dec 2026, 09:14"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("activity page missing %q", want)
		}
	}
	// The feed must not imply per-session history, because playtime is keyed (user, game)
	// and the depot never recorded individual runs.
	if !strings.Contains(out, "most recent session per title") {
		t.Error("the feed must say playtime is per title, not per session")
	}

	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "activity.html", gin.H{
		"Title": "Activity", "Feed": []activityRow{}, "CSRF": "t",
	}); err != nil {
		t.Fatalf("empty activity: %v", err)
	}
	if !strings.Contains(buf.String(), "Nothing has happened on this account yet") {
		t.Error("an account with no history must be told how a line appears")
	}
}

func TestAgoReadsAsRecency(t *testing.T) {
	cases := []struct {
		name string
		d    time.Duration
		want string
	}{
		{"under a minute", 5 * time.Second, "just now"},
		{"minutes", 12 * time.Minute, "12 min ago"},
		{"hours", 5 * time.Hour, "5 h ago"},
		{"days", 3 * 24 * time.Hour, "3 d ago"},
	}
	for _, tc := range cases {
		got := ago(pgtype.Timestamptz{Time: time.Now().Add(-tc.d), Valid: true})
		if got != tc.want {
			t.Errorf("ago(%s) = %q, want %q", tc.name, got, tc.want)
		}
	}

	// Past a month the recency stopped being the point, so it becomes a date.
	old := ago(pgtype.Timestamptz{Time: time.Now().Add(-90 * 24 * time.Hour), Valid: true})
	if strings.Contains(old, "ago") {
		t.Errorf("a three-month-old event should read as a date, got %q", old)
	}
	if s := ago(pgtype.Timestamptz{}); s != "" {
		t.Errorf("an absent timestamp should render empty, got %q", s)
	}
}

func TestHumanBytesIsTheTemplateFunc(t *testing.T) {
	// The FuncMap and the handlers must not drift into two byte formatters.
	for _, tc := range []struct {
		n    int64
		want string
	}{{900, "900 B"}, {3200, "3 kB"}, {12 << 20, "12 MB"}, {3 << 30, "3.0 GB"}} {
		if got := humanBytes(tc.n); got != tc.want {
			t.Errorf("humanBytes(%d) = %q, want %q", tc.n, got, tc.want)
		}
	}
}
