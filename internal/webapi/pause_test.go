package webapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakePauseAccessor struct {
	paused bool
	active int
}

func (f *fakePauseAccessor) Pause()           { f.paused = true }
func (f *fakePauseAccessor) Resume()          { f.paused = false }
func (f *fakePauseAccessor) IsPaused() bool   { return f.paused }
func (f *fakePauseAccessor) ActiveCount() int { return f.active }

func TestPauseHandler_GetReturnsState(t *testing.T) {
	t.Parallel()

	acc := &fakePauseAccessor{paused: false, active: 3}
	h := PauseHandler(acc, nil)

	req := httptest.NewRequest(http.MethodGet, "/api/pause", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	var resp pauseResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Paused {
		t.Error("Paused = true, want false")
	}
	if resp.Active != 3 {
		t.Errorf("Active = %d, want 3", resp.Active)
	}
}

func TestPauseHandler_PostPausesAndReturnsState(t *testing.T) {
	t.Parallel()

	acc := &fakePauseAccessor{paused: false, active: 2}
	h := PauseHandler(acc, nil)

	req := httptest.NewRequest(http.MethodPost, "/api/pause", strings.NewReader(`{"paused":true}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rr.Code, rr.Body.String())
	}
	var resp pauseResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.Paused {
		t.Error("Paused = false after POST paused=true")
	}
	if !acc.paused {
		t.Error("accessor.paused = false after Pause()")
	}
}

func TestPauseHandler_PostResumesAndReturnsState(t *testing.T) {
	t.Parallel()

	acc := &fakePauseAccessor{paused: true, active: 0}
	h := PauseHandler(acc, nil)

	req := httptest.NewRequest(http.MethodPost, "/api/pause", strings.NewReader(`{"paused":false}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rr.Code, rr.Body.String())
	}
	var resp pauseResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Paused {
		t.Error("Paused = true after POST paused=false")
	}
	if acc.paused {
		t.Error("accessor.paused = true after Resume()")
	}
}

func TestPauseHandler_PostBadBodyReturns400(t *testing.T) {
	t.Parallel()

	acc := &fakePauseAccessor{}
	h := PauseHandler(acc, nil)

	req := httptest.NewRequest(http.MethodPost, "/api/pause", strings.NewReader(`not-json`))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rr.Code)
	}
}

func TestStatusHandler_IncludesPauseFields(t *testing.T) {
	t.Parallel()

	lister := &fakeLister{
		ready: []Record{{ID: "orcha-1", Title: "[programmer] task", Status: "open"}},
	}
	acc := &fakePauseAccessor{paused: true, active: 1}

	h := StatusHandler(lister, 2, acc, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	var body struct {
		Stats Stats `json:"stats"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.Stats.Paused {
		t.Error("stats.paused = false, want true")
	}
	if body.Stats.Active != 1 {
		t.Errorf("stats.active = %d, want 1", body.Stats.Active)
	}
}

func TestStatusHandler_NilPauseAccessorZeroFields(t *testing.T) {
	t.Parallel()

	lister := &fakeLister{}
	h := StatusHandler(lister, 1, nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	var body struct {
		Stats Stats `json:"stats"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Stats.Paused {
		t.Error("stats.paused = true with nil accessor, want false")
	}
	if body.Stats.Active != 0 {
		t.Errorf("stats.active = %d with nil accessor, want 0", body.Stats.Active)
	}
}
