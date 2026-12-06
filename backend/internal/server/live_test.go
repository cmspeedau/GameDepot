package server

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	db "github.com/cmspeedau/gamedepot/internal/database/db"
)

// Live check against a real Postgres, gated behind GAMEDEPOT_LIVE_DB=1 with
// DATABASE_URL pointing at a migrated database.
//
// It exists because game_companies once had PRIMARY KEY (game_id, company_id), which
// left the role column unable to hold both roles for one company. LinkGameCompany is
// ON CONFLICT DO NOTHING, so the second role disappeared without an error: every
// self-published title (developer and publisher are the same studio) lost its
// publisher on ingest. Migration 00010 widened the key; nothing in the unit suite can
// see either the bug or the fix, because they need the constraint to exist.
func TestLiveCompanyRolesPersist(t *testing.T) {
	if os.Getenv("GAMEDEPOT_LIVE_DB") != "1" {
		t.Skip("set GAMEDEPOT_LIVE_DB=1 and DATABASE_URL to check against a real database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
	q := db.New(pool)

	gameID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	companyID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	studio := "Verify Studio " + uuid.NewString()[:8]

	if _, err := q.CreateGame(ctx, db.CreateGameParams{
		ID:   gameID,
		Slug: "verify-" + uuid.NewString()[:8],
		Name: studio,
	}); err != nil {
		t.Fatalf("create game: %v", err)
	}
	if _, err := q.CreateCompany(ctx, db.CreateCompanyParams{ID: companyID, Name: studio}); err != nil {
		t.Fatalf("create company: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, "DELETE FROM games WHERE id = $1", gameID)
		_, _ = pool.Exec(ctx, "DELETE FROM companies WHERE id = $1", companyID)
	}()

	link := func(role string) {
		if err := q.LinkGameCompany(ctx, db.LinkGameCompanyParams{
			GameID: gameID, CompanyID: companyID, Role: role,
		}); err != nil {
			t.Fatalf("link %s: %v", role, err)
		}
	}
	roles := func() map[string]bool {
		rows, err := q.ListCompaniesForGame(ctx, gameID)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		got := map[string]bool{}
		for _, row := range rows {
			if row.Name != studio {
				continue
			}
			got[row.Role] = true
		}
		return got
	}

	// One studio wearing both hats must keep both.
	link("developer")
	link("publisher")
	got := roles()
	if !got["developer"] || !got["publisher"] {
		t.Fatalf("roles = %v, want both developer and publisher", got)
	}

	// Re-applying the same metadata stays idempotent.
	link("developer")
	link("publisher")
	if n := countRows(ctx, t, pool, gameID); n != 2 {
		t.Fatalf("relinking produced %d rows, want 2", n)
	}

	// A role-scoped unlink must not touch the other role — the shape the game form
	// depends on when a selection is cleared.
	if err := q.UnlinkGameCompaniesByRole(ctx, db.UnlinkGameCompaniesByRoleParams{
		GameID: gameID, Role: "publisher",
	}); err != nil {
		t.Fatalf("unlink publisher: %v", err)
	}
	got = roles()
	if !got["developer"] || got["publisher"] {
		t.Fatalf("after unlinking publisher roles = %v, want developer only", got)
	}
}

func countRows(ctx context.Context, t *testing.T, pool *pgxpool.Pool, gameID pgtype.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx,
		"select count(*) from game_companies where game_id = $1 and role in ('developer','publisher')", gameID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}
