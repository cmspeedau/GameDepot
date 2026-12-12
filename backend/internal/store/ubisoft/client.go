// Package ubisoft is the Ubisoft Connect storefront adapter.
//
// client.go holds the HTTP side of the provider: session creation (with the
// device-check challenge and two-factor exchange), remember-me renewal, and the
// GraphQL ownership query that discovers entitled titles. Install acquisition
// lives on the demux socket (socket.go) and is wired up separately.
package ubisoft

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/google/uuid"

	"github.com/cmspeedau/gamedepot/internal/store"
)

const (
	// One app id for every HTTP call, including the GraphQL ownership gateway.
	//
	// The widely published Ubisoft Connect PC client id, 3ad0af50-b1e5-4e5f-8c69-b1b17d3a4e9a,
	// is what the desktop launcher sends, and ADR-0011 recorded it as a second constant with
	// its own role. It is not accepted here: on 2026-12-10 a live library fetch answered 401
	// with `Application "3ad0af50-…" is unauthorized` / UNAUTHORIZED_APPLICATION. The
	// predecessor's getUbisoftOwnedTitles sent UBISOFT_SESSION_APP_ID to the same gateway, and
	// the demux socket carries no app id at all (its protobuf authenticates as "uplay_pc"),
	// so nothing in this flow needs the launcher value. It is deliberately not kept as a
	// constant: an unused id that Ubisoft has just rejected invites reuse.
	ubiSessionAppID = "f68a4bb5-608a-4ff2-8123-be8ef797e0a6"
	ubiLoginUA      = "GameDepot/1.0 (Ubisoft Connect sessions API)"
	ubiSessionsURL  = "https://public-ubiservices.ubi.com/v3/profiles/sessions"
	ubiGraphQLURL   = "https://public-ubiservices.ubi.com/v1/profiles/me/uplay/graphql"
	ubiOwnedQuery   = "{ viewer { games { nodes { id spaceId name releaseDate } } } }"
)

// Config is the HTTP endpoint set for one Ubisoft client. Empty fields take the
// defaults.
type Config struct {
	SessionsURL string
	GraphQLURL  string
	HTTPClient  *http.Client
	Timeout     time.Duration
}

func DefaultConfig() Config {
	return Config{
		SessionsURL: ubiSessionsURL,
		GraphQLURL:  ubiGraphQLURL,
		Timeout:     20 * time.Second,
	}
}

// Tokens is one Ubisoft session's sealed credentials.
type Tokens struct {
	Ticket           string
	SessionID        string
	UserID           string
	Username         string
	NameOnPlatform   string
	RememberMeTicket string
}

// UbisoftSession is the raw shape Ubisoft returns from the sessions endpoint.
type UbisoftSession struct {
	Ticket           string `json:"ticket"`
	SessionID        string `json:"sessionId"`
	UserID           string `json:"userId"`
	Username         string `json:"username"`
	NameOnPlatform   string `json:"nameOnPlatform"`
	Expiration       string `json:"expiration"`
	ServerTime       string `json:"serverTime"`
	RememberMeTicket string `json:"rememberMeTicket"`
	Profiles         []struct {
		NameOnPlatform string `json:"nameOnPlatform"`
	} `json:"profiles"`
	PlatformType string `json:"platformType"`
}

// TwoFactorRequired is returned instead of a session when Ubisoft demands a code.
type TwoFactorRequired struct {
	TwoFactorTicket string
	Method          string
}

// LoginResult is either a session or a 2FA challenge.
type LoginResult struct {
	Session   *UbisoftSession
	TwoFactor *TwoFactorRequired
}

// UbisoftOwnedTitle is one entitled product.
type UbisoftOwnedTitle struct {
	ID          string `json:"id"`
	SpaceID     string `json:"spaceId"`
	Name        string `json:"name"`
	ReleaseDate string `json:"releaseDate"`
}

// Client is the store.Provider for Ubisoft. Acquisition is not wired yet; Library
// works against the GraphQL ownership endpoint.
type Client struct {
	cfg    Config
	tokens Tokens
	http   *http.Client
}

func NewClient(cfg Config, tokens Tokens) *Client {
	if cfg.SessionsURL == "" {
		cfg.SessionsURL = ubiSessionsURL
	}
	if cfg.GraphQLURL == "" {
		cfg.GraphQLURL = ubiGraphQLURL
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 20 * time.Second
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: cfg.Timeout}
	}
	return &Client{cfg: cfg, tokens: tokens, http: hc}
}

// Name satisfies store.Provider.
func (c *Client) Name() string { return "ubisoft" }

// AuthorizeURL is not used; Ubisoft auth is credential-based.
func AuthorizeURL() string { return "" }

// Tokens returns the client's stored session tokens.
func (c *Client) Tokens() Tokens { return c.tokens }

// CreateUbisoftSession authenticates with email+password, handling the device-check
// challenge and the 2FA exchange transparently where possible.
func CreateUbisoftSession(ctx context.Context, cfg Config, email, password string) (LoginResult, error) {
	if cfg.SessionsURL == "" {
		cfg.SessionsURL = ubiSessionsURL
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 20 * time.Second
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: cfg.Timeout}
	}
	basic := base64.StdEncoding.EncodeToString([]byte(email + ":" + password))
	headers := map[string]string{
		"Ubi-AppId":     ubiSessionAppID,
		"Content-Type":  "application/json",
		"User-Agent":    ubiLoginUA,
		"Authorization": "Basic " + basic,
	}
	attempt, err := ubiSessionPost(ctx, hc, cfg.SessionsURL, headers)
	if err != nil {
		return LoginResult{}, err
	}
	if attempt.challenge != "" && !isTwoFactorBody(attempt.body) {
		headers["Ubi-Challenge"] = attempt.challenge
		attempt, err = ubiSessionPost(ctx, hc, cfg.SessionsURL, headers)
		if err != nil {
			return LoginResult{}, err
		}
	}
	if isTwoFactorBody(attempt.body) {
		return LoginResult{TwoFactor: &TwoFactorRequired{
			TwoFactorTicket: attempt.body["twoFactorAuthenticationTicket"].(string),
			Method:          twoFactorMethod(attempt.body),
		}}, nil
	}
	sess, err := readUbisoftSession(attempt)
	if err != nil {
		return LoginResult{}, err
	}
	return LoginResult{Session: &sess}, nil
}

func twoFactorMethod(body map[string]any) string {
	if m, ok := body["twoFactorAuthenticationMethod"].(string); ok && m != "" {
		return m
	}
	return "unknown"
}

func isTwoFactorBody(body map[string]any) bool {
	_, ok := body["twoFactorAuthenticationTicket"].(string)
	return ok
}

type ubiAttempt struct {
	status    int
	body      map[string]any
	challenge string
}

func ubiSessionPost(ctx context.Context, hc *http.Client, url string, headers map[string]string) (ubiAttempt, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader([]byte(`{"rememberMe":true}`)))
	if err != nil {
		return ubiAttempt{}, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return ubiAttempt{}, fmt.Errorf("ubisoft: authentication service unreachable: %w", err)
	}
	defer resp.Body.Close()
	body := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return ubiAttempt{status: resp.StatusCode, body: body, challenge: resp.Header.Get("Ubi-Challenge")}, nil
}

func readUbisoftSession(attempt ubiAttempt) (UbisoftSession, error) {
	raw, _ := json.Marshal(attempt.body)
	var sess UbisoftSession
	if err := json.Unmarshal(raw, &sess); err != nil {
		return UbisoftSession{}, fmt.Errorf("ubisoft: session decode: %w", err)
	}
	if attempt.status != http.StatusOK || sess.Ticket == "" {
		msg, _ := attempt.body["message"].(string)
		if attempt.status == http.StatusUnauthorized {
			if msg == "" {
				msg = "Ubisoft rejected the email or password"
			}
			// Wrapped as ErrReauth so the caller can tell a rejected credential from a
			// transient outage. GOG and Epic already do this; without it a dead
			// remember-me ticket looked like a network failure and the connection was
			// never flagged, so the dashboard kept retrying a session that could not work.
			return UbisoftSession{}, fmt.Errorf("ubisoft: %s: %w", msg, store.ErrReauth)
		}
		botWall := attempt.status == http.StatusForbidden && attempt.body["message"] == nil && attempt.body["environment"] == nil
		suffix := ""
		if botWall {
			suffix = ": blocked by Ubisoft's bot protection"
		} else if msg != "" {
			suffix = ": " + msg
		}
		return UbisoftSession{}, fmt.Errorf("ubisoft: authentication failed (%d)%s", attempt.status, suffix)
	}
	if sess.UserID == "" {
		return UbisoftSession{}, errors.New("ubisoft: session returned without a user id")
	}
	return sess, nil
}

// CompleteUbisoftTwoFactor exchanges a 2FA ticket + code for a real session.
func CompleteUbisoftTwoFactor(ctx context.Context, cfg Config, code, ticket string) (UbisoftSession, error) {
	if code == "" || ticket == "" {
		return UbisoftSession{}, errors.New("ubisoft: a 2FA code and challenge ticket are required")
	}
	if cfg.SessionsURL == "" {
		cfg.SessionsURL = ubiSessionsURL
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 20 * time.Second
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: cfg.Timeout}
	}
	headers := map[string]string{
		"Ubi-AppId":     ubiSessionAppID,
		"Content-Type":  "application/json",
		"User-Agent":    ubiLoginUA,
		"Authorization": "ubi_2fa_v1 t=" + ticket,
		"Ubi-2FACode":   code,
	}
	attempt, err := ubiSessionPost(ctx, hc, cfg.SessionsURL, headers)
	if err != nil {
		return UbisoftSession{}, err
	}
	return readUbisoftSession(attempt)
}

// LoginUbisoftWithRememberTicket re-opens a session from a long-lived ticket.
func LoginUbisoftWithRememberTicket(ctx context.Context, cfg Config, rememberTicket string) (UbisoftSession, error) {
	if rememberTicket == "" {
		return UbisoftSession{}, errors.New("ubisoft: a remember-me ticket is required")
	}
	if cfg.SessionsURL == "" {
		cfg.SessionsURL = ubiSessionsURL
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 20 * time.Second
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: cfg.Timeout}
	}
	headers := map[string]string{
		"Ubi-AppId":     ubiSessionAppID,
		"Content-Type":  "application/json",
		"User-Agent":    ubiLoginUA,
		"Authorization": "rm_v1 t=" + rememberTicket,
	}
	attempt, err := ubiSessionPost(ctx, hc, cfg.SessionsURL, headers)
	if err != nil {
		return UbisoftSession{}, err
	}
	return readUbisoftSession(attempt)
}

// RefreshUbisoftSession renews a session by replaying its ticket.
func RefreshUbisoftSession(ctx context.Context, cfg Config, ticket string) (UbisoftSession, error) {
	if ticket == "" {
		return UbisoftSession{}, errors.New("ubisoft: a session ticket is required")
	}
	if cfg.SessionsURL == "" {
		cfg.SessionsURL = ubiSessionsURL
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 20 * time.Second
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: cfg.Timeout}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.SessionsURL, bytes.NewReader([]byte(`{"rememberMe":true}`)))
	if err != nil {
		return UbisoftSession{}, err
	}
	req.Header.Set("Ubi-AppId", ubiSessionAppID)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", ubiLoginUA)
	req.Header.Set("Authorization", "Ubi_v1 t="+ticket)
	resp, err := hc.Do(req)
	if err != nil {
		return UbisoftSession{}, fmt.Errorf("ubisoft: refresh unreachable: %w", err)
	}
	defer resp.Body.Close()
	// A ticket Ubisoft will not replay is a dead session, not an outage: say so, or the
	// caller treats it as transient and the connection is never flagged for re-auth.
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return UbisoftSession{}, fmt.Errorf("ubisoft: %w", store.ErrReauth)
	}
	if resp.StatusCode != http.StatusOK {
		return UbisoftSession{}, fmt.Errorf("ubisoft: refresh failed (%d)", resp.StatusCode)
	}
	var sess UbisoftSession
	if err := json.NewDecoder(resp.Body).Decode(&sess); err != nil {
		return UbisoftSession{}, fmt.Errorf("ubisoft: refresh decode: %w", err)
	}
	return sess, nil
}

// GetUbisoftOwnedTitles lists titles owned by the account via the GraphQL gateway.
func GetUbisoftOwnedTitles(ctx context.Context, cfg Config, ticket string) ([]UbisoftOwnedTitle, error) {
	if ticket == "" {
		return nil, errors.New("ubisoft: a session ticket is required")
	}
	if cfg.GraphQLURL == "" {
		cfg.GraphQLURL = ubiGraphQLURL
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 20 * time.Second
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: cfg.Timeout}
	}
	body, _ := json.Marshal(map[string]string{"query": ubiOwnedQuery})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.GraphQLURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Ubi-AppId", ubiSessionAppID)
	req.Header.Set("Ubi-RequestedPlatformType", "uplaypc")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Ubi_v1 t="+ticket)
	req.Header.Set("Ubi-SessionId", uuid.NewString())
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ubisoft: owned titles unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		// Excerpted rather than quoted whole: a 401 page can be large, and one line already
		// carries the reason Ubisoft gives.
		excerpt := errorExcerpt(b)
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			// A rejected ticket is a dead credential, not a transient failure. Without the
			// marker the caller cannot tell "renew from the remember-me ticket" from "back off",
			// and a working account reads as needing a password.
			return nil, fmt.Errorf("ubisoft: owned titles failed (%d): %s: %w",
				resp.StatusCode, excerpt, store.ErrReauth)
		}
		return nil, fmt.Errorf("ubisoft: owned titles failed (%d): %s", resp.StatusCode, excerpt)
	}
	var payload struct {
		Data struct {
			Viewer struct {
				Games struct {
					Nodes []UbisoftOwnedTitle `json:"nodes"`
				} `json:"games"`
			} `json:"viewer"`
		} `json:"data"`
		Errors []struct {
			Message    string `json:"message"`
			Extensions struct {
				Code string `json:"code"`
			} `json:"extensions"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("ubisoft: owned titles decode: %w", err)
	}
	if len(payload.Errors) > 0 {
		e := payload.Errors[0]
		msg := e.Message
		if msg == "" {
			msg = e.Extensions.Code
		}
		if msg == "" {
			msg = "unknown error"
		}
		return nil, fmt.Errorf("ubisoft: library query failed: %s", msg)
	}
	return payload.Data.Viewer.Games.Nodes, nil
}

// Library implements store.Provider against the GraphQL ownership endpoint.
func (c *Client) Library(ctx context.Context) ([]store.Game, error) {
	titles, err := GetUbisoftOwnedTitles(ctx, c.cfg, c.tokens.Ticket)
	if err != nil {
		return nil, err
	}
	out := make([]store.Game, 0, len(titles))
	for _, t := range titles {
		id := t.SpaceID
		if id == "" {
			id = t.ID
		}
		out = append(out, store.Game{ID: id, Title: t.Name})
	}
	return out, nil
}

// Acquire resolves one Ubisoft product, downloads and decodes its install manifest,
// and stages the install tree under the caller's staging directory.
func (c *Client) Acquire(ctx context.Context, productID string, opts store.AcquireOptions) (store.Result, error) {
	if opts.StagingDir == "" {
		return store.Result{}, store.Configf("a staging directory is required")
	}
	if opts.Language == "" {
		opts.Language = "en-US"
	}
	if opts.Platform == "" {
		opts.Platform = "windows"
	}

	acq, err := ConnectUbisoft(ctx, c.tokens.Ticket, false)
	if err != nil {
		return store.Result{}, err
	}
	// Tracked rather than deferred one-by-one: a stall recovery opens a second acquisition, and
	// the demux socket holds a TCP connection that must not leak per recovery.
	acquisitions := []*UbisoftAcquisitionClient{acq}
	defer func() {
		for _, a := range acquisitions {
			a.Destroy()
		}
	}()

	games, err := acq.ListOwnedGames(ctx)
	if err != nil {
		return store.Result{}, err
	}
	var game *UbisoftOwnedGame
	for i := range games {
		if games[i].SpaceID == productID || fmt.Sprintf("%d", games[i].ProductID) == productID {
			game = &games[i]
			break
		}
	}
	if game == nil {
		return store.Result{}, fmt.Errorf("ubisoft: product %s is not owned by this account", productID)
	}
	if game.LatestManifest == "" {
		return store.Result{}, fmt.Errorf("ubisoft: product %s publishes no install manifest", productID)
	}

	creds, err := acq.GetDownloadCredentials(ctx, game.ProductID)
	if err != nil {
		return store.Result{}, err
	}
	session, err := acq.OpenDownloads(ctx, game.ProductID, creds)
	if err != nil {
		return store.Result{}, err
	}

	// Fetch the install manifest. Two things the predecessor did that this port had not:
	// the path must be manifests/<hash>.manifest rather than the bare hash (the service
	// mints a URL for any string, so the wrong shape returns a valid-looking URL that the
	// CDN 404s), and the whole acquisition is gated on this one object, so a stall gets one
	// retry with a freshly minted URL rather than aborting before a byte is downloaded.
	manifestPath := ManifestCdnPath(game.LatestManifest)
	var manifestBytes []byte
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		manifestURLs, err := session.MintUrls(ctx, []string{manifestPath})
		if err != nil {
			lastErr = err
			continue
		}
		if len(manifestURLs) == 0 || len(manifestURLs[0]) == 0 {
			lastErr = fmt.Errorf("ubisoft: mint returned no URL for the install manifest")
			continue
		}
		manifestBytes, err = fetchUbisoftAny(ctx, c.http, manifestURLs[0])
		if err == nil {
			lastErr = nil
			break
		}
		lastErr = err
		slog.WarnContext(ctx, "ubisoft manifest fetch failed, re-minting once",
			"attempt", attempt+1, "err", err)
	}
	if lastErr != nil {
		return store.Result{}, lastErr
	}
	m, err := ParseManifest(manifestBytes)
	if err != nil {
		return store.Result{}, err
	}
	plan, err := BuildPlan(m, opts.Language)
	if err != nil {
		return store.Result{}, err
	}
	if len(plan.Files) == 0 {
		return store.Result{}, fmt.Errorf("ubisoft: build %s lists no files to install", game.LatestManifest)
	}

	versionName := strings.ToLower(game.LatestManifest)
	versionDir := filepath.Join(opts.StagingDir, versionName)
	if err := os.MkdirAll(versionDir, 0o755); err != nil {
		return store.Result{}, fmt.Errorf("ubisoft: staging: %w", err)
	}

	// Mint every slice URL before transferring anything. The demux socket is one serialised
	// channel, and asking it for one path at a time cost 1854 round trips on a 3.4 GB title —
	// most of a 42-minute run — until it stopped answering at request 1810 and the whole
	// acquisition was lost with the tree already written. At a hundred paths per request the same
	// title needs 18, and a stall is now a re-mintable batch rather than the end of the run.
	unique := plan.UniqueSlices()
	uniquePaths := make([]string, 0, len(unique))
	for _, s := range unique {
		uniquePaths = append(uniquePaths, s.CDNPath)
	}
	sliceURLs, err := mintSliceUrls(ctx,
		func(ctx context.Context, paths []string) ([][]string, error) {
			return session.MintUrlBatch(ctx, paths)
		},
		uniquePaths, ubisoftMintBatch,
		func(ctx context.Context) (batchMinter, error) {
			// A full reset, not just a new download connection: the stall may be the socket
			// itself, and re-opening a service channel over a dead channel recovers nothing.
			fresh, cerr := ConnectUbisoft(ctx, c.tokens.Ticket, false)
			if cerr != nil {
				return nil, fmt.Errorf("ubisoft: reconnect after stall: %w", cerr)
			}
			freshCreds, cerr := fresh.GetDownloadCredentials(ctx, game.ProductID)
			if cerr == nil {
				var reopened *UbisoftDownloadSession
				reopened, cerr = fresh.OpenDownloads(ctx, game.ProductID, freshCreds)
				if cerr == nil {
					acquisitions = append(acquisitions, fresh)
					session = reopened
					return reopened.MintUrlBatch, nil
				}
			}
			fresh.Destroy()
			return nil, fmt.Errorf("ubisoft: re-establish download service after stall: %w", cerr)
		})
	if err != nil {
		return store.Result{}, err
	}

	// Stream the build: each slice is decompressed straight into its file at its declared
	// offset and hashed on the way past, so peak memory is one slice rather than one title.
	// The previous shape held every decompressed slice in a map for the whole run and
	// allocated each file whole before writing it once at the end — measured 2026-12-12 on a
	// live Far Cry 3 ingest at 4.5 GiB RSS with 4.0 GiB of the host swapped, the same cliff
	// Epic's assembly hit before it was streamed.
	//
	// Without the cache a slice shared between files is fetched again instead of held, so the
	// duplication is logged up front the way Epic's is: if Ubisoft turns out to share slices
	// heavily the answer is a bounded memo, not an unbounded one.
	var sliceRequests int
	for _, pf := range plan.Files {
		sliceRequests += len(pf.Slices)
	}
	slog.InfoContext(ctx, "ubisoft build ready to stage",
		"product", productID,
		"manifest", game.LatestManifest,
		"files", len(plan.Files),
		"bytes", plan.TotalBytes,
		"slice_requests", sliceRequests,
		"slice_unique", len(plan.UniqueSlices()))

	var total int64
	written := 0
	var done int64
	declared := int64(plan.TotalBytes)
	report := func(n int64) {
		done += n
		if opts.OnProgress == nil || declared <= 0 {
			return
		}
		if done > declared {
			done = declared
		}
		opts.OnProgress(done, declared)
	}
	fetch := func(ctx context.Context, sl PlanSlice, f *os.File) (int64, error) {
		return c.streamSlice(ctx, session, sl, f, sliceURLs[sl.CDNPath])
	}

	for _, pf := range plan.Files {
		// Progress moves per slice, not per file: a title's largest .dat runs to hundreds of
		// megabytes and a bar that only ticks when one lands is indistinguishable from a hang.
		if err := writeUbisoftFile(ctx, versionDir, pf, fetch, report); err != nil {
			return store.Result{}, err
		}
		if opts.OnFile != nil {
			opts.OnFile(pf.Path, int64(pf.Size))
		}
		total += int64(pf.Size)
		written++
	}

	launches := make([]store.Launch, 0, len(game.Launches))
	for _, l := range game.Launches {
		launches = append(launches, store.Launch{Name: l.Name, Exe: l.Executable, Args: l.Arguments})
	}

	return store.Result{
		Dir:         versionDir,
		Files:       written,
		TotalSize:   total,
		BuildID:     game.LatestManifest,
		VersionName: versionName,
		Launches:    launches,
	}, nil
}

// ubiURLRef describes a download URL without its credential.
//
// Ubisoft signs every slice and manifest URL with a `_tkn_` query carrying an expiry, an ACL
// and an HMAC — a bearer grant for that object. An error that interpolates the whole URL
// writes that grant into the container log and onto the task page, where anyone with read
// access can fetch the file. Scheme, host and path still say which CDN and which object
// failed, which is all the diagnosis needs.
func ubiURLRef(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "(unreadable URL)"
	}
	return u.Scheme + "://" + u.Host + u.Path
}

// errorExcerpt is the first line of an upstream error body, shortened. Ubisoft's CDNs answer
// a plain page; enough to tell "not found" from "forbidden" is all that is useful, and a
// whole document in an error string buries the cause.
func errorExcerpt(body []byte) string {
	s := strings.Join(strings.Fields(string(body)), " ")
	if len(s) > 120 {
		return s[:120] + "…"
	}
	return s
}

func fetchUbisoftBytes(ctx context.Context, hc *http.Client, url string) ([]byte, error) {
	if hc == nil {
		hc = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, fmt.Errorf("ubisoft: fetch %s: %d %s", ubiURLRef(url), resp.StatusCode, errorExcerpt(b))
	}
	return io.ReadAll(io.LimitReader(resp.Body, 512<<20))
}

// fetchUbisoftAny tries each URL Ubisoft offered for one object until one serves it.
//
// The mint response carries mirrors precisely so a client can move on when a host is dead;
// taking only the first turns one bad edge server into a failed ingest. The attempt number
// is logged rather than the URL, because the URL's query is the credential.
func fetchUbisoftAny(ctx context.Context, hc *http.Client, urls []string) ([]byte, error) {
	if len(urls) == 0 {
		return nil, errors.New("ubisoft: no download URL offered")
	}
	var lastErr error
	for i, u := range urls {
		body, err := fetchUbisoftBytes(ctx, hc, u)
		if err == nil {
			if i > 0 {
				slog.InfoContext(ctx, "ubisoft object served by a later mirror",
					"attempt", i+1, "offered", len(urls))
			}
			return body, nil
		}
		lastErr = err
		slog.WarnContext(ctx, "ubisoft mirror failed, trying the next offered",
			"attempt", i+1, "offered", len(urls), "err", err)
	}
	return nil, lastErr
}

// sliceFetcher places one slice's decompressed bytes into f at the slice's offset and reports
// how many it wrote. It is a seam: the assembly below can be tested without a live download
// session, which is the only way its memory behaviour is testable at all.
type sliceFetcher func(ctx context.Context, sl PlanSlice, f *os.File) (int64, error)

// writeUbisoftFile assembles one manifest file by streaming its slices into a temp file at
// their declared offsets, then renames it into place.
//
// The file is pre-sized to the manifest's length so slices may land in any order — a patched
// build delivers them out of order deliberately — and nothing is renamed until every slice has
// been placed, so a failed file leaves no partial entry in the tree.
func writeUbisoftFile(ctx context.Context, versionDir string, pf PlanFile, fetch sliceFetcher, report func(int64)) error {
	target := filepath.Join(versionDir, filepath.FromSlash(pf.Path))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".ubi-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	placed := false
	defer func() {
		if !placed {
			tmp.Close()
			os.Remove(tmpName)
		}
	}()
	if err := tmp.Truncate(int64(pf.Size)); err != nil {
		return err
	}
	for _, sl := range pf.Slices {
		if sl.Offset+sl.Size > pf.Size {
			return fmt.Errorf("ubisoft: %s: slice at %d for %d bytes exceeds the declared file size %d",
				pf.Path, sl.Offset, sl.Size, pf.Size)
		}
		n, err := fetch(ctx, sl, tmp)
		if err != nil {
			return fmt.Errorf("ubisoft: %s: %w", pf.Path, err)
		}
		if n > int64(sl.Size) {
			return fmt.Errorf("ubisoft: %s: slice delivered %d bytes for %d declared", pf.Path, n, sl.Size)
		}
		if report != nil {
			report(n)
		}
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		return err
	}
	placed = true
	return nil
}

// streamSlice places one slice into f, trying the URL minted for it in the batch pass first and
// only then walking the candidate directories, which re-mints per path.
//
// The order is the point: the batch pass keeps the socket out of the transfer, so a slice that
// 404s costs one CDN request before the fallback, not a round trip per attempt.
func (c *Client) streamSlice(ctx context.Context, session *UbisoftDownloadSession, sl PlanSlice, f *os.File, pre []string) (int64, error) {
	var lastErr error
	for _, u := range pre {
		n, err := streamUbisoftSlice(ctx, c.http, u, sl.CDNPath, f, int64(sl.Offset), sl.VerifySha1)
		if err == nil {
			return n, nil
		}
		lastErr = err
	}
	if len(pre) > 0 {
		slog.WarnContext(ctx, "ubisoft pre-minted url did not serve the slice, walking candidates",
			"slice", sl.CDNPath, "err", lastErr)
		lastErr = nil
	}
	paths, err := SliceCdnPathCandidates(sl.CDNPath)
	if err != nil {
		return 0, err
	}
	for _, p := range paths {
		urls, err := session.MintUrls(ctx, []string{p})
		if err != nil {
			lastErr = err
			continue
		}
		if len(urls) == 0 {
			lastErr = fmt.Errorf("ubisoft: mint returned no URL for %s", p)
			continue
		}
		for _, u := range urls[0] {
			n, err := streamUbisoftSlice(ctx, c.http, u, sl.CDNPath, f, int64(sl.Offset), sl.VerifySha1)
			if err == nil {
				return n, nil
			}
			lastErr = err
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("ubisoft: slice %s: no candidate succeeded", sl.CDNPath)
	}
	return 0, lastErr
}

// streamUbisoftSlice copies one object into f at offset, decompressing and hashing on the way,
// and returns the bytes placed.
//
// The body is never held: it exists only inside io.Copy's buffer, which is what keeps a
// 300 MB slice from costing 300 MB of RAM. The hash is taken over the decompressed bytes, as
// the manifest's slice hash describes the file content, not the transport framing.
func streamUbisoftSlice(ctx context.Context, hc *http.Client, raw, label string, f *os.File, offset int64, wantSha1 string) (int64, error) {
	var sink *sliceSink
	err := getUbisoftBody(ctx, hc, raw, func(body io.Reader) error {
		sink = &sliceSink{f: f, off: offset, h: sha1.New()}
		return copyUbisoftStream(body, sink)
	})
	// A 0x78 header that is not a zlib stream is the predecessor's raw-deflate case, and it is
	// reachable: 0x78 decodes as a stored deflate block whose second byte fails zlib's
	// check-bits rule, so the framing cannot be settled without reading the body. It
	// re-requests rather than buffering the slice to guess, because buffering is the bug.
	if errors.Is(err, errUbisoftRawDeflate) {
		err = getUbisoftBody(ctx, hc, raw, func(body io.Reader) error {
			sink = &sliceSink{f: f, off: offset, h: sha1.New()}
			fr := flate.NewReader(body)
			defer fr.Close()
			_, e := io.Copy(sink, fr)
			return e
		})
	}
	if err != nil {
		return 0, err
	}
	got := strings.ToUpper(hex.EncodeToString(sink.h.Sum(nil)))
	if got != strings.ToUpper(wantSha1) {
		return 0, fmt.Errorf("ubisoft: slice %s content hash mismatch", label)
	}
	return sink.n, nil
}

// sliceSink writes a slice into the file being assembled at a running cursor, hashing the
// bytes as they pass. Nothing is retained between calls.
type sliceSink struct {
	f   *os.File
	off int64
	h   hash.Hash
	n   int64
}

func (s *sliceSink) Write(p []byte) (int, error) {
	n, err := s.f.WriteAt(p, s.off)
	if n > 0 {
		s.h.Write(p[:n])
		s.off += int64(n)
		s.n += int64(n)
	}
	return n, err
}

func getUbisoftBody(ctx context.Context, hc *http.Client, raw string, fn func(io.Reader) error) error {
	if hc == nil {
		hc = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return fmt.Errorf("ubisoft: fetch %s: %d %s", ubiURLRef(raw), resp.StatusCode, errorExcerpt(b))
	}
	return fn(resp.Body)
}

// errUbisoftRawDeflate marks a body whose 0x78 header did not decode as zlib, so the caller
// can retry it as raw deflate instead of holding the whole slice to decide.
var errUbisoftRawDeflate = errors.New("ubisoft: zlib framing failed")

// copyUbisoftStream sniffs the transport framing from a peekable prefix and streams the
// decoded bytes into w.
//
// It reads the same magics the buffered decoder did — zstd (either spelling), gzip, zlib,
// then stored — but never needs the object in memory, which is the whole point of this path.
func copyUbisoftStream(body io.Reader, w io.Writer) error {
	br := bufio.NewReader(body)
	head, err := br.Peek(4)
	if err != nil && err != io.EOF && len(head) == 0 {
		return err
	}
	switch {
	case len(head) >= 4 && head[0] == 0x28 && head[1] == 0xb5 && head[2] == 0x2f && head[3] == 0xfd:
		dec, err := zstd.NewReader(br)
		if err != nil {
			return err
		}
		defer dec.Close()
		_, err = io.Copy(w, dec)
		return err
	case len(head) >= 2 && head[0] == 0x1f && head[1] == 0x8b:
		gr, err := gzip.NewReader(br)
		if err != nil {
			return err
		}
		defer gr.Close()
		_, err = io.Copy(w, gr)
		return err
	case len(head) >= 1 && head[0] == 0x78:
		zr, err := zlib.NewReader(br)
		if err != nil {
			return errUbisoftRawDeflate
		}
		defer zr.Close()
		if _, err := io.Copy(w, zr); err != nil {
			return fmt.Errorf("%w: %v", errUbisoftRawDeflate, err)
		}
		return nil
	}
	_, err = io.Copy(w, br)
	return err
}

// LatestBuild reports the newest install manifest SHA for a product, by running the
// ownership half of the acquisition flow.
func (c *Client) LatestBuild(ctx context.Context, productID, platform string) (store.BuildInfo, error) {
	acq, err := ConnectUbisoft(ctx, c.tokens.Ticket, false)
	if err != nil {
		return store.BuildInfo{}, err
	}
	defer acq.Destroy()
	games, err := acq.ListOwnedGames(ctx)
	if err != nil {
		return store.BuildInfo{}, err
	}
	for _, g := range games {
		if g.SpaceID == productID || fmt.Sprintf("%d", g.ProductID) == productID {
			return store.BuildInfo{ID: g.LatestManifest, VersionName: g.LatestManifest}, nil
		}
	}
	return store.BuildInfo{}, fmt.Errorf("ubisoft: product %s not owned", productID)
}
