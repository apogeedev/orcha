// Package roles discovers the set of role agents available in a bdd project.
// Role tags are the name portion of their role/<name> rune keys.
package roles

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"orcha/internal/trackerstore"

	"github.com/apogeedev/bdd"
)

// DefaultCacheTTL is how long a successful discovery is cached.
const DefaultCacheTTL = 60 * time.Second

// Role describes a single role agent available in the target project.
type Role struct {
	Tag         string
	BdID        string
	Title       string
	Description string
}

type roleRecord struct {
	ID          string `json:"id"`
	Tag         string
	Title       string `json:"title"`
	IssueType   string `json:"issue_type"`
	Description string `json:"description"`
}

// Lister returns the raw set of role issues in the project.
type Lister func(ctx context.Context) ([]roleRecord, error)

// Option customizes a Discoverer.
type Option func(*Discoverer)

// Discoverer caches role lookups for a short window.
type Discoverer struct {
	ttl  time.Duration
	list Lister
	now  func() time.Time

	mu       sync.Mutex
	cached   []Role
	cachedAt time.Time
}

// NewDiscoverer builds a Discoverer. Callers must provide a store or lister.
// The projectDir argument is retained for compatibility with existing callers.
func NewDiscoverer(_ string, opts ...Option) *Discoverer {
	d := &Discoverer{
		ttl: DefaultCacheTTL,
		now: time.Now,
	}
	for _, opt := range opts {
		opt(d)
	}
	if d.list == nil {
		d.list = func(context.Context) ([]roleRecord, error) {
			return nil, fmt.Errorf("roles: discoverer requires a tracker store or lister")
		}
	}
	return d
}

// WithCacheTTL overrides the cache window. A non-positive value disables caching.
func WithCacheTTL(ttl time.Duration) Option {
	return func(d *Discoverer) { d.ttl = ttl }
}

// WithLister overrides how role issues are fetched (useful for tests).
func WithLister(list Lister) Option {
	return func(d *Discoverer) { d.list = list }
}

// WithClock overrides the time source (useful for tests).
func WithClock(now func() time.Time) Option {
	return func(d *Discoverer) { d.now = now }
}

// WithStore makes the Discoverer read role runes from the tracker store.
func WithStore(store *trackerstore.Store) Option {
	return WithLister(newStoreLister(store))
}

// WithStaticRoles returns an Option that makes the Discoverer return a fixed
// set of roles without shelling out to bd. Intended for use in tests.
func WithStaticRoles(rs []Role) Option {
	return WithLister(func(context.Context) ([]roleRecord, error) {
		records := make([]roleRecord, len(rs))
		for i, r := range rs {
			records[i] = roleRecord{
				ID:          r.BdID,
				Tag:         r.Tag,
				Title:       r.Title,
				IssueType:   "role",
				Description: r.Description,
			}
		}
		return records, nil
	})
}

// Discover returns the cached role set, refreshing if the cache has expired.
func (d *Discoverer) Discover(ctx context.Context) ([]Role, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.ttl > 0 && !d.cachedAt.IsZero() && d.now().Sub(d.cachedAt) < d.ttl {
		return append([]Role(nil), d.cached...), nil
	}

	records, err := d.list(ctx)
	if err != nil {
		return nil, err
	}

	roles := make([]Role, 0, len(records))
	for _, r := range records {
		if r.IssueType != "" && r.IssueType != "role" {
			continue
		}
		tag := r.Tag
		if tag == "" {
			tag = roleTagFromKey(r.ID)
		}
		if tag == "" {
			continue
		}
		roles = append(roles, Role{Tag: tag, BdID: r.ID, Title: r.Title, Description: r.Description})
	}

	d.cached = append([]Role(nil), roles...)
	d.cachedAt = d.now()

	return roles, nil
}

// Invalidate clears the cache so the next Discover call refreshes.
func (d *Discoverer) Invalidate() {
	d.mu.Lock()
	d.cached = nil
	d.cachedAt = time.Time{}
	d.mu.Unlock()
}

// ExtractTag parses "[role] <Name> — ..." into a canonical lowercase tag.
// Returns "" if the title does not match the expected shape.
func ExtractTag(title string) string {
	return extractTag(title)
}

// extractTag is the unexported implementation used within the package.
func extractTag(title string) string {
	t := strings.TrimSpace(title)
	const prefix = "[role]"
	if !strings.HasPrefix(strings.ToLower(t), prefix) {
		return ""
	}
	t = strings.TrimSpace(t[len(prefix):])

	// Stop at the first em-dash, en-dash, or hyphen separator surrounded by spaces.
	for _, sep := range []string{" — ", " – ", " - "} {
		if i := strings.Index(t, sep); i >= 0 {
			t = t[:i]
			break
		}
	}

	t = strings.TrimSpace(t)
	if t == "" {
		return ""
	}

	// Canonicalize: lowercase, collapse internal whitespace to single '-'.
	t = strings.ToLower(t)
	fields := strings.Fields(t)
	return strings.Join(fields, "-")
}

func roleTagFromKey(key string) string {
	const prefix = "role/"
	if !strings.HasPrefix(key, prefix) {
		return ""
	}
	tag := strings.TrimPrefix(key, prefix)
	if tag == "" || strings.Contains(tag, "/") {
		return ""
	}
	return tag
}

// newStoreLister lists runes of kind "role" from the tracker store and
// projects them into roleRecords. Rune keys supply role tags and bodies supply
// descriptions; titles are descriptive only.
func newStoreLister(store *trackerstore.Store) Lister {
	return func(ctx context.Context) ([]roleRecord, error) {
		summaries, err := store.ListRunes(ctx, bdd.RuneQuery{Kind: "role"})
		if err != nil {
			return nil, fmt.Errorf("roles: list role runes: %w", err)
		}
		records := make([]roleRecord, 0, len(summaries))
		for _, s := range summaries {
			rn, err := store.GetRune(ctx, s.Key)
			if err != nil {
				return nil, fmt.Errorf("roles: get rune %s: %w", s.Key, err)
			}
			records = append(records, roleRecord{
				ID:          rn.Key,
				Tag:         roleTagFromKey(rn.Key),
				Title:       rn.Title,
				IssueType:   "role",
				Description: rn.Body,
			})
		}
		return records, nil
	}
}
