package server

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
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
	"github.com/cmspeedau/gamedepot/internal/depot"
	"github.com/cmspeedau/gamedepot/internal/tasks"
)

func (s *Server) depotRoot() string {
	return filepath.Join(s.cfg.DataDir, "depot")
}

// stagingRoot holds the temporary tree a store ingest assembles before chunking it into
// the depot. It is scratch space: contents are removed when a run finishes, including a
// failed one, and the scheduled cleanup may sweep leftovers older than a day.
func (s *Server) stagingRoot() string {
	return filepath.Join(s.cfg.DataDir, "staging")
}

// ---------- libraries ----------

func (s *Server) handleLibrariesPage(c *gin.Context) {
	libs, _ := s.db.ListLibraries(c.Request.Context())
	detections, _ := s.db.ListLibraryDetections(c.Request.Context())
	byLibrary := map[string][]db.ListLibraryDetectionsRow{}
	for _, d := range detections {
		key := uuid.UUID(d.LibraryID.Bytes).String()
		byLibrary[key] = append(byLibrary[key], d)
	}
	s.render(c, "libraries.html", gin.H{
		"Title":      "Libraries",
		"Libraries":  libs,
		"Detections": byLibrary,
		"Scanning":   s.cfg.ScanInterval > 0,
	})
}

func (s *Server) handleCreateLibrary(c *gin.Context) {
	name := strings.TrimSpace(c.PostForm("name"))
	path := strings.TrimSpace(c.PostForm("path"))
	if name == "" || path == "" {
		c.Redirect(http.StatusFound, "/dashboard/libraries?flash=missing+fields")
		return
	}
	_, _ = s.db.CreateLibrary(c.Request.Context(), db.CreateLibraryParams{
		ID:   pgtype.UUID{Bytes: uuid.New(), Valid: true},
		Name: name,
		Path: path,
		Kind: "directory",
	})
	c.Redirect(http.StatusFound, "/dashboard/libraries?flash=created")
}

func (s *Server) handleDeleteLibrary(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.String(400, "bad id")
		return
	}
	_ = s.db.DeleteLibrary(c.Request.Context(), pgtype.UUID{Bytes: id, Valid: true})
	c.Redirect(http.StatusFound, "/dashboard/libraries?flash=deleted")
}

// DetectedInstall pairs a catalog game version with the library file that proves
// it is present, so a scan can answer what a library already has installed.
type DetectedInstall struct {
	GameID     string `json:"gameId"`
	VersionID  string `json:"versionId"`
	Executable string `json:"executable"`
	Path       string `json:"path"`
}

// matchLibraryFile returns the scanned file that satisfies a launch
// executable, if any. Executables are relative to the install root, so they are
// compared against scanned relative paths.
func matchLibraryFile(files []depot.DepotFile, executable string) (depot.DepotFile, bool) {
	for _, f := range files {
		if f.Rel == executable {
			return f, true
		}
	}
	return depot.DepotFile{}, false
}

// scanLibrary walks one library root and records every catalog version whose launch
// executable is present, then drops the rows this pass did not stamp. started is the
// moment the pass began: a row seen now is stamped after it, and a row last seen before
// it means the file is gone, so a deleted game stops being reported as installed instead
// of lingering forever.
//
// It returns what the pass found. A library root that matches nothing is not an error;
// it just means the directory holds no known launch executable yet.
func (s *Server) scanLibrary(ctx context.Context, lib db.Library, started time.Time) ([]DetectedInstall, error) {
	// Truncate to the microsecond Postgres actually stores. A nanosecond-precision bound
	// can compare greater than the timestamp this same pass wrote, which would delete the
	// detection the moment it was recorded.
	started = started.Truncate(time.Microsecond)
	files, err := depot.CollectFiles(lib.Path)
	if err != nil {
		return nil, err
	}
	games, err := s.db.ListGames(ctx)
	if err != nil {
		return nil, err
	}
	detections := []DetectedInstall{}
	for _, g := range games {
		versions, err := s.db.ListGameVersions(ctx, g.ID)
		if err != nil {
			continue
		}
		for _, v := range versions {
			launches, err := s.db.ListLaunchesForVersion(ctx, v.ID)
			if err != nil {
				continue
			}
			for _, l := range launches {
				f, ok := matchLibraryFile(files, l.Executable)
				if !ok {
					continue
				}
				if err := s.db.UpsertLibraryDetection(ctx, db.UpsertLibraryDetectionParams{
					LibraryID:  lib.ID,
					GameID:     g.ID,
					VersionID:  v.ID,
					Executable: l.Executable,
					Path:       f.Abs,
					Size:       f.Size,
				}); err != nil {
					continue
				}
				detections = append(detections, DetectedInstall{
					GameID:     uuid.UUID(g.ID.Bytes).String(),
					VersionID:  uuid.UUID(v.ID.Bytes).String(),
					Executable: l.Executable,
					Path:       f.Abs,
				})
			}
		}
	}
	// A stale-row failure only means an old detection survives one more pass, which the
	// next pass corrects. It must not throw away the detections just recorded.
	if err := s.db.DeleteStaleLibraryDetections(ctx, db.DeleteStaleLibraryDetectionsParams{
		LibraryID:  lib.ID,
		LastSeenAt: pgtype.Timestamptz{Time: started, Valid: true},
	}); err != nil {
		slog.ErrorContext(ctx, "prune library detections", "library", lib.Name, "err", err)
	}
	return detections, nil
}

// LibraryScanReport summarizes a pass over every library source.
type LibraryScanReport struct {
	Libraries  int
	Scanned    int
	Detections int
}

// RunLibraryScan is the scheduled half of version detection: an operator drops files
// into a library directory and the next pass records which catalog versions they
// satisfy, with no dashboard click involved. A library that cannot be walked is logged
// and skipped so one unreadable path does not stop the rest.
func (s *Server) RunLibraryScan(ctx context.Context) (LibraryScanReport, error) {
	libs, err := s.db.ListLibraries(ctx)
	if err != nil {
		return LibraryScanReport{}, err
	}
	report := LibraryScanReport{Libraries: len(libs)}
	for _, lib := range libs {
		started := time.Now()
		detections, err := s.scanLibrary(ctx, lib, started)
		if err != nil {
			slog.ErrorContext(ctx, "library scan", "library", lib.Name, "path", lib.Path, "err", err)
			continue
		}
		report.Scanned++
		report.Detections += len(detections)
	}
	return report, nil
}

// handleLibraryScan scans one library on demand and reports the count back through the
// page, which lists the persisted detections. It is a dashboard route, so it redirects
// like every other dashboard action rather than answering a page with JSON.
func (s *Server) handleLibraryScan(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.String(400, "bad id")
		return
	}
	lib, err := s.db.GetLibrary(c.Request.Context(), pgtype.UUID{Bytes: id, Valid: true})
	if err != nil {
		c.Redirect(http.StatusFound, "/dashboard/libraries?flash="+urlEscape("library not found"))
		return
	}
	detections, err := s.scanLibrary(c.Request.Context(), lib, time.Now())
	if err != nil {
		slog.ErrorContext(c.Request.Context(), "library scan", "library", lib.Name, "err", err)
		c.Redirect(http.StatusFound, "/dashboard/libraries?flash="+urlEscape("scan failed: "+err.Error()))
		return
	}
	c.Redirect(http.StatusFound, "/dashboard/libraries?flash="+urlEscape(
		fmt.Sprintf("%s: %d version(s) detected", lib.Name, len(detections))))
}

// handleLibraryDetections reports what the library scans found on the server's disk, so a
// device can distinguish "I have this installed" from "the instance has these files
// somewhere".
//
// It is deliberately a separate route rather than another field on /api/v1/library:
// installedVersionId means this device installed the game and can launch it, and folding a
// server-side detection into that would make an uninstalled game look launchable.
func (s *Server) handleLibraryDetections(c *gin.Context) {
	rows, err := s.db.ListLibraryDetections(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"code": "internal", "message": "list detections failed"}})
		return
	}
	type item struct {
		GameID      string `json:"gameId"`
		GameName    string `json:"gameName"`
		VersionID   string `json:"versionId"`
		VersionName string `json:"versionName"`
		Library     string `json:"library"`
		Executable  string `json:"executable"`
		Path        string `json:"path"`
		Size        int64  `json:"size"`
		LastSeenAt  string `json:"lastSeenAt"`
	}
	out := make([]item, 0, len(rows))
	for _, d := range rows {
		out = append(out, item{
			GameID:      uuidOf(d.GameID),
			GameName:    d.GameName,
			VersionID:   uuidOf(d.VersionID),
			VersionName: d.VersionName,
			Library:     d.LibraryName,
			Executable:  d.Executable,
			Path:        d.Path,
			Size:        d.Size,
			LastSeenAt:  timeOf(d.LastSeenAt),
		})
	}
	c.JSON(http.StatusOK, out)
}

// ---------- publish ----------

func (s *Server) handlePublishPage(c *gin.Context) {
	games, _ := s.db.ListGames(c.Request.Context())
	libs, _ := s.db.ListLibraries(c.Request.Context())
	s.render(c, "publish.html", gin.H{"Title": "Publish release", "Games": games, "Libraries": libs})
}

func (s *Server) handlePublishSubmit(c *gin.Context) {
	sess := c.MustGet("session").(*auth.Session)
	gameID, err := uuid.Parse(c.PostForm("game_id"))
	if err != nil {
		c.Redirect(http.StatusFound, "/dashboard/releases/new?flash=bad+game")
		return
	}
	versionID, err := uuid.Parse(c.PostForm("version_id"))
	if err != nil {
		c.Redirect(http.StatusFound, "/dashboard/releases/new?flash=bad+version")
		return
	}
	sourceDir := strings.TrimSpace(c.PostForm("source_dir"))
	if sourceDir == "" {
		c.Redirect(http.StatusFound, "/dashboard/releases/new?flash=missing+source")
		return
	}

	task := s.tasks.Start("publish", sess.UserID, func(ctx context.Context, t *tasks.Task) error {
		t.AppendLog("walking source: " + sourceDir)
		digest, err := depot.BuildRelease(sourceDir, s.depotRoot(), func(done, total int64) {
			if total > 0 {
				t.SetProgress(float64(done) / float64(total))
			}
		})
		if err != nil {
			return err
		}
		t.AppendLog("published digest: " + digest)

		// read manifest for total size
		manifestBytes, err := os.ReadFile(filepath.Join(s.depotRoot(), "manifests", digest+".json"))
		if err != nil {
			return err
		}
		var m depot.Manifest
		if err := json.Unmarshal(manifestBytes, &m); err != nil {
			return err
		}

		_, err = s.db.CreateRelease(ctx, db.CreateReleaseParams{
			ID:          pgtype.UUID{Bytes: uuid.New(), Valid: true},
			GameID:      pgtype.UUID{Bytes: gameID, Valid: true},
			VersionID:   pgtype.UUID{Bytes: versionID, Valid: true},
			Digest:      digest,
			Manifest:    manifestBytes,
			TotalSize:   m.TotalSize,
			PublishedBy: pgtype.UUID{Bytes: sess.UserID, Valid: true},
		})
		if err != nil {
			return err
		}
		t.AppendLog("release row created")
		return nil
	})

	c.Redirect(http.StatusFound, "/dashboard/tasks/"+task.ID.String())
}

// ---------- tasks ----------

// eta estimates what is left from the byte progress and the time spent getting there.
// It stays empty whenever there is nothing honest to say: the task is not running, no
// bytes have landed yet, or it is finished. The estimate is an average over the whole
// run, so a title whose big files come last will read optimistic early and a throttled
// provider will read behind; it is a guide, not a promise.
func eta(v tasks.View) string {
	if v.State != tasks.StateRunning || v.Progress <= 0 || v.Progress >= 1 {
		return ""
	}
	elapsed := time.Since(v.CreatedAt)
	if elapsed <= 0 {
		return ""
	}
	left := time.Duration(float64(elapsed)/v.Progress - float64(elapsed))
	// Under a minute gets its own words. humanDuration prints sub-minute spans as
	// "0 min", which is a deliberate choice for playtime but reads as nonsense for a
	// countdown, and this function is not the place to change that decision.
	if left < time.Minute {
		return "under a minute left"
	}
	return humanDuration(int64(left.Seconds())) + " left"
}

// taskRow is one line of the task list, formatted so the template does no arithmetic.
type taskRow struct {
	ID      string
	Kind    string
	Target  string
	State   string
	Running bool
	Done    bool
	Failed  bool
	Pct     int
	Eta     string
	Files   int
	Updated string
	Ago     string
}

// handleTasksPage lists what this process is running and what it recently finished.
//
// Every long operation redirects to a single task page and nothing linked back, so an
// operator watching a 40 GB ingest could not see the others or leave that page without
// retyping a URL. The list is process-local because nothing writes the tasks table, and
// the page says so rather than implying history survives a restart.
func (s *Server) handleTasksPage(c *gin.Context) {
	views := s.tasks.List()
	rows := make([]taskRow, 0, len(views))
	for _, v := range views {
		stamp := pgtype.Timestamptz{Time: v.UpdatedAt, Valid: true}
		rows = append(rows, taskRow{
			ID:      v.ID.String(),
			Kind:    v.Kind,
			Target:  v.Target,
			State:   string(v.State),
			Running: v.State == tasks.StateRunning,
			Done:    v.State == tasks.StateDone,
			Failed:  v.State == tasks.StateFailed,
			Pct:     int(v.Progress * 100),
			Eta:     eta(v),
			Files:   v.FilesDone,
			Updated: when(stamp),
			Ago:     ago(stamp),
		})
	}
	data := gin.H{
		"Title": "Tasks",
		"Tasks": rows,
	}
	if c.GetHeader("HX-Request") == "true" {
		// The list polls, so the poll must return the table rather than a whole document.
		s.render(c, "tasks_rows", data)
		return
	}
	s.render(c, "tasks.html", data)
}

func (s *Server) handleTaskPage(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.String(400, "bad id")
		return
	}
	task, ok := s.tasks.Get(id)
	if !ok {
		if c.GetHeader("HX-Request") == "true" {
			// The page polls this route every two seconds, and htmx does not swap on an
			// error status, so a 404 here leaves the poll running forever against a task
			// that no longer exists: measured at 101 requests and still counting. Answer
			// with a fragment that carries no poll attribute, which stops it, and say why
			// the task is gone.
			s.render(c, "task_gone", gin.H{"TaskID": id.String()})
			return
		}
		// Nothing survives a restart: the registry is process-local, so the id a redirect
		// handed the browser can be dead while the server is perfectly healthy. Say that
		// rather than returning a bare string with no way back.
		c.Status(404)
		s.render(c, "error.html", gin.H{
			"Title": "Task not found",
			"Flash": "This task is no longer in this process. Task state is not persisted, so a restart clears it.",
		})
		return
	}
	view := task.View()
	data := gin.H{
		"Title":   "Task",
		"Task":    view,
		"Running": view.State == tasks.StateRunning,
		"Eta":     eta(view),
	}
	if c.GetHeader("HX-Request") == "true" {
		// The page polls every two seconds, so only the task body changes.
		s.render(c, "task_body", data)
		return
	}
	s.render(c, "task.html", data)
}

// handleTaskCancel stops a running task. A task that already finished is not
// cancellable and the request simply lands on the task page.
func (s *Server) handleTaskCancel(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.String(400, "bad id")
		return
	}
	task, ok := s.tasks.Get(id)
	if !ok {
		c.String(404, "task not found")
		return
	}
	if task.Cancel() {
		task.AppendLog("cancel requested")
	}
	c.Redirect(http.StatusFound, "/dashboard/tasks/"+id.String()+"?flash=cancelled")
}

// ---------- verify ----------

func (s *Server) handleVerifyRelease(c *gin.Context) {
	digest := c.Param("digest")
	rel, err := s.db.GetReleaseByDigest(c.Request.Context(), digest)
	if err != nil {
		c.String(404, "release not found")
		return
	}
	var m depot.Manifest
	if err := json.Unmarshal(rel.Manifest, &m); err != nil {
		c.String(500, "bad manifest")
		return
	}
	if err := depot.VerifyRelease(s.depotRoot(), m); err != nil {
		c.Redirect(http.StatusFound, "/dashboard/releases?flash=verify+failed:+%22"+err.Error()+"%22")
		return
	}
	c.Redirect(http.StatusFound, "/dashboard/releases?flash=verified")
}

// releaseView is one published release for the admin list. The manifest is decoded only
// for its counts: the full file table belongs to a single release, and repeating it across
// a list of hundreds would be the slowest query in the dashboard.
type releaseView struct {
	ID              string
	GameID          string
	Digest          string
	GameName        string
	GameSlug        string
	VersionName     string
	VersionPlatform string
	Size            int64
	Files           int
	Objects         int
	PublishedAt     string
	PublishedBy     string
}

// handleReleasesPage lists what has actually been published. The verify route has
// redirected here since it was written, and the page did not exist, so an integrity check
// appeared to work and then landed on a 404 — and until now the only way to see a
// release's digest, size or publish time was to query the database.
func (s *Server) handleReleasesPage(c *gin.Context) {
	page := 1
	if n, err := strconv.Atoi(c.Query("page")); err == nil && n > 1 {
		page = n
	}
	limit := int32(adminListPageSize)
	offset := int32((page - 1) * adminListPageSize)
	pattern := adminSearchPattern(c.Query("q"))

	rows, err := s.db.ListReleasesPage(c.Request.Context(), db.ListReleasesPageParams{
		Name: pattern, Limit: limit, Offset: offset,
	})
	if err != nil {
		c.String(http.StatusInternalServerError, "list releases failed")
		return
	}
	total, err := s.db.CountReleasesPage(c.Request.Context(), pattern)
	if err != nil {
		c.String(http.StatusInternalServerError, "count releases failed")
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

	views := make([]releaseView, 0, len(rows))
	for _, r := range rows {
		v := releaseView{
			ID:              uuidOf(r.ID),
			GameID:          uuidOf(r.GameID),
			Digest:          r.Digest,
			GameName:        r.GameName,
			GameSlug:        r.GameSlug,
			VersionName:     r.VersionName,
			VersionPlatform: r.VersionPlatform,
			Size:            r.TotalSize,
			PublishedAt:     timeOf(r.PublishedAt),
			PublishedBy:     r.PublishedBy.String,
		}
		// A manifest that will not parse is still listed: its digest and size are true,
		// and hiding the row would hide the fact that it is unreadable.
		var m depot.Manifest
		if err := json.Unmarshal(r.Manifest, &m); err == nil {
			v.Files = len(m.Files)
			v.Objects = len(m.Objects)
		}
		views = append(views, v)
	}

	data := gin.H{
		"Title":    "Releases",
		"Releases": views,
		"Page":     page,
		"Pages":    pages,
		"Total":    total,
		"Search":   strings.TrimSpace(c.Query("q")),
		"Prev":     prev,
		"Next":     next,
	}
	if c.GetHeader("HX-Request") == "true" {
		s.render(c, "releases_table", data)
		return
	}
	s.render(c, "releases.html", data)
}

// ---------- client API: releases & depot ----------

func (s *Server) handleRelease(c *gin.Context) {
	versionID, err := uuid.Parse(c.Param("versionId"))
	if err != nil {
		c.JSON(400, gin.H{"error": gin.H{"code": "bad_request", "message": "bad id"}})
		return
	}
	// find game_id from version? need game id. Look up version first via db? No GetGameVersionByID? We have GetGameVersion (by id).
	gv, err := s.db.GetGameVersion(c.Request.Context(), pgtype.UUID{Bytes: versionID, Valid: true})
	if err != nil {
		c.JSON(404, gin.H{"error": gin.H{"code": "not_found", "message": "version not found"}})
		return
	}
	rel, err := s.db.GetReleaseByGameVersion(c.Request.Context(), db.GetReleaseByGameVersionParams{
		GameID:    gv.GameID,
		VersionID: pgtype.UUID{Bytes: versionID, Valid: true},
	})
	if err != nil {
		c.JSON(404, gin.H{"error": gin.H{"code": "not_found", "message": "release not found"}})
		return
	}
	launches, err := s.db.ListLaunchesForVersion(c.Request.Context(), pgtype.UUID{Bytes: versionID, Valid: true})
	if err != nil {
		launches = nil
	}
	launchDTOs := make([]launchDTO, 0, len(launches))
	for _, l := range launches {
		launchDTOs = append(launchDTOs, launchDTO{
			ID:         uuidOf(l.ID),
			Name:       l.Name,
			Platform:   l.Platform,
			Executable: l.Executable,
			Arguments:  l.Arguments,
			WorkingDir: l.WorkingDir,
		})
	}
	c.JSON(200, gin.H{
		"digest":      rel.Digest,
		"totalSize":   rel.TotalSize,
		"manifestUrl": "/api/v1/depot/manifests/" + rel.Digest,
		"launches":    launchDTOs,
	})
}

func (s *Server) handleDepotManifest(c *gin.Context) {
	digest := c.Param("digest")
	rel, err := s.db.GetReleaseByDigest(c.Request.Context(), digest)
	if err != nil {
		c.JSON(404, gin.H{"error": gin.H{"code": "not_found", "message": "manifest not found"}})
		return
	}
	c.Data(200, "application/json", rel.Manifest)
}

// parseRange interprets a single byte range header ("bytes=start-end" or the
// suffix form "bytes=-N") against a total object size, returning the inclusive
// byte window it authorizes. It reports ok=false for absent or unsatisfiable
// ranges, which the caller answers with 416 and an unsatisfied-range marker.
func parseRange(header string, total int64) (start, end int64, ok bool) {
	if !strings.HasPrefix(header, "bytes=") {
		return 0, 0, false
	}
	rest := header[len("bytes="):]
	dash := strings.IndexByte(rest, '-')
	if dash < 0 {
		return 0, 0, false
	}
	s := rest[:dash]
	e := rest[dash+1:]
	if s == "" && e == "" {
		return 0, 0, false
	}
	if s == "" {
		n, err := strconv.ParseInt(e, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		if n >= total {
			return 0, total - 1, true
		}
		return total - n, total - 1, true
	}
	start64, err1 := strconv.ParseInt(s, 10, 64)
	var end64 int64
	var err2 error
	end64, err2 = strconv.ParseInt(e, 10, 64)
	if err1 != nil || err2 != nil || start64 > end64 || start64 >= total {
		return 0, 0, false
	}
	if end64 > total-1 {
		end64 = total - 1
	}
	return start64, end64, true
}

func (s *Server) handleDepotObject(c *gin.Context) {
	shaHex := c.Param("sha256")
	if len(shaHex) != 64 {
		c.Status(400)
		return
	}
	sha, err := hex.DecodeString(shaHex)
	if err != nil {
		c.Status(400)
		return
	}
	path := filepath.Join(s.depotRoot(), "objects", shaHex[:2], shaHex)
	f, err := os.Open(path)
	if err != nil {
		c.Status(404)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		c.Status(500)
		return
	}
	total := info.Size()
	c.Header("Cache-Control", "public, max-age=31536000, immutable")
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Accept-Ranges", "bytes")

	// Range is a request header and must not be echoed on the response; the window it
	// authorizes is carried by Content-Range alone.

	if rangeHeader := c.GetHeader("Range"); rangeHeader != "" {
		start, end, ok := parseRange(rangeHeader, total)
		if !ok {
			c.Header("Content-Range", fmt.Sprintf("bytes */%d", total))
			c.Status(416)
			return
		}
		c.Header("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
		c.Writer.WriteHeader(http.StatusPartialContent)
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			c.Status(500)
			return
		}
		_, err = io.Copy(c.Writer, io.LimitReader(f, end-start+1))
		_ = sha
		return
	}
	c.Status(200)
	_, err = io.Copy(c.Writer, f)
	_ = sha
}
