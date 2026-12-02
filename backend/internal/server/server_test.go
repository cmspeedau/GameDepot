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
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	db "github.com/cmspeedau/gamedepot/internal/database/db"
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
