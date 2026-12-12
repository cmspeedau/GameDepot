package ubisoft

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cmspeedau/gamedepot/internal/store"
)

// A rejected credential has to be distinguishable from an outage, because the server flags a
// connection for re-auth only when it can see store.ErrReauth — and it deliberately does NOT
// flag on a transient failure, so that a rate-limited endpoint does not mark a good account
// dead. Before this, both looked identical: a plain error.
func TestRefreshDistinguishesRejectedCredentialFromOutage(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		wantReauth bool
	}{
		{"unauthorized", http.StatusUnauthorized, true},
		{"forbidden", http.StatusForbidden, true},
		{"server error", http.StatusInternalServerError, false},
		{"bad gateway", http.StatusBadGateway, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			_, err := RefreshUbisoftSession(context.Background(),
				Config{SessionsURL: srv.URL, Timeout: 5 * time.Second}, "tkt")
			if err == nil {
				t.Fatal("a non-200 must be an error")
			}
			if got := errors.Is(err, store.ErrReauth); got != tc.wantReauth {
				t.Errorf("ErrReauth = %v, want %v (err: %v)", got, tc.wantReauth, err)
			}
		})
	}
}

// The remember-me route carries the same distinction, since it is the one that succeeds
// after the access ticket has already expired.
func TestRememberTicketRejectionIsReauth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]any{"message": "ticket expired"})
	}))
	defer srv.Close()
	_, err := LoginUbisoftWithRememberTicket(context.Background(),
		Config{SessionsURL: srv.URL, Timeout: 5 * time.Second}, "rm-dead")
	if !errors.Is(err, store.ErrReauth) {
		t.Fatalf("err = %v, want it to wrap store.ErrReauth", err)
	}
	// The human-readable reason survives the wrap; the dashboard shows it.
	if !strings.Contains(err.Error(), "ticket expired") {
		t.Errorf("err = %v, want Ubisoft's message preserved", err)
	}
}

func TestCreateUbisoftSessionSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"ticket": "tkt", "sessionId": "sid", "userId": "uid", "rememberMeTicket": "rm",
		})
	}))
	defer srv.Close()
	cfg := Config{SessionsURL: srv.URL, Timeout: 5 * 1e9}
	res, err := CreateUbisoftSession(context.Background(), cfg, "a@b.com", "pw")
	if err != nil {
		t.Fatal(err)
	}
	if res.Session == nil || res.Session.Ticket != "tkt" || res.Session.UserID != "uid" {
		t.Fatalf("session = %+v", res.Session)
	}
	if res.TwoFactor != nil {
		t.Fatal("unexpected 2FA")
	}
}

func TestCreateUbisoftSessionTwoFactor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"twoFactorAuthenticationTicket": "2fa-tkt",
			"twoFactorAuthenticationMethod": "email",
		})
	}))
	defer srv.Close()
	cfg := Config{SessionsURL: srv.URL, Timeout: 5 * 1e9}
	res, err := CreateUbisoftSession(context.Background(), cfg, "a@b.com", "pw")
	if err != nil {
		t.Fatal(err)
	}
	if res.Session != nil {
		t.Fatal("expected 2FA, got session")
	}
	if res.TwoFactor == nil || res.TwoFactor.TwoFactorTicket != "2fa-tkt" {
		t.Fatalf("2fa = %+v", res.TwoFactor)
	}
}

func TestCreateUbisoftSessionChallengeRetry(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Ubi-Challenge", "nonce-1")
			w.WriteHeader(401)
			json.NewEncoder(w).Encode(map[string]any{"message": "challenge"})
			return
		}
		if r.Header.Get("Ubi-Challenge") != "nonce-1" {
			t.Errorf("challenge not echoed")
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ticket": "tkt", "userId": "uid"})
	}))
	defer srv.Close()
	cfg := Config{SessionsURL: srv.URL, Timeout: 5 * 1e9}
	res, err := CreateUbisoftSession(context.Background(), cfg, "a@b.com", "pw")
	if err != nil {
		t.Fatal(err)
	}
	if res.Session == nil || res.Session.Ticket != "tkt" {
		t.Fatalf("session = %+v", res.Session)
	}
}

func TestGetUbisoftOwnedTitles(t *testing.T) {
	seen := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The gateway checks the app id, the ticket and the mere presence of a session
		// id, and the stub used to ignore all three — which is how a port that sent the
		// launcher's app id here shipped until Ubisoft answered 401
		// UNAUTHORIZED_APPLICATION on a live account.
		seen["appid"] = r.Header.Get("Ubi-AppId")
		seen["auth"] = r.Header.Get("Authorization")
		seen["session"] = r.Header.Get("Ubi-SessionId")
		seen["platform"] = r.Header.Get("Ubi-RequestedPlatformType")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"viewer": map[string]any{
					"games": map[string]any{
						"nodes": []map[string]any{
							{"id": "1", "spaceId": "sp-1", "name": "Game One"},
							{"id": "2", "spaceId": "sp-2", "name": "Game Two"},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()
	cfg := Config{GraphQLURL: srv.URL, Timeout: 5 * 1e9}
	titles, err := GetUbisoftOwnedTitles(context.Background(), cfg, "tkt")
	if err != nil {
		t.Fatal(err)
	}
	if len(titles) != 2 || titles[0].SpaceID != "sp-1" || titles[1].Name != "Game Two" {
		t.Fatalf("titles = %+v", titles)
	}
	// The sessions app id, not the launcher's: Ubisoft rejects 3ad0af50 here with
	// UNAUTHORIZED_APPLICATION, and the predecessor sent the session id to this gateway.
	if seen["appid"] != ubiSessionAppID {
		t.Errorf("Ubi-AppId = %q, want the sessions app id %q", seen["appid"], ubiSessionAppID)
	}
	if seen["auth"] != "Ubi_v1 t=tkt" {
		t.Errorf("Authorization = %q", seen["auth"])
	}
	// Ubisoft assigns no meaning to the session id's value; its presence is what is checked.
	if len(seen["session"]) < 30 {
		t.Errorf("Ubi-SessionId = %q, want a generated uuid", seen["session"])
	}
	if seen["platform"] != "uplaypc" {
		t.Errorf("Ubi-RequestedPlatformType = %q", seen["platform"])
	}
}

func TestGetUbisoftOwnedTitlesError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"errors": []map[string]any{{"message": "boom", "extensions": map[string]any{"code": "X"}}},
		})
	}))
	defer srv.Close()
	cfg := Config{GraphQLURL: srv.URL, Timeout: 5 * 1e9}
	_, err := GetUbisoftOwnedTitles(context.Background(), cfg, "tkt")
	if err == nil || !contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
}

// TestGetUbisoftOwnedTitlesMarksADeadTicket is what makes auto-renewal reachable at all. The
// server can only renew from the remember-me ticket if a rejected ticket is distinguishable from
// an outage, and the operator should not have to read Ubisoft's JSON to learn the difference.
// Measured live 2026-12-12: the body below is the exact 401 a working account returned three
// hours after its connection row was stamped with a 24 h expiry.
func TestGetUbisoftOwnedTitlesMarksADeadTicket(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"errors":[{"message":"Ticket is expired.","extensions":{"http":{"status":401},"code":"INVALID_TICKET"}}]}`))
	}))
	defer srv.Close()
	cfg := Config{GraphQLURL: srv.URL, Timeout: 5 * 1e9}
	_, err := GetUbisoftOwnedTitles(context.Background(), cfg, "secret-ticket-value")
	if !errors.Is(err, store.ErrReauth) {
		t.Fatalf("err = %v, want it to wrap store.ErrReauth so the caller renews", err)
	}
	if !strings.Contains(err.Error(), "Ticket is expired") {
		t.Errorf("error %q lost the reason Ubisoft gave", err)
	}
	if strings.Contains(err.Error(), "secret-ticket-value") {
		t.Errorf("error %q echoes the ticket value", err)
	}
}

// TestGetUbisoftOwnedTitlesOutageIsNotReauth keeps a 500 from being read as a dead credential:
// flagging on a transient failure marks a good account as needing a password.
func TestGetUbisoftOwnedTitlesOutageIsNotReauth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("upstream outage"))
	}))
	defer srv.Close()
	cfg := Config{GraphQLURL: srv.URL, Timeout: 5 * 1e9}
	_, err := GetUbisoftOwnedTitles(context.Background(), cfg, "tkt")
	if err == nil {
		t.Fatal("a 500 must be an error")
	}
	if errors.Is(err, store.ErrReauth) {
		t.Errorf("a 500 was reported as a rejected credential: %v", err)
	}
}

func TestClientLibrary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"viewer": map[string]any{
					"games": map[string]any{
						"nodes": []map[string]any{
							{"id": "1", "spaceId": "sp-1", "name": "Game One"},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()
	c := NewClient(Config{GraphQLURL: srv.URL, Timeout: 5 * 1e9}, Tokens{Ticket: "tkt"})
	games, err := c.Library(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(games) != 1 || games[0].ID != "sp-1" || games[0].Title != "Game One" {
		t.Fatalf("games = %+v", games)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
