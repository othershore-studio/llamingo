// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package backend

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/othershore-studio/llamingo/internal/debuglog"
)

// Anthropic talks to the Anthropic Messages API (/v1/messages) as a SECOND,
// opt-in Backend — for testing and experimentation alongside the local
// llama-server, NOT a first-class local-sovereign path (a Claude connection
// leaves the machine; the client should be explicit about that). It is a thin,
// hand-rolled client (net/http + newline-framed SSE, the same shape as
// LlamaCppNative) rather than the official anthropic-sdk-go, to keep the
// dependency surface lean; if this backend ever graduates to first-class,
// swapping in the SDK is a contained change behind the Backend seam.
//
// Honest-budget note: the Messages API has no client-side tokenizer, so Tokenize
// and ApplyTemplate here produce an APPROXIMATE pre-flight estimate. The
// authoritative token count comes back exact from each response's usage (ChatStream
// sets Delta.Usage from message_start/message_delta), which is what contextbudget
// folds in as Budget.Authoritative — so the budget is estimated before the turn and
// exact after it, the same honest story as the llama backend.
//
// Sampling note: on current models adaptive thinking is on and those models reject
// temperature/top_p/top_k (HTTP 400). So this backend ignores SetSampling — a Claude
// "connection" is a persona by its system prompt alone, not by temperature/min_p.
type Anthropic struct {
	mu          sync.RWMutex
	apiKey      string
	baseURL     string
	version     string
	model       string
	maxTokens   int
	ctxWindow   int
	http        *http.Client
	idleTimeout time.Duration
}

const (
	anthropicDefaultBaseURL = "https://api.anthropic.com"
	// anthropicVersion is the anthropic-version request header (the API version).
	anthropicVersion = "2026-10-21"
	// anthropicDefaultModel is the cheapest current model — a deliberate default for
	// a metered testing budget. Override with WithAnthropicModel (e.g. a Sonnet or
	// Opus when the experiment needs more capability).
	anthropicDefaultModel = "claude-haiku-5-5"
	// anthropicDefaultMaxTokens is the output cap. The Messages API requires one
	// (unlike llama-server, which has its own default); generous because we always
	// stream, so there is no HTTP-timeout concern, and adaptive thinking shares it.
	anthropicDefaultMaxTokens = 16000
)

// AnthropicOption configures an Anthropic backend.
type AnthropicOption func(*Anthropic)

// WithAnthropicModel sets the model id (e.g. "claude-sonnet-5-5"). No date suffix.
func WithAnthropicModel(m string) AnthropicOption {
	return func(a *Anthropic) {
		if m != "" {
			a.model = m
		}
	}
}

// WithAnthropicMaxTokens overrides the output-token cap (default anthropicDefaultMaxTokens).
func WithAnthropicMaxTokens(n int) AnthropicOption {
	return func(a *Anthropic) {
		if n > 0 {
			a.maxTokens = n
		}
	}
}

// WithAnthropicBaseURL overrides the API base (default https://api.anthropic.com);
// mainly for tests pointing at a fake server.
func WithAnthropicBaseURL(u string) AnthropicOption {
	return func(a *Anthropic) {
		if u != "" {
			a.baseURL = strings.TrimRight(u, "/")
		}
	}
}

// WithAnthropicVersion overrides the anthropic-version header (default anthropicVersion).
func WithAnthropicVersion(v string) AnthropicOption {
	return func(a *Anthropic) {
		if v != "" {
			a.version = v
		}
	}
}

// WithAnthropicContextWindow overrides the context window reported by Props (used
// only by the budget meter; the API enforces the real limit). Default: a per-model
// lookup, 1M for current models.
func WithAnthropicContextWindow(n int) AnthropicOption {
	return func(a *Anthropic) {
		if n > 0 {
			a.ctxWindow = n
		}
	}
}

// WithAnthropicHTTPClient sets the HTTP client (tests inject the fake server's client).
func WithAnthropicHTTPClient(c *http.Client) AnthropicOption {
	return func(a *Anthropic) {
		if c != nil {
			a.http = c
		}
	}
}

// WithAnthropicIdleTimeout overrides how long ChatStream tolerates silence from the
// API before treating the connection as dead (default streamIdleTimeout).
func WithAnthropicIdleTimeout(d time.Duration) AnthropicOption {
	return func(a *Anthropic) {
		if d > 0 {
			a.idleTimeout = d
		}
	}
}

// NewAnthropic returns an Anthropic backend using the given API key. The key is
// never persisted here — callers read it from the environment/config at construction.
func NewAnthropic(apiKey string, opts ...AnthropicOption) *Anthropic {
	a := &Anthropic{
		apiKey:      apiKey,
		baseURL:     anthropicDefaultBaseURL,
		version:     anthropicVersion,
		model:       anthropicDefaultModel,
		maxTokens:   anthropicDefaultMaxTokens,
		http:        http.DefaultClient,
		idleTimeout: streamIdleTimeout,
	}
	for _, o := range opts {
		o(a)
	}
	if a.ctxWindow == 0 {
		a.ctxWindow = anthropicContextWindow(a.model)
	}
	return a
}

var _ Backend = (*Anthropic)(nil)
var _ Reconfigurable = (*Anthropic)(nil)

// anthropicContextWindow is the context window to report for a model, used only by
// the budget pill (the API enforces the real limit). Current models are 1M; the one
// live exception is Haiku 4.5 at 200K. Override with WithAnthropicContextWindow for
// anything not covered here.
func anthropicContextWindow(model string) int {
	switch model {
	case "claude-haiku-4-5":
		return 200000
	default:
		return 1000000
	}
}

// SetConnection re-points the backend. For the Anthropic backend the connection's
// "token" is the API key; an empty token is ignored so a tokenless connection switch
// can't silently wipe the key.
func (a *Anthropic) SetConnection(baseURL, token string) {
	a.mu.Lock()
	if baseURL != "" {
		a.baseURL = strings.TrimRight(baseURL, "/")
	}
	if token != "" {
		a.apiKey = token
	}
	a.mu.Unlock()
}

// SetSampling is a no-op: current models reject temperature/top_p/top_k with adaptive
// thinking on, so this backend never sends sampling knobs. Kept to satisfy Reconfigurable.
func (a *Anthropic) SetSampling(temperature, minP *float64) {}

// SetRepetition is a no-op: the Anthropic backend doesn't expose DRY / n-gram
// repetition sampling. Kept to satisfy Reconfigurable.
func (a *Anthropic) SetRepetition(dryMultiplier *float64, noRepeatNgram *int) {}

// BaseURL returns the API base URL.
func (a *Anthropic) BaseURL() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.baseURL
}

// Token returns the API key.
func (a *Anthropic) Token() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.apiKey
}

// Props reports the configured model and context window. It makes no network call —
// the Messages API has no /props equivalent, and the context window is known per model.
func (a *Anthropic) Props(ctx context.Context) (Props, error) {
	a.mu.RLock()
	model, nctx := a.model, a.ctxWindow
	a.mu.RUnlock()
	// Vision: every current Claude model accepts image input and the Messages API has
	// no capability flag to query, so report it unconditionally (true).
	return Props{NCtx: nctx, ModelID: model, ModelAlias: model, Vision: true}, nil
}

// Tokenize returns an APPROXIMATE token count for the pre-flight budget. The Messages
// API has no client-side tokenizer; the authoritative count comes from response usage.
func (a *Anthropic) Tokenize(ctx context.Context, text string) (int, error) {
	return approxTokens(text), nil
}

// approxTokens is a deterministic ~4-characters-per-token estimate (matches
// lcpptest.ApproxTokens so budget math stays predictable in tests).
func approxTokens(s string) int {
	n := len([]rune(s))
	if n == 0 {
		return 0
	}
	return (n + 3) / 4
}

// ApplyTemplate flattens messages to a role-tagged string, used only to feed the
// pre-flight budget estimate. The real templating happens server-side at Anthropic.
func (a *Anthropic) ApplyTemplate(ctx context.Context, msgs []Message) (string, error) {
	var b strings.Builder
	for i, m := range msgs {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(string(m.Role))
		b.WriteByte('\n')
		b.WriteString(m.Content)
	}
	return b.String(), nil
}

// ChatStream streams a completion over /v1/messages. Text and reasoning stream as they
// arrive; streamed tool-call inputs are accumulated by block index and delivered,
// assembled, on the terminal (Done) delta along with the authoritative usage.
func (a *Anthropic) ChatStream(ctx context.Context, req ChatRequest, fn func(Delta) error) error {
	body, err := a.buildRequest(req)
	if err != nil {
		return err
	}
	// The raw request we send to the Messages API — the faithful debug payload, paired
	// with the loop's response by the exchange id (a no-op when debug is off). No sampler
	// here: this backend ignores temperature/min_p (see SetSampling).
	debuglog.Record(ctx, debuglog.ChannelLlama, debuglog.KindRequest, debuglog.ExchangeID(ctx), body)

	// Watchdog against a silently dropped connection: if no data arrives for
	// a.idleTimeout, cancel the request so the read returns with a clear error
	// instead of hanging the turn. Reset on every line, so a long but live
	// generation is never cut off.
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var timedOut atomic.Bool
	watchdog := time.AfterFunc(a.idleTimeout, func() {
		timedOut.Store(true)
		cancel()
	})
	defer watchdog.Stop()

	resp, err := a.post(reqCtx, "/v1/messages", body)
	if err != nil {
		if timedOut.Load() {
			return fmt.Errorf("anthropic: no response for %s — the API may be unreachable", a.idleTimeout)
		}
		return err
	}
	defer resp.Body.Close()
	watchdog.Reset(a.idleTimeout)

	acc := map[int]*ToolCall{}
	var order []int
	var usage *Usage
	emittedDone := false
	emitDone := func() error {
		if emittedDone {
			return nil
		}
		emittedDone = true
		if usage != nil {
			usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
		}
		d := Delta{Done: true, Usage: usage}
		sort.Ints(order)
		for _, idx := range order {
			d.ToolCalls = append(d.ToolCalls, *acc[idx])
		}
		return fn(d)
	}

	br := bufio.NewReader(resp.Body)
	for {
		line, readErr := br.ReadString('\n')
		if readErr == nil {
			watchdog.Reset(a.idleTimeout)
		}
		if data, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "data:"); ok {
			if data = strings.TrimSpace(data); data != "" {
				if err := a.handleEvent(data, acc, &order, &usage, fn); err != nil {
					return err
				}
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			if timedOut.Load() {
				return fmt.Errorf("anthropic: stream went silent for %s — the API connection may have dropped", a.idleTimeout)
			}
			return fmt.Errorf("anthropic: read stream: %w", readErr)
		}
	}
	// Anthropic closes the stream after message_stop, so EOF above ends the loop;
	// emit the single terminal Done delta (assembled tool calls + authoritative usage).
	return emitDone()
}

// handleEvent parses one SSE data line (an Anthropic stream event) and updates the
// accumulators / emits deltas. It emits content and reasoning as they arrive; the
// terminal Done delta is emitted by ChatStream's emitDone.
func (a *Anthropic) handleEvent(data string, acc map[int]*ToolCall, order *[]int, usage **Usage, fn func(Delta) error) error {
	ev, err := parseAnthropicEvent(data)
	if err != nil {
		return fmt.Errorf("anthropic: parse stream event: %w", err)
	}
	switch ev.Type {
	case "message_start":
		if ev.Message != nil && ev.Message.Usage != nil {
			*usage = &Usage{PromptTokens: ev.Message.Usage.InputTokens, CompletionTokens: ev.Message.Usage.OutputTokens}
		}
	case "content_block_start":
		if ev.ContentBlock != nil && ev.ContentBlock.Type == "tool_use" {
			tc := &ToolCall{ID: ev.ContentBlock.ID, Type: "function"}
			tc.Function.Name = ev.ContentBlock.Name
			acc[ev.Index] = tc
			*order = append(*order, ev.Index)
		}
	case "content_block_delta":
		if ev.Delta == nil {
			return nil
		}
		switch ev.Delta.Type {
		case "text_delta":
			if ev.Delta.Text != "" {
				return fn(Delta{Content: ev.Delta.Text})
			}
		case "thinking_delta":
			if ev.Delta.Thinking != "" {
				return fn(Delta{Reasoning: ev.Delta.Thinking})
			}
		case "input_json_delta":
			if tc := acc[ev.Index]; tc != nil {
				tc.Function.Arguments += ev.Delta.PartialJSON
			}
		}
	case "message_delta":
		if ev.Usage != nil {
			if *usage == nil {
				*usage = &Usage{}
			}
			(*usage).CompletionTokens = ev.Usage.OutputTokens
		}
	case "error":
		if ev.Error != nil {
			return fmt.Errorf("anthropic: stream error: %s: %s", ev.Error.Type, ev.Error.Message)
		}
		return fmt.Errorf("anthropic: stream error")
	}
	return nil
}

// anthropicEvent is the union of the SSE event fields ChatStream reads. Each event's
// data carries a "type" that selects which nested fields are present.
type anthropicEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		Usage *anthropicUsage `json:"usage"`
	} `json:"message"`
	ContentBlock *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"content_block"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage *anthropicUsage `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

type anthropicUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

func parseAnthropicEvent(data string) (anthropicEvent, error) {
	var e anthropicEvent
	if err := json.Unmarshal([]byte(data), &e); err != nil {
		return anthropicEvent{}, err
	}
	return e, nil
}

// buildRequest translates a ChatRequest into the Messages API request body.
func (a *Anthropic) buildRequest(req ChatRequest) (map[string]any, error) {
	a.mu.RLock()
	model, maxTokens := a.model, a.maxTokens
	a.mu.RUnlock()

	system, msgs, err := toAnthropicMessages(req.Messages)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"model":      model,
		"max_tokens": maxTokens,
		"stream":     true,
		"messages":   msgs,
		// Adaptive thinking on, summarized so the reasoning trace streams (llaminGO
		// shows thinking by default). No temperature/top_p — rejected with thinking on.
		"thinking": map[string]any{"type": "adaptive", "display": "summarized"},
	}
	if system != "" {
		body["system"] = system
	}
	if len(req.Tools) > 0 {
		body["tools"] = anthropicToolsWire(req.Tools)
	}
	return body, nil
}

// anthropicMsg and the block types below are the wire shapes for the Messages API.
type anthropicMsg struct {
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

type anthropicTextBlock struct {
	Type string `json:"type"` // "text"
	Text string `json:"text"`
}

type anthropicToolUseBlock struct {
	Type  string          `json:"type"` // "tool_use"
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type anthropicToolResultBlock struct {
	Type      string `json:"type"` // "tool_result"
	ToolUseID string `json:"tool_use_id"`
	Content   string `json:"content"`
}

type anthropicImageBlock struct {
	Type   string               `json:"type"` // "image"
	Source anthropicImageSource `json:"source"`
}

type anthropicImageSource struct {
	Type      string `json:"type"`       // "base64"
	MediaType string `json:"media_type"` // e.g. "image/png"
	Data      string `json:"data"`       // base64-encoded image bytes
}

// toAnthropicMessages translates llaminGO's OpenAI-shaped messages into the Messages
// API shape: system messages lift out to the top-level `system` string; assistant tool
// calls become tool_use blocks; tool results become tool_result blocks inside a user
// message. Adjacent same-role messages are merged so the result strictly alternates
// user/assistant, which the API requires.
func toAnthropicMessages(in []Message) (system string, out []anthropicMsg, err error) {
	var systems []string
	for _, m := range in {
		switch m.Role {
		case RoleSystem:
			if strings.TrimSpace(m.Content) != "" {
				systems = append(systems, m.Content)
			}
		case RoleUser:
			var blocks []any
			if m.Content != "" {
				blocks = append(blocks, anthropicTextBlock{Type: "text", Text: m.Content})
			}
			for _, img := range m.Images {
				blocks = append(blocks, anthropicImageBlock{
					Type:   "image",
					Source: anthropicImageSource{Type: "base64", MediaType: img.MediaType, Data: base64.StdEncoding.EncodeToString(img.Data)},
				})
			}
			if len(blocks) == 0 { // preserve prior behaviour for an empty user turn
				blocks = append(blocks, anthropicTextBlock{Type: "text", Text: ""})
			}
			out = appendBlocks(out, "user", blocks)
		case RoleAssistant:
			var blocks []any
			if m.Content != "" {
				blocks = append(blocks, anthropicTextBlock{Type: "text", Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				input := json.RawMessage(tc.Function.Arguments)
				if len(bytes.TrimSpace([]byte(tc.Function.Arguments))) == 0 {
					input = json.RawMessage("{}")
				}
				blocks = append(blocks, anthropicToolUseBlock{Type: "tool_use", ID: tc.ID, Name: tc.Function.Name, Input: input})
			}
			out = appendBlocks(out, "assistant", blocks)
		case RoleTool:
			out = appendBlocks(out, "user", []any{anthropicToolResultBlock{Type: "tool_result", ToolUseID: m.ToolCallID, Content: m.Content}})
		default:
			return "", nil, fmt.Errorf("anthropic: unknown message role %q", m.Role)
		}
	}
	return strings.Join(systems, "\n\n"), out, nil
}

// appendBlocks adds content blocks as a message of the given role, merging into the
// previous message when it has the same role (keeping strict user/assistant
// alternation). Empty block slices (e.g. an assistant message with no text and no
// tool calls) are dropped.
func appendBlocks(out []anthropicMsg, role string, blocks []any) []anthropicMsg {
	if len(blocks) == 0 {
		return out
	}
	if n := len(out); n > 0 && out[n-1].Role == role {
		out[n-1].Content = append(out[n-1].Content, blocks...)
		return out
	}
	return append(out, anthropicMsg{Role: role, Content: blocks})
}

// anthropicToolsWire maps tool definitions to the Messages API shape. input_schema is
// required, so a tool with no parameters gets an empty object schema.
func anthropicToolsWire(tools []ToolDef) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		m := map[string]any{"name": t.Name, "description": t.Description}
		if len(t.Parameters) > 0 {
			m["input_schema"] = t.Parameters
		} else {
			m["input_schema"] = map[string]any{"type": "object"}
		}
		out = append(out, m)
	}
	return out
}

func (a *Anthropic) post(ctx context.Context, path string, body any) (*http.Response, error) {
	buf, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	a.mu.RLock()
	base, key, version := a.baseURL, a.apiKey, a.version
	a.mu.RUnlock()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", key)
	req.Header.Set("anthropic-version", version)
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("anthropic: POST %s: %w", path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		resp.Body.Close()
		return nil, fmt.Errorf("anthropic: POST %s: status %d: %s", path, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return resp, nil
}
