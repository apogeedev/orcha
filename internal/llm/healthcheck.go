package llm

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

const (
	// HealthcheckProbeTimeout is the per-probe deadline for LLM reachability checks.
	HealthcheckProbeTimeout  = 5 * time.Second
	healthcheckSilencePeriod = 10 * time.Minute
)

// ProbeFn checks LLM endpoint reachability; returns nil if healthy.
type ProbeFn func(ctx context.Context) error

// NewURLProbe returns a ProbeFn that GETs <baseURL>/v1/models and expects 2xx.
func NewURLProbe(baseURL string) ProbeFn {
	url := strings.TrimRight(baseURL, "/") + "/v1/models"
	return func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("http %d", resp.StatusCode)
		}
		return nil
	}
}

// HealthChecker runs periodic LLM endpoint probes and logs state transitions.
type HealthChecker struct {
	probe    ProbeFn
	interval time.Duration
	logger   *slog.Logger
}

// NewHealthChecker returns a HealthChecker. interval=0 disables it.
func NewHealthChecker(probe ProbeFn, interval time.Duration, logger *slog.Logger) *HealthChecker {
	return &HealthChecker{
		probe:    probe,
		interval: interval,
		logger:   logger,
	}
}

// Run starts the health check loop and blocks until ctx is cancelled.
// If interval is <= 0, Run returns immediately without probing.
func (h *HealthChecker) Run(ctx context.Context) {
	if h.interval <= 0 {
		return
	}

	ticker := time.NewTicker(h.interval)
	defer ticker.Stop()

	var (
		wasDown    bool
		lastLogged time.Time
	)

	check := func() {
		probeCtx, cancel := context.WithTimeout(ctx, HealthcheckProbeTimeout)
		defer cancel()
		err := h.probe(probeCtx)
		down := err != nil

		switch {
		case down && !wasDown:
			// transition up→down (or initial down)
			h.logger.Error("daemon: llm endpoint unreachable", "error", err)
			lastLogged = time.Now()
			wasDown = true
		case down && wasDown:
			// sustained down: repeat at most once per silence period
			if time.Since(lastLogged) >= healthcheckSilencePeriod {
				h.logger.Error("daemon: llm endpoint unreachable", "error", err)
				lastLogged = time.Now()
			}
		case !down && wasDown:
			// recovery
			h.logger.Info("daemon: llm endpoint healthy")
			wasDown = false
		}
		// !down && !wasDown: healthy and was healthy — silent
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			check()
		}
	}
}
