// Package llm is a thin client for a local llama-server exposing the
// OpenAI-compatible /v1/chat/completions endpoint.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	defaultBaseURL = "http://localhost:8080"
	defaultModel   = "local-model"
	defaultTimeout = 30 * time.Second
)

// Client calls an OpenAI-compatible chat completions endpoint.
type Client struct {
	BaseURL    string
	Model      string
	HTTPClient *http.Client
}

// New returns a Client with sensible defaults for a local llama-server.
func New(baseURL, model string) *Client {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	if model == "" {
		model = defaultModel
	}
	return &Client{
		BaseURL:    baseURL,
		Model:      model,
		HTTPClient: &http.Client{Timeout: defaultTimeout},
	}
}

type chatOptions struct {
	temperature    float64
	maxTokens      int
	stop           []string
	responseFormat json.RawMessage
	enableThinking bool
	stripThinkTags bool
}

// Option configures a single ChatOnce call.
type Option func(*chatOptions)

// WithTemperature overrides the sampling temperature (default 0.1).
func WithTemperature(t float64) Option { return func(o *chatOptions) { o.temperature = t } }

// WithMaxTokens caps the number of completion tokens.
func WithMaxTokens(n int) Option { return func(o *chatOptions) { o.maxTokens = n } }

// WithStop sets stop sequences.
func WithStop(s []string) Option { return func(o *chatOptions) { o.stop = s } }

// WithResponseFormat sets the raw response_format field (e.g. json_schema).
func WithResponseFormat(raw json.RawMessage) Option {
	return func(o *chatOptions) { o.responseFormat = raw }
}

// WithThinking enables the qwen3-style thinking mode. Off by default.
func WithThinking(enable bool) Option {
	return func(o *chatOptions) {
		o.enableThinking = enable
		o.stripThinkTags = !enable
	}
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model              string          `json:"model"`
	Messages           []chatMessage   `json:"messages"`
	Temperature        float64         `json:"temperature"`
	MaxTokens          int             `json:"max_tokens,omitempty"`
	Stop               []string        `json:"stop,omitempty"`
	ResponseFormat     json.RawMessage `json:"response_format,omitempty"`
	ChatTemplateKwargs map[string]any  `json:"chat_template_kwargs,omitempty"`
}

type chatResponse struct {
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error,omitempty"`
}

var thinkTagRE = regexp.MustCompile(`(?s)<think>.*?</think>`)

// ChatOnce performs a single-shot chat completion and returns the assistant
// content, with any <think>...</think> blocks stripped when thinking is
// disabled.
func (c *Client) ChatOnce(ctx context.Context, system, user string, opts ...Option) (string, error) {
	o := chatOptions{
		temperature:    0.1,
		enableThinking: false,
		stripThinkTags: true,
	}
	for _, opt := range opts {
		opt(&o)
	}

	msgs := make([]chatMessage, 0, 2)
	if system != "" {
		msgs = append(msgs, chatMessage{Role: "system", Content: system})
	}
	msgs = append(msgs, chatMessage{Role: "user", Content: user})

	req := chatRequest{
		Model:       c.Model,
		Messages:    msgs,
		Temperature: o.temperature,
		MaxTokens:   o.maxTokens,
		Stop:        o.stop,
	}
	if len(o.responseFormat) > 0 {
		req.ResponseFormat = o.responseFormat
	}
	req.ChatTemplateKwargs = map[string]any{"enable_thinking": o.enableThinking}

	body, err := json.Marshal(req)
	if err != nil {
		return "", fmt.Errorf("marshal request: %w", err)
	}

	url := strings.TrimRight(c.BaseURL, "/") + "/v1/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultTimeout}
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("http do: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("llm http %d: %s", resp.StatusCode, truncate(string(respBody), 512))
	}

	var parsed chatResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}
	if parsed.Error != nil {
		return "", fmt.Errorf("llm error: %s", parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 {
		return "", fmt.Errorf("llm returned no choices")
	}

	out := parsed.Choices[0].Message.Content
	if o.stripThinkTags {
		out = thinkTagRE.ReplaceAllString(out, "")
	}
	return strings.TrimSpace(out), nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
