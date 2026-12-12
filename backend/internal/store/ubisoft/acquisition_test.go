package ubisoft

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cmspeedau/gamedepot/internal/proto/downloadservicepb"
)

// oneResponse is the shape the predecessor coded against: a single UrlResponse carrying one
// downloadUrls entry per requested path, positionally. Built as one group on purpose — a
// helper that emits one group per path silently stops covering this branch.
func oneResponse(perPath ...[]string) *downloadservicepb.UrlRsp {
	group := &downloadservicepb.UrlRsp_UrlResponse{}
	for _, urls := range perPath {
		group.DownloadUrls = append(group.DownloadUrls,
			&downloadservicepb.UrlRsp_DownloadUrls{Urls: urls})
	}
	return &downloadservicepb.UrlRsp{UrlResponses: []*downloadservicepb.UrlRsp_UrlResponse{group}}
}

// perPathResponses is the other shape: one UrlResponse per requested path.
func perPathResponses(perPath ...[]string) *downloadservicepb.UrlRsp {
	out := &downloadservicepb.UrlRsp{}
	for _, urls := range perPath {
		out.UrlResponses = append(out.UrlResponses, &downloadservicepb.UrlRsp_UrlResponse{
			DownloadUrls: []*downloadservicepb.UrlRsp_DownloadUrls{{Urls: urls}},
		})
	}
	return out
}

// TestUrlCandidatesMapsBothResponseShapes is the guard for a silent failure: taking
// downloadUrls[0] for every path hands each file the first object's URL, which mints fine and
// downloads fine, and only shows up as corrupt content later. The predecessor indexed
// downloadUrls[index] positionally, and the live service answers in that shape.
func TestUrlCandidatesMapsBothResponseShapes(t *testing.T) {
	paths := []string{"a.bin", "b.bin", "c.bin"}

	// One response, one entry per path.
	got := urlCandidatesPerPath(oneResponse([]string{"u-a"}, []string{"u-b"}, []string{"u-c"}), paths)
	if len(got) != 3 {
		t.Fatalf("got %d paths, want 3", len(got))
	}
	for i, want := range []string{"u-a", "u-b", "u-c"} {
		if len(got[i]) != 1 || got[i][0] != want {
			t.Errorf("path %d = %v, want [%s]: positional mapping is wrong", i, got[i], want)
		}
	}

	// One response per path, each carrying a mirror.
	got = urlCandidatesPerPath(perPathResponses(
		[]string{"x-a", "m-a"}, []string{"x-b", "m-b"}, []string{"x-c", "m-c"}), paths)
	if got[1][0] != "x-b" || got[2][0] != "x-c" {
		t.Errorf("per-path responses mapped wrong: %v", got)
	}
	// Mirrors in the same message are kept, not discarded.
	if len(got[0]) != 2 || got[0][1] != "m-a" {
		t.Errorf("path 0 = %v, want both offered URLs", got[0])
	}

	// A single path is ambiguous between the two shapes and must still map correctly.
	if got := urlCandidatesPerPath(oneResponse([]string{"only"}), []string{"only"}); len(got[0]) != 1 || got[0][0] != "only" {
		t.Errorf("single path = %v", got)
	}

	if out := urlCandidatesPerPath(nil, paths); len(out) != 3 || len(out[0]) != 0 {
		t.Errorf("nil response = %v, want empty per-path lists", out)
	}
}

// TestFetchUbisoftAnyTriesEveryMirror: a dead edge server must not fail an object the next
// one serves. The mint response carries mirrors for exactly this reason.
func TestFetchUbisoftAnyTriesEveryMirror(t *testing.T) {
	var hits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.URL.Path)
		if r.URL.Path == "/dead" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write([]byte("payload"))
	}))
	defer srv.Close()

	body, err := fetchUbisoftAny(context.Background(), srv.Client(),
		[]string{srv.URL + "/dead", srv.URL + "/live"})
	if err != nil {
		t.Fatalf("the second mirror should have served it: %v", err)
	}
	if string(body) != "payload" {
		t.Fatalf("body = %q", body)
	}
	if len(hits) != 2 || hits[1] != "/live" {
		t.Errorf("requests = %v, want /dead then /live", hits)
	}

	// Every mirror failing surfaces the last error rather than a nil.
	if _, err := fetchUbisoftAny(context.Background(), srv.Client(),
		[]string{srv.URL + "/dead", srv.URL + "/dead"}); err == nil {
		t.Error("all mirrors failing must be an error")
	}
	if _, err := fetchUbisoftAny(context.Background(), srv.Client(), nil); err == nil {
		t.Error("no URL offered must be an error, not an empty success")
	}
}

// TestFetchErrorDropsTheSignedToken is the credential rule applied to a URL shape this
// project only recently started reading. Ubisoft signs each download URL with a `_tkn_`
// query carrying expiry, ACL and HMAC; the first live failure printed the whole thing into
// the log and onto the task page, which is a fetchable grant for anyone who can read either.
func TestFetchErrorDropsTheSignedToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte("404 Not found"))
	}))
	defer srv.Close()

	signed := srv.URL + "/uplaypc/downloads/205/ABCDEF?_tkn_=exp=1797069636~acl=%2Fuplaypc" +
		"~data=432e1048~hmac=d269395692bcb5c44a6c3cd7904c697b"
	_, err := fetchUbisoftBytes(context.Background(), srv.Client(), signed)
	if err == nil {
		t.Fatal("a 404 must be an error")
	}
	msg := err.Error()
	for _, secret := range []string{"_tkn_", "hmac", "d269395692bcb5c44a6c3cd7904c697b", "exp=1797069636"} {
		if strings.Contains(msg, secret) {
			t.Errorf("error leaks the signed query (%q): %s", secret, msg)
		}
	}
	// The parts that identify the failure survive: which CDN, which object, which status.
	for _, want := range []string{"/uplaypc/downloads/205/ABCDEF", "404"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q lost %q", msg, want)
		}
	}
}
