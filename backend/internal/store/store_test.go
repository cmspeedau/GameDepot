package store

import (
	"strings"
	"testing"
)

// TestResponseShape pins the classifier that lets a provider decode failure describe
// itself without quoting the body it failed on.
func TestResponseShape(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"empty", "", "empty"},
		{"json object", `{`, "JSON"},
		{"json array", `[`, "JSON"},
		{"html", "<html>", "HTML, not JSON"},
		{"binary", "binary", "unrecognised"},
	}
	for _, tc := range cases {
		if got := ResponseShape([]byte(tc.body)); got != tc.want {
			t.Errorf("ResponseShape(%s %q) = %q, want %q", tc.name, tc.body, got, tc.want)
		}
	}
	// The gzip arm needs raw bytes, which a string literal cannot hold honestly.
	if got := ResponseShape([]byte{0x1f, 0x8b, 0x08, 0x00}); got != "gzip, undecoded" {
		t.Errorf("ResponseShape(gzip magic) = %q, want %q", got, "gzip, undecoded")
	}
}

// TestResponseShapeNeverRepeatsTheBody is the reason the function returns a class rather
// than an excerpt: the payloads that fail to decode are the credential-bearing ones.
func TestResponseShapeNeverRepeatsTheBody(t *testing.T) {
	secret := `{"access_token":"super-secret-value","refresh_token":"also-secret"}`
	got := ResponseShape([]byte(secret))
	if got != "JSON" {
		t.Fatalf("shape = %q, want JSON", got)
	}
	// A label, not an excerpt: it must never carry anything from the payload.
	if strings.Contains(got, "secret") || len(got) > len("gzip, undecoded") {
		t.Errorf("a shape label must stay short and fixed, got %q", got)
	}
}
