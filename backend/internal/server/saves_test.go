package server

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	db "github.com/cmspeedau/gamedepot/internal/database/db"
)

// TestUnknownSavePathPlaceholders guards the one validation that saves the operator from a
// delayed failure: a template with a placeholder the desktop cannot expand is stored
// happily, then errors during a sync on the device that runs the game — far from the form
// that created it. {save} and {steamid} are named in the save_paths migration comment but
// default_vars never implemented them, so they belong in the rejected set.
func TestUnknownSavePathPlaceholders(t *testing.T) {
	cases := []struct {
		tmpl string
		want []string
	}{
		{"{appdata}/{p}/saves/**", nil},
		{"{user}/Documents/{name}/save", nil},
		{"{home}/.local/share/gyrostation", nil},
		{"/tmp/opencode/saves-{p}/**", nil},
		{"no placeholders at all", nil},
		{"{savedata}/x", []string{"savedata"}},
		{`{steamid}\Software\Game`, []string{"steamid"}},
		{"{save}", []string{"save"}},
		{"{a}/{b}/c", []string{"a", "b"}},
		{"{appdata}/{oops}", []string{"oops"}},
		{"unterminated {brace", nil},
		{"{}", []string{""}},
	}
	for _, tc := range cases {
		got := unknownPlaceholders(tc.tmpl)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("unknownPlaceholders(%q) = %v, want %v", tc.tmpl, got, tc.want)
		}
	}
}

func TestGamePageSavePathsRenders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(testConfig(), nil)

	filePath := db.SavePath{
		ID: pgtype.UUID{Bytes: uuid.New(), Valid: true}, Platform: "windows", Kind: "file",
		Template: "{appdata}/{p}/saves/**", Recursive: true,
	}
	regPath := db.SavePath{
		ID: pgtype.UUID{Bytes: uuid.New(), Valid: true}, Platform: "windows", Kind: "registry",
		Template: `HKCU\Software\Game\saves`, Recursive: false,
	}

	data := gamePageData("steam")
	gameID := uuid.UUID(data["Game"].(db.Game).ID.Bytes).String()
	data["SavePaths"] = []db.SavePath{filePath, regPath}

	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "game.html", data); err != nil {
		t.Fatalf("game.html with save paths: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"Cloud save locations",
		filePath.Template,
		regPath.Template,
		// The registry row must say the client skips it rather than looking configured.
		"not collected yet",
		`action="/dashboard/games/` + gameID + `/save-paths"`,
		`action="/dashboard/save-paths/` + uuid.UUID(regPath.ID.Bytes).String() + `/delete"`,
		`name="game_id" value="` + gameID + `"`,
		`<option value="windows">`,
		`<option value="*">`,
		`<option value="registry">`,
		`name="template"`,
		`name="recursive" value="1" checked`,
		"Add path",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("save paths section missing %q", want)
		}
	}
	// A file path must not be marked as uncollected.
	if strings.Count(out, "not collected yet") != 1 {
		t.Errorf("expected exactly one registry warning, got %d", strings.Count(out, "not collected yet"))
	}

	// With nothing recorded the page must say saves are off, not render an empty table.
	data["SavePaths"] = []db.SavePath{}
	buf.Reset()
	if err := s.templates.ExecuteTemplate(&buf, "game.html", data); err != nil {
		t.Fatalf("game.html without save paths: %v", err)
	}
	out = buf.String()
	if !strings.Contains(out, "No save locations recorded") {
		t.Error("the empty state must say cloud saves are off for this title")
	}
	if strings.Contains(out, "<th class=\"py-2 px-3\">Platform</th>") {
		t.Error("an empty list should not render a table header")
	}
	// The add form stays available either way.
	if !strings.Contains(out, "Add path") {
		t.Error("the add form must be offered when there are no paths yet")
	}
}
