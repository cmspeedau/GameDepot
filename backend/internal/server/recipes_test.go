package server

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestNormalizeProfileKeepsCollectionsTyped guards the wire shape of a runner recipe.
// A nil Go slice marshals as JSON null, and the desktop decodes args into a Vec: a
// recipe saved without arguments — the common case — arrived as "args": null, the client
// could not parse the profile, and the Play button failed before it ever spawned
// anything. Empty collections are the contract, not null.
func TestNormalizeProfileKeepsCollectionsTyped(t *testing.T) {
	blob, err := json.Marshal(normalizeProfile(RunnerProfile{Runner: "direct", Exe: "game.sh"}))
	if err != nil {
		t.Fatal(err)
	}
	out := string(blob)
	if strings.Contains(out, "null") {
		t.Fatalf("marshalled profile contains null: %s", out)
	}
	if !strings.Contains(out, `"args":[]`) || !strings.Contains(out, `"env":{}`) {
		t.Fatalf("empty collections must marshal as [] and {}, got %s", out)
	}

	// Values already present survive untouched.
	p := normalizeProfile(RunnerProfile{Args: []string{"--windowed"}, Env: map[string]string{"A": "1"}})
	if len(p.Args) != 1 || p.Env["A"] != "1" {
		t.Fatalf("normalization changed populated fields: %+v", p)
	}
}

func TestProfileForResponse(t *testing.T) {
	t.Run("stored nulls become empty collections", func(t *testing.T) {
		stored := []byte(`{"cwd": "", "env": null, "exe": "game.sh", "args": null, "runner": "direct"}`)
		out := profileForResponse(stored)
		if strings.Contains(string(out), "null") {
			t.Fatalf("a pre-fix row still served nulls: %s", out)
		}
		var p RunnerProfile
		if err := json.Unmarshal(out, &p); err != nil {
			t.Fatalf("client-shaped decode failed: %v (%s)", err, out)
		}
		if p.Exe != "game.sh" || p.Runner != "direct" {
			t.Errorf("fields lost in translation: %+v", p)
		}
		if p.Args == nil || p.Env == nil {
			t.Errorf("decoded as nil rather than empty: %+v", p)
		}
	})

	t.Run("no recipe at all is a usable default", func(t *testing.T) {
		out := profileForResponse(nil)
		if strings.Contains(string(out), "null") {
			t.Fatalf("empty profile served nulls: %s", out)
		}
		var p RunnerProfile
		if err := json.Unmarshal(out, &p); err != nil {
			t.Fatal(err)
		}
		if p.Runner != "direct" {
			t.Errorf("runner = %q, want the direct default", p.Runner)
		}
	})

	t.Run("an unparseable blob is passed through rather than dropped", func(t *testing.T) {
		stored := []byte(`{"runner":"weird","extra":{"kept":true}}`)
		out := profileForResponse(stored)
		if !strings.Contains(string(out), `"kept":true`) {
			t.Errorf("unknown content was discarded: %s", out)
		}
	})
}
