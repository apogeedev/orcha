package llm

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func logLines(s string) []string {
	var lines []string
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// runUntilProbes runs hc.Run in a goroutine, waits until probe has been called
// at least n times, cancels the context, and returns the log output.
func runUntilProbes(t *testing.T, probe ProbeFn, n int) []string {
	t.Helper()
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))

	called := make(chan struct{}, 100)
	wrapped := func(ctx context.Context) error {
		err := probe(ctx)
		called <- struct{}{}
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	hc := NewHealthChecker(wrapped, time.Millisecond, logger)

	done := make(chan struct{})
	go func() {
		defer close(done)
		hc.Run(ctx)
	}()

	for i := 0; i < n; i++ {
		select {
		case <-called:
		case <-time.After(2 * time.Second):
			t.Fatalf("probe not called %d times within timeout (got %d)", n, i)
		}
	}
	cancel()
	<-done

	return logLines(buf.String())
}

func TestHealthCheckerRun(t *testing.T) {
	t.Parallel()

	errDown := errors.New("connection refused")

	t.Run("initial down logs immediately", func(t *testing.T) {
		t.Parallel()
		probe := func(_ context.Context) error { return errDown }
		lines := runUntilProbes(t, probe, 1)
		if len(lines) < 1 || !strings.Contains(lines[0], "unreachable") {
			t.Fatalf("want unreachable on first probe, got %v", lines)
		}
	})

	t.Run("sustained down does not spam within silence period", func(t *testing.T) {
		t.Parallel()
		probe := func(_ context.Context) error { return errDown }
		lines := runUntilProbes(t, probe, 5)
		// silence period is 10 min so only the first tick logs
		if len(lines) != 1 || !strings.Contains(lines[0], "unreachable") {
			t.Fatalf("want exactly 1 unreachable line for 5 sustained-down probes, got %v", lines)
		}
	})

	t.Run("recovery logs healthy", func(t *testing.T) {
		t.Parallel()
		call := 0
		probe := func(_ context.Context) error {
			call++
			if call <= 2 {
				return errDown
			}
			return nil
		}
		lines := runUntilProbes(t, probe, 3)
		var hasUnreachable, hasHealthy bool
		for _, l := range lines {
			if strings.Contains(l, "unreachable") {
				hasUnreachable = true
			}
			if strings.Contains(l, "healthy") {
				hasHealthy = true
			}
		}
		if !hasUnreachable || !hasHealthy {
			t.Fatalf("want unreachable + healthy lines, got %v", lines)
		}
	})

	t.Run("ctx cancellation stops the loop", func(t *testing.T) {
		t.Parallel()
		probed := make(chan struct{}, 1)
		probe := func(_ context.Context) error {
			select {
			case probed <- struct{}{}:
			default:
			}
			return nil
		}

		ctx, cancel := context.WithCancel(context.Background())
		hc := NewHealthChecker(probe, time.Millisecond, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))

		done := make(chan struct{})
		go func() {
			defer close(done)
			hc.Run(ctx)
		}()

		<-probed
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Run did not return after ctx cancellation")
		}
	})

	t.Run("disabled interval returns immediately without probing", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		probed := false
		hc := NewHealthChecker(func(_ context.Context) error {
			probed = true
			return errDown
		}, 0, slog.New(slog.NewTextHandler(&buf, nil)))
		hc.Run(context.Background())
		if probed || buf.Len() != 0 {
			t.Fatalf("expected no probe and no logs when interval=0")
		}
	})

	t.Run("negative interval returns immediately without probing", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		probed := false
		hc := NewHealthChecker(func(_ context.Context) error {
			probed = true
			return errDown
		}, -time.Second, slog.New(slog.NewTextHandler(&buf, nil)))
		hc.Run(context.Background())
		if probed || buf.Len() != 0 {
			t.Fatalf("expected no probe and no logs when interval<0")
		}
	})
}
