package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"orcha/internal/dispatch"

	"github.com/apogeedev/bdd"
)

// AgentResetter supplies reset eligibility and queues requests in the dispatcher.
type AgentResetter interface {
	AgentResetTargets(context.Context) map[string]string
	RequestAgentReset(ctx context.Context, id, target string) error
}

func WithAgentResets(resetter AgentResetter) AgentsOption {
	return func(o *agentsOptions) {
		o.resetTargets = resetter
	}
}

func AgentResetHandler(resetter AgentResetter, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Target string `json:"target"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		if err := dec.Decode(&body); err != nil || body.Target == "" || dec.Decode(new(any)) != io.EOF {
			writeJSONError(w, http.StatusBadRequest, errors.New("expected a JSON object with a reset target"))
			return
		}
		err := resetter.RequestAgentReset(r.Context(), r.PathValue("id"), body.Target)
		switch {
		case err == nil:
			w.WriteHeader(http.StatusAccepted)
		case errors.Is(err, bdd.ErrNotFound):
			writeJSONError(w, http.StatusNotFound, errors.New("card not found"))
		case errors.Is(err, dispatch.ErrResetConflict):
			writeJSONError(w, http.StatusConflict, err)
		default:
			logger.Warn("api.agent_reset.failed", "card", r.PathValue("id"), "err", err)
			writeJSONError(w, http.StatusInternalServerError, errors.New("could not queue agent reset"))
		}
	})
}
