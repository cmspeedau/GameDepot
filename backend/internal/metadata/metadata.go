// Package metadata enriches a catalog game from an external provider.
//
// Providers are optional and never authoritative: a lookup returns a starting point
// that an admin applies, and every field stays editable by hand afterwards. A
// provider that is down, rate limited or simply missing a title costs the operator
// nothing but the attempt, which is why the dashboard treats manual entry as the
// fallback rather than an error path.
//
// The first provider is Steam's public storefront API. It needs no key or account,
// which matters for a self-hosted instance, and it is addressed by app id so a wrong
// match is visible before anything is applied.
package metadata

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound means the provider does not know the id. It is distinct from a
// transport failure so the dashboard can say "no such app" rather than "lookup
// failed".
var ErrNotFound = errors.New("metadata: no result for that id")

// Game is one normalized provider result. Empty slices and zero times mean the
// provider had nothing, and the caller keeps whatever it already had.
type Game struct {
	Title       string
	Summary     string
	Description string
	Developers  []string
	Publishers  []string
	Genres      []string
	ReleasedAt  *time.Time
	CoverURL    string
	StoreURL    string
}

// Candidate is one search hit, enough to show a list and let a human pick.
type Candidate struct {
	ID    string
	Title string
}

// Provider is a metadata source. Search answers a name; Fetch resolves a candidate
// id into the fields a catalog entry needs.
type Provider interface {
	Name() string
	Search(ctx context.Context, query string) ([]Candidate, error)
	Fetch(ctx context.Context, id string) (Game, error)
}
