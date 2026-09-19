package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestChatOnceRequestShapeAndResponse(t *testing.T) {
	var gotReq chatRequest
	var gotPath, gotContentType string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotContentType = r.Header.Get("Content-Type")
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &gotReq); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"programmer"}}]}`))
	}))
	defer srv.Close()

	client := New(srv.URL, "qwen3.5-9b")
	out, err := client.ChatOnce(context.Background(), "classify role", "fix a bug in go code")
	if err != nil {
		t.Fatalf("ChatOnce() error = %v", err)
	}
	if out != "programmer" {
		t.Fatalf("ChatOnce() = %q, want programmer", out)
	}
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("path = %q, want /v1/chat/completions", gotPath)
	}
	if gotContentType != "application/json" {
		t.Fatalf("content-type = %q, want application/json", gotContentType)
	}
	if gotReq.Model != "qwen3.5-9b" {
		t.Fatalf("model = %q, want qwen3.5-9b", gotReq.Model)
	}
	if gotReq.Temperature != 0.1 {
		t.Fatalf("temperature = %v, want 0.1", gotReq.Temperature)
	}
	if len(gotReq.Messages) != 2 {
		t.Fatalf("messages = %d, want 2", len(gotReq.Messages))
	}
	if gotReq.Messages[0].Role != "system" || gotReq.Messages[0].Content != "classify role" {
		t.Fatalf("system message = %+v", gotReq.Messages[0])
	}
	if gotReq.Messages[1].Role != "user" || gotReq.Messages[1].Content != "fix a bug in go code" {
		t.Fatalf("user message = %+v", gotReq.Messages[1])
	}
	if v, ok := gotReq.ChatTemplateKwargs["enable_thinking"].(bool); !ok || v {
		t.Fatalf("enable_thinking default = %v, want false", gotReq.ChatTemplateKwargs["enable_thinking"])
	}
}

func TestChatOnceOmitsSystemMessageWhenEmpty(t *testing.T) {
	var gotReq chatRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotReq)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()

	client := New(srv.URL, "m")
	if _, err := client.ChatOnce(context.Background(), "", "hi"); err != nil {
		t.Fatalf("ChatOnce() error = %v", err)
	}
	if len(gotReq.Messages) != 1 || gotReq.Messages[0].Role != "user" {
		t.Fatalf("messages = %+v, want single user message", gotReq.Messages)
	}
}

func TestChatOnceStripsThinkTagsByDefault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"<think>plan...</think>\nprogrammer"}}]}`))
	}))
	defer srv.Close()

	client := New(srv.URL, "m")
	out, err := client.ChatOnce(context.Background(), "s", "u")
	if err != nil {
		t.Fatalf("ChatOnce() error = %v", err)
	}
	if out != "programmer" {
		t.Fatalf("ChatOnce() = %q, want programmer", out)
	}
}

func TestChatOnceWithThinkingPreservesTags(t *testing.T) {
	var gotReq chatRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotReq)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"<think>x</think>y"}}]}`))
	}))
	defer srv.Close()

	client := New(srv.URL, "m")
	out, err := client.ChatOnce(context.Background(), "s", "u", WithThinking(true))
	if err != nil {
		t.Fatalf("ChatOnce() error = %v", err)
	}
	if !strings.Contains(out, "<think>") {
		t.Fatalf("ChatOnce() = %q, want think tags preserved", out)
	}
	if v, ok := gotReq.ChatTemplateKwargs["enable_thinking"].(bool); !ok || !v {
		t.Fatalf("enable_thinking = %v, want true", gotReq.ChatTemplateKwargs["enable_thinking"])
	}
}

func TestChatOnceAppliesOptions(t *testing.T) {
	var gotReq chatRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotReq)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()

	responseFormat := json.RawMessage(`{"type":"json_object"}`)
	client := New(srv.URL, "m")
	_, err := client.ChatOnce(
		context.Background(),
		"s",
		"u",
		WithTemperature(0.7),
		WithMaxTokens(64),
		WithStop([]string{"\n"}),
		WithResponseFormat(responseFormat),
	)
	if err != nil {
		t.Fatalf("ChatOnce() error = %v", err)
	}
	if gotReq.Temperature != 0.7 {
		t.Fatalf("temperature = %v, want 0.7", gotReq.Temperature)
	}
	if gotReq.MaxTokens != 64 {
		t.Fatalf("max_tokens = %d, want 64", gotReq.MaxTokens)
	}
	if len(gotReq.Stop) != 1 || gotReq.Stop[0] != "\n" {
		t.Fatalf("stop = %v, want [\\n]", gotReq.Stop)
	}
	if string(gotReq.ResponseFormat) != `{"type":"json_object"}` {
		t.Fatalf("response_format = %s", gotReq.ResponseFormat)
	}
}

func TestChatOnceReturnsHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
	}))
	defer srv.Close()

	client := New(srv.URL, "m")
	_, err := client.ChatOnce(context.Background(), "", "hi")
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("ChatOnce() error = %v, want status code", err)
	}
}

func TestChatOnceRejectsEmptyChoices(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer srv.Close()

	client := New(srv.URL, "m")
	if _, err := client.ChatOnce(context.Background(), "", "hi"); err == nil {
		t.Fatal("ChatOnce() error = nil, want error")
	}
}

func TestChatOnceHonorsContextCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	client := New(srv.URL, "m")
	if _, err := client.ChatOnce(ctx, "", "hi"); err == nil {
		t.Fatal("ChatOnce() error = nil, want context error")
	}
}
