package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/cmspeedau/gamedepot/internal/auth"
	db "github.com/cmspeedau/gamedepot/internal/database/db"
	"github.com/cmspeedau/gamedepot/internal/metadata"
)

// ---------- objects ----------

func (s *Server) objectPath(sha []byte) string {
	hexsha := hex.EncodeToString(sha)
	return filepath.Join(s.cfg.DataDir, "objects", hexsha[:2], hexsha)
}

func storeFile(dst string, src multipart.File, size int64) (string, error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	tmp := dst + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	w := io.MultiWriter(f, h)
	if _, err := io.Copy(w, src); err != nil {
		f.Close()
		os.Remove(tmp)
		return "", err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return "", err
	}
	f.Close()
	sum := hex.EncodeToString(h.Sum(nil))
	if sum != filepath.Base(dst) {
		os.Remove(tmp)
		return "", fmt.Errorf("hash mismatch")
	}
	if err := os.Rename(tmp, dst); err != nil {
		// maybe already exists
		os.Remove(tmp)
		if _, err2 := os.Stat(dst); err2 != nil {
			return "", err
		}
	}
	return sum, nil
}

func (s *Server) handleObjectServe(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.Status(400)
		return
	}
	obj, err := s.db.GetObjectByID(c.Request.Context(), pgtype.UUID{Bytes: id, Valid: true})
	if err != nil {
		c.Status(404)
		return
	}
	sha := obj.Sha256
	path := s.objectPath(sha)
	f, err := os.Open(path)
	if err != nil {
		c.Status(404)
		return
	}
	defer f.Close()

	etag := `"` + hex.EncodeToString(sha) + `"`
	if inm := c.GetHeader("If-None-Match"); inm != "" && inm == etag {
		c.Status(304)
		return
	}
	c.Header("ETag", etag)
	c.Header("Cache-Control", "public, max-age=31536000, immutable")
	c.Header("Content-Type", obj.ContentType)
	c.Status(200)
	io.Copy(c.Writer, f)
}

func (s *Server) handleObjectUpload(c *gin.Context) {
	file, header, err := c.Request.FormFile("file")
	if err != nil {
		c.String(400, "missing file")
		return
	}
	defer file.Close()

	// compute hash first by reading into temp
	tmpDir := filepath.Join(s.cfg.DataDir, "objects")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		c.String(500, "mkdir error")
		return
	}
	tmp, err := os.CreateTemp(tmpDir, ".upload-*")
	if err != nil {
		c.String(500, "temp error")
		return
	}
	tmpPath := tmp.Name()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), file); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		c.String(500, "read error")
		return
	}
	tmp.Close()
	sum := h.Sum(nil)

	dst := s.objectPath(sum)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		os.Remove(tmpPath)
		c.String(500, "mkdir error")
		return
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		// maybe exists; remove tmp
		os.Remove(tmpPath)
		if _, err2 := os.Stat(dst); err2 != nil {
			c.String(500, "store error")
			return
		}
	}

	// content type
	ct := header.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/octet-stream"
	}

	// upsert object row
	existing, err := s.db.GetObjectBySHA256(c.Request.Context(), sum)
	var objID uuid.UUID
	if err == nil {
		objID = existing.ID.Bytes
	} else {
		id := uuid.New()
		row, err := s.db.CreateObject(c.Request.Context(), db.CreateObjectParams{
			ID:          pgtype.UUID{Bytes: id, Valid: true},
			Sha256:      sum,
			Size:        header.Size,
			ContentType: ct,
		})
		if err != nil {
			// maybe race; try get
			if ex, err2 := s.db.GetObjectBySHA256(c.Request.Context(), sum); err2 == nil {
				objID = ex.ID.Bytes
			} else {
				c.String(500, "db error")
				return
			}
		} else {
			objID = row.ID.Bytes
		}
	}

	// redirect back with flash containing id
	c.Redirect(http.StatusFound, "/dashboard/objects?flash=uploaded:"+uuid.UUID(objID).String())
}

// ---------- games ----------

// adminListPageSize is how many rows the admin lists show per page when the
// request does not ask for a different size.
const adminListPageSize = 20

// adminSearchPattern turns a raw search box value into an ILIKE pattern,
// defaulting to a match-all pattern when the box is empty.
func adminSearchPattern(raw string) string {
	q := strings.TrimSpace(raw)
	if q == "" {
		return "%"
	}
	return "%" + strings.ReplaceAll(q, "%", "\\%") + "%"
}

func (s *Server) handleGamesPage(c *gin.Context) {
	page := 1
	if n, err := strconv.Atoi(c.Query("page")); err == nil && n > 1 {
		page = n
	}
	limit := int32(adminListPageSize)
	offset := int32((page - 1) * adminListPageSize)
	pattern := adminSearchPattern(c.Query("q"))
	games, err := s.db.ListGamesPage(c.Request.Context(), db.ListGamesPageParams{Name: pattern, Limit: limit, Offset: offset})
	if err != nil {
		c.String(500, "list games failed")
		return
	}
	total, err := s.db.CountGamesPage(c.Request.Context(), pattern)
	if err != nil {
		c.String(500, "count games failed")
		return
	}
	pages := int(int64((total + int64(limit) - 1) / int64(limit)))
	if page > pages && pages > 0 {
		page = pages
	}
	prev, next := 0, 0
	if page > 1 {
		prev = page - 1
	}
	if page < pages {
		next = page + 1
	}
	data := gin.H{
		"Title":  "Games",
		"Games":  games,
		"Page":   page,
		"Pages":  pages,
		"Total":  total,
		"Search": strings.TrimSpace(c.Query("q")),
		"Prev":   prev,
		"Next":   next,
	}
	if c.GetHeader("HX-Request") == "true" {
		// HTMX updates this list through fragments, so an in-place search or page
		// change answers with the list fragment alone.
		s.render(c, "games_table", data)
		return
	}
	s.render(c, "games.html", data)
}

func (s *Server) handleGameNew(c *gin.Context) {
	companies, _ := s.db.ListCompanies(c.Request.Context())
	tags, _ := s.db.ListTags(c.Request.Context())
	provider := ""
	if s.metadata != nil {
		provider = s.metadata.Name()
	}
	s.render(c, "game_form.html", gin.H{
		"Title":            "New game",
		"Companies":        companies,
		"Tags":             tags,
		"MetadataProvider": provider,
		"Providers":        s.providerNames(),
		"MetadataChoices":  len(s.providers) > 1,
	})
}

func (s *Server) handleGameCreate(c *gin.Context) {
	name := strings.TrimSpace(c.PostForm("name"))
	slug := strings.TrimSpace(c.PostForm("slug"))
	summary := c.PostForm("summary")
	description := c.PostForm("description")
	if name == "" {
		c.Redirect(http.StatusFound, "/dashboard/games/new?flash=name+required")
		return
	}
	if slug == "" {
		slug = slugify(name)
	}
	id := uuid.New()
	var coverID pgtype.UUID
	if v := c.PostForm("cover_object_id"); v != "" {
		if u, err := uuid.Parse(v); err == nil {
			coverID = pgtype.UUID{Bytes: u, Valid: true}
		}
	}
	_, err := s.db.CreateGame(c.Request.Context(), db.CreateGameParams{
		ID:            pgtype.UUID{Bytes: id, Valid: true},
		Slug:          slug,
		Name:          name,
		Summary:       summary,
		Description:   description,
		CoverObjectID: coverID,
	})
	if err != nil {
		c.Redirect(http.StatusFound, "/dashboard/games/new?flash=create+failed")
		return
	}
	c.Redirect(http.StatusFound, "/dashboard/games/"+id.String()+"?flash=created")
}

func (s *Server) handleGamePage(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.String(400, "bad id")
		return
	}
	game, err := s.db.GetGameByID(c.Request.Context(), pgtype.UUID{Bytes: id, Valid: true})
	if err != nil {
		c.String(404, "not found")
		return
	}
	versions, _ := s.db.ListGameVersions(c.Request.Context(), pgtype.UUID{Bytes: id, Valid: true})
	type versionLaunch struct {
		Version  db.GameVersion
		Launches []db.Launch
	}
	vls := make([]versionLaunch, 0, len(versions))
	for _, v := range versions {
		ls, _ := s.db.ListLaunchesForVersion(c.Request.Context(), v.ID)
		vls = append(vls, versionLaunch{Version: v, Launches: ls})
	}
	companies, _ := s.db.ListCompaniesForGame(c.Request.Context(), pgtype.UUID{Bytes: id, Valid: true})
	tags, _ := s.db.ListTagsForGame(c.Request.Context(), pgtype.UUID{Bytes: id, Valid: true})
	allCompanies, _ := s.db.ListCompanies(c.Request.Context())
	allTags, _ := s.db.ListTags(c.Request.Context())
	developerIDs := map[string]bool{}
	publisherIDs := map[string]bool{}
	for _, company := range companies {
		key := uuid.UUID(company.ID.Bytes).String()
		switch company.Role {
		case "publisher":
			publisherIDs[key] = true
		default:
			developerIDs[key] = true
		}
	}
	tagIDs := map[string]bool{}
	for _, tag := range tags {
		tagIDs[uuid.UUID(tag.ID.Bytes).String()] = true
	}
	recipe, _ := s.db.GetRunnerRecipeForGame(c.Request.Context(), pgtype.UUID{Bytes: id, Valid: true})
	// Save locations are per game and per platform; the desktop reads them through
	// GET /api/v1/saves/manifests/:gameId and collects nothing without them.
	savePaths, _ := s.db.ListSavePaths(c.Request.Context(), pgtype.UUID{Bytes: id, Valid: true})
	var recipeProfile RunnerProfile
	if len(recipe.Profile) > 0 {
		_ = json.Unmarshal(recipe.Profile, &recipeProfile)
	}
	// The runner id is a fact about the fleet until an operator overrules it. Devices
	// report what they actually have, so the page shows that read-only; an empty field
	// means nothing has been reported and nobody has typed one, and stays editable for
	// exactly that case.
	runnerReported := false
	if strings.TrimSpace(recipeProfile.RunnerID) == "" {
		if row, err := s.db.GetLatestClientRunner(c.Request.Context()); err == nil {
			recipeProfile.RunnerID = row.Version
			runnerReported = true
		}
	}
	provider := ""
	if s.metadata != nil {
		provider = s.metadata.Name()
	}
	s.render(c, "game.html", gin.H{
		"Title":            game.Name,
		"Game":             game,
		"Versions":         versions,
		"VersionLaunches":  vls,
		"Companies":        companies,
		"Tags":             tags,
		"AllCompanies":     allCompanies,
		"AllTags":          allTags,
		"DeveloperIDs":     developerIDs,
		"PublisherIDs":     publisherIDs,
		"TagIDs":           tagIDs,
		"MetadataProvider": provider,
		"Providers":        s.providerNames(),
		"MetadataChoices":  len(s.providers) > 1,
		"Recipe":           recipe,
		"RecipeProfile":    recipeProfile,
		"RunnerReported":   runnerReported,
		"SavePaths":        savePaths,
	})
}

func (s *Server) handleGameVersions(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(400, gin.H{"error": gin.H{"code": "bad_request", "message": "bad id"}})
		return
	}
	versions, err := s.db.ListGameVersions(c.Request.Context(), pgtype.UUID{Bytes: id, Valid: true})
	if err != nil {
		c.JSON(404, gin.H{"error": gin.H{"code": "not_found", "message": "game not found"}})
		return
	}
	type item struct {
		ID         string `json:"id"`
		Name       string `json:"name"`
		Platform   string `json:"platform"`
		TotalSize  int64  `json:"totalSize"`
		ReleasedAt string `json:"releasedAt"`
	}
	out := make([]item, 0, len(versions))
	for _, v := range versions {
		out = append(out, item{
			ID:         uuidOf(v.ID),
			Name:       v.Name,
			Platform:   v.Platform,
			TotalSize:  v.TotalSize,
			ReleasedAt: timeOf(v.CreatedAt),
		})
	}
	c.JSON(200, out)
}

func (s *Server) handleGameUpdate(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.String(400, "bad id")
		return
	}
	gameID := pgtype.UUID{Bytes: id, Valid: true}
	name := strings.TrimSpace(c.PostForm("name"))
	slug := strings.TrimSpace(c.PostForm("slug"))
	summary := c.PostForm("summary")
	description := c.PostForm("description")
	if slug == "" {
		slug = slugify(name)
	}
	var coverID pgtype.UUID
	if v := c.PostForm("cover_object_id"); v != "" {
		if u, err := uuid.Parse(v); err == nil {
			coverID = pgtype.UUID{Bytes: u, Valid: true}
		}
	}
	_ = s.db.UpdateGame(c.Request.Context(), db.UpdateGameParams{
		ID:            gameID,
		Slug:          slug,
		Name:          name,
		Summary:       summary,
		Description:   description,
		CoverObjectID: coverID,
		ReleasedAt:    parseReleaseDate(c.PostForm("released_at")),
	})
	// The relations are part of the manual metadata surface: an empty selection
	// clears the role rather than leaving an old value behind.
	s.setGameCompanyIDs(c.Request.Context(), id, "developer", c.PostFormArray("developers"))
	s.setGameCompanyIDs(c.Request.Context(), id, "publisher", c.PostFormArray("publishers"))
	s.setGameTagIDs(c.Request.Context(), id, c.PostFormArray("tags"))
	c.Redirect(http.StatusFound, "/dashboard/games/"+id.String()+"?flash=updated")
}

// parseReleaseDate accepts the date input's value. An empty or malformed value
// clears the date, matching what the form showed.
func parseReleaseDate(raw string) pgtype.Timestamptz {
	if strings.TrimSpace(raw) == "" {
		return pgtype.Timestamptz{}
	}
	t, err := time.Parse("2006-01-02", strings.TrimSpace(raw))
	if err != nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: t, Valid: true}
}

// setGameCompanyIDs replaces one role's companies with the submitted set. Roles are
// separate so saving developers does not touch publishers.
func (s *Server) setGameCompanyIDs(ctx context.Context, gameID uuid.UUID, role string, raw []string) {
	gid := pgtype.UUID{Bytes: gameID, Valid: true}
	_ = s.db.UnlinkGameCompaniesByRole(ctx, db.UnlinkGameCompaniesByRoleParams{GameID: gid, Role: role})
	seen := map[string]bool{}
	for _, value := range raw {
		u, err := uuid.Parse(strings.TrimSpace(value))
		if err != nil || seen[u.String()] {
			continue
		}
		seen[u.String()] = true
		_ = s.db.LinkGameCompany(ctx, db.LinkGameCompanyParams{
			GameID:    gid,
			CompanyID: pgtype.UUID{Bytes: u, Valid: true},
			Role:      role,
		})
	}
}

// setGameTagIDs replaces the game's tags with the submitted set.
func (s *Server) setGameTagIDs(ctx context.Context, gameID uuid.UUID, raw []string) {
	gid := pgtype.UUID{Bytes: gameID, Valid: true}
	_ = s.db.UnlinkGameTags(ctx, gid)
	seen := map[string]bool{}
	for _, value := range raw {
		u, err := uuid.Parse(strings.TrimSpace(value))
		if err != nil || seen[u.String()] {
			continue
		}
		seen[u.String()] = true
		_ = s.db.LinkGameTag(ctx, db.LinkGameTagParams{
			GameID: gid,
			TagID:  pgtype.UUID{Bytes: u, Valid: true},
		})
	}
}

// handleGameMetadataSearch answers the game page's lookup box with a fragment of
// candidates. It is a GET so a failed attempt costs nothing to retry, and it never
// writes: applying is a separate, explicit action.
func (s *Server) handleGameMetadataSearch(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.String(400, "bad id")
		return
	}
	s.renderMetadataSearch(c, id.String())
}

// handleMetadataSearch is the same lookup for the create page, where there is no game yet
// to apply onto: the fragment offers Create and the chosen match becomes the new row.
func (s *Server) handleMetadataSearch(c *gin.Context) {
	s.renderMetadataSearch(c, "")
}

// metadataProvider resolves the source a request asked for. An empty name takes the default,
// which keeps every link and form built before a second provider existed working, and so does
// an unfamiliar name: a stale page should still answer rather than fail.
func (s *Server) metadataProvider(name string) metadata.Provider {
	if name != "" {
		for _, p := range s.providers {
			if p.Name() == name {
				return p
			}
		}
	}
	return s.metadata
}

// providerNames lists the enabled sources for the dashboard's picker.
func (s *Server) providerNames() []string {
	names := make([]string, 0, len(s.providers))
	for _, p := range s.providers {
		names = append(names, p.Name())
	}
	return names
}

// renderMetadataSearch answers a lookup box with a fragment of candidates. It is a GET so
// a failed attempt costs nothing to retry, and it never writes — applying or creating is
// the separate, explicit action.
func (s *Server) renderMetadataSearch(c *gin.Context, gameID string) {
	query := strings.TrimSpace(c.Query("q"))
	provider := s.metadataProvider(c.Query("p"))
	data := gin.H{"GameID": gameID, "Query": query, "Create": gameID == ""}
	if provider == nil {
		data["Error"] = "No metadata provider is configured. Edit the fields by hand."
		s.render(c, "game_metadata_results.html", data)
		return
	}
	data["Provider"] = provider.Name()
	if query == "" {
		s.render(c, "game_metadata_results.html", data)
		return
	}
	hits, err := provider.Search(c.Request.Context(), query)
	if err != nil {
		data["Error"] = "Lookup failed: " + err.Error()
	} else {
		data["Hits"] = hits
	}
	s.render(c, "game_metadata_results.html", data)
}

// handleGameMetadataApply copies one provider result onto the game. Fields the
// provider did not supply keep their current value, and the cover is downloaded
// into the object store so the catalog still serves local art. Every field stays
// editable afterwards, which is the manual fallback.
func (s *Server) handleGameMetadataApply(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.String(400, "bad id")
		return
	}
	gameID := pgtype.UUID{Bytes: id, Valid: true}
	game, err := s.db.GetGameByID(c.Request.Context(), gameID)
	if err != nil {
		c.String(404, "not found")
		return
	}
	provider := s.metadataProvider(c.PostForm("provider"))
	if provider == nil {
		c.Redirect(http.StatusFound, "/dashboard/games/"+id.String()+"?flash="+urlEscape("no metadata provider is configured"))
		return
	}
	externalID := strings.TrimSpace(c.PostForm("id"))
	result, err := provider.Fetch(c.Request.Context(), externalID)
	if err != nil {
		c.Redirect(http.StatusFound, "/dashboard/games/"+id.String()+"?flash="+urlEscape("lookup failed: "+err.Error()))
		return
	}

	coverID, coverNote := s.metadataCover(c.Request.Context(), result)
	params := db.UpdateGameParams{
		ID:            gameID,
		Slug:          game.Slug,
		Name:          game.Name,
		Summary:       game.Summary,
		Description:   game.Description,
		CoverObjectID: coverID,
		ReleasedAt:    game.ReleasedAt,
	}
	if result.Title != "" {
		params.Name = result.Title
	}
	if result.Summary != "" {
		params.Summary = result.Summary
	}
	if result.Description != "" {
		params.Description = result.Description
	}
	if result.ReleasedAt != nil {
		params.ReleasedAt = pgtype.Timestamptz{Time: *result.ReleasedAt, Valid: true}
	}
	if err := s.db.UpdateGame(c.Request.Context(), params); err != nil {
		c.Redirect(http.StatusFound, "/dashboard/games/"+id.String()+"?flash="+urlEscape("save failed: "+err.Error()))
		return
	}
	s.metadataRelations(c.Request.Context(), id, result)
	s.setMetadataRef(c.Request.Context(), gameID, provider.Name(), externalID)
	flash := "metadata applied from " + provider.Name() + ": " + params.Name + coverNote
	c.Redirect(http.StatusFound, "/dashboard/games/"+id.String()+"?flash="+urlEscape(flash))
}

// handleGameCreateFromMetadata creates a catalog entry from a provider match, so adding a
// known game is a search and a choice rather than eight empty fields typed by hand. The
// operator still picked the match, which is what keeps a provider non-authoritative: a
// wrong title is refused before it can become a row.
func (s *Server) handleGameCreateFromMetadata(c *gin.Context) {
	provider := s.metadataProvider(c.PostForm("provider"))
	if provider == nil {
		c.Redirect(http.StatusFound, "/dashboard/games/new?flash="+urlEscape("no metadata provider is configured"))
		return
	}
	externalID := strings.TrimSpace(c.PostForm("id"))
	result, err := provider.Fetch(c.Request.Context(), externalID)
	if err != nil {
		c.Redirect(http.StatusFound, "/dashboard/games/new?flash="+urlEscape("lookup failed: "+err.Error()))
		return
	}
	// A match with no title cannot name a row, so the typed query is the fallback rather
	// than an invented one.
	name := strings.TrimSpace(result.Title)
	if name == "" {
		name = strings.TrimSpace(c.PostForm("query"))
	}
	if name == "" {
		c.Redirect(http.StatusFound, "/dashboard/games/new?flash="+urlEscape("the provider returned no title to name the game with"))
		return
	}
	slug := slugify(name)
	id := uuid.New()
	coverID, coverNote := s.metadataCover(c.Request.Context(), result)
	if _, err := s.db.CreateGame(c.Request.Context(), db.CreateGameParams{
		ID:            pgtype.UUID{Bytes: id, Valid: true},
		Slug:          slug,
		Name:          name,
		Summary:       result.Summary,
		Description:   result.Description,
		CoverObjectID: coverID,
		ReleasedAt:    timestamptzPtr(result.ReleasedAt),
	}); err != nil {
		c.Redirect(http.StatusFound, "/dashboard/games/new?flash="+urlEscape(
			"create failed, a game with that slug may already exist: "+slug))
		return
	}
	s.metadataRelations(c.Request.Context(), id, result)
	s.setMetadataRef(c.Request.Context(), pgtype.UUID{Bytes: id, Valid: true}, provider.Name(), externalID)
	c.Redirect(http.StatusFound, "/dashboard/games/"+id.String()+"?flash="+urlEscape(
		"created from "+provider.Name()+": "+name+coverNote))
}

// metadataCover imports a provider's artwork into the object store so catalog art stays
// local and offline. A failure comes back as a note rather than an error: a missing cover
// is not a reason to refuse the rest of a match.
func (s *Server) metadataCover(ctx context.Context, result metadata.Game) (pgtype.UUID, string) {
	if result.CoverURL == "" {
		return pgtype.UUID{}, ""
	}
	objectID, err := s.importObjectFromURL(ctx, result.CoverURL)
	if err != nil {
		return pgtype.UUID{}, "; cover not downloaded: " + err.Error()
	}
	return pgtype.UUID{Bytes: objectID, Valid: true}, ""
}

// metadataRelations records the companies and genres a provider named. Both write paths
// end here, so a game cannot gain provider provenance without its people and genres.
func (s *Server) metadataRelations(ctx context.Context, gameID uuid.UUID, result metadata.Game) {
	s.replaceCompaniesByName(ctx, gameID, "developer", result.Developers)
	s.replaceCompaniesByName(ctx, gameID, "publisher", result.Publishers)
	s.replaceTagsByName(ctx, gameID, result.Genres)
}

func (s *Server) setMetadataRef(ctx context.Context, gameID pgtype.UUID, provider, externalID string) {
	_ = s.db.SetGameMetadataRef(ctx, db.SetGameMetadataRefParams{
		ID:               gameID,
		MetadataProvider: provider,
		MetadataID:       externalID,
	})
}

// timestamptzPtr maps a provider date, which may be absent, onto the column type.
func timestamptzPtr(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *t, Valid: true}
}

// replaceCompaniesByName resolves provider names to company rows, creating any that
// do not exist yet, then replaces the role's links.
func (s *Server) replaceCompaniesByName(ctx context.Context, gameID uuid.UUID, role string, names []string) {
	gid := pgtype.UUID{Bytes: gameID, Valid: true}
	_ = s.db.UnlinkGameCompaniesByRole(ctx, db.UnlinkGameCompaniesByRoleParams{GameID: gid, Role: role})
	seen := map[string]bool{}
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		key := strings.ToLower(name)
		if name == "" || seen[key] {
			continue
		}
		seen[key] = true
		company, err := s.db.CreateCompany(ctx, db.CreateCompanyParams{
			ID:   pgtype.UUID{Bytes: uuid.New(), Valid: true},
			Name: name,
		})
		if err != nil {
			continue
		}
		_ = s.db.LinkGameCompany(ctx, db.LinkGameCompanyParams{GameID: gid, CompanyID: company.ID, Role: role})
	}
}

// replaceTagsByName resolves provider genres to tags, creating missing ones.
func (s *Server) replaceTagsByName(ctx context.Context, gameID uuid.UUID, names []string) {
	gid := pgtype.UUID{Bytes: gameID, Valid: true}
	_ = s.db.UnlinkGameTags(ctx, gid)
	seen := map[string]bool{}
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		slug := slugify(name)
		if slug == "" || seen[slug] {
			continue
		}
		seen[slug] = true
		tag, err := s.db.CreateTag(ctx, db.CreateTagParams{
			ID:   pgtype.UUID{Bytes: uuid.New(), Valid: true},
			Slug: slug,
			Name: name,
		})
		if err != nil {
			continue
		}
		_ = s.db.LinkGameTag(ctx, db.LinkGameTagParams{GameID: gid, TagID: tag.ID})
	}
}

// importObjectFromURL fetches provider artwork into the object store so covers stay
// local and offline. Only https is accepted and the body is bounded; the content
// type must sniff as an image.
func (s *Server) importObjectFromURL(ctx context.Context, rawURL string) (uuid.UUID, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return uuid.Nil, fmt.Errorf("not an https url")
	}
	timeout := s.cfg.MetadataTimeout
	if timeout < 20*time.Second {
		timeout = 20 * time.Second
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return uuid.Nil, err
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return uuid.Nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return uuid.Nil, fmt.Errorf("cover answered %s", resp.Status)
	}
	const maxCover = 8 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxCover+1))
	if err != nil {
		return uuid.Nil, err
	}
	if len(data) == 0 {
		return uuid.Nil, fmt.Errorf("cover is empty")
	}
	if len(data) > maxCover {
		return uuid.Nil, fmt.Errorf("cover exceeds %d bytes", maxCover)
	}
	contentType := strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	if contentType == "" || contentType == "application/octet-stream" {
		contentType = http.DetectContentType(data)
	}
	if !strings.HasPrefix(contentType, "image/") {
		return uuid.Nil, fmt.Errorf("cover is %s, not an image", contentType)
	}

	sum := sha256.Sum256(data)
	dst := s.objectPath(sum[:])
	if _, err := os.Stat(dst); err != nil {
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return uuid.Nil, err
		}
		tmp, err := os.CreateTemp(filepath.Dir(dst), ".cover-*")
		if err != nil {
			return uuid.Nil, err
		}
		tmpPath := tmp.Name()
		if _, err := tmp.Write(data); err != nil {
			tmp.Close()
			os.Remove(tmpPath)
			return uuid.Nil, err
		}
		if err := tmp.Sync(); err != nil {
			tmp.Close()
			os.Remove(tmpPath)
			return uuid.Nil, err
		}
		tmp.Close()
		if err := os.Rename(tmpPath, dst); err != nil {
			os.Remove(tmpPath)
			if _, statErr := os.Stat(dst); statErr != nil {
				return uuid.Nil, err
			}
		}
	}
	if existing, err := s.db.GetObjectBySHA256(ctx, sum[:]); err == nil {
		return existing.ID.Bytes, nil
	}
	row, err := s.db.CreateObject(ctx, db.CreateObjectParams{
		ID:          pgtype.UUID{Bytes: uuid.New(), Valid: true},
		Sha256:      sum[:],
		Size:        int64(len(data)),
		ContentType: contentType,
	})
	if err == nil {
		return row.ID.Bytes, nil
	}
	if existing, err2 := s.db.GetObjectBySHA256(ctx, sum[:]); err2 == nil {
		return existing.ID.Bytes, nil
	}
	return uuid.Nil, err
}

func (s *Server) handleGameDelete(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.String(400, "bad id")
		return
	}
	_ = s.db.DeleteGame(c.Request.Context(), pgtype.UUID{Bytes: id, Valid: true})
	c.Redirect(http.StatusFound, "/dashboard/games?flash=deleted")
}

// ---------- companies & tags ----------

func (s *Server) handleCompaniesPage(c *gin.Context) {
	companies, _ := s.db.ListCompanies(c.Request.Context())
	s.render(c, "companies.html", gin.H{"Title": "Companies", "Companies": companies})
}

func (s *Server) handleCreateCompany(c *gin.Context) {
	name := strings.TrimSpace(c.PostForm("name"))
	if name == "" {
		c.Redirect(http.StatusFound, "/dashboard/companies?flash=name+required")
		return
	}
	_, _ = s.db.CreateCompany(c.Request.Context(), db.CreateCompanyParams{
		ID:   pgtype.UUID{Bytes: uuid.New(), Valid: true},
		Name: name,
	})
	c.Redirect(http.StatusFound, "/dashboard/companies?flash=created")
}

func (s *Server) handleTagsPage(c *gin.Context) {
	tags, _ := s.db.ListTags(c.Request.Context())
	s.render(c, "tags.html", gin.H{"Title": "Tags", "Tags": tags})
}

func (s *Server) handleCreateTag(c *gin.Context) {
	name := strings.TrimSpace(c.PostForm("name"))
	if name == "" {
		c.Redirect(http.StatusFound, "/dashboard/tags?flash=name+required")
		return
	}
	slug := slugify(name)
	_, _ = s.db.CreateTag(c.Request.Context(), db.CreateTagParams{
		ID:   pgtype.UUID{Bytes: uuid.New(), Valid: true},
		Slug: slug,
		Name: name,
	})
	c.Redirect(http.StatusFound, "/dashboard/tags?flash=created")
}

// ---------- versions ----------

func (s *Server) handleCreateVersion(c *gin.Context) {
	gameID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.String(400, "bad game id")
		return
	}
	name := strings.TrimSpace(c.PostForm("name"))
	platform := c.PostForm("platform")
	if name == "" || platform == "" {
		c.Redirect(http.StatusFound, "/dashboard/games/"+gameID.String()+"?flash=missing+fields")
		return
	}
	_, err = s.db.CreateGameVersion(c.Request.Context(), db.CreateGameVersionParams{
		ID:       pgtype.UUID{Bytes: uuid.New(), Valid: true},
		GameID:   pgtype.UUID{Bytes: gameID, Valid: true},
		Name:     name,
		Platform: platform,
	})
	if err != nil {
		c.Redirect(http.StatusFound, "/dashboard/games/"+gameID.String()+"?flash=version+failed")
		return
	}
	c.Redirect(http.StatusFound, "/dashboard/games/"+gameID.String()+"?flash=version+created")
}

// ---------- collections ----------

func (s *Server) handleCollectionsPage(c *gin.Context) {
	sess := c.MustGet("session").(*auth.Session)
	cols, _ := s.db.ListCollectionsForUser(c.Request.Context(), pgtype.UUID{Bytes: sess.UserID, Valid: true})
	s.render(c, "collections.html", gin.H{"Title": "Collections", "Collections": cols})
}

func (s *Server) handleCreateCollection(c *gin.Context) {
	sess := c.MustGet("session").(*auth.Session)
	name := strings.TrimSpace(c.PostForm("name"))
	if name == "" {
		c.Redirect(http.StatusFound, "/dashboard/collections?flash=name+required")
		return
	}
	_, _ = s.db.CreateCollection(c.Request.Context(), db.CreateCollectionParams{
		ID:     pgtype.UUID{Bytes: uuid.New(), Valid: true},
		UserID: pgtype.UUID{Bytes: sess.UserID, Valid: true},
		Name:   name,
	})
	c.Redirect(http.StatusFound, "/dashboard/collections?flash=created")
}

// ---------- client API ----------

func (s *Server) handleLibrary(c *gin.Context) {
	games, err := s.db.ListGames(c.Request.Context())
	if err != nil {
		c.JSON(500, gin.H{"error": gin.H{"code": "internal", "message": "list failed"}})
		return
	}
	// Per-client install state, so the desktop can show what it has installed.
	installed := map[string]string{}
	if client, ok := c.Get("client"); ok {
		if cl, ok := client.(db.Client); ok {
			rows, _ := s.db.ListClientInstalls(c.Request.Context(), cl.ID)
			for _, r := range rows {
				if r.VersionID.Valid {
					installed[uuid.UUID(r.GameID.Bytes).String()] = uuid.UUID(r.VersionID.Bytes).String()
				}
			}
		}
	}
	type item struct {
		ID               string  `json:"id"`
		Name             string  `json:"name"`
		Summary          string  `json:"summary"`
		CoverURL         *string `json:"coverUrl"`
		InstalledVersion *string `json:"installedVersionId"`
	}
	out := make([]item, 0, len(games))
	for _, g := range games {
		it := item{ID: uuid.UUID(g.ID.Bytes).String(), Name: g.Name, Summary: g.Summary}
		if g.CoverObjectID.Valid {
			u := "/api/v1/objects/" + uuid.UUID(g.CoverObjectID.Bytes).String()
			it.CoverURL = &u
		}
		if v, ok := installed[it.ID]; ok {
			vv := v
			it.InstalledVersion = &vv
		}
		out = append(out, it)
	}
	c.JSON(200, out)
}

func (s *Server) handleObjectsPage(c *gin.Context) {
	s.render(c, "objects.html", gin.H{"Title": "Objects"})
}
func (s *Server) handleGame(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(400, gin.H{"error": gin.H{"code": "bad_request", "message": "bad id"}})
		return
	}
	g, err := s.db.GetGameByID(c.Request.Context(), pgtype.UUID{Bytes: id, Valid: true})
	if err != nil {
		c.JSON(404, gin.H{"error": gin.H{"code": "not_found", "message": "game not found"}})
		return
	}
	c.JSON(200, g)
}

// handleReportInstall records that a paired client has installed a version of a game,
// so the server can report install state back in the library listing.
func (s *Server) handleReportInstall(c *gin.Context) {
	client, _ := c.Get("client")
	cl, _ := client.(db.Client)
	gameID, err := uuid.Parse(c.PostForm("gameId"))
	if err != nil {
		// also accept path param or JSON
		if v := c.Param("id"); v != "" {
			gameID, err = uuid.Parse(v)
		}
	}
	if err != nil {
		// try JSON body
		var body struct {
			GameID    string `json:"gameId"`
			VersionID string `json:"versionId"`
		}
		if berr := c.ShouldBindJSON(&body); berr == nil {
			gameID, _ = uuid.Parse(body.GameID)
			vid, _ := uuid.Parse(body.VersionID)
			if gameID != uuid.Nil {
				_, _ = s.db.UpsertClientInstall(c.Request.Context(), db.UpsertClientInstallParams{
					ID:        pgtype.UUID{Bytes: uuid.New(), Valid: true},
					ClientID:  cl.ID,
					GameID:    pgtype.UUID{Bytes: gameID, Valid: true},
					VersionID: pgtype.UUID{Bytes: vid, Valid: vid != uuid.Nil},
				})
				c.JSON(200, gin.H{"ok": true})
				return
			}
		}
		c.JSON(400, gin.H{"error": gin.H{"code": "bad_request", "message": "gameId required"}})
		return
	}
	versionID, _ := uuid.Parse(c.PostForm("versionId"))
	_, err = s.db.UpsertClientInstall(c.Request.Context(), db.UpsertClientInstallParams{
		ID:        pgtype.UUID{Bytes: uuid.New(), Valid: true},
		ClientID:  cl.ID,
		GameID:    pgtype.UUID{Bytes: gameID, Valid: true},
		VersionID: pgtype.UUID{Bytes: versionID, Valid: versionID != uuid.Nil},
	})
	if err != nil {
		c.JSON(500, gin.H{"error": gin.H{"code": "server_error", "message": "save failed"}})
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else if r == ' ' || r == '-' || r == '_' {
			b.WriteRune('-')
		}
	}
	out := b.String()
	for strings.Contains(out, "--") {
		out = strings.ReplaceAll(out, "--", "-")
	}
	return strings.Trim(out, "-")
}
