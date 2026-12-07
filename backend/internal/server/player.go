package server

// player.go holds the pages a normal signed-in user sees. These are the routes exempt from
// requireAdmin, so they read only what belongs to the caller — their devices, installs,
// playtime and save slots — alongside the shared catalog. Nothing here edits the catalog:
// a player looks and manages their own saves, and the instance owner does the rest.

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/cmspeedau/gamedepot/internal/auth"
	db "github.com/cmspeedau/gamedepot/internal/database/db"
)

// libraryRow is one title as a player sees it: what exists on the instance, which of this
// account's devices hold it, and what the account has done with it.
//
// Playtime and timestamps arrive already formatted. The dashboard's timeOf helper produces
// RFC3339, which is right for an operator reading a log and wrong for a person scanning
// their library — "142380 s" is not a duration anyone can read at a glance.
type libraryRow struct {
	ID              string
	Name            string
	Summary         string
	CoverObjectID   string
	Version         string
	VersionPlatform string
	Size            int64
	PublishedAt     string
	OnServer        bool
	ServerLibrary   string
	InstalledOn     []string
	Playtime        string
	LastPlayed      string
	SaveSlots       int
	SavesUpdated    string
	Compatibility   string
	Provenance      string
}

// humanDuration renders seconds the way a library should: never more than two units, and
// empty rather than "0 min" for a title that has not been played.
func humanDuration(seconds int64) string {
	if seconds <= 0 {
		return ""
	}
	h := seconds / 3600
	m := (seconds % 3600) / 60
	switch {
	case h == 0:
		return fmt.Sprintf("%d min", m)
	case m == 0:
		return fmt.Sprintf("%d h", h)
	default:
		return fmt.Sprintf("%d h %d min", h, m)
	}
}

// when formats a database timestamp for reading, not for diffing.
func when(t pgtype.Timestamptz) string {
	if !t.Valid {
		return ""
	}
	return t.Time.Format("2 Jan 2006, 15:04")
}

// ago renders a moment the way a history list reads — "12 min ago" rather than a timestamp —
// and falls back to a date once an event is far enough back that recency stopped being the
// point. Both are shown: the absolute time stays in When for the title attribute.
func ago(t pgtype.Timestamptz) string {
	if !t.Valid {
		return ""
	}
	d := time.Since(t.Time)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%d d ago", int(d.Hours()/24))
	default:
		return t.Time.Format("2 Jan 2006")
	}
}

// activityLimit caps the history feed. Each stream is read with the same limit so a single
// huge table cannot push the other two off the page before the merge trims them.
const activityLimit = 60

type activityRow struct {
	Kind   string // played, saved or installed — the view picks an icon and verb from this
	Game   string
	Detail string
	When   string
	Ago    string
	At     time.Time
}

// handleActivityPage is the account's history: what it played, what it saved, and what got
// installed on its devices, newest first.
//
// The three streams live in three tables with no shared ancestor, so they are read apart and
// merged here. Playtime is keyed (user, game) and so holds only the most recent moment per
// title — which is why this reads as "recently played" rather than a session log. The depot
// never recorded individual sessions, and inventing that history here would be a lie.
func (s *Server) handleActivityPage(c *gin.Context) {
	sess := c.MustGet("session").(*auth.Session)
	ctx := c.Request.Context()
	userID := pgtype.UUID{Bytes: sess.UserID, Valid: true}

	rows := make([]activityRow, 0, activityLimit)

	pt, err := s.db.ListPlaytimeForUser(ctx, userID)
	if err != nil {
		c.String(http.StatusInternalServerError, "playtime lookup failed")
		return
	}
	for _, p := range pt {
		if !p.LastPlayedAt.Valid {
			continue
		}
		name := ""
		if g, err := s.db.GetGameByID(ctx, p.GameID); err == nil {
			name = g.Name
		}
		rows = append(rows, activityRow{
			Kind:   "played",
			Game:   name,
			Detail: humanDuration(p.Seconds) + " played",
			When:   when(p.LastPlayedAt),
			Ago:    ago(p.LastPlayedAt),
			At:     p.LastPlayedAt.Time,
		})
	}

	vs, err := s.db.ListRecentSaveVersionsForUser(ctx, userID)
	if err != nil {
		c.String(http.StatusInternalServerError, "save history lookup failed")
		return
	}
	for _, v := range vs {
		detail := fmt.Sprintf("%d file%s · %s · slot %d", v.FileCount, plural(v.FileCount), humanBytes(v.Size), v.SlotIndex)
		if v.Pinned {
			detail += " · pinned"
		}
		rows = append(rows, activityRow{
			Kind:   "saved",
			Game:   v.GameName,
			Detail: detail,
			When:   when(v.CreatedAt),
			Ago:    ago(v.CreatedAt),
			At:     v.CreatedAt.Time,
		})
	}

	ins, err := s.db.ListRecentInstallsForUser(ctx, userID)
	if err != nil {
		c.String(http.StatusInternalServerError, "install history lookup failed")
		return
	}
	for _, i := range ins {
		at := i.UpdatedAt
		verb := "updated on"
		// The two timestamps differ only after a re-install, so an equal pair means this is
		// the first time the device held the title.
		if i.InstalledAt.Valid && i.UpdatedAt.Valid && i.InstalledAt.Time.Equal(i.UpdatedAt.Time) {
			at = i.InstalledAt
			verb = "installed on"
		}
		rows = append(rows, activityRow{
			Kind:   "installed",
			Game:   i.GameName,
			Detail: verb + " " + i.ClientName,
			When:   when(at),
			Ago:    ago(at),
			At:     at.Time,
		})
	}

	sort.SliceStable(rows, func(a, b int) bool { return rows[a].At.After(rows[b].At) })
	if len(rows) > activityLimit {
		rows = rows[:activityLimit]
	}

	s.render(c, "activity.html", gin.H{
		"Title": "Activity",
		"Feed":  rows,
	})
}

func plural(n int32) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func (s *Server) handleLibraryPage(c *gin.Context) {
	sess := c.MustGet("session").(*auth.Session)
	ctx := c.Request.Context()
	userID := pgtype.UUID{Bytes: sess.UserID, Valid: true}

	page := 1
	if n, err := strconv.Atoi(c.Query("page")); err == nil && n > 1 {
		page = n
	}
	limit := int32(adminListPageSize)
	offset := int32((page - 1) * adminListPageSize)
	pattern := adminSearchPattern(c.Query("q"))

	games, err := s.db.ListGamesPage(ctx, db.ListGamesPageParams{Name: pattern, Limit: limit, Offset: offset})
	if err != nil {
		c.String(http.StatusInternalServerError, "list games failed")
		return
	}
	total, err := s.db.CountGamesPage(ctx, pattern)
	if err != nil {
		c.String(http.StatusInternalServerError, "count games failed")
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

	// Every lookup below is one query for the whole page. Doing this per game would be a
	// dozen queries per row on an instance with hundreds of titles.
	latest := map[string]db.ListLatestReleasesRow{}
	if rows, err := s.db.ListLatestReleases(ctx); err == nil {
		for _, r := range rows {
			latest[uuidOf(r.GameID)] = r
		}
	}
	detected := map[string]string{}
	if rows, err := s.db.ListLibraryDetections(ctx); err == nil {
		for _, d := range rows {
			detected[uuidOf(d.GameID)] = d.LibraryName
		}
	}
	compat := map[string]string{}
	if rows, err := s.db.ListGameRecipes(ctx); err == nil {
		for _, r := range rows {
			compat[uuidOf(r.GameID)] = r.Compatibility
		}
	}
	provenance := map[string]string{}
	if rows, err := s.db.ListAllStoreProducts(ctx); err == nil {
		for _, p := range rows {
			if p.GameID.Valid {
				provenance[uuidOf(p.GameID)] = p.Provider
			}
		}
	}
	play := map[string]db.ListPlaytimeForUserRow{}
	if rows, err := s.db.ListPlaytimeForUser(ctx, userID); err == nil {
		for _, p := range rows {
			play[uuidOf(p.GameID)] = p
		}
	}
	slots := map[string]int{}
	synced := map[string]string{}
	if rows, err := s.db.ListSlots(ctx, db.ListSlotsParams{UserID: userID}); err == nil {
		for _, sl := range rows {
			k := uuidOf(sl.GameID)
			slots[k]++
			if at := timeOf(sl.UpdatedAt); at > synced[k] {
				synced[k] = at
			}
		}
	}
	// Which of this account's live devices hold each title. Revoked devices are skipped:
	// their token is dead, so reporting them as holding an install would be wrong.
	installedOn := map[string][]string{}
	if clients, err := s.db.ListClientsForUser(ctx, userID); err == nil {
		for _, cl := range clients {
			if cl.RevokedAt.Valid {
				continue
			}
			ins, err := s.db.ListClientInstalls(ctx, cl.ID)
			if err != nil {
				continue
			}
			for _, in := range ins {
				k := uuidOf(in.GameID)
				installedOn[k] = append(installedOn[k], cl.Name)
			}
		}
	}

	rows := make([]libraryRow, 0, len(games))
	for _, g := range games {
		key := uuidOf(g.ID)
		row := libraryRow{
			ID: key, Name: g.Name, Summary: g.Summary,
			CoverObjectID: uuidOf(g.CoverObjectID),
			Compatibility: compat[key],
			Provenance:    provenance[key],
			SaveSlots:     slots[key],
			SavesUpdated:  synced[key],
			InstalledOn:   installedOn[key],
		}
		if rel, ok := latest[key]; ok {
			row.Version = rel.VersionName
			row.VersionPlatform = rel.VersionPlatform
			row.Size = rel.TotalSize
			row.PublishedAt = when(rel.PublishedAt)
		}
		if lib, ok := detected[key]; ok {
			row.OnServer = true
			row.ServerLibrary = lib
		}
		if p, ok := play[key]; ok {
			row.Playtime = humanDuration(p.Seconds)
			row.LastPlayed = when(p.LastPlayedAt)
		}
		rows = append(rows, row)
	}

	s.render(c, "library.html", gin.H{
		"Title":  "Library",
		"Games":  rows,
		"Page":   page,
		"Pages":  pages,
		"Total":  total,
		"Search": strings.TrimSpace(c.Query("q")),
		"Prev":   prev,
		"Next":   next,
	})
}

// saveSlotRow is one of the account's save slots, with the game name and version history
// resolved so the template does no lookups. Files and Size describe the head version, which
// is the one a restore would write back.
type saveSlotRow struct {
	Slot        db.SaveSlot
	Game        string
	VersionName string
	Versions    int
	Files       int32
	Size        int64
	Pinned      bool
	Updated     string
}

// handleMySavesPage lists this account's save slots with the version history behind each,
// which is the part of cloud saves a player owns: the catalog is the owner's business, the
// saves are theirs.
func (s *Server) handleMySavesPage(c *gin.Context) {
	sess := c.MustGet("session").(*auth.Session)
	ctx := c.Request.Context()
	userID := pgtype.UUID{Bytes: sess.UserID, Valid: true}

	slots, err := s.db.ListSlots(ctx, db.ListSlotsParams{UserID: userID})
	if err != nil {
		c.String(http.StatusInternalServerError, "list slots failed")
		return
	}
	rows := make([]saveSlotRow, 0, len(slots))
	for _, sl := range slots {
		r := saveSlotRow{Slot: sl, Updated: when(sl.UpdatedAt)}
		if g, err := s.db.GetGameByID(ctx, sl.GameID); err == nil {
			r.Game = g.Name
		}
		if vs, err := s.db.ListVersions(ctx, sl.ID); err == nil {
			r.Versions = len(vs)
			for _, v := range vs {
				if v.Pinned {
					r.Pinned = true
					break
				}
			}
		}
		if sl.HeadVersionID.Valid {
			if v, err := s.db.GetVersionByID(ctx, sl.HeadVersionID); err == nil {
				r.VersionName = strconv.Itoa(int(v.VersionSeq))
				r.Files = v.FileCount
				r.Size = v.Size
			}
		}
		rows = append(rows, r)
	}
	s.render(c, "my_saves.html", gin.H{
		"Title": "Cloud saves",
		"Slots": rows,
	})
}

// handleSettingsPage is the account page: name, password, sessions and paired devices.
func (s *Server) handleSettingsPage(c *gin.Context) {
	sess := c.MustGet("session").(*auth.Session)
	ctx := c.Request.Context()
	userID := pgtype.UUID{Bytes: sess.UserID, Valid: true}

	user, err := s.db.GetUserByID(ctx, userID)
	if err != nil {
		c.String(http.StatusInternalServerError, "user lookup failed")
		return
	}
	clients, _ := s.db.ListClientsForUser(ctx, userID)
	sessions, _ := s.db.ListSessionsForUser(ctx, userID)
	s.render(c, "settings.html", gin.H{
		"Title":     "Settings",
		"User":      user,
		"Clients":   clients,
		"Sessions":  sessions,
		"CurrentID": sess.ID,
	})
}

func (s *Server) handleUpdateProfile(c *gin.Context) {
	sess := c.MustGet("session").(*auth.Session)
	name := strings.TrimSpace(c.PostForm("display_name"))
	if len(name) > 80 {
		name = name[:80]
	}
	if err := s.db.UpdateUserDisplayName(c.Request.Context(), db.UpdateUserDisplayNameParams{
		ID: pgtype.UUID{Bytes: sess.UserID, Valid: true}, DisplayName: name,
	}); err != nil {
		c.Redirect(http.StatusFound, "/dashboard/settings?flash="+urlEscape("could not save"))
		return
	}
	c.Redirect(http.StatusFound, "/dashboard/settings?flash="+urlEscape("profile saved"))
}

// handleChangePassword lets an account change its own password without an administrator.
//
// The current password is verified first, and on success every session for the account is
// removed, so a stolen or forgotten-about browser is signed out rather than left holding a
// valid cookie against the new secret. The desktop clients keep working: they authenticate
// with device tokens, not this password.
func (s *Server) handleChangePassword(c *gin.Context) {
	sess := c.MustGet("session").(*auth.Session)
	ctx := c.Request.Context()
	userID := pgtype.UUID{Bytes: sess.UserID, Valid: true}
	back := "/dashboard/settings"

	current := c.PostForm("current")
	next := c.PostForm("new")
	if len(next) < 10 {
		c.Redirect(http.StatusFound, back+"?flash="+urlEscape("new password too short (10 characters minimum)"))
		return
	}
	stored, err := s.db.GetUserByID(ctx, userID)
	if err != nil {
		c.Redirect(http.StatusFound, back+"?flash="+urlEscape("account not found"))
		return
	}
	ok, err := auth.VerifyPassword(current, stored.PasswordHash)
	if err != nil || !ok {
		// Deliberately vague: this is a form that already knows the username.
		c.Redirect(http.StatusFound, back+"?flash="+urlEscape("current password is incorrect"))
		return
	}
	hash, err := auth.HashPassword(next)
	if err != nil {
		c.Redirect(http.StatusFound, back+"?flash="+urlEscape("could not save"))
		return
	}
	if err := s.db.UpdateUserPassword(ctx, db.UpdateUserPasswordParams{
		ID: userID, PasswordHash: hash,
	}); err != nil {
		c.Redirect(http.StatusFound, back+"?flash="+urlEscape("could not save"))
		return
	}
	if err := s.db.DeleteSessionsForUser(ctx, userID); err != nil {
		slogError(c, err)
	}
	auth.ClearSessionCookie(c.Writer)
	c.Redirect(http.StatusFound, "/signin?flash="+urlEscape("password changed, sign in again"))
}

// handleRevokeOwnClient lets an account retire a device it paired. RevokeClient takes any
// id, so this uses the ownership-scoped variant: without it, a user could unpair someone
// else's machine by guessing a uuid.
func (s *Server) handleRevokeOwnClient(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.String(http.StatusBadRequest, "bad id")
		return
	}
	sess := c.MustGet("session").(*auth.Session)
	rows, err := s.db.RevokeClientForUser(c.Request.Context(), db.RevokeClientForUserParams{
		ID: pgtype.UUID{Bytes: id, Valid: true}, UserID: pgtype.UUID{Bytes: sess.UserID, Valid: true},
	})
	if err != nil {
		c.Redirect(http.StatusFound, "/dashboard/settings?flash="+urlEscape("could not revoke"))
		return
	}
	if rows == 0 {
		c.Redirect(http.StatusFound, "/dashboard/settings?flash="+urlEscape("device not found"))
		return
	}
	c.Redirect(http.StatusFound, "/dashboard/settings?flash="+urlEscape("device revoked"))
}
