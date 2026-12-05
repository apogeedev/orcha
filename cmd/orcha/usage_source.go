package main

import (
	"context"
	"log/slog"

	"orcha/internal/agentcfg"
	"orcha/internal/webapi"
)

type usageGetter interface {
	Get(ctx context.Context) (webapi.UsageResponse, error)
}

// usageSource adapts the webapi usage fetchers to dispatch.UsageSource.
type usageSource struct {
	claude usageGetter
	codex  usageGetter
	logger *slog.Logger
}

// Usage returns the higher of the family's 5-hour and 7-day percentages.
func (s usageSource) Usage(ctx context.Context, family agentcfg.Family) (int, bool) {
	var getter usageGetter
	switch family {
	case agentcfg.FamilyClaude:
		getter = s.claude
	case agentcfg.FamilyCodex:
		getter = s.codex
	}
	if getter == nil {
		return 0, false
	}
	resp, err := getter.Get(ctx)
	if err != nil {
		s.logger.Warn("usage.fetch_failed", slog.Int("family", int(family)), slog.Any("err", err))
		return 0, false
	}
	pct := resp.SevenDay
	if resp.FiveHour != nil {
		pct = max(pct, *resp.FiveHour)
	}
	return pct, true
}
