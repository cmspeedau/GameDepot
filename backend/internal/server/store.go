package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/cmspeedau/gamedepot/internal/auth"
	db "github.com/cmspeedau/gamedepot/internal/database/db"
	"github.com/cmspeedau/gamedepot/internal/ingest"
	"github.com/cmspeedau/gamedepot/internal/store"
	"github.com/cmspeedau/gamedepot/internal/store/epic"
	"github.com/cmspeedau/gamedepot/internal/store/gog"
	"github.com/cmspeedau/gamedepot/internal/store/ubisoft"
	"github.com/cmspeedau/gamedepot/internal/tasks"
)

// storeView is what the dashboard shows about one connection: never a credential.
type storeView struct {
	ID          string
	Provider    string
	Account     string
	Status      string
	NeedsReauth bool
	ExpiresAt   string
	UpdatedAt   string
}

// storeLibraryTTL bounds how long a resolved provider list is reused.
//
// Epic's answer costs one catalog request per namespace: 96 namespaces for a
// 660-entitlement account, measured at 40 to 47 seconds for the page. A collection of
// 500 games has more, and re-walking it on every load is not acceptable, so the result is
// cached per provider for this long and the page says when it was resolved. Ownership does
// not change minute to minute, and Re-resolve bypasses the cache when it has.
const storeLibraryTTL = 4 * time.Hour

type cachedLibrary struct {
	games     []store.Game
	fetchedAt time.Time
}

// libraryCache is process-local, like the task registry. A restart empties it, which is
// the same trade this instance already makes elsewhere and the page does not hide.
// ubiChallengeTTL bounds how long a held Ubisoft 2FA ticket stays usable. Ubisoft's own
// window is short, and a ticket left in memory past a user walking away is a credential
// with no owner, so the entry expires rather than waiting to be cleared.
const ubiChallengeTTL = 10 * time.Minute

type ubiChallenge struct {
	ticket  string
	method  string
	created time.Time
}

// pendingChallenges holds Ubisoft 2FA tickets between the two posts that need them: the
// password post that receives the challenge, and the code post that completes it.
//
// Server-side rather than a hidden form field on purpose. The ticket is a bearer
// credential for the sessions endpoint, and putting it in the DOM exposes it to anything
// that reads the page — extensions, saved copies, the browser's own history of the form.
// ADR-0011 requires the challenge to reach the client as a first-class step; it says
// nothing about storing the secret there.
type pendingChallenges struct {
	mu      sync.Mutex
	entries map[string]ubiChallenge
}

func (p *pendingChallenges) put(userID, ticket, method string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.entries == nil {
		p.entries = map[string]ubiChallenge{}
	}
	p.entries[userID] = ubiChallenge{ticket: ticket, method: method, created: time.Now()}
}

// get returns a live ticket without consuming it: a wrong code must stay retryable, and
// Ubisoft's ticket survives the attempt.
func (p *pendingChallenges) get(userID string) (ubiChallenge, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[userID]
	if !ok || time.Since(e.created) > ubiChallengeTTL {
		if ok {
			delete(p.entries, userID)
		}
		return ubiChallenge{}, false
	}
	return e, true
}

func (p *pendingChallenges) clear(userID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.entries, userID)
}

type libraryCache struct {
	mu      sync.Mutex
	entries map[string]cachedLibrary
}

func (c *libraryCache) get(provider string) (cachedLibrary, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[provider]
	if !ok || time.Since(e.fetchedAt) > storeLibraryTTL {
		return cachedLibrary{}, false
	}
	return e, true
}

func (c *libraryCache) put(provider string, games []store.Game) time.Time {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]cachedLibrary{}
	}
	c.entries[provider] = cachedLibrary{games: games, fetchedAt: now}
	return now
}

// resolveStoreLibrary serves one account's list, from cache when it is fresh. The bool
// says whether the rows came from cache, so the page can label them instead of implying
// they were just fetched.
//
// The key is provider plus account id, not provider alone. An instance can hold several
// connections for one provider, and the client is chosen as "the newest active
// connection", so a provider-only key would serve one account's library to another and
// change which one is correct whenever a connection is re-added.
//
// A failed fetch leaves the previous answer in place until it expires: a provider outage
// is not a reason to show an operator a library of nothing.
func (s *Server) resolveStoreLibrary(c *gin.Context, provider, accountID string,
	fetch func(context.Context) ([]store.Game, error)) ([]store.Game, time.Time, bool, error) {

	key := provider + "|" + accountID
	if c.Query("refresh") != "1" {
		if e, ok := s.libraries.get(key); ok {
			return e.games, e.fetchedAt, true, nil
		}
	}
	games, err := fetch(c.Request.Context())
	if err != nil {
		return nil, time.Time{}, false, err
	}
	return games, s.libraries.put(key, games), false, nil
}

// storesReady reports whether the store surface can work. A credential key is the whole
// condition: a connection whose tokens cannot be sealed is a liability rather than a
// feature, so the absence of a key is the only honest reason this is off. The dashboard
// uses it to hide the entry point rather than link to a page that could only explain
// itself.
func (s *Server) storesReady() bool {
	return s.secrets.Enabled()
}

// storeEnabled guards the routes that read or write provider state. 503 rather than 404:
// the endpoints exist, and the failure is configuration the operator can fix in one line.
func (s *Server) storeEnabled(c *gin.Context) bool {
	if !s.secrets.Enabled() {
		c.String(http.StatusServiceUnavailable,
			"store ingestion needs GAMEDEPOT_CREDENTIAL_KEY (32 bytes, hex or base64) to seal stored credentials")
		return false
	}
	return true
}

func maskConnection(row db.StoreConnection) storeView {
	view := storeView{
		ID:        uuidOf(row.ID),
		Provider:  row.Provider,
		Account:   textOr(row.AccountLabel),
		Status:    row.Status,
		UpdatedAt: row.UpdatedAt.Time.Format("2006-01-02 15:04"),
	}
	if view.Account == "" {
		view.Account = textOr(row.AccountID)
	}
	if row.ExpiresAt.Valid {
		view.ExpiresAt = row.ExpiresAt.Time.Format("2006-01-02 15:04")
	}
	view.NeedsReauth = row.Status == "error"
	return view
}

// handleStoresPage lists store connections and, for GOG, the entitled library with an
// ingest action per title.
func (s *Server) handleStoresPage(c *gin.Context) {
	// The page renders whether or not a key exists: an operator looking for this surface
	// should be told the one variable they need rather than handed a bare status string.
	// The connect, library and ingest routes keep the strict guard.
	if !s.secrets.Enabled() {
		s.render(c, "stores.html", gin.H{"Title": "Store connections", "Unconfigured": true})
		return
	}
	rows, err := s.db.ListStoreConnections(c.Request.Context())
	if err != nil {
		slog.ErrorContext(c.Request.Context(), "store connections list", "err", err)
	}
	views := make([]storeView, 0, len(rows))
	for _, row := range rows {
		views = append(views, maskConnection(row))
	}
	s.render(c, "stores.html", gin.H{
		"Title":             "Store connections",
		"Connections":       views,
		"AuthorizeURL":      gog.AuthorizeURL(),
		"EpicAuthorizeURL":  epic.AuthorizeURL(),
		"UbisoftPending2FA": s.ubiPending2FA(c),
	})
}

// ubiPending2FA reports whether this dashboard user has an unresolved Ubisoft challenge,
// so the page offers the code field rather than making them retype credentials to get it.
func (s *Server) ubiPending2FA(c *gin.Context) bool {
	value, ok := c.Get("session")
	if !ok {
		return false
	}
	sess, ok := value.(*auth.Session)
	if !ok {
		return false
	}
	_, live := s.ubiChallenges.get(sess.UserID.String())
	return live
}

// handleGogConnect exchanges a pasted sign-in code for a session and stores it sealed.
func (s *Server) handleGogConnect(c *gin.Context) {
	if !s.storeEnabled(c) {
		return
	}
	code := c.PostForm("code")
	if strings.TrimSpace(code) == "" {
		c.Redirect(http.StatusFound, "/dashboard/stores?flash=paste+the+code")
		return
	}
	tokens, err := gog.ExchangeCodeWithConfig(c.Request.Context(), s.gogConfig(), code)
	if err != nil {
		slog.WarnContext(c.Request.Context(), "gog connect failed", "err", err)
		c.Redirect(http.StatusFound, "/dashboard/stores?flash="+urlEscape(flashOf(err)))
		return
	}
	if err := s.saveGogConnection(c.Request.Context(), tokens); err != nil {
		slog.ErrorContext(c.Request.Context(), "gog connection save", "err", err)
		c.Redirect(http.StatusFound, "/dashboard/stores?flash=save+failed")
		return
	}
	c.Redirect(http.StatusFound, "/dashboard/stores?flash=connected")
}

func (s *Server) saveGogConnection(ctx context.Context, tokens gog.Tokens) error {
	return s.saveProviderConnection(ctx, "gog", "GOG account", tokens.AccountID,
		tokens.AccessToken, tokens.RefreshToken, time.Duration(tokens.ExpiresIn)*time.Second)
}

// handleEpicConnect exchanges a pasted code from Epic's redirect page for a session.
func (s *Server) handleEpicConnect(c *gin.Context) {
	if !s.storeEnabled(c) {
		return
	}
	code := c.PostForm("code")
	if strings.TrimSpace(code) == "" {
		c.Redirect(http.StatusFound, "/dashboard/stores?flash=paste+the+code")
		return
	}
	tokens, err := epic.ExchangeCode(c.Request.Context(), s.epicConfig(), code)
	if err != nil {
		slog.WarnContext(c.Request.Context(), "epic connect failed", "err", err)
		c.Redirect(http.StatusFound, "/dashboard/stores?flash="+urlEscape(flashOf(err)))
		return
	}
	label := "Epic account"
	if err := s.saveProviderConnection(c.Request.Context(), "epic", label, tokens.AccountID,
		tokens.AccessToken, tokens.RefreshToken, time.Duration(tokens.ExpiresIn)*time.Second); err != nil {
		slog.ErrorContext(c.Request.Context(), "epic connection save", "err", err)
		c.Redirect(http.StatusFound, "/dashboard/stores?flash=save+failed")
		return
	}
	c.Redirect(http.StatusFound, "/dashboard/stores?flash=connected")
}

// handleUbisoftConnect authenticates with email+password and stores the session.
func (s *Server) handleUbisoftConnect(c *gin.Context) {
	if !s.storeEnabled(c) {
		return
	}
	email := strings.TrimSpace(c.PostForm("email"))
	password := c.PostForm("password")
	if email == "" || password == "" {
		c.Redirect(http.StatusFound, "/dashboard/stores?flash=email+and+password+required")
		return
	}
	res, err := ubisoft.CreateUbisoftSession(c.Request.Context(), ubisoft.DefaultConfig(), email, password)
	if err != nil {
		slog.WarnContext(c.Request.Context(), "ubisoft connect failed", "err", err)
		c.Redirect(http.StatusFound, "/dashboard/stores?flash="+urlEscape(flashOf(err)))
		return
	}
	if res.TwoFactor != nil {
		// ADR-0011 made this challenge a first-class interactive step. The ticket is held
		// server-side against the dashboard user so the code post can complete it without
		// a bearer credential ever reaching the page.
		userID := c.MustGet("session").(*auth.Session).UserID.String()
		s.ubiChallenges.put(userID, res.TwoFactor.TwoFactorTicket, res.TwoFactor.Method)
		method := strings.TrimSpace(res.TwoFactor.Method)
		if method == "" {
			method = "your Ubisoft account"
		}
		slog.InfoContext(c.Request.Context(), "ubisoft 2fa challenge issued", "method", method)
		c.Redirect(http.StatusFound, "/dashboard/stores?flash="+urlEscape("code sent to "+method))
		return
	}
	if err := s.saveUbisoftSession(c.Request.Context(), *res.Session); err != nil {
		slog.ErrorContext(c.Request.Context(), "ubisoft connection save", "err", err)
		c.Redirect(http.StatusFound, "/dashboard/stores?flash=save+failed")
		return
	}
	c.Redirect(http.StatusFound, "/dashboard/stores?flash=connected")
}

// saveUbisoftSession stores a completed session, whether it came straight from a password
// or from finishing a 2FA challenge. Ubisoft does not report a session lifetime we can
// trust across regions, so the expiry is the same assumption the connect path has always
// made; renewal is what keeps the row usable rather than this number.
func (s *Server) saveUbisoftSession(ctx context.Context, sess ubisoft.UbisoftSession) error {
	return s.saveProviderConnection(ctx, "ubisoft", "Ubisoft account", sess.UserID,
		sess.Ticket, sess.RememberMeTicket, 24*time.Hour)
}

// handleUbisoftTwoFactor exchanges the operator's code for the session the challenge
// started. A wrong code leaves the ticket in place so it can be retried; a ticket Ubisoft
// itself rejects is cleared, because replaying a dead challenge only produces the same 401.
func (s *Server) handleUbisoftTwoFactor(c *gin.Context) {
	if !s.storeEnabled(c) {
		return
	}
	userID := c.MustGet("session").(*auth.Session).UserID.String()
	chal, ok := s.ubiChallenges.get(userID)
	if !ok {
		c.Redirect(http.StatusFound, "/dashboard/stores?flash="+
			urlEscape("no Ubisoft sign-in is pending; connect again"))
		return
	}
	code := strings.TrimSpace(c.PostForm("code"))
	if code == "" {
		c.Redirect(http.StatusFound, "/dashboard/stores?flash=enter+the+code")
		return
	}
	session, err := ubisoft.CompleteUbisoftTwoFactor(c.Request.Context(),
		ubisoft.DefaultConfig(), code, chal.ticket)
	if err != nil {
		if errors.Is(err, store.ErrReauth) {
			s.ubiChallenges.clear(userID)
		}
		slog.WarnContext(c.Request.Context(), "ubisoft 2fa failed", "err", err)
		c.Redirect(http.StatusFound, "/dashboard/stores?flash="+urlEscape(flashOf(err)))
		return
	}
	s.ubiChallenges.clear(userID)
	if err := s.saveUbisoftSession(c.Request.Context(), session); err != nil {
		slog.ErrorContext(c.Request.Context(), "ubisoft connection save", "err", err)
		c.Redirect(http.StatusFound, "/dashboard/stores?flash=save+failed")
		return
	}
	c.Redirect(http.StatusFound, "/dashboard/stores?flash=connected")
}

// handleUbisoftLibrary renders the entitled games as an HTMX fragment.
func (s *Server) handleUbisoftLibrary(c *gin.Context) {
	if !s.storeEnabled(c) {
		return
	}
	client, conn, ok := s.ubisoftClient(c.Request.Context())
	if !ok {
		s.render(c, "stores_ubisoft.html", gin.H{"Error": "No Ubisoft connection. Connect an account first."})
		return
	}
	games, fetchedAt, fromCache, err := s.resolveStoreLibrary(c, "ubisoft", textOr(conn.AccountID), client.Library)
	if errors.Is(err, store.ErrReauth) {
		// The row's expiry is assumed, so a dead access ticket can arrive while the connection
		// still reads valid. Renew from the remember-me ticket — it needs no password — and try
		// once before telling the operator to sign in again.
		if fresh, _, ok := s.ubisoftClientForce(c.Request.Context(), true); ok {
			client = fresh
			games, fetchedAt, fromCache, err = s.resolveStoreLibrary(c, "ubisoft", textOr(conn.AccountID), client.Library)
		}
	}
	if err != nil {
		msg := "Library fetch failed"
		if errors.Is(err, store.ErrReauth) {
			msg = "Ubisoft rejected the stored credential; connect the account again."
			s.markStoreConnectionError(c.Request.Context(), "ubisoft")
		}
		s.render(c, "stores_ubisoft.html", gin.H{"Error": msg + ": " + err.Error()})
		return
	}
	seen := map[string]bool{}
	items := make([]store.Game, 0, len(games))
	for _, g := range games {
		if seen[g.ID] {
			continue
		}
		seen[g.ID] = true
		items = append(items, g)
	}
	s.render(c, "stores_ubisoft.html", gin.H{
		"Games":     items,
		"FetchedAt": fetchedAt,
		"FromCache": fromCache,
		"Provider":  "ubisoft",
	})
}

// handleUbisoftIngest acquires a title's files into the depot and keeps launching as a
// Connect handoff.
//
// Two accepted decisions meet here, and the previous handler implemented only one of them.
// ADR-0011 made the demux socket the acquisition route, so the bytes belong in the depot like
// any GOG or Epic release; ADR-0012 says a title whose DRM expects its storefront stays
// `store_client`, and Ubisoft is exactly that case even once GameDepot holds the files. The
// old version created a game, a store product with no build or digest, and the handoff recipe,
// and never called Client.Acquire — the one capability ADR-0011 exists to author.
//
// So: ingest first, then write the handoff recipe against the game the ingest produced. The
// recipe is not written instead of content any more, and content does not replace the recipe.
func (s *Server) handleUbisoftIngest(c *gin.Context) {
	if !s.storeEnabled(c) {
		return
	}
	sess := c.MustGet("session").(*auth.Session)
	productID := strings.TrimSpace(c.PostForm("product_id"))
	if productID == "" {
		c.Redirect(http.StatusFound, "/dashboard/stores?flash=invalid+product+id")
		return
	}
	title := strings.TrimSpace(c.PostForm("title"))
	if title == "" {
		title = "Ubisoft title " + productID
	}
	platform := strings.TrimSpace(c.PostForm("platform"))
	if platform == "" {
		platform = "windows"
	}
	switch platform {
	case "windows", "macos", "linux":
	default:
		c.Redirect(http.StatusFound, "/dashboard/stores?flash="+urlEscape("unsupported platform: "+platform))
		return
	}

	// Forced renewal: an ingest runs for tens of minutes and the demux socket authenticates with
	// this ticket, so starting a long run on a credential that is already dead wastes it.
	client, _, ok := s.ubisoftClientForce(c.Request.Context(), true)
	if !ok {
		c.Redirect(http.StatusFound, "/dashboard/stores?flash=no+ubisoft+connection")
		return
	}
	// The task runs after this handler returns, when the request context has been
	// recycled, so everything it reads is copied out first.
	force := c.PostForm("force") == "1"
	publisherID := pgtype.UUID{Bytes: sess.UserID, Valid: true}

	task := s.tasks.StartFor("ingest", "ubisoft:"+productID+":"+platform, sess.UserID,
		func(ctx context.Context, t *tasks.Task) error {
			t.AppendLog(fmt.Sprintf("acquiring Ubisoft product %s (%s)", productID, platform))
			result, err := s.ingestSvc.Run(ctx, client, ingest.Options{
				Provider:    "ubisoft",
				ProductID:   productID,
				Title:       title,
				Platform:    platform,
				StagingRoot: s.stagingRoot(),
				DepotRoot:   s.depotRoot(),
				PublisherID: publisherID,
				Force:       force,
				Progress: func(done, total int64) {
					if total > 0 {
						t.SetProgress(float64(done) / float64(total))
					}
				},
				OnFile: func(path string, size int64) {
					t.RecordFile(path, size)
				},
			})
			if err != nil {
				if errors.Is(err, store.ErrReauth) {
					s.markStoreConnectionError(ctx, "ubisoft")
				}
				return err
			}
			// The content is GameDepot's now; the launch is still Connect's. Written after
			// the release exists so a failed acquisition leaves no half-purpose recipe.
			if err := s.ensureUbisoftHandoff(ctx, result.GameID); err != nil {
				slog.WarnContext(ctx, "ubisoft handoff recipe not written",
					"game", result.GameID.String(), "err", err)
				t.AppendLog("warning: release published but the store_client recipe failed: " + err.Error())
			}
			if result.Reused {
				t.AppendLog("already current at build " + result.BuildID)
				return nil
			}
			t.AppendLog(fmt.Sprintf("published %s (%d files, %d bytes)", result.Digest, result.Files, result.Bytes))
			t.AppendLog("launches through Ubisoft Connect (store_client)")
			t.AppendLog("game: /dashboard/games/" + result.GameID.String())
			return nil
		})
	c.Redirect(http.StatusFound, "/dashboard/tasks/"+task.ID.String())
}

// ensureUbisoftHandoff makes sure the game launches through Ubisoft Connect, without
// overwriting a recipe an operator has customised. An existing recipe is left alone even if
// its runner is not store_client: someone may have set up a prefix deliberately, and an
// ingest must not undo that choice as a side effect.
func (s *Server) ensureUbisoftHandoff(ctx context.Context, gameID uuid.UUID) error {
	if _, err := s.db.GetRunnerRecipeForGame(ctx, pgtype.UUID{Bytes: gameID, Valid: true}); err == nil {
		return nil
	}
	profile := map[string]any{"runner": "store_client", "storeClient": "ubisoft"}
	blob, err := json.Marshal(profile)
	if err != nil {
		return err
	}
	_, err = s.db.CreateRunnerRecipe(ctx, db.CreateRunnerRecipeParams{
		ID:            pgtype.UUID{Bytes: uuid.New(), Valid: true},
		GameID:        pgtype.UUID{Bytes: gameID, Valid: true},
		Profile:       blob,
		Source:        "ubisoft",
		Compatibility: "untested",
	})
	return err
}

// ubisoftClient returns a usable Ubisoft client for the instance's newest active connection,
// renewing only when the stored expiry says the session is close to its end.
func (s *Server) ubisoftClient(ctx context.Context) (*ubisoft.Client, db.StoreConnection, bool) {
	return s.ubisoftClientForce(ctx, false)
}

// ubisoftClientForce renews through the remember-me ticket regardless of the stored expiry when
// force is set.
//
// This exists because the row's expiry is assumed rather than parsed — ubisoftTokens writes a
// flat 24 h — while Ubisoft's access ticket dies well inside that. Measured 2026-12-12: the same
// connection fetched the owned list at 10:18 and was answered "Ticket is expired." at 11:21, so
// renewIfExpiring's ten-minute window could not fire and the long-lived remember-me ticket, which
// needs no password, sat unused while the page reported a dead account.
func (s *Server) ubisoftClientForce(ctx context.Context, force bool) (*ubisoft.Client, db.StoreConnection, bool) {
	sess, ok := s.providerSession(ctx, "ubisoft")
	if !ok {
		return nil, db.StoreConnection{}, false
	}
	cfg := ubisoft.DefaultConfig()
	if force && sess.Refresh != "" {
		tokens, err := s.renewUbisoft(ctx, cfg, sess)
		if err == nil {
			s.persistRenewedTokens(ctx, sess.Conn, tokens)
			return ubisoft.NewClient(cfg, ubisoft.Tokens{Ticket: tokens.Access, RememberMeTicket: tokens.Refresh}), sess.Conn, true
		}
		slog.WarnContext(ctx, "ubisoft forced renewal failed", "err", err)
		if errors.Is(err, store.ErrReauth) {
			s.markStoreConnectionError(ctx, "ubisoft")
			return nil, db.StoreConnection{}, false
		}
		// Transient: keep the stored ticket and let the call itself fail visibly rather than
		// turning a rate limit into a dead connection.
	}
	client := ubisoft.NewClient(cfg, ubisoft.Tokens{Ticket: sess.Access, RememberMeTicket: sess.Refresh})
	// GOG and Epic both renew here; Ubisoft did not, so a connection that had worked once
	// became a permanent "needs sign-in" the next day even though the long-lived remember-me
	// ticket needed no password at all.
	if tokens, abort, renewed := s.renewIfExpiring(ctx, sess, func(ctx context.Context) (renewedTokens, error) {
		return s.renewUbisoft(ctx, cfg, sess)
	}); abort {
		return nil, db.StoreConnection{}, false
	} else if renewed {
		client = ubisoft.NewClient(cfg, ubisoft.Tokens{Ticket: tokens.Access, RememberMeTicket: tokens.Refresh})
	}
	return client, sess.Conn, true
}

// renewUbisoft mints a fresh access ticket. The remember-me ticket comes first because an expired
// access ticket cannot renew itself, which is the whole reason the ticket route exists; falling
// back to the access ticket covers a connection stored before a remember-me value was captured.
func (s *Server) renewUbisoft(ctx context.Context, cfg ubisoft.Config, sess session) (renewedTokens, error) {
	if sess.Refresh != "" {
		fresh, err := ubisoft.LoginUbisoftWithRememberTicket(ctx, cfg, sess.Refresh)
		if err == nil {
			return ubisoftTokens(fresh, nil)
		}
		if !errors.Is(err, store.ErrReauth) {
			return renewedTokens{}, err
		}
	}
	fresh, err := ubisoft.RefreshUbisoftSession(ctx, cfg, sess.Access)
	return ubisoftTokens(fresh, err)
}

// ubisoftTokens maps a renewed session onto the rotation the connection row stores. The
// expiry is assumed rather than parsed: Ubisoft's expiration field is a string whose format
// has varied, and the connect path already assumes a day, so renewing on a different
// reading of it would make two code paths disagree about when a session dies.
func ubisoftTokens(sess ubisoft.UbisoftSession, err error) (renewedTokens, error) {
	if err != nil {
		return renewedTokens{}, err
	}
	return renewedTokens{
		Access:    sess.Ticket,
		Refresh:   sess.RememberMeTicket,
		ExpiresIn: 24 * time.Hour,
	}, nil
}

// no active connection exists. It is the single dispatch point the store update check
// uses so adding a provider means extending one switch.
func (s *Server) providerClient(ctx context.Context, provider string) (store.Provider, db.StoreConnection, bool) {
	switch provider {
	case "gog":
		c, conn, ok := s.gogClient(ctx)
		if !ok {
			return nil, db.StoreConnection{}, false
		}
		return c, conn, true
	case "epic":
		c, conn, ok := s.epicClient(ctx)
		if !ok {
			return nil, db.StoreConnection{}, false
		}
		return c, conn, true
	case "ubisoft":
		// Forced: this feeds the unattended update check, where a ticket that expired inside
		// its nominal day would otherwise be counted as a dead connection until somebody
		// opened the page. One login call per pass is nothing against a six-hour interval.
		c, conn, ok := s.ubisoftClientForce(ctx, true)
		if !ok {
			return nil, db.StoreConnection{}, false
		}
		return c, conn, true
	default:
		return nil, db.StoreConnection{}, false
	}
}

// StoreUpdateReport summarizes one store update check pass.
type StoreUpdateReport struct {
	Checked  int
	Outdated []ingest.StoreProductStatus
	Errors   int
}

// RunStoreUpdateCheck compares every recorded store product against the build the
// provider serves now and reports which are outdated. It never downloads; ingest is
// still triggered explicitly by an operator or a later automation step.
func (s *Server) RunStoreUpdateCheck(ctx context.Context) (StoreUpdateReport, error) {
	report := StoreUpdateReport{}
	if !s.storesReady() {
		return report, nil
	}
	products, err := s.db.ListAllStoreProducts(ctx)
	if err != nil {
		return report, fmt.Errorf("store update check: list products: %w", err)
	}
	byProvider := map[string][]db.StoreProduct{}
	for _, p := range products {
		byProvider[p.Provider] = append(byProvider[p.Provider], p)
	}
	for provider, ps := range byProvider {
		client, _, ok := s.providerClient(ctx, provider)
		if !ok {
			slog.WarnContext(ctx, "store update check: no active connection", "provider", provider)
			report.Errors += len(ps)
			continue
		}
		statuses := ingest.CheckStoreProducts(ctx, client, ps)
		for _, st := range statuses {
			report.Checked++
			if st.Err != nil {
				report.Errors++
				slog.WarnContext(ctx, "store update check: build lookup failed",
					"provider", st.Provider, "product", st.ProductID, "platform", st.Platform, "err", st.Err)
				continue
			}
			if st.Outdated {
				report.Outdated = append(report.Outdated, st)
				slog.InfoContext(ctx, "store update check: update available",
					"provider", st.Provider, "product", st.ProductID, "title", st.Title,
					"platform", st.Platform, "current", st.CurrentBuild, "latest", st.LatestBuild)
			}
		}
	}
	slog.InfoContext(ctx, "store update check complete",
		"checked", report.Checked, "outdated", len(report.Outdated), "errors", report.Errors)
	return report, nil
}

// handleEpicLibrary lists the account's entitled products. Epic builds are now acquired
// through the same ingest path as GOG: the binary install manifest is downloaded and
// decoded before the install tree is staged, and chunk downloads stream from Epic's CDN.
func (s *Server) handleEpicLibrary(c *gin.Context) {
	if !s.storeEnabled(c) {
		return
	}
	client, conn, ok := s.epicClient(c.Request.Context())
	if !ok {
		s.render(c, "stores_epic.html", gin.H{"Error": "No Epic connection. Connect an account first."})
		return
	}
	games, fetchedAt, fromCache, err := s.resolveStoreLibrary(c, "epic", textOr(conn.AccountID), client.Library)
	if err != nil {
		if errors.Is(err, store.ErrReauth) {
			s.markStoreConnectionError(c.Request.Context(), "epic")
		}
		s.render(c, "stores_epic.html", gin.H{"Error": "Epic library request failed: " + err.Error()})
		return
	}
	s.render(c, "stores_epic.html", gin.H{
		"Games":     games,
		"FetchedAt": fetchedAt,
		"FromCache": fromCache,
		"Provider":  "epic",
	})
}

// handleEpicIngest queues one Epic product for acquisition through the same ingest
// path as GOG: resolve the build, download and decode the binary install manifest,
// stage the files, then build a release. The task row is the job record.
func (s *Server) handleEpicIngest(c *gin.Context) {
	if !s.storeEnabled(c) {
		return
	}
	sess := c.MustGet("session").(*auth.Session)
	productID := strings.TrimSpace(c.PostForm("product_id"))
	if !epic.ValidProductID(productID) {
		c.Redirect(http.StatusFound, "/dashboard/stores?flash=invalid+product+id")
		return
	}
	title := strings.TrimSpace(c.PostForm("title"))
	platform := strings.TrimSpace(c.PostForm("platform"))
	if platform == "" {
		platform = "windows"
	}
	switch platform {
	case "windows", "macos", "linux":
	default:
		c.Redirect(http.StatusFound, "/dashboard/stores?flash="+urlEscape("unsupported platform: "+platform))
		return
	}

	client, _, ok := s.epicClient(c.Request.Context())
	if !ok {
		c.Redirect(http.StatusFound, "/dashboard/stores?flash=no+epic+connection")
		return
	}
	// The task runs after this handler returns, when the request context has been
	// recycled, so everything it reads is copied out first.
	force := c.PostForm("force") == "1"
	publisherID := pgtype.UUID{Bytes: sess.UserID, Valid: true}

	task := s.tasks.StartFor("ingest", "epic:"+productID+":"+platform, sess.UserID,
		func(ctx context.Context, t *tasks.Task) error {
			t.AppendLog(fmt.Sprintf("acquiring Epic product %s (%s)", productID, platform))
			result, err := s.ingestSvc.Run(ctx, client, ingest.Options{
				Provider:    "epic",
				ProductID:   productID,
				Title:       title,
				Platform:    platform,
				StagingRoot: s.stagingRoot(),
				DepotRoot:   s.depotRoot(),
				PublisherID: publisherID,
				Force:       force,
				Progress: func(done, total int64) {
					if total > 0 {
						t.SetProgress(float64(done) / float64(total))
					}
				},
				OnFile: func(path string, size int64) {
					t.RecordFile(path, size)
				},
			})
			if err != nil {
				if errors.Is(err, store.ErrReauth) {
					s.markStoreConnectionError(ctx, "epic")
				}
				return err
			}
			if result.Reused {
				t.AppendLog("already current at build " + result.BuildID)
				return nil
			}
			t.AppendLog(fmt.Sprintf("published %s (%d files, %d bytes)", result.Digest, result.Files, result.Bytes))
			t.AppendLog("game: /dashboard/games/" + result.GameID.String())
			return nil
		})
	c.Redirect(http.StatusFound, "/dashboard/tasks/"+task.ID.String())
}

// handleStoreDisconnect removes a stored connection. Tokens are dropped, not just
// marked: a revoked credential should not survive in the database.
func (s *Server) handleStoreDisconnect(c *gin.Context) {
	if !s.storeEnabled(c) {
		return
	}
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.Redirect(http.StatusFound, "/dashboard/stores?flash=bad+id")
		return
	}
	if err := s.db.DeleteStoreConnection(c.Request.Context(), pgtype.UUID{Bytes: id, Valid: true}); err != nil {
		slog.ErrorContext(c.Request.Context(), "store connection delete", "err", err)
	}
	c.Redirect(http.StatusFound, "/dashboard/stores?flash=disconnected")
}

// handleGogLibrary renders the entitled games as an HTMX fragment.
func (s *Server) handleGogLibrary(c *gin.Context) {
	if !s.storeEnabled(c) {
		return
	}
	client, conn, ok := s.gogClient(c.Request.Context())
	if !ok {
		s.render(c, "stores_library.html", gin.H{"Error": "No GOG connection. Connect an account first."})
		return
	}
	games, fetchedAt, fromCache, err := s.resolveStoreLibrary(c, "gog", textOr(conn.AccountID), client.Library)
	if err != nil {
		msg := "Library fetch failed"
		if errors.Is(err, store.ErrReauth) {
			msg = "GOG rejected the stored credential; connect the account again."
			s.markStoreConnectionError(c.Request.Context(), "gog")
		}
		s.render(c, "stores_library.html", gin.H{"Error": msg + ": " + err.Error()})
		return
	}
	seen := map[string]bool{}
	items := make([]store.Game, 0, len(games))
	for _, g := range games {
		if seen[g.ID] {
			continue
		}
		seen[g.ID] = true
		items = append(items, g)
	}
	s.render(c, "stores_library.html", gin.H{
		"Games":     items,
		"FetchedAt": fetchedAt,
		"FromCache": fromCache,
		"Provider":  "gog",
	})
}

// handleGogIngest queues one product for acquisition. The task row is the job record:
// progress, log and failure state are visible on the task page like any other job.
func (s *Server) handleGogIngest(c *gin.Context) {
	if !s.storeEnabled(c) {
		return
	}
	sess := c.MustGet("session").(*auth.Session)
	productID := strings.TrimSpace(c.PostForm("product_id"))
	if !gog.ValidProductID(productID) {
		c.Redirect(http.StatusFound, "/dashboard/stores?flash=invalid+product+id")
		return
	}
	title := strings.TrimSpace(c.PostForm("title"))
	platform := strings.TrimSpace(c.PostForm("platform"))
	if platform == "" {
		platform = "windows"
	}
	// Reject an unacquirable platform before starting a task that can only fail, so
	// the operator reads the reason in the flash instead of opening a dead job.
	if _, err := gog.ContentOS(platform); err != nil {
		slog.InfoContext(c.Request.Context(), "gog ingest refused", "product", productID, "platform", platform, "err", err)
		c.Redirect(http.StatusFound, "/dashboard/stores?flash="+urlEscape(flashOf(err)))
		return
	}

	client, _, ok := s.gogClient(c.Request.Context())
	if !ok {
		c.Redirect(http.StatusFound, "/dashboard/stores?flash=no+gog+connection")
		return
	}
	// The task runs after this handler returns, when the request context has been
	// recycled, so everything it reads is copied out first.
	force := c.PostForm("force") == "1"
	publisherID := pgtype.UUID{Bytes: sess.UserID, Valid: true}

	task := s.tasks.StartFor("ingest", "gog:"+productID+":"+platform, sess.UserID,
		func(ctx context.Context, t *tasks.Task) error {
			t.AppendLog(fmt.Sprintf("acquiring GOG product %s (%s)", productID, platform))
			result, err := s.ingestSvc.Run(ctx, client, ingest.Options{
				Provider:    "gog",
				ProductID:   productID,
				Title:       title,
				Platform:    platform,
				StagingRoot: s.stagingRoot(),
				DepotRoot:   s.depotRoot(),
				PublisherID: publisherID,
				Force:       force,
				Progress: func(done, total int64) {
					if total > 0 {
						t.SetProgress(float64(done) / float64(total))
					}
				},
				OnFile: func(path string, size int64) {
					t.RecordFile(path, size)
				},
			})
			if err != nil {
				if errors.Is(err, store.ErrReauth) {
					s.markStoreConnectionError(ctx, "gog")
				}
				return err
			}
			if result.Reused {
				t.AppendLog("already current at build " + result.BuildID)
				return nil
			}
			t.AppendLog(fmt.Sprintf("published %s (%d files, %d bytes)", result.Digest, result.Files, result.Bytes))
			t.AppendLog("game: /dashboard/games/" + result.GameID.String())
			return nil
		})
	c.Redirect(http.StatusFound, "/dashboard/tasks/"+task.ID.String())
}

// gogConfig points the provider at this deployment's settings.
func (s *Server) gogConfig() gog.Config {
	cfg := gog.DefaultConfig()
	cfg.Timeout = 2 * time.Minute // chunk fetches are large
	return cfg
}

// session is one provider's decrypted credentials plus its stored row.
type session struct {
	Conn    db.StoreConnection
	Access  string
	Refresh string
}

// renewedTokens is what a provider hands back after rotating its pair.
type renewedTokens struct {
	Access    string
	Refresh   string
	ExpiresIn time.Duration
}

// providerSession loads the newest active connection for a provider and opens its
// sealed credentials. A value that will not decrypt means the deployment key changed:
// the connection is flagged rather than treated as plaintext.
func (s *Server) providerSession(ctx context.Context, provider string) (session, bool) {
	conn, err := s.db.NewestActiveStoreConnection(ctx, provider)
	if err != nil {
		return session{}, false
	}
	access, err := s.secrets.Open(conn.AccessToken)
	if err != nil {
		slog.WarnContext(ctx, "stored access token undecryptable; the credential key changed?",
			"provider", provider, "err", err)
		s.markStoreConnectionError(ctx, provider)
		return session{}, false
	}
	out := session{Conn: conn, Access: access}
	if conn.RefreshToken.Valid {
		refresh, err := s.secrets.Open(conn.RefreshToken.String)
		if err != nil {
			slog.WarnContext(ctx, "stored refresh token undecryptable", "provider", provider, "err", err)
			s.markStoreConnectionError(ctx, provider)
			return session{}, false
		}
		out.Refresh = refresh
	}
	return out, true
}

// renewIfExpiring renews a session whose access token is close to expiry and persists
// the rotated pair. Providers rotate refresh tokens on use, so writing both values back
// is not optional: a dropped rotation breaks the account next time.
//
// A transient provider failure is deliberately not treated as a dead credential; the
// existing access token may still work, and retrying a rate-limited endpoint in a loop
// is worse than letting the next call fail visibly.
func (s *Server) renewIfExpiring(ctx context.Context, sess session, renew func(ctx context.Context) (renewedTokens, error)) (renewedTokens, bool, bool) {
	needsRefresh := sess.Conn.ExpiresAt.Valid && time.Until(sess.Conn.ExpiresAt.Time) < 10*time.Minute && sess.Refresh != ""
	if !needsRefresh {
		return renewedTokens{}, false, false
	}
	tokens, err := renew(ctx)
	if err != nil {
		slog.WarnContext(ctx, "token refresh failed", "provider", sess.Conn.Provider, "err", err)
		if errors.Is(err, store.ErrReauth) {
			s.markStoreConnectionError(ctx, sess.Conn.Provider)
			return renewedTokens{}, true, false
		}
		return renewedTokens{}, false, false
	}
	s.persistRenewedTokens(ctx, sess.Conn, tokens)
	return tokens, false, true
}

// persistRenewedTokens seals a rotated pair onto the connection row and advances its expiry.
// Providers rotate refresh tokens on use, so a dropped rotation breaks the account the next time
// it needs to renew.
func (s *Server) persistRenewedTokens(ctx context.Context, conn db.StoreConnection, tokens renewedTokens) {
	sealed, err := s.secrets.Seal(tokens.Access)
	if err != nil {
		slog.WarnContext(ctx, "rotated token could not be sealed", "err", err)
		return
	}
	sealedRefresh := ""
	if tokens.Refresh != "" {
		sealedRefresh, _ = s.secrets.Seal(tokens.Refresh)
	}
	if err := s.db.UpdateStoreConnectionToken(ctx, db.UpdateStoreConnectionTokenParams{
		ID:           conn.ID,
		AccessToken:  sealed,
		RefreshToken: pgtype.Text{String: sealedRefresh, Valid: sealedRefresh != ""},
		ExpiresAt:    pgtype.Timestamptz{Time: time.Now().Add(tokens.ExpiresIn), Valid: tokens.ExpiresIn > 0},
	}); err != nil {
		slog.WarnContext(ctx, "rotated token not saved", "provider", conn.Provider, "err", err)
	}
}

// gogClient returns a usable GOG client for the instance's newest active connection.
func (s *Server) gogClient(ctx context.Context) (*gog.Client, db.StoreConnection, bool) {
	sess, ok := s.providerSession(ctx, "gog")
	if !ok {
		return nil, db.StoreConnection{}, false
	}
	cfg := s.gogConfig()
	client := gog.NewClient(cfg, gog.Tokens{AccessToken: sess.Access, RefreshToken: sess.Refresh})
	if tokens, abort, renewed := s.renewIfExpiring(ctx, sess, func(ctx context.Context) (renewedTokens, error) {
		fresh, err := client.Refresh(ctx)
		return gogTokens(fresh, err)
	}); abort {
		return nil, db.StoreConnection{}, false
	} else if renewed {
		client = gog.NewClient(cfg, gog.Tokens{AccessToken: tokens.Access, RefreshToken: tokens.Refresh, ExpiresIn: int(tokens.ExpiresIn.Seconds())})
	}
	return client, sess.Conn, true
}

func gogTokens(t gog.Tokens, err error) (renewedTokens, error) {
	if err != nil {
		return renewedTokens{}, err
	}
	return renewedTokens{
		Access:    t.AccessToken,
		Refresh:   t.RefreshToken,
		ExpiresIn: time.Duration(t.ExpiresIn) * time.Second,
	}, nil
}

// epicClientTokens is the only place an Epic client's token set is assembled.
//
// AccountID is part of it, not an optional extra: Epic scopes the entitlements endpoint to
// an account id and it cannot be derived from the bearer token, so a client built without
// one quietly lists fewer games than the account owns. That is what happened when this
// helper did not exist and the two construction sites each remembered two of the three
// fields.
func epicClientTokens(access, refresh, accountID string, expiresIn int) epic.Tokens {
	return epic.Tokens{
		AccessToken:  access,
		RefreshToken: refresh,
		AccountID:    accountID,
		ExpiresIn:    expiresIn,
	}
}

// epicClient returns a usable Epic client for the instance's newest active connection.
func (s *Server) epicClient(ctx context.Context) (*epic.Client, db.StoreConnection, bool) {
	sess, ok := s.providerSession(ctx, "epic")
	if !ok {
		return nil, db.StoreConnection{}, false
	}
	cfg := s.epicConfig()
	// AccountID has to travel with the tokens. Epic scopes the entitlements endpoint to an
	// account id, and it is not derivable from the bearer token, so a client built without
	// one silently falls back to the launcher library: a shorter list than the account
	// actually owns, with no error anywhere to say so.
	accountID := textOr(sess.Conn.AccountID)
	if accountID == "" {
		slog.WarnContext(ctx, "epic: connection has no account id, entitled products will be missing from the library")
	}
	client := epic.NewClient(cfg, epicClientTokens(sess.Access, sess.Refresh, accountID, 0))
	if tokens, abort, renewed := s.renewIfExpiring(ctx, sess, func(ctx context.Context) (renewedTokens, error) {
		fresh, err := client.Refresh(ctx)
		return epicTokens(fresh, err)
	}); abort {
		return nil, db.StoreConnection{}, false
	} else if renewed {
		client = epic.NewClient(cfg, epicClientTokens(
			tokens.Access, tokens.Refresh, accountID, int(tokens.ExpiresIn.Seconds())))
	}
	return client, sess.Conn, true
}

func epicTokens(t epic.Tokens, err error) (renewedTokens, error) {
	if err != nil {
		return renewedTokens{}, err
	}
	return renewedTokens{
		Access:    t.AccessToken,
		Refresh:   t.RefreshToken,
		ExpiresIn: time.Duration(t.ExpiresIn) * time.Second,
	}, nil
}

func (s *Server) epicConfig() epic.Config {
	cfg := epic.DefaultConfig()
	cfg.Timeout = 2 * time.Minute
	return cfg
}

// saveProviderConnection stores a freshly exchanged token pair, sealed. A reconnect
// replaces the previous row for the same account rather than accumulating connections.
func (s *Server) saveProviderConnection(ctx context.Context, provider, label, accountID string, access, refresh string, expiresIn time.Duration) error {
	sealedAccess, err := s.secrets.Seal(access)
	if err != nil {
		return err
	}
	sealedRefresh := ""
	if refresh != "" {
		if sealedRefresh, err = s.secrets.Seal(refresh); err != nil {
			return err
		}
	}
	_, err = s.db.CreateStoreConnection(ctx, db.CreateStoreConnectionParams{
		ID:           pgtype.UUID{Bytes: uuid.New(), Valid: true},
		Provider:     provider,
		AccountLabel: pgtype.Text{String: label, Valid: label != ""},
		AccountID:    pgtype.Text{String: accountID, Valid: accountID != ""},
		AccessToken:  sealedAccess,
		RefreshToken: pgtype.Text{String: sealedRefresh, Valid: sealedRefresh != ""},
		ExpiresAt:    pgtype.Timestamptz{Time: time.Now().Add(expiresIn), Valid: expiresIn > 0},
		Status:       "active",
	})
	return err
}

func (s *Server) markStoreConnectionError(ctx context.Context, provider string) {
	conn, err := s.db.NewestActiveStoreConnection(ctx, provider)
	if err != nil {
		return
	}
	if err := s.db.SetStoreConnectionStatus(ctx, db.SetStoreConnectionStatusParams{
		ID: conn.ID, Status: "error",
	}); err != nil {
		slog.ErrorContext(ctx, "store connection status update", "err", err)
	}
}

func flashOf(err error) string {
	msg := err.Error()
	if i := strings.LastIndex(msg, ": "); i > 0 && i+2 < len(msg) {
		msg = msg[i+2:]
	}
	if len(msg) > 90 {
		msg = msg[:90]
	}
	return strings.ReplaceAll(msg, " ", "+")
}

func urlEscape(s string) string {
	return strings.NewReplacer("%", "%25", "&", "%26", "#", "%23").Replace(s)
}

func textOr(t pgtype.Text) string {
	if t.Valid {
		return t.String
	}
	return ""
}
