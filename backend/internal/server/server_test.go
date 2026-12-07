package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	db "github.com/cmspeedau/gamedepot/internal/database/db"
	"github.com/cmspeedau/gamedepot/internal/tasks"
)

func newTestRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(RequestID())
	r.Use(AccessLog())
	r.GET("/api/v1/health", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	r.GET("/api/v1/ready", func(c *gin.Context) { c.Status(http.StatusOK) })
	r.GET("/api/v1/ok", func(c *gin.Context) { c.Status(http.StatusOK) })
	return r
}

func TestRequestIDGeneratesAndEchoes(t *testing.T) {
	r := newTestRouter()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if got := w.Header().Get(RequestIDHeader); got == "" {
		t.Fatalf("expected generated request id header, got empty")
	}
}

func TestRequestIDReusesIncomingValue(t *testing.T) {
	r := newTestRouter()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	req.Header.Set(RequestIDHeader, "client-supplied-id")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if got := w.Header().Get(RequestIDHeader); got != "client-supplied-id" {
		t.Fatalf("expected client-supplied-id, got %q", got)
	}
}

func TestAccessLogEmitsStructuredLineWithRequestID(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(NewContextHandler(slog.NewJSONHandler(&buf, nil))))
	defer slog.SetDefault(prev)

	r := newTestRouter()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/ok", nil)
	req.Header.Set(RequestIDHeader, "req-abc-123")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("access log is not JSON: %v (%q)", err, buf.String())
	}
	if got := rec["msg"]; got != "http_request" {
		t.Fatalf("log msg = %v, want http_request", got)
	}
	if got := rec["request_id"]; got != "req-abc-123" {
		t.Fatalf("log request_id = %v, want req-abc-123", got)
	}
	if got := rec["status"]; got != float64(200) {
		t.Fatalf("log status = %v, want 200", got)
	}
	if !bytes.Contains(buf.Bytes(), []byte("duration_ms")) {
		t.Fatalf("access log missing duration_ms: %q", buf.String())
	}
}

func TestHealthReturnsNoContentWithoutDatabase(t *testing.T) {
	s := &Server{}
	r := gin.New()
	r.GET("/api/v1/health", s.handleHealth)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("health status = %d, want 204", w.Code)
	}
}

func TestReadyReturns503WhenDatabaseUnreachable(t *testing.T) {
	cfg, err := pgxpool.ParseConfig("postgres://gd:gd@127.0.0.1:1/gamedepot?sslmode=disable")
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("new pool: %v", err)
	}
	defer pool.Close()

	s := &Server{pool: pool}
	r := gin.New()
	r.GET("/api/v1/ready", s.handleReady)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/ready", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("ready status = %d, want 503 when database unreachable", w.Code)
	}
}

// TestDashboardRoutesRegister keeps the route table honest: a conflicting route
// panics while registering, and a missing dashboard route would only surface as a
// 404 in production.
func TestDashboardRoutesRegister(t *testing.T) {
	s := New(testConfig(), nil)
	// Constructing the handler registers every route. Gin's tree panics on
	// conflicting patterns, so reaching this line means the dashboard routes
	// (including /dashboard/libraries/:id/scan) registered cleanly.
	_ = s.Handler()
}

// TestParseRange covers the byte-range parser behind depot object resume:
// inclusive windows, clamping, suffix ranges and unsatisfiable answers.
func TestParseRange(t *testing.T) {
	cases := []struct {
		name      string
		header    string
		total     int64
		wantStart int64
		wantEnd   int64
		wantOK    bool
	}{
		{"absent", "", 100, 0, 0, false},
		{"not bytes unit", "items=0-1", 100, 0, 0, false},
		{"full window", "bytes=0-99", 100, 0, 99, true},
		{"middle window", "bytes=10-19", 100, 10, 19, true},
		{"end clamps to size", "bytes=90-200", 100, 90, 99, true},
		{"start at size unsatisfiable", "bytes=100-199", 100, 0, 0, false},
		{"inverted range unsatisfiable", "bytes=20-10", 100, 0, 0, false},
		{"suffix ten", "bytes=-10", 100, 90, 99, true},
		{"suffix covers all", "bytes=-200", 100, 0, 99, true},
		{"suffix zero invalid", "bytes=-0", 100, 0, 0, false},
		{"multi range unsupported", "bytes=0-1,3-4", 100, 0, 0, false},
	}
	for _, tc := range cases {
		start, end, ok := parseRange(tc.header, tc.total)
		if ok != tc.wantOK || start != tc.wantStart || end != tc.wantEnd {
			t.Errorf("%s: got (%d, %d, %v), want (%d, %d, %v)",
				tc.name, start, end, ok, tc.wantStart, tc.wantEnd, tc.wantOK)
		}
	}
}

func TestVersionReturnsBuildVersion(t *testing.T) {
	s := &Server{}
	r := gin.New()
	r.GET("/api/v1/version", s.handleVersion)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/version", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("version status = %d, want 200", w.Code)
	}
	var rec map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &rec); err != nil {
		t.Fatalf("version body is not JSON: %v (%q)", err, w.Body.String())
	}
	if got := rec["version"]; got != "0.1.0" {
		t.Fatalf("version = %v, want 0.1.0", got)
	}
}

// TestAdminListFragmentsRender keeps the HTMX list fragments honest: a template
// typo would only surface as a blank dashboard otherwise, and ADR-0003 requires
// pages to be rendered in tests because html/template is not type checked.
func TestAdminListFragmentsRender(t *testing.T) {
	s := New(testConfig(), nil)

	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "games_table", gin.H{
		"Title":  "Games",
		"Games":  []db.Game{{ID: pgtype.UUID{Valid: true}, Name: "Timberborn"}},
		"Page":   1,
		"Pages":  1,
		"Total":  1,
		"Search": "",
		"Prev":   0,
		"Next":   0,
		"CSRF":   "token-abc",
	}); err != nil {
		t.Fatalf("games_table: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"Timberborn", `name="_csrf" value="token-abc"`, "page 1 of 1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("games_table missing %q", want)
		}
	}

	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "users_table", gin.H{
		"Title":  "Users",
		"Users":  []db.ListUsersRow{{Username: "ada", Admin: true, Disabled: false}},
		"Page":   1,
		"Pages":  1,
		"Total":  1,
		"Search": "",
		"Prev":   0,
		"Next":   0,
		"CSRF":   "token-abc",
	}); err != nil {
		t.Fatalf("users_table: %v", err)
	}
	out = buf.String()
	for _, want := range []string{"ada", `name="_csrf" value="token-abc"`, "page 1 of 1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("users_table missing %q", want)
		}
	}
}

// TestTaskFragmentRendersCancelOnlyWhenRunning keeps the task page honest: the
// cancel button must appear only while a task runs, and the polled fragment must
// carry the CSRF token its cancel POST needs.
func TestTaskFragmentRendersCancelOnlyWhenRunning(t *testing.T) {
	s := New(testConfig(), nil)
	running := tasks.View{ID: uuid.New(), Kind: "publish", State: tasks.StateRunning}

	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "task_body", gin.H{
		"Task":    running,
		"Running": true,
		"CSRF":    "token-abc",
	}); err != nil {
		t.Fatalf("running task_body: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"Cancel", `name="_csrf" value="token-abc"`, "running"} {
		if !strings.Contains(out, want) {
			t.Fatalf("running task_body missing %q", want)
		}
	}

	buf.Reset()
	finished := running
	finished.State = tasks.StateDone
	if err := s.templates.ExecuteTemplate(&buf, "task_body", gin.H{
		"Task":    finished,
		"Running": false,
		"CSRF":    "token-abc",
	}); err != nil {
		t.Fatalf("finished task_body: %v", err)
	}
	if strings.Contains(buf.String(), "Cancel") {
		t.Fatal("a finished task must not offer a cancel button")
	}
}

// TestAdminOnlyDestinationsAreHiddenFromUsers keeps the chrome honest after the dashboard
// gained its server-side admin gate. A link that answers 403 is worse than no link, and the
// gate and the nav must agree — they had already drifted once, with Games sitting outside
// the IsAdmin block.
func TestAdminOnlyDestinationsAreHiddenFromUsers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	adminOnly := []string{"/dashboard/games", "/dashboard/releases/new", "/dashboard/releases",
		"/dashboard/libraries", "/dashboard/users", "/dashboard/clients", "/dashboard/stores",
		"/dashboard/invitations", "/dashboard/companies", "/dashboard/tags", "/dashboard/collections",
		"/dashboard/tasks"}

	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "dashboard.html", gin.H{
		"Title": "Dashboard", "Username": "player", "IsAdmin": false,
		"StoresEnabled": true, "CSRF": "token-abc",
	}); err != nil {
		t.Fatalf("home as a user: %v", err)
	}
	out := buf.String()
	for _, path := range adminOnly {
		if strings.Contains(out, `href="`+path+`"`) {
			t.Errorf("home page offers %s to a non-admin, which now answers 403", path)
		}
	}
	if !strings.Contains(out, `href="/dashboard/sessions"`) || !strings.Contains(out, "My sessions") {
		t.Error("a normal user must be offered their own sessions")
	}

	// The same page for an administrator keeps every card, so the gate cannot quietly
	// narrow what the owner sees.
	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "dashboard.html", gin.H{
		"Title": "Dashboard", "Username": "admin", "IsAdmin": true,
		"StoresEnabled": true, "CSRF": "token-abc",
	}); err != nil {
		t.Fatalf("home as an admin: %v", err)
	}
	out = buf.String()
	for _, path := range []string{"/dashboard/games", "/dashboard/releases/new", "/dashboard/libraries",
		"/dashboard/users", "/dashboard/clients", "/dashboard/stores", "/dashboard/sessions"} {
		if !strings.Contains(out, `href="`+path+`"`) {
			t.Errorf("administrator home missing %s", path)
		}
	}

	// The nav must agree with the middleware, in both the tab bar and the account dropdown.
	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "nav", gin.H{
		"Username": "player", "IsAdmin": false, "StoresEnabled": true, "CSRF": "token-abc",
	}); err != nil {
		t.Fatalf("nav as a user: %v", err)
	}
	out = buf.String()
	for _, path := range adminOnly {
		if strings.Contains(out, `href="`+path+`"`) {
			t.Errorf("nav shows %s to a non-admin", path)
		}
	}
	if !strings.Contains(out, `href="/dashboard/sessions"`) {
		t.Error("the nav must keep a route to the user's own sessions")
	}
	if !strings.Contains(out, `href="/dashboard"`) {
		t.Error("the nav must keep the dashboard entry")
	}

	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "nav", gin.H{
		"Username": "admin", "IsAdmin": true, "StoresEnabled": true, "CSRF": "token-abc",
	}); err != nil {
		t.Fatalf("nav as an admin: %v", err)
	}
	out = buf.String()
	for _, path := range []string{"/dashboard/games", "/dashboard/releases", "/dashboard/releases/new",
		"/dashboard/libraries", "/dashboard/users", "/dashboard/clients", "/dashboard/stores",
		"/dashboard/sessions", "/dashboard/tasks", "/dashboard/tags", "/dashboard/companies",
		"/dashboard/collections"} {
		if !strings.Contains(out, `href="`+path+`"`) {
			t.Errorf("administrator nav missing %s", path)
		}
	}

	// Discovery must survive an unconfigured instance. Gating the tab on StoresEnabled
	// meant an owner with no sealing key could not reach the one page that names the
	// variable they need to set — the gate hid its own instructions.
	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "nav", gin.H{
		"Username": "admin", "IsAdmin": true, "StoresEnabled": false, "CSRF": "token-abc",
	}); err != nil {
		t.Fatalf("nav as an admin with no credential key: %v", err)
	}
	if !strings.Contains(buf.String(), `href="/dashboard/stores"`) {
		t.Error("Discovery must stay reachable for an administrator when ingestion is unconfigured")
	}
	// A player still must not see it, configured or not.
	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "nav", gin.H{
		"Username": "player", "IsAdmin": false, "StoresEnabled": false, "CSRF": "token-abc",
	}); err != nil {
		t.Fatalf("nav as a user with no credential key: %v", err)
	}
	if strings.Contains(buf.String(), `href="/dashboard/stores"`) {
		t.Error("nav shows store connections to a non-admin")
	}
}
