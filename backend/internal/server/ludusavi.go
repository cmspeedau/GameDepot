package server

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/cmspeedau/gamedepot/internal/auth"
	db "github.com/cmspeedau/gamedepot/internal/database/db"
	"github.com/cmspeedau/gamedepot/internal/ludusavi"
)

// handleLudusaviImport seeds a game's save locations, and its launch command when it has
// none, from the community database Ludusavi maintains.
//
// This replaces the step that made cloud saves unusable in practice: save paths are
// authored by hand on the game page, so a fresh ingest arrives with none and a sync
// silently collects zero files — reported as success. The database already knows where the
// title keeps its saves and how it is started, and it knows things about games nobody has
// played yet.
//
// Two deliberate limits:
//
//   - Rows are added, never overwritten. An operator who narrowed a path to one folder is
//     not re-widened by pressing import again; the flash says how many were added.
//   - The launch command is only filled in when the recipe has no executable. Ludusavi's
//     entry is a hint from a community dataset, not a verified launch, and it must not
//     replace something that demonstrably works.
func (s *Server) handleLudusaviImport(c *gin.Context) {
	gameID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.String(http.StatusBadRequest, "bad id")
		return
	}
	sess := c.MustGet("session").(*auth.Session)
	back := "/dashboard/games/" + gameID.String()
	ctx := c.Request.Context()
	game, err := s.db.GetGameByID(ctx, pgtype.UUID{Bytes: gameID, Valid: true})
	if err != nil {
		c.Redirect(http.StatusFound, back+"?flash="+urlEscape("game not found"))
		return
	}

	m, source, err := ludusavi.Fetch(ctx, s.cfg.DataDir+"/ludusavi/manifest.yaml",
		&http.Client{Timeout: 3 * time.Minute}, 0)
	if err != nil {
		// The cause goes to the log; the operator gets the one line that tells them
		// whether to retry or file it.
		slog.ErrorContext(ctx, "ludusavi import failed", "game", game.Name, "err", err)
		c.Redirect(http.StatusFound, back+"?flash="+urlEscape("ludusavi: "+err.Error()))
		return
	}

	key, entry, near := m.Lookup(game.Name)
	if key == "" {
		msg := "not in the ludusavi database"
		if len(near) > 0 {
			msg += " — close: " + strings.Join(near, ", ")
		}
		c.Redirect(http.StatusFound, back+"?flash="+urlEscape(msg))
		return
	}

	existing, _ := s.db.ListSavePaths(ctx, pgtype.UUID{Bytes: gameID, Valid: true})
	added, skipped := 0, 0
	for _, p := range entry.SavePaths() {
		dupe := false
		for _, e := range existing {
			if e.Platform == p.Platform && e.Template == p.Template {
				dupe = true
				break
			}
		}
		if dupe {
			skipped++
			continue
		}
		if _, err := s.db.AddSavePath(ctx, db.AddSavePathParams{
			ID:        pgtype.UUID{Bytes: uuid.New(), Valid: true},
			GameID:    pgtype.UUID{Bytes: gameID, Valid: true},
			Platform:  p.Platform,
			Kind:      "file",
			Template:  p.Template,
			Recursive: p.Recursive,
			CreatedBy: pgtype.UUID{Bytes: sess.UserID, Valid: true},
		}); err != nil {
			slog.ErrorContext(ctx, "ludusavi save path not written",
				"game", game.Name, "platform", p.Platform, "err", err)
			c.Redirect(http.StatusFound, back+"?flash="+urlEscape("could not write a save path"))
			return
		}
		added++
	}

	// The launch command fills an empty recipe only.
	launchNote := ""
	exe, args, ok := entry.LaunchHint(ludusavi.PlatformWindows)
	if ok {
		recipe, err := s.db.GetRunnerRecipeForGame(ctx, pgtype.UUID{Bytes: gameID, Valid: true})
		if err == nil {
			var p RunnerProfile
			_ = json.Unmarshal(recipe.Profile, &p)
			if strings.TrimSpace(p.Exe) == "" {
				p.Exe = exe
				p.Args = args
				if p.Runner == "" {
					p.Runner = "direct"
				}
				blob, err := json.Marshal(normalizeProfile(p))
				if err == nil {
					if _, err := s.db.UpdateRunnerRecipe(ctx, db.UpdateRunnerRecipeParams{
						ID: recipe.ID, Profile: blob, Source: recipe.Source,
						Compatibility: recipe.Compatibility,
					}); err != nil {
						slog.ErrorContext(ctx, "ludusavi launch hint not written",
							"game", game.Name, "err", err)
					} else {
						launchNote = ", launch set to " + exe
					}
				}
			} else {
				launchNote = ", launch left as authored"
			}
		} else {
			launchNote = ", no recipe to fill"
		}
	}

	slog.InfoContext(ctx, "ludusavi import", "game", game.Name, "key", key,
		"source", source, "paths_added", added, "paths_present", skipped, "launch", launchNote != "")
	msg := "imported from ludusavi: " + strconv.Itoa(added) + " path(s) added"
	if skipped > 0 {
		msg += ", " + strconv.Itoa(skipped) + " already present"
	}
	c.Redirect(http.StatusFound, back+"?flash="+urlEscape(msg+launchNote))
}
