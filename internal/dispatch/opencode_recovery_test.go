package dispatch

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"orcha/internal/agentcfg"
	"orcha/internal/conversation"
)

// fakeRuntimeErrors is an in-memory RuntimeErrorStore with the same
// exactly-once claim semantics as the SQLite implementation (which is covered
// directly in internal/conversation).
type fakeRuntimeErrors struct {
	mu       sync.Mutex
	rows     map[string][]conversation.Message // card ID → runtime_error rows
	claimed  map[string]bool                   // card ID + "\x00" + source ID
	queryErr error
}

func newFakeRuntimeErrors() *fakeRuntimeErrors {
	return &fakeRuntimeErrors{
		rows:    make(map[string][]conversation.Message),
		claimed: make(map[string]bool),
	}
}

func (f *fakeRuntimeErrors) add(cardID, sourceID, payload string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[cardID] = append(f.rows[cardID], conversation.Message{
		Role:        conversation.RoleRuntimeError,
		SourceID:    sourceID,
		PayloadJSON: payload,
	})
}

func (f *fakeRuntimeErrors) UnhandledRuntimeErrors(_ context.Context, cardID string) ([]conversation.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	var out []conversation.Message
	for _, m := range f.rows[cardID] {
		if !f.claimed[cardID+"\x00"+m.SourceID] {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *fakeRuntimeErrors) ClaimRuntimeError(_ context.Context, cardID, sourceID string, _ time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := cardID + "\x00" + sourceID
	if f.claimed[key] {
		return false, nil
	}
	f.claimed[key] = true
	return true, nil
}

// opencodeRegistry builds a registry with two opencode agents pointed at
// different providers, so provider-scoped backoff isolation is observable.
func opencodeRegistry(t *testing.T) *agentcfg.Registry {
	t.Helper()
	agents := agentcfg.MergeWithDefaults([]agentcfg.Agent{
		{Name: "opencode-router", Family: agentcfg.FamilyOpencode, Model: "openrouter/anthropic/claude", Effort: "medium", ReviewerName: "claude"},
		{Name: "opencode-direct", Family: agentcfg.FamilyOpencode, Model: "openai/gpt-5", Effort: "medium", ReviewerName: "claude"},
	})
	reg, err := agentcfg.NewRegistry(agents, "claude")
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}
	return reg
}

// opencodeHarness wires a harness whose runtime-error source is errs and whose
// registry carries the two opencode agents.
func opencodeHarness(t *testing.T, errs *fakeRuntimeErrors, mutate func(*Config)) *harness {
	t.Helper()
	reg := opencodeRegistry(t)
	return newHarness(t, func(cfg *Config) {
		cfg.Registry = reg
		cfg.RuntimeErrors = errs
		if mutate != nil {
			mutate(cfg)
		}
	})
}

// opencodeWorker registers a live opencode worker on a real tmux stub window.
func (h *harness) opencodeWorker(cardID, agentName string) *worker {
	h.t.Helper()
	agent, ok := h.d.cfg.Registry.Get(agentName)
	if !ok {
		h.t.Fatalf("agent %q not in registry", agentName)
	}
	window := h.tmux.addWindow("[programmer] " + cardID)
	w := &worker{cardID: cardID, window: window, role: "programmer", agent: agent, kind: workerImplementer}
	h.d.trackWorker(w)
	return w
}

func (h *harness) lastNote(cardID string) string {
	h.t.Helper()
	notes, err := h.store.Notes(h.ctx, cardID)
	if err != nil {
		h.t.Fatalf("Notes(%s): %v", cardID, err)
	}
	if len(notes) == 0 {
		return ""
	}
	return notes[len(notes)-1].Body
}

func rateLimitPayload(retryAfter string) string {
	data := `{"statusCode":429}`
	if retryAfter != "" {
		data = `{"statusCode":429,"retryAfter":` + retryAfter + `}`
	}
	return `{"type":"runtime_error","sessionID":"ses_1","messageID":"msg_1","name":"APIError",` +
		`"message":"rate limited","statusCode":429,"isRetryable":true,"providerID":"openrouter",` +
		`"modelID":"anthropic/claude","data":` + data + `}`
}

func TestOpencodeRateLimitRecyclesAndBacksOff(t *testing.T) {
	errs := newFakeRuntimeErrors()
	h := opencodeHarness(t, errs, nil)
	c := h.newImpl("rate limited work", "role:programmer", "agent:opencode-router")
	w := h.opencodeWorker(c.ID, "opencode-router")
	errs.add(c.ID, "oc:msgerr:msg_1", rateLimitPayload("120"))

	if !h.d.handleOpencodeRuntimeErrors(h.ctx, c.ID, w) {
		t.Fatal("handleOpencodeRuntimeErrors() = false, want the worker to be recycled")
	}
	if h.d.getWorker(c.ID) != nil {
		t.Fatal("worker still tracked after a rate limit")
	}
	if len(h.tmux.killed) != 1 || h.tmux.killed[0] != w.window {
		t.Fatalf("killed windows = %v, want [%s]", h.tmux.killed, w.window)
	}

	note := h.lastNote(c.ID)
	for _, want := range []string{"rate limit", "openrouter", "opencode-router", "resumes after"} {
		if !strings.Contains(note, want) {
			t.Errorf("note = %q, want it to mention %q", note, want)
		}
	}

	agent, _ := h.d.cfg.Registry.Get("opencode-router")
	if !h.d.agentBackoffActive(agent) {
		t.Fatal("opencode-router is not backed off after a 429")
	}
	h.advance(2 * time.Minute)
	if h.d.agentBackoffActive(agent) {
		t.Fatal("opencode-router still backed off after the provider's Retry-After elapsed")
	}
}

func TestOpencodeRateLimitFallbackWhenMetadataAbsent(t *testing.T) {
	errs := newFakeRuntimeErrors()
	h := opencodeHarness(t, errs, nil)
	c := h.newImpl("rate limited work", "role:programmer", "agent:opencode-router")
	w := h.opencodeWorker(c.ID, "opencode-router")
	errs.add(c.ID, "oc:msgerr:msg_1", rateLimitPayload(""))

	if !h.d.handleOpencodeRuntimeErrors(h.ctx, c.ID, w) {
		t.Fatal("handleOpencodeRuntimeErrors() = false")
	}
	agent, _ := h.d.cfg.Registry.Get("opencode-router")
	h.advance(defaultOpencodeRateLimitFallback - time.Second)
	if !h.d.agentBackoffActive(agent) {
		t.Fatal("bounded fallback backoff expired early")
	}
	h.advance(2 * time.Second)
	if h.d.agentBackoffActive(agent) {
		t.Fatal("bounded fallback backoff did not expire")
	}
}

// TestOpencodeRateLimitUsesRetryAfterMs covers the payload the 2.x reader
// emits: the delay is a top-level millisecond count.
func TestOpencodeRateLimitUsesRetryAfterMs(t *testing.T) {
	errs := newFakeRuntimeErrors()
	h := opencodeHarness(t, errs, nil)
	c := h.newImpl("rate limited work", "role:programmer", "agent:opencode-router")
	w := h.opencodeWorker(c.ID, "opencode-router")
	errs.add(c.ID, "oc:msg_1:error", `{"type":"runtime_error","name":"provider.rate-limit",`+
		`"message":"Slow down","statusCode":429,"retryAfterMs":2500,"providerID":"openrouter"}`)

	if !h.d.handleOpencodeRuntimeErrors(h.ctx, c.ID, w) {
		t.Fatal("handleOpencodeRuntimeErrors() = false")
	}
	agent, _ := h.d.cfg.Registry.Get("opencode-router")
	h.advance(2 * time.Second)
	if !h.d.agentBackoffActive(agent) {
		t.Fatal("backoff expired before retryAfterMs")
	}
	h.advance(time.Second)
	if h.d.agentBackoffActive(agent) {
		t.Fatal("backoff outlasted retryAfterMs")
	}
}

func TestOpencodeBackoffIsProviderScoped(t *testing.T) {
	errs := newFakeRuntimeErrors()
	h := opencodeHarness(t, errs, nil)
	c := h.newImpl("rate limited work", "role:programmer", "agent:opencode-router")
	w := h.opencodeWorker(c.ID, "opencode-router")
	errs.add(c.ID, "oc:msgerr:msg_1", rateLimitPayload("120"))
	h.d.handleOpencodeRuntimeErrors(h.ctx, c.ID, w)

	router, _ := h.d.cfg.Registry.Get("opencode-router")
	direct, _ := h.d.cfg.Registry.Get("opencode-direct")
	claude, _ := h.d.cfg.Registry.Get("claude")
	if !h.d.agentBackoffActive(router) {
		t.Fatal("the rate-limited opencode agent is not backed off")
	}
	if h.d.agentBackoffActive(direct) {
		t.Fatal("an opencode agent on a different provider was blocked by another provider's rate limit")
	}
	if h.d.agentBackoffActive(claude) {
		t.Fatal("an opencode provider rate limit leaked into the claude runtime-wide backoff")
	}

	// The Claude/Codex runtime-wide model is untouched: a claude backoff still
	// blocks every claude agent.
	h.d.setBackoff("claude", h.d.now().Add(time.Hour))
	if !h.d.agentBackoffActive(claude) {
		t.Fatal("runtime-wide claude backoff no longer applies")
	}
	if h.d.agentBackoffActive(direct) {
		t.Fatal("a claude runtime backoff leaked into opencode")
	}
}

func TestOpencodeTransientFailureRecyclesAndResumes(t *testing.T) {
	errs := newFakeRuntimeErrors()
	h := opencodeHarness(t, errs, nil)
	c := h.newImpl("transient work", "role:programmer", "agent:opencode-router")
	w := h.opencodeWorker(c.ID, "opencode-router")
	errs.add(c.ID, "oc:msgerr:msg_5xx", `{"type":"runtime_error","name":"APIError","statusCode":503,`+
		`"isRetryable":true,"providerID":"openrouter","modelID":"anthropic/claude","message":"upstream unavailable"}`)

	if !h.d.handleOpencodeRuntimeErrors(h.ctx, c.ID, w) {
		t.Fatal("handleOpencodeRuntimeErrors() = false, want a recycle")
	}
	if len(h.tmux.killed) != 1 {
		t.Fatalf("killed windows = %v, want the window recycled once", h.tmux.killed)
	}
	if note := h.lastNote(c.ID); !strings.Contains(note, "transient failure") {
		t.Errorf("note = %q, want it to name the transient failure", note)
	}
	agent, _ := h.d.cfg.Registry.Get("opencode-router")
	if !h.d.agentBackoffActive(agent) {
		t.Fatal("no backoff applied for a transient failure")
	}
	h.advance(defaultOpencodeTransientBackoff + time.Second)
	if h.d.agentBackoffActive(agent) {
		t.Fatal("transient backoff did not expire; work would never resume")
	}
	if hasLabel(h.card(c.ID).Labels, humanLabel) {
		t.Fatal("a transient failure escalated to a human on the first occurrence")
	}
}

func TestOpencodePermanentFailureEscalatesWithoutRecycleLoop(t *testing.T) {
	errs := newFakeRuntimeErrors()
	h := opencodeHarness(t, errs, func(cfg *Config) { cfg.MaxOpFailures = 2 })
	c := h.newImpl("misconfigured work", "role:programmer", "agent:opencode-router")

	payload := func(n int) string {
		return `{"type":"runtime_error","name":"ProviderAuthError","statusCode":401,"isRetryable":false,` +
			`"providerID":"openrouter","modelID":"anthropic/claude","message":"invalid credentials ` +
			string(rune('a'+n)) + `"}`
	}

	// First permanent failure: noted and recycled, but not yet escalated.
	w := h.opencodeWorker(c.ID, "opencode-router")
	errs.add(c.ID, "oc:msgerr:auth-1", payload(0))
	if !h.d.handleOpencodeRuntimeErrors(h.ctx, c.ID, w) {
		t.Fatal("handleOpencodeRuntimeErrors() = false for a permanent failure")
	}
	note := h.lastNote(c.ID)
	for _, want := range []string{"operator action", "ProviderAuthError", "openrouter"} {
		if !strings.Contains(note, want) {
			t.Errorf("note = %q, want it to mention %q", note, want)
		}
	}
	if hasLabel(h.card(c.ID).Labels, humanLabel) {
		t.Fatal("escalated before reaching MaxOpFailures")
	}
	agent, _ := h.d.cfg.Registry.Get("opencode-router")
	if h.d.agentBackoffActive(agent) {
		t.Fatal("a permanent failure applied a backoff; it must not pretend the provider will recover")
	}

	// Second: the repeated-operation cap is reached and the card is parked for
	// a human instead of being recycled until the watchdog fires.
	w2 := h.opencodeWorker(c.ID, "opencode-router")
	errs.add(c.ID, "oc:msgerr:auth-2", payload(1))
	if !h.d.handleOpencodeRuntimeErrors(h.ctx, c.ID, w2) {
		t.Fatal("handleOpencodeRuntimeErrors() = false on the second permanent failure")
	}
	if !hasLabel(h.card(c.ID).Labels, humanLabel) {
		t.Fatalf("card not escalated after %d permanent provider failures; labels = %v", 2, h.card(c.ID).Labels)
	}
}

func TestOpencodeAbortedMessageIsHistoryOnly(t *testing.T) {
	errs := newFakeRuntimeErrors()
	h := opencodeHarness(t, errs, nil)
	c := h.newImpl("aborted work", "role:programmer", "agent:opencode-router")
	w := h.opencodeWorker(c.ID, "opencode-router")
	errs.add(c.ID, "oc:msgerr:aborted", `{"type":"runtime_error","name":"MessageAbortedError",`+
		`"providerID":"openrouter","modelID":"anthropic/claude","message":"aborted"}`)

	if h.d.handleOpencodeRuntimeErrors(h.ctx, c.ID, w) {
		t.Fatal("handleOpencodeRuntimeErrors() = true for an aborted message")
	}
	if h.d.getWorker(c.ID) == nil {
		t.Fatal("worker was dropped for an aborted message")
	}
	if len(h.tmux.killed) != 0 {
		t.Fatalf("killed windows = %v, want none", h.tmux.killed)
	}
	agent, _ := h.d.cfg.Registry.Get("opencode-router")
	if h.d.agentBackoffActive(agent) {
		t.Fatal("an aborted message produced a rate-limit backoff")
	}
	if note := h.lastNote(c.ID); note != "" {
		t.Fatalf("note = %q, want none for an aborted message", note)
	}
}

func TestOpencodeSameSourceErrorHandledOnce(t *testing.T) {
	errs := newFakeRuntimeErrors()
	h := opencodeHarness(t, errs, nil)
	c := h.newImpl("rate limited work", "role:programmer", "agent:opencode-router")
	w := h.opencodeWorker(c.ID, "opencode-router")
	errs.add(c.ID, "oc:msgerr:msg_1", rateLimitPayload("120"))
	h.d.handleOpencodeRuntimeErrors(h.ctx, c.ID, w)

	notesAfterFirst, err := h.store.Notes(h.ctx, c.ID)
	if err != nil {
		t.Fatalf("Notes(): %v", err)
	}

	// The same source error is still in the conversation history (nothing
	// deletes it); a second pass with a fresh window must not act again.
	w2 := h.opencodeWorker(c.ID, "opencode-router")
	if h.d.handleOpencodeRuntimeErrors(h.ctx, c.ID, w2) {
		t.Fatal("handleOpencodeRuntimeErrors() = true on a replay of an already-handled error")
	}
	notesAfterSecond, err := h.store.Notes(h.ctx, c.ID)
	if err != nil {
		t.Fatalf("Notes(): %v", err)
	}
	if len(notesAfterSecond) != len(notesAfterFirst) {
		t.Fatalf("notes grew from %d to %d on a replay", len(notesAfterFirst), len(notesAfterSecond))
	}
	if len(h.tmux.killed) != 1 {
		t.Fatalf("killed windows = %v, want exactly one recycle", h.tmux.killed)
	}
}

func TestOpencodeAdoptedWorkerAfterRestartSkipsHandledErrors(t *testing.T) {
	errs := newFakeRuntimeErrors()
	// A previous daemon run already claimed and acted on this error.
	errs.add("tst-1", "oc:msgerr:msg_old", rateLimitPayload("120"))
	if _, err := errs.ClaimRuntimeError(context.Background(), "tst-1", "oc:msgerr:msg_old", time.Now()); err != nil {
		t.Fatalf("ClaimRuntimeError(): %v", err)
	}

	h := opencodeHarness(t, errs, nil)
	c := h.newImpl("restarted work", "role:programmer", "agent:opencode-router")
	// Re-key the pre-claimed error onto whatever card ID bdd handed out.
	errs.mu.Lock()
	errs.rows[c.ID] = errs.rows["tst-1"]
	errs.claimed[c.ID+"\x00oc:msgerr:msg_old"] = true
	errs.mu.Unlock()

	w := h.opencodeWorker(c.ID, "opencode-router")
	if h.d.handleOpencodeRuntimeErrors(h.ctx, c.ID, w) {
		t.Fatal("an adopted worker reprocessed an error handled before the restart")
	}
	agent, _ := h.d.cfg.Registry.Get("opencode-router")
	if h.d.agentBackoffActive(agent) {
		t.Fatal("a pre-restart error re-applied a backoff")
	}
	if len(h.tmux.killed) != 0 {
		t.Fatalf("killed windows = %v, want none", h.tmux.killed)
	}
}

func TestOpencodeBootstrapFailureIsClassified(t *testing.T) {
	errs := newFakeRuntimeErrors()
	h := opencodeHarness(t, errs, func(cfg *Config) {
		cfg.ReadyPollInterval = time.Millisecond
	})
	c := h.newImpl("bootstrap failure", "role:programmer", "agent:opencode-router")
	agent, _ := h.d.cfg.Registry.Get("opencode-router")

	window := h.tmux.addWindow("[programmer] " + c.ID)
	h.tmux.cmds[window] = "opencode"
	h.tmux.panes[window] = "OpenCode 1.18.23\nworking"
	// Readiness never confirms; time advances so the ready deadline elapses.
	h.d.cfg.OpencodeReadinessVerifier = func(context.Context, string, string, string, string) (bool, error) {
		h.advance(time.Second)
		return false, nil
	}
	errs.add(c.ID, "oc:msgerr:boot", rateLimitPayload("120"))

	w := &worker{cardID: c.ID, window: window, role: "programmer", agent: agent, kind: workerImplementer, spawning: true}
	h.d.trackWorker(w)
	h.d.spawns.Add(1)
	h.d.bootstrap(h.ctx, w, "/worktree", "kickoff", "opaque-id")

	if h.d.getWorker(c.ID) != nil {
		t.Fatal("worker still tracked after a bootstrap-time provider failure")
	}
	if !h.d.agentBackoffActive(agent) {
		t.Fatal("a bootstrap-time 429 did not apply a provider backoff")
	}
	if note := h.lastNote(c.ID); !strings.Contains(note, "rate limit") {
		t.Errorf("note = %q, want the bootstrap-time rate limit recorded", note)
	}
}

func TestOpencodeRecoveryIgnoresOtherFamilies(t *testing.T) {
	errs := newFakeRuntimeErrors()
	h := opencodeHarness(t, errs, nil)
	c := h.newImpl("claude work", "role:programmer", "agent:claude")
	agent, _ := h.d.cfg.Registry.Get("claude")
	window := h.tmux.addWindow("[programmer] " + c.ID)
	w := &worker{cardID: c.ID, window: window, role: "programmer", agent: agent, kind: workerImplementer}
	h.d.trackWorker(w)
	errs.add(c.ID, "oc:msgerr:msg_1", rateLimitPayload("120"))

	if h.d.handleOpencodeRuntimeErrors(h.ctx, c.ID, w) {
		t.Fatal("opencode recovery acted on a claude worker")
	}
	if h.d.agentBackoffActive(agent) {
		t.Fatal("claude picked up an opencode provider backoff")
	}
}

// TestOpencodeNoteMessageIsSanitized proves the note path runs the untrusted
// provider message through the conversation sanitizer.
func TestOpencodeNoteMessageIsSanitized(t *testing.T) {
	errs := newFakeRuntimeErrors()
	h := opencodeHarness(t, errs, nil)
	c := h.newImpl("leaky provider message", "role:programmer", "agent:opencode-router")
	w := h.opencodeWorker(c.ID, "opencode-router")
	errs.add(c.ID, "oc:msgerr:leak", `{"type":"runtime_error","name":"APIError","statusCode":429,`+
		`"providerID":"openrouter","modelID":"anthropic/claude",`+
		`"message":"quota exceeded\nauthorization: Bearer sk-abcdefghijklmnopqrst"}`)

	h.d.handleOpencodeRuntimeErrors(h.ctx, c.ID, w)
	note := h.lastNote(c.ID)
	if strings.Contains(note, "sk-abcdefghijklmnopqrst") {
		t.Fatalf("note leaked a credential: %q", note)
	}
	if !strings.Contains(note, "quota exceeded") {
		t.Errorf("note = %q, want the diagnostic part of the provider message kept", note)
	}
}

// TestOpencodeSecondErrorInBatchSurvivesRecycle covers a batch carrying two
// distinct source errors: the first recycles the window, and the second must
// not be silently consumed by that pass — the fresh worker still applies its
// recovery.
func TestOpencodeSecondErrorInBatchSurvivesRecycle(t *testing.T) {
	errs := newFakeRuntimeErrors()
	h := opencodeHarness(t, errs, func(cfg *Config) { cfg.MaxOpFailures = 1 })
	c := h.newImpl("two failures in one batch", "role:programmer", "agent:opencode-router")
	w := h.opencodeWorker(c.ID, "opencode-router")

	errs.add(c.ID, "oc:msgerr:msg_5xx", `{"type":"runtime_error","name":"APIError","statusCode":503,`+
		`"isRetryable":true,"providerID":"openrouter","modelID":"anthropic/claude","message":"upstream unavailable"}`)
	errs.add(c.ID, "oc:msgerr:auth", `{"type":"runtime_error","name":"ProviderAuthError","statusCode":401,`+
		`"isRetryable":false,"providerID":"openrouter","modelID":"anthropic/claude","message":"invalid credentials"}`)

	if !h.d.handleOpencodeRuntimeErrors(h.ctx, c.ID, w) {
		t.Fatal("handleOpencodeRuntimeErrors() = false, want the 503 to recycle the window")
	}
	if len(h.tmux.killed) != 1 {
		t.Fatalf("killed windows = %v, want exactly one recycle in the first pass", h.tmux.killed)
	}
	if note := h.lastNote(c.ID); !strings.Contains(note, "transient failure") {
		t.Fatalf("note = %q, want the transient failure noted first", note)
	}
	if hasLabel(h.card(c.ID).Labels, humanLabel) {
		t.Fatal("the permanent failure escalated inside the pass that handled the transient one")
	}

	// The 401 was left unclaimed, so the fresh worker still sees it.
	unhandled, err := errs.UnhandledRuntimeErrors(h.ctx, c.ID)
	if err != nil {
		t.Fatalf("UnhandledRuntimeErrors(): %v", err)
	}
	if len(unhandled) != 1 || unhandled[0].SourceID != "oc:msgerr:auth" {
		t.Fatalf("unhandled = %v, want only the 401 left for the next pass", unhandled)
	}

	w2 := h.opencodeWorker(c.ID, "opencode-router")
	if !h.d.handleOpencodeRuntimeErrors(h.ctx, c.ID, w2) {
		t.Fatal("the queued permanent failure was dropped instead of being handled by the fresh worker")
	}
	notes, err := h.store.Notes(h.ctx, c.ID)
	if err != nil {
		t.Fatalf("Notes(): %v", err)
	}
	var joined string
	for _, n := range notes {
		joined += n.Body + "\n"
	}
	for _, want := range []string{"operator action", "ProviderAuthError"} {
		if !strings.Contains(joined, want) {
			t.Errorf("notes = %q, want them to mention %q", joined, want)
		}
	}
	if !hasLabel(h.card(c.ID).Labels, humanLabel) {
		t.Fatalf("card not escalated for the queued permanent failure; labels = %v", h.card(c.ID).Labels)
	}

	// And nothing is left to replay a third time.
	w3 := h.opencodeWorker(c.ID, "opencode-router")
	if h.d.handleOpencodeRuntimeErrors(h.ctx, c.ID, w3) {
		t.Fatal("an already-handled batch was processed again")
	}
}
