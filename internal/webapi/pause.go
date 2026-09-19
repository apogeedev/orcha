package webapi

import (
	"encoding/json"
	"log/slog"
	"net/http"
)

// PauseStateAccessor is implemented by the daemon's Dispatcher to expose
// graceful-pause controls to the HTTP layer.
type PauseStateAccessor interface {
	Pause()
	Resume()
	IsPaused() bool
	ActiveCount() int
}

// pauseResponse is the body returned by GET and POST /api/pause.
type pauseResponse struct {
	Paused bool `json:"paused"`
	Active int  `json:"active"`
}

// PauseHandler returns an http.Handler for GET and POST /api/pause.
//
// GET returns the current pause state and active agent count.
// POST accepts {"paused": bool} and flips the daemon state accordingly,
// returning the updated state.
func PauseHandler(accessor PauseStateAccessor, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(noopWriter{}, nil))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body struct {
				Paused bool `json:"paused"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				logger.Warn("api.pause.decode_error", "err", err)
				writeJSONError(w, http.StatusBadRequest, err)
				return
			}
			if body.Paused {
				accessor.Pause()
			} else {
				accessor.Resume()
			}
		}

		resp := pauseResponse{
			Paused: accessor.IsPaused(),
			Active: accessor.ActiveCount(),
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(resp)
	})
}
