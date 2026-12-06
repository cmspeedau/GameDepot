package metadata

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	steamSearchURL  = "https://store.steampowered.com/api/storesearch/"
	steamDetailsURL = "https://store.steampowered.com/api/appdetails"
	steamStoreURL   = "https://store.steampowered.com/app/"

	steamMaxSearchBytes  = 1 << 20
	steamMaxDetailsBytes = 8 << 20
	steamMaxResults      = 10
)

// steamAppIDPattern is checked before an id reaches a query, so an id copied into a
// form cannot smuggle parameters. Steam app ids are decimal.
var steamAppIDPattern = regexp.MustCompile(`^[0-9]{1,20}$`)

// Steam is the public storefront metadata provider. It needs no API key, which is
// why it is the default for a self-hosted instance.
type Steam struct {
	searchURL  string
	detailsURL string
	client     *http.Client
}

// NewSteam builds a provider with a per-request timeout. A non-positive timeout is
// replaced with five seconds so a misconfiguration cannot hang a request forever.
func NewSteam(timeout time.Duration) *Steam {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &Steam{
		searchURL:  steamSearchURL,
		detailsURL: steamDetailsURL,
		client:     &http.Client{Timeout: timeout},
	}
}

func (s *Steam) Name() string { return "steam" }

// Search asks the storefront for apps matching a name. Bundles and other result
// kinds are dropped: only an app can be installed, so only an app is offered.
func (s *Steam) Search(ctx context.Context, query string) ([]Candidate, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	u := s.searchURL + "?l=english&cc=US&term=" + url.QueryEscape(q)
	body, err := s.get(ctx, u, steamMaxSearchBytes)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Items []struct {
			Type string          `json:"type"`
			Name string          `json:"name"`
			ID   json.RawMessage `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("metadata: steam search: %w", err)
	}
	out := make([]Candidate, 0, len(payload.Items))
	for _, item := range payload.Items {
		if item.Type != "app" {
			continue
		}
		id := steamID(item.ID)
		title := strings.TrimSpace(item.Name)
		if id == "" || title == "" {
			continue
		}
		out = append(out, Candidate{ID: id, Title: title})
		if len(out) == steamMaxResults {
			break
		}
	}
	return out, nil
}

// steamID accepts the id as a number or a string: the storefront has used both, and
// the shape check is what matters.
func steamID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return strconv.FormatInt(n, 10)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	return ""
}

// Fetch resolves one app into catalog fields. The storefront wraps the payload keyed
// by app id, and reports a missing or delisted app as success=false.
func (s *Steam) Fetch(ctx context.Context, id string) (Game, error) {
	appID := strings.TrimSpace(id)
	if !steamAppIDPattern.MatchString(appID) {
		return Game{}, fmt.Errorf("metadata: %q is not a Steam app id", id)
	}
	u := s.detailsURL + "?l=english&cc=US&appids=" + appID
	body, err := s.get(ctx, u, steamMaxDetailsBytes)
	if err != nil {
		return Game{}, err
	}
	var payload map[string]struct {
		Success bool `json:"success"`
		Data    struct {
			Name         string `json:"name"`
			ShortDesc    string `json:"short_description"`
			DetailedDesc string `json:"detailed_description"`
			Developers   []string
			Publishers   []string
			Genres       []struct{ Description string }
			ReleaseDate  struct {
				Date string `json:"date"`
			} `json:"release_date"`
			HeaderImage string `json:"header_image"`
			Type        string `json:"type"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return Game{}, fmt.Errorf("metadata: steam details: %w", err)
	}
	entry, ok := payload[appID]
	if !ok || !entry.Success {
		return Game{}, ErrNotFound
	}
	d := entry.Data
	if strings.TrimSpace(d.Name) == "" {
		return Game{}, ErrNotFound
	}
	out := Game{
		Title:       strings.TrimSpace(d.Name),
		Summary:     plainText(d.ShortDesc),
		Description: plainText(d.DetailedDesc),
		Developers:  cleanNames(d.Developers),
		Publishers:  cleanNames(d.Publishers),
		StoreURL:    steamStoreURL + appID + "/",
	}
	for _, g := range d.Genres {
		if name := strings.TrimSpace(g.Description); name != "" {
			out.Genres = append(out.Genres, name)
		}
	}
	out.ReleasedAt = steamReleaseDate(d.ReleaseDate.Date)
	if strings.HasPrefix(d.HeaderImage, "https://") {
		out.CoverURL = d.HeaderImage
	}
	return out, nil
}

// get performs one bounded request and returns the body. The size limit is enforced
// while reading so a surprising response cannot fill memory.
func (s *Steam) get(ctx context.Context, rawURL string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("metadata: steam request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("metadata: steam answered %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("metadata: steam read: %w", err)
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("metadata: steam response exceeds %d bytes", limit)
	}
	return body, nil
}

func cleanNames(in []string) []string {
	out := make([]string, 0, len(in))
	for _, name := range in {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

var (
	scriptTag = regexp.MustCompile(`(?is)<script.*?</script>`)
	styleTag  = regexp.MustCompile(`(?is)<style.*?</style>`)
	brTag     = regexp.MustCompile(`(?i)<br\s*/?>`)
	blockEnd  = regexp.MustCompile(`(?i)</(p|div|li|h[1-6]|tr)\s*>`)
	anyTag    = regexp.MustCompile(`(?s)<[^>]*>`)
	blankRuns = regexp.MustCompile(`\n{3,}`)
	spaces    = regexp.MustCompile(`[ \t]+`)
)

// plainText turns the storefront's HTML into readable text. The rendered dashboard
// escapes it anyway; stripping keeps tags out of the description instead of showing
// them literally.
func plainText(in string) string {
	s := scriptTag.ReplaceAllString(in, "")
	s = styleTag.ReplaceAllString(s, "")
	s = brTag.ReplaceAllString(s, "\n")
	s = blockEnd.ReplaceAllString(s, "\n")
	s = anyTag.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = strings.ReplaceAll(s, "\u00a0", " ")
	s = spaces.ReplaceAllString(s, " ")
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(line)
	}
	s = strings.Join(lines, "\n")
	s = blankRuns.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

var steamDateLayouts = []string{"2 Jan, 2006", "Jan 2, 2006", "2 January 2006", "January 2, 2006", "2 Jan 2006", "2006"}

// steamReleaseDate parses the display date the storefront returns. "Coming soon"
// and other prose yield nil, which leaves whatever the catalog already has.
func steamReleaseDate(raw string) *time.Time {
	value := strings.TrimSpace(raw)
	for _, layout := range steamDateLayouts {
		if t, err := time.Parse(layout, value); err == nil {
			return &t
		}
	}
	return nil
}
