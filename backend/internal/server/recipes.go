package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	db "github.com/cmspeedau/gamedepot/internal/database/db"
)

// handleGameRecipe serves the runner recipe (if any) for a game to a paired client.
func (s *Server) handleGameRecipe(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "bad_request", "message": "bad game id"}})
		return
	}
	gameID := pgtype.UUID{Bytes: id, Valid: true}

	var recipe db.RunnerRecipe
	if v := c.Query("versionId"); v != "" {
		vid, err := uuid.Parse(v)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "bad_request", "message": "bad version id"}})
			return
		}
		recipe, err = s.db.GetRunnerRecipeForVersion(c.Request.Context(), db.GetRunnerRecipeForVersionParams{
			GameID:    gameID,
			VersionID: pgtype.UUID{Bytes: vid, Valid: true},
		})
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"code": "not_found", "message": "recipe not found"}})
			return
		}
	} else {
		recipe, err = s.db.GetRunnerRecipeForGame(c.Request.Context(), gameID)
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"code": "not_found", "message": "recipe not found"}})
			return
		}
	}

	// Re-marshal from the typed shape rather than passing the stored blob through:
	// recipes written before the empty-collection fix still carry "args": null in the
	// database, and a client cannot decode that.
	profile := profileForResponse(recipe.Profile)
	// The runner id is what the device reported rather than what someone typed, whenever
	// the recipe does not already state one. A recipe that names a runner keeps it: an
	// operator's decision outranks one machine's inventory.
	if id := s.autoRunnerID(c); id != "" {
		profile = withRunnerID(profile, id)
	}
	c.JSON(http.StatusOK, gin.H{
		"id":     uuid.UUID(recipe.ID.Bytes).String(),
		"gameId": uuid.UUID(recipe.GameID.Bytes).String(),
		"versionId": func() string {
			if recipe.VersionID.Valid {
				return uuid.UUID(recipe.VersionID.Bytes).String()
			}
			return ""
		}(),
		"profile":       profile,
		"source":        recipe.Source,
		"compatibility": recipe.Compatibility,
		"createdAt":     recipe.CreatedAt.Time.UTC().Format("2006-01-02T15:04:05Z07:00"),
		"updatedAt":     recipe.UpdatedAt.Time.UTC().Format("2006-01-02T15:04:05Z07:00"),
	})
}

// handleRecordCompatibility lets a paired client report the outcome of a real
// launch attempt against a game's recipe. It updates the recipe's compatibility
// field (creating a game-wide recipe if none exists yet).
func (s *Server) handleRecordCompatibility(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "bad_request", "message": "bad game id"}})
		return
	}
	gameID := pgtype.UUID{Bytes: id, Valid: true}
	compat := strings.TrimSpace(c.PostForm("compatibility"))
	if compat == "" {
		// also accept JSON body
		var body struct {
			Compatibility string `json:"compatibility"`
		}
		_ = c.ShouldBindJSON(&body)
		compat = strings.TrimSpace(body.Compatibility)
	}
	if compat == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "bad_request", "message": "compatibility required"}})
		return
	}
	existing, err := s.db.GetRunnerRecipeForGame(c.Request.Context(), gameID)
	if err == nil {
		_, err = s.db.UpdateRunnerRecipe(c.Request.Context(), db.UpdateRunnerRecipeParams{
			ID:            existing.ID,
			Profile:       existing.Profile,
			Source:        existing.Source,
			Compatibility: compat,
		})
	} else {
		_, err = s.db.CreateRunnerRecipe(c.Request.Context(), db.CreateRunnerRecipeParams{
			ID:            pgtype.UUID{Bytes: uuid.New(), Valid: true},
			GameID:        gameID,
			Profile:       []byte("{}"),
			Source:        "client",
			Compatibility: compat,
		})
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"code": "server_error", "message": "save failed"}})
		return
	}
	c.JSON(http.StatusOK, gin.H{"gameId": id.String(), "compatibility": compat})
}

// RunnerProfile is the validated shape of a runner recipe's profile. It replaces
// the previous unvalidated blob served to clients.
type RunnerProfile struct {
	Runner      string            `json:"runner"`      // direct | umu | store_client
	Exe         string            `json:"exe"`         // path inside the install, relative
	Args        []string          `json:"args"`        // arguments, never shell-expanded
	Env         map[string]string `json:"env"`         // extra environment variables
	Cwd         string            `json:"cwd"`         // working directory inside the install
	RunnerID    string            `json:"runnerId"`    // umu runner id (when runner=umu)
	StoreClient string            `json:"storeClient"` // provider name (when runner=store_client)
}

var validRunners = map[string]bool{"direct": true, "umu": true, "store_client": true}

// normalizeProfile replaces nil collections with empty ones so a profile always marshals
// as "args": [] and "env": {}. Go writes a nil slice as JSON null, and the desktop cannot
// decode null into a Vec — so a recipe saved with no arguments, which is the common case,
// would break GET /api/v1/games/:id/recipe for every client.
func normalizeProfile(p RunnerProfile) RunnerProfile {
	if p.Args == nil {
		p.Args = []string{}
	}
	if p.Env == nil {
		p.Env = map[string]string{}
	}
	return p
}

// profileForResponse renders a stored profile blob for the client. A blob that parses is
// re-marshalled from the typed shape so nulls become empty collections; one that does not
// is served as found rather than failing the route, because a recipe the client can read
// is better than a 500.
func profileForResponse(raw []byte) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`{"runner":"direct","args":[],"env":{}}`)
	}
	if p, err := parseRunnerProfile(string(raw)); err == nil {
		blob, marshalErr := json.Marshal(normalizeProfile(p))
		if marshalErr == nil {
			return blob
		}
	}
	return json.RawMessage(raw)
}

// parseRunnerProfile validates and decodes a profile JSON blob.
func parseRunnerProfile(raw string) (RunnerProfile, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return RunnerProfile{Runner: "direct"}, nil
	}
	var p RunnerProfile
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return RunnerProfile{}, fmt.Errorf("invalid profile json: %w", err)
	}
	if p.Runner == "" {
		p.Runner = "direct"
	}
	if !validRunners[p.Runner] {
		return RunnerProfile{}, fmt.Errorf("unknown runner %q", p.Runner)
	}
	if p.Runner == "umu" && p.RunnerID == "" {
		return RunnerProfile{}, fmt.Errorf("runnerId required for umu")
	}
	if p.Runner == "store_client" && p.StoreClient == "" {
		return RunnerProfile{}, fmt.Errorf("storeClient required for store_client")
	}
	return p, nil
}

// handleReportRunners records which runner software the calling device has, and which of
// them it picked.
//
// This is what makes the recipe's runner id a fact instead of a guess. The field used to be
// a string an operator typed into a form with no way to know whether that build existed
// anywhere; a device that has GE-Proton11, a CachyOS build and UMU-Proton can run the same
// title under any of them, and the choice changes the result. The report replaces the
// device's rows, so a removed runner cannot linger as a suggestion.
//
// It does not change what the device launches with — the client picks from its own
// discovery and its own setting — it only tells the instance what is there.
func (s *Server) handleReportRunners(c *gin.Context) {
	client := c.MustGet("client").(db.Client)
	var body struct {
		Chosen string `json:"chosen"`
		Umu    string `json:"umu"`
		Builds []struct {
			Kind    string `json:"kind"`
			Version string `json:"version"`
			Path    string `json:"path"`
		} `json:"builds"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "bad_request", "message": "invalid body"}})
		return
	}
	ctx := c.Request.Context()
	if err := s.db.DeleteClientRunners(ctx, client.ID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"code": "internal", "message": "report failed"}})
		return
	}
	count := 0
	if umu := strings.TrimSpace(body.Umu); umu != "" {
		if err := s.db.InsertClientRunner(ctx, db.InsertClientRunnerParams{
			ClientID: client.ID, Kind: "umu", Version: "umu-run", Path: umu,
			Chosen: false,
		}); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"code": "internal", "message": "report failed"}})
			return
		}
		count++
	}
	chosen := strings.TrimSpace(body.Chosen)
	for _, b := range body.Builds {
		version := strings.TrimSpace(b.Version)
		kind := strings.TrimSpace(b.Kind)
		if version == "" || kind == "" {
			continue
		}
		if err := s.db.InsertClientRunner(ctx, db.InsertClientRunnerParams{
			ClientID: client.ID, Kind: kind, Version: version,
			Path:   strings.TrimSpace(b.Path),
			Chosen: version == chosen,
		}); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"code": "internal", "message": "report failed"}})
			return
		}
		count++
	}
	c.JSON(http.StatusOK, gin.H{"reported": count})
}

// autoRunnerID is what the requesting device reported, or "" if it has reported nothing.
// Whether that value may be used is decided in one place — withRunnerID, which refuses to
// overwrite a stored one — because a precedence rule enforced in two places cannot be
// tested: removing either half still passes.
func (s *Server) autoRunnerID(c *gin.Context) string {
	value, ok := c.Get("client")
	if !ok {
		return ""
	}
	client, ok := value.(db.Client)
	if !ok {
		return ""
	}
	return s.reportedRunnerID(c.Request.Context(), client.ID)
}

// withRunnerID sets the one field on an already-rendered profile, and is where the
// precedence lives: a recipe that already names a runner was set deliberately, and an
// operator outranks one machine's inventory. A profile that does not parse is passed
// through unchanged — a recipe the server cannot read is still served rather than turned
// into a 500.
func withRunnerID(raw json.RawMessage, id string) json.RawMessage {
	if id == "" {
		return raw
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return raw
	}
	if v, ok := m["runnerId"].(string); ok && strings.TrimSpace(v) != "" {
		return raw
	}
	m["runnerId"] = id
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}

// reportedRunnerID is the runner id the instance can state as fact for this device: what
// the device itself reported, preferring the build it chose. An empty string means nothing
// has ever been reported, which the dashboard renders as a blank field ready for someone
// to fill in rather than as a value it invented.
func (s *Server) reportedRunnerID(ctx context.Context, clientID pgtype.UUID) string {
	if !clientID.Valid {
		return ""
	}
	row, err := s.db.GetClientRunnerPreference(ctx, clientID)
	if err != nil {
		return ""
	}
	return row.Version
}

// handleSaveRunnerRecipe creates or updates the recipe for a game (game-wide,
// no specific version).
func (s *Server) handleSaveRunnerRecipe(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.String(http.StatusBadRequest, "bad game id")
		return
	}
	runner := c.PostForm("runner")
	if runner == "" {
		runner = "direct"
	}
	profile := RunnerProfile{
		Runner:      runner,
		Exe:         strings.TrimSpace(c.PostForm("exe")),
		Cwd:         strings.TrimSpace(c.PostForm("cwd")),
		RunnerID:    strings.TrimSpace(c.PostForm("runner_id")),
		StoreClient: strings.TrimSpace(c.PostForm("store_client")),
	}
	if args := strings.TrimSpace(c.PostForm("args")); args != "" {
		profile.Args = strings.Fields(args)
	}
	if env := strings.TrimSpace(c.PostForm("env")); env != "" {
		profile.Env = map[string]string{}
		for _, line := range strings.Split(env, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			kv := strings.SplitN(line, "=", 2)
			if len(kv) == 2 {
				profile.Env[strings.TrimSpace(kv[0])] = strings.TrimSpace(kv[1])
			}
		}
	}
	profile = normalizeProfile(profile)
	if _, err := parseRunnerProfile(mustMarshal(profile)); err != nil {
		c.Redirect(http.StatusFound, "/dashboard/games/"+id.String()+"?flash="+urlEscape(err.Error()))
		return
	}
	blob, _ := json.Marshal(profile)
	gameID := pgtype.UUID{Bytes: id, Valid: true}
	existing, err := s.db.GetRunnerRecipeForGame(c.Request.Context(), gameID)
	if err == nil {
		_, err = s.db.UpdateRunnerRecipe(c.Request.Context(), db.UpdateRunnerRecipeParams{
			ID:            existing.ID,
			Profile:       blob,
			Source:        "manual",
			Compatibility: existing.Compatibility,
		})
	} else {
		_, err = s.db.CreateRunnerRecipe(c.Request.Context(), db.CreateRunnerRecipeParams{
			ID:            pgtype.UUID{Bytes: uuid.New(), Valid: true},
			GameID:        gameID,
			Profile:       blob,
			Source:        "manual",
			Compatibility: "untested",
		})
	}
	if err != nil {
		c.Redirect(http.StatusFound, "/dashboard/games/"+id.String()+"?flash=save+failed")
		return
	}
	c.Redirect(http.StatusFound, "/dashboard/games/"+id.String()+"?flash=recipe+saved")
}

func mustMarshal(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// handleDeleteRunnerRecipe removes the game-wide recipe.
func (s *Server) handleDeleteRunnerRecipe(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.String(http.StatusBadRequest, "bad game id")
		return
	}
	recipe, err := s.db.GetRunnerRecipeForGame(c.Request.Context(), pgtype.UUID{Bytes: id, Valid: true})
	if err == nil {
		_ = s.db.DeleteRunnerRecipe(c.Request.Context(), recipe.ID)
	}
	c.Redirect(http.StatusFound, "/dashboard/games/"+id.String()+"?flash=recipe+deleted")
}
