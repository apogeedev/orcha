package roles

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestExtractTag(t *testing.T) {
	tests := []struct {
		name  string
		title string
		want  string
	}{
		{"programmer em-dash", "[role] Programmer — orcha — Go implementation", "programmer"},
		{"qa em-dash", "[role] QA — orcha — verification and smoke tests", "qa"},
		{"it em-dash", "[role] IT — orcha — local infra and services", "it"},
		{"hyphenated name", "[role] Game-Director — studio — kickoff", "game-director"},
		{"two-word name collapsed", "[role] Game Designer — studio — whatever", "game-designer"},
		{"ascii hyphen separator", "[role] Artist - studio - pipeline", "artist"},
		{"en-dash separator", "[role] Advisor – studio – help", "advisor"},
		{"case-insensitive prefix", "[ROLE] Programmer — orcha — Go", "programmer"},
		{"leading whitespace", "  [role] Programmer — orcha", "programmer"},
		{"no prefix", "Programmer — orcha — Go", ""},
		{"empty", "", ""},
		{"prefix only", "[role]", ""},
		{"prefix with whitespace only", "[role]   ", ""},
		{"wrong prefix", "[programmer] foo — bar", ""},
		{"no separator returns whole name", "[role] Programmer", "programmer"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractTag(tc.title); got != tc.want {
				t.Fatalf("extractTag(%q) = %q, want %q", tc.title, got, tc.want)
			}
		})
	}
}

func TestDiscoverFiltersAndMapsRoles(t *testing.T) {
	records := []roleRecord{
		{ID: "role/programmer", Title: "Programmer", IssueType: "role", Description: "Writes Go code."},
		{ID: "role/qa", Title: "Quality assurance", IssueType: "role"},
		{ID: "task", Title: "[role] Task Pretender — should be ignored", IssueType: "task"},
		{ID: "invalid-key", Title: "not a role issue", IssueType: "role"},
		{ID: "role/game-director", Title: "Game Director", IssueType: "role"},
	}

	d := NewDiscoverer("", WithLister(func(context.Context) ([]roleRecord, error) {
		return records, nil
	}))

	got, err := d.Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	want := []Role{
		{Tag: "programmer", BdID: "role/programmer", Title: records[0].Title, Description: "Writes Go code."},
		{Tag: "qa", BdID: "role/qa", Title: records[1].Title},
		{Tag: "game-director", BdID: "role/game-director", Title: records[4].Title},
	}

	if len(got) != len(want) {
		t.Fatalf("got %d roles, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("role[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestDiscoverCachesWithinTTL(t *testing.T) {
	var calls atomic.Int32
	lister := func(context.Context) ([]roleRecord, error) {
		calls.Add(1)
		return []roleRecord{{ID: "role/programmer", Title: "Programmer"}}, nil
	}

	now := time.Unix(1_000_000, 0)
	clock := func() time.Time { return now }

	d := NewDiscoverer("",
		WithLister(lister),
		WithClock(clock),
		WithCacheTTL(60*time.Second),
	)

	for i := 0; i < 3; i++ {
		if _, err := d.Discover(context.Background()); err != nil {
			t.Fatalf("Discover #%d: %v", i, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 lister call during cache window, got %d", calls.Load())
	}

	now = now.Add(61 * time.Second)
	if _, err := d.Discover(context.Background()); err != nil {
		t.Fatalf("Discover after TTL: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected refresh after TTL, got calls=%d", calls.Load())
	}

	d.Invalidate()
	if _, err := d.Discover(context.Background()); err != nil {
		t.Fatalf("Discover after Invalidate: %v", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("expected refresh after Invalidate, got calls=%d", calls.Load())
	}
}

func TestDiscoverListerError(t *testing.T) {
	sentinel := errors.New("bd exploded")
	d := NewDiscoverer("", WithLister(func(context.Context) ([]roleRecord, error) {
		return nil, sentinel
	}))

	if _, err := d.Discover(context.Background()); !errors.Is(err, sentinel) {
		t.Fatalf("Discover err = %v, want %v", err, sentinel)
	}
}

func TestDiscoverDoesNotCacheErrors(t *testing.T) {
	var calls atomic.Int32
	lister := func(context.Context) ([]roleRecord, error) {
		calls.Add(1)
		if calls.Load() == 1 {
			return nil, errors.New("transient")
		}
		return []roleRecord{{ID: "role/programmer", Title: "Programmer"}}, nil
	}

	d := NewDiscoverer("", WithLister(lister), WithCacheTTL(time.Hour))
	if _, err := d.Discover(context.Background()); err == nil {
		t.Fatal("expected first call to error")
	}
	got, err := d.Discover(context.Background())
	if err != nil {
		t.Fatalf("second Discover: %v", err)
	}
	if len(got) != 1 || got[0].Tag != "programmer" {
		t.Fatalf("unexpected roles after retry: %+v", got)
	}
}

func TestDiscoverConcurrentMissPerformsSingleFetch(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	lister := func(context.Context) ([]roleRecord, error) {
		if calls.Add(1) == 2 {
			started <- struct{}{}
			<-release
		}
		return []roleRecord{{ID: "role/programmer", Title: "Programmer"}}, nil
	}

	now := time.Unix(1_000_000, 0)
	clock := func() time.Time { return now }
	d := NewDiscoverer("",
		WithLister(lister),
		WithClock(clock),
		WithCacheTTL(time.Hour),
	)

	if _, err := d.Discover(context.Background()); err != nil {
		t.Fatalf("prime Discover: %v", err)
	}

	now = now.Add(2 * time.Hour)

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	results := make(chan []Role, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			roles, err := d.Discover(context.Background())
			errs <- err
			results <- roles
		}()
	}

	<-started
	select {
	case <-started:
		t.Fatal("saw second lister call during concurrent cache miss")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	wg.Wait()
	close(errs)
	close(results)

	if calls.Load() != 2 {
		t.Fatalf("expected exactly one refresh call after cache expiry, got %d total calls", calls.Load())
	}
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Discover error: %v", err)
		}
	}
	for roles := range results {
		if len(roles) != 1 || roles[0].Tag != "programmer" {
			t.Fatalf("unexpected concurrent Discover result: %+v", roles)
		}
	}
}
