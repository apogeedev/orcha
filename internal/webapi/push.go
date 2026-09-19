package webapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os/exec"
	"strings"
	"time"
)

const pushTimeout = 60 * time.Second

// GitRunner runs git push in a directory and returns the combined output and
// any error. Injected for testing.
type GitRunner func(ctx context.Context, dir string) ([]byte, error)

// DefaultGitRunner shells out to plain `git push` in dir.
func DefaultGitRunner(ctx context.Context, dir string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", "push")
	cmd.Dir = dir
	return cmd.CombinedOutput()
}

// PushHandler returns an http.Handler for POST /api/push.
//
// It runs git push in projectDir and returns {"ok":true} on success or
// {"error":"<combined output>"} on failure.
func PushHandler(runner GitRunner, projectDir string, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(noopWriter{}, nil))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), pushTimeout)
		defer cancel()

		out, err := runner(ctx, projectDir)
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg == "" {
				msg = err.Error()
			}
			logger.Warn("api.push.error", "err", err, "output", msg)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusInternalServerError)
			b, _ := json.Marshal(struct {
				Error string `json:"error"`
			}{Error: msg})
			_, _ = w.Write(b)
			return
		}

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
}
