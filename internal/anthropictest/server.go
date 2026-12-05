// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Package anthropictest provides a deterministic, in-process fake of the Anthropic
// Messages API (/v1/messages), so the Anthropic backend path is tested network-free.
// Streamed completions are built from the SSE event sequence the real API emits
// (message_start → content blocks → message_delta → message_stop); the server also
// records each request body so a test can assert the message/tool translation.
// It is the Anthropic-backend analogue of internal/lcpptest.
package anthropictest

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
)

// Server is a fake Anthropic Messages API. Embed-free wrapper over httptest.Server
// that also captures request bodies.
type Server struct {
	*httptest.Server
	mu       sync.Mutex
	requests [][]byte
}

// NewServer starts a fake whose /v1/messages returns the given SSE bodies on
// successive calls (the last one repeats, so a single turn can answer every call).
// With no turns it returns a default text reply.
func NewServer(turns ...string) *Server {
	if len(turns) == 0 {
		turns = []string{TextTurn("Hello from the fake.", 10, 5)}
	}
	s := &Server{}
	var calls int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.requests = append(s.requests, body)
		s.mu.Unlock()
		i := int(atomic.AddInt32(&calls, 1)) - 1
		if i >= len(turns) {
			i = len(turns) - 1
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write([]byte(turns[i]))
	})
	s.Server = httptest.NewServer(mux)
	return s
}

// Requests returns the raw JSON request bodies received, in order.
func (s *Server) Requests() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]byte, len(s.requests))
	copy(out, s.requests)
	return out
}

// LastRequest returns the most recent request body, or nil if none.
func (s *Server) LastRequest() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.requests) == 0 {
		return nil
	}
	return s.requests[len(s.requests)-1]
}

// sse formats one Server-Sent Event the way the Messages API does: an `event:` line
// naming the type, then a `data:` line with the JSON payload, then a blank line.
func sse(payload map[string]any) string {
	b, _ := json.Marshal(payload)
	typ, _ := payload["type"].(string)
	return "event: " + typ + "\ndata: " + string(b) + "\n\n"
}

// TextTurn builds a plain text reply: message_start (with input usage) → a text block
// streaming text → message_delta (output usage) → message_stop.
func TextTurn(text string, inputTokens, outputTokens int) string {
	var b strings.Builder
	b.WriteString(messageStart(inputTokens))
	b.WriteString(sse(map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}}))
	b.WriteString(sse(map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": text}}))
	b.WriteString(sse(map[string]any{"type": "content_block_stop", "index": 0}))
	b.WriteString(messageEnd("end_turn", outputTokens))
	return b.String()
}

// ThinkingTurn builds a reply with a thinking block (block 0) followed by a text block
// (block 1), exercising thinking_delta → Delta.Reasoning.
func ThinkingTurn(thinking, text string, inputTokens, outputTokens int) string {
	var b strings.Builder
	b.WriteString(messageStart(inputTokens))
	b.WriteString(sse(map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "thinking", "thinking": ""}}))
	b.WriteString(sse(map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "thinking_delta", "thinking": thinking}}))
	b.WriteString(sse(map[string]any{"type": "content_block_stop", "index": 0}))
	b.WriteString(sse(map[string]any{"type": "content_block_start", "index": 1, "content_block": map[string]any{"type": "text", "text": ""}}))
	b.WriteString(sse(map[string]any{"type": "content_block_delta", "index": 1, "delta": map[string]any{"type": "text_delta", "text": text}}))
	b.WriteString(sse(map[string]any{"type": "content_block_stop", "index": 1}))
	b.WriteString(messageEnd("end_turn", outputTokens))
	return b.String()
}

// ToolUseTurn builds a reply with a single tool_use block whose input streams as one
// input_json_delta chunk.
func ToolUseTurn(id, name, inputJSON string, inputTokens, outputTokens int) string {
	var b strings.Builder
	b.WriteString(messageStart(inputTokens))
	b.WriteString(sse(map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "tool_use", "id": id, "name": name, "input": map[string]any{}}}))
	b.WriteString(sse(map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": inputJSON}}))
	b.WriteString(sse(map[string]any{"type": "content_block_stop", "index": 0}))
	b.WriteString(messageEnd("tool_use", outputTokens))
	return b.String()
}

func messageStart(inputTokens int) string {
	return sse(map[string]any{"type": "message_start", "message": map[string]any{
		"id": "msg_fake", "type": "message", "role": "assistant",
		"usage": map[string]any{"input_tokens": inputTokens, "output_tokens": 0},
	}})
}

func messageEnd(stopReason string, outputTokens int) string {
	return sse(map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stopReason}, "usage": map[string]any{"output_tokens": outputTokens}}) +
		sse(map[string]any{"type": "message_stop"})
}
