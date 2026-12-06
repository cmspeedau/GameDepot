package metadata

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func steamForTest(t *testing.T, search, details string) *Steam {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("l"); got != "english" {
			t.Errorf("language = %q, want english", got)
		}
		switch r.URL.Path {
		case "/search":
			fmt.Fprint(w, search)
		case "/details":
			fmt.Fprint(w, details)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	steam := NewSteam(2 * time.Second)
	steam.searchURL = srv.URL + "/search"
	steam.detailsURL = srv.URL + "/details"
	steam.client = srv.Client()
	return steam
}

func TestSteamSearchKeepsAppsOnly(t *testing.T) {
	const body = `{"total":4,"items":[
		{"type":"app","name":"Hades","id":1145360},
		{"type":"bundle","name":"Hades Bundle","id":999},
		{"type":"app","name":"Hades II","id":"1145350"},
		{"type":"app","name":"","id":0}
	]}`
	steam := steamForTest(t, body, "")
	hits, err := steam.Search(context.Background(), "  hades  ")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 {
		t.Fatalf("hits = %+v, want two apps", hits)
	}
	if hits[0].ID != "1145360" || hits[0].Title != "Hades" {
		t.Errorf("first hit = %+v", hits[0])
	}
	if hits[1].ID != "1145350" {
		t.Errorf("a numeric string id must be kept, got %+v", hits[1])
	}
}

func TestSteamSearchEmptyQuerySkipsRequest(t *testing.T) {
	steam := NewSteam(0)
	hits, err := steam.Search(context.Background(), "   ")
	if err != nil || hits != nil {
		t.Fatalf("hits = %v, err = %v", hits, err)
	}
}

func TestSteamFetchNormalizesFields(t *testing.T) {
	const body = `{"570":{"success":true,"data":{
		"name":"Dota 2",
		"short_description":"A competitive game.&nbsp;Free.",
		"detailed_description":"<p>First line</p><p>Second <b>line</b></p><script>ignore()</script><style>.x{}</style>",
		"developers":["Valve","  "],
		"publishers":["Valve"],
		"genres":[{"description":"Action"},{"description":""}],
		"release_date":{"date":"9 Jul, 2013"},
		"header_image":"https://cdn.example/header.jpg"
	}}}`
	steam := steamForTest(t, "", body)
	game, err := steam.Fetch(context.Background(), "570")
	if err != nil {
		t.Fatal(err)
	}
	if game.Title != "Dota 2" {
		t.Errorf("title = %q", game.Title)
	}
	if game.Summary != "A competitive game. Free." {
		t.Errorf("summary = %q", game.Summary)
	}
	if strings.Contains(game.Description, "<") || !strings.Contains(game.Description, "First line") {
		t.Errorf("description = %q, want tags stripped", game.Description)
	}
	if strings.Contains(game.Description, "ignore()") || strings.Contains(game.Description, ".x{}") {
		t.Errorf("description kept script/style content: %q", game.Description)
	}
	if len(game.Developers) != 1 || game.Developers[0] != "Valve" {
		t.Errorf("developers = %v", game.Developers)
	}
	if len(game.Genres) != 1 || game.Genres[0] != "Action" {
		t.Errorf("genres = %v", game.Genres)
	}
	if game.ReleasedAt == nil || game.ReleasedAt.Format("2006-01-02") != "2013-07-09" {
		t.Errorf("released = %v", game.ReleasedAt)
	}
	if game.StoreURL != "https://store.steampowered.com/app/570/" {
		t.Errorf("store url = %q", game.StoreURL)
	}
	if game.CoverURL != "https://cdn.example/header.jpg" {
		t.Errorf("cover = %q", game.CoverURL)
	}
}

func TestSteamFetchMissingAppIsNotFound(t *testing.T) {
	steam := steamForTest(t, "", `{"999":{"success":false}}`)
	if _, err := steam.Fetch(context.Background(), "999"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestSteamFetchRejectsNonAppIDBeforeRequest(t *testing.T) {
	steam := NewSteam(0)
	for _, bad := range []string{"", "12a", "-1", "1 2", "1/2", "123456789012345678901"} {
		if _, err := steam.Fetch(context.Background(), bad); err == nil {
			t.Errorf("Fetch(%q) accepted a non-app id", bad)
		}
	}
}

func TestSteamHTTPFailureIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	steam := NewSteam(time.Second)
	steam.searchURL = srv.URL + "/search"
	steam.client = srv.Client()
	if _, err := steam.Search(context.Background(), "hades"); err == nil {
		t.Fatal("a 429 must surface as an error")
	}
}

func TestSteamReleaseDateProseIsIgnored(t *testing.T) {
	if got := steamReleaseDate("Coming soon"); got != nil {
		t.Fatalf("released = %v, want nil", got)
	}
}
