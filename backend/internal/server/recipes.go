package server

import (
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
