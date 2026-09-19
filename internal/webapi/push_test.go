package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func successRunner(_ context.Context, _ string) ([]byte, error) {
	return []byte("Everything up-to-date"), nil
}

func failureRunner(_ context.Context, _ string) ([]byte, error) {
	return []byte("error: failed to push some refs"), errors.New("exit status 1")
}

func TestPushHandler_Success(t *testing.T) {
	t.Parallel()

	h := PushHandler(successRunner, "/tmp", nil)
	req := httptest.NewRequest(http.MethodPost, "/api/push", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rr.Code, rr.Body.String())
	}
	var body struct {
		OK bool `json:"ok"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.OK {
		t.Error("ok = false, want true")
	}
}

func TestPushHandler_Failure(t *testing.T) {
	t.Parallel()

	h := PushHandler(failureRunner, "/tmp", nil)
	req := httptest.NewRequest(http.MethodPost, "/api/push", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body = %s", rr.Code, rr.Body.String())
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Error == "" {
		t.Error("error field empty, want non-empty git output")
	}
}
