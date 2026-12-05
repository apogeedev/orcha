package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"orcha/internal/agentcfg"
	"orcha/internal/webapi"
)

type fakeUsageGetter struct {
	resp webapi.UsageResponse
	err  error
}

func (f fakeUsageGetter) Get(context.Context) (webapi.UsageResponse, error) { return f.resp, f.err }

func TestUsageSource(t *testing.T) {
	five := 91
	src := usageSource{
		claude: fakeUsageGetter{resp: webapi.UsageResponse{FiveHour: &five, SevenDay: 12}},
		codex:  fakeUsageGetter{resp: webapi.UsageResponse{SevenDay: 40}},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	for _, tc := range []struct {
		family agentcfg.Family
		pct    int
		ok     bool
	}{
		{agentcfg.FamilyClaude, 91, true},
		{agentcfg.FamilyCodex, 40, true}, // nil 5h window is ignored
		{agentcfg.FamilyOpencode, 0, false},
		{agentcfg.Family(99), 0, false},
	} {
		if pct, ok := src.Usage(context.Background(), tc.family); pct != tc.pct || ok != tc.ok {
			t.Errorf("Usage(%d) = (%d, %v), want (%d, %v)", tc.family, pct, ok, tc.pct, tc.ok)
		}
	}
	src.claude = fakeUsageGetter{err: errors.New("boom")}
	if pct, ok := src.Usage(context.Background(), agentcfg.FamilyClaude); pct != 0 || ok {
		t.Errorf("Usage on error = (%d, %v), want (0, false)", pct, ok)
	}
}
