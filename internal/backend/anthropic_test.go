// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package backend

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/othershore-studio/llamingo/internal/anthropictest"
)

func newTestAnthropic(t *testing.T, srv *anthropictest.Server, opts ...AnthropicOption) *Anthropic {
	t.Helper()
	base := []AnthropicOption{
		WithAnthropicBaseURL(srv.URL),
		WithAnthropicHTTPClient(srv.Client()),
		WithAnthropicModel("claude-haiku-5-5"),
	}
	return NewAnthropic("test-key", append(base, opts...)...)
}

// collectStream runs a ChatRequest against the backend and gathers the streamed text,
// reasoning, and terminal Done delta.
func collectStream(t *testing.T, a *Anthropic, req ChatRequest) (content, reasoning string, done Delta) {
	t.Helper()
	var c, r strings.Builder
	err := a.ChatStream(context.Background(), req, func(d Delta) error {
		c.WriteString(d.Content)
		r.WriteString(d.Reasoning)
		if d.Done {
			done = d
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	if !done.Done {
		t.Fatal("no terminal Done delta emitted")
	}
	return c.String(), r.String(), done
}

func TestAnthropicProps(t *testing.T) {
	// Props makes no network call — it works without a server.
	a := NewAnthropic("k", WithAnthropicModel("claude-sonnet-5-5"))
	p, err := a.Props(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if p.ModelID != "claude-sonnet-5-5" {
		t.Errorf("ModelID = %q, want claude-sonnet-5-5", p.ModelID)
	}
	if p.NCtx != 1_000_000 {
		t.Errorf("NCtx = %d, want 1000000", p.NCtx)
	}

	// The one live context-window exception.
	h := NewAnthropic("k", WithAnthropicModel("claude-haiku-4-5"))
	ph, _ := h.Props(context.Background())
	if ph.NCtx != 200_000 {
		t.Errorf("haiku-4-5 NCtx = %d, want 200000", ph.NCtx)
	}
}

func TestAnthropicChatStreamText(t *testing.T) {
	srv := anthropictest.NewServer(anthropictest.TextTurn("Hello there.", 12, 4))
	defer srv.Close()
	a := newTestAnthropic(t, srv)

	content, _, done := collectStream(t, a, ChatRequest{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if content != "Hello there." {
		t.Errorf("content = %q, want %q", content, "Hello there.")
	}
	if done.Usage == nil {
		t.Fatal("no usage on Done delta")
	}
	if done.Usage.PromptTokens != 12 || done.Usage.CompletionTokens != 4 || done.Usage.TotalTokens != 16 {
		t.Errorf("usage = %+v, want {12 4 16}", *done.Usage)
	}
}

func TestAnthropicChatStreamThinking(t *testing.T) {
	srv := anthropictest.NewServer(anthropictest.ThinkingTurn("Let me think...", "The answer is 42.", 20, 10))
	defer srv.Close()
	a := newTestAnthropic(t, srv)

	content, reasoning, _ := collectStream(t, a, ChatRequest{Messages: []Message{{Role: RoleUser, Content: "q"}}})
	if reasoning != "Let me think..." {
		t.Errorf("reasoning = %q", reasoning)
	}
	if content != "The answer is 42." {
		t.Errorf("content = %q", content)
	}
}

func TestAnthropicChatStreamToolCall(t *testing.T) {
	srv := anthropictest.NewServer(anthropictest.ToolUseTurn("toolu_1", "get_weather", `{"location":"Paris"}`, 15, 8))
	defer srv.Close()
	a := newTestAnthropic(t, srv)

	_, _, done := collectStream(t, a, ChatRequest{
		Messages: []Message{{Role: RoleUser, Content: "weather in Paris?"}},
		Tools:    []ToolDef{{Name: "get_weather", Description: "Get weather", Parameters: json.RawMessage(`{"type":"object"}`)}},
	})
	if len(done.ToolCalls) != 1 {
		t.Fatalf("want 1 tool call, got %d", len(done.ToolCalls))
	}
	tc := done.ToolCalls[0]
	if tc.ID != "toolu_1" || tc.Function.Name != "get_weather" || tc.Function.Arguments != `{"location":"Paris"}` {
		t.Errorf("tool call = %+v", tc)
	}
}

// TestAnthropicRequestTranslation is the key correctness test: the OpenAI-shaped
// messages must become the Messages API shape — system lifted out, tool calls as
// tool_use, tool results as tool_result in a user message, adjacent same-role merged,
// and no temperature (rejected with thinking on).
func TestAnthropicRequestTranslation(t *testing.T) {
	srv := anthropictest.NewServer(anthropictest.TextTurn("ok", 5, 1))
	defer srv.Close()
	a := newTestAnthropic(t, srv)

	req := ChatRequest{
		Messages: []Message{
			{Role: RoleSystem, Content: "You are a test."},
			{Role: RoleUser, Content: "weather?"},
			{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "toolu_1", Type: "function", Function: FunctionCall{Name: "get_weather", Arguments: `{"location":"Paris"}`}}}},
			{Role: RoleTool, ToolCallID: "toolu_1", Content: "72F"},
			{Role: RoleUser, Content: "thanks"},
		},
		Tools: []ToolDef{{Name: "get_weather", Description: "Get weather", Parameters: json.RawMessage(`{"type":"object","properties":{"location":{"type":"string"}}}`)}},
	}
	_, _, _ = collectStream(t, a, req)

	raw := srv.LastRequest()
	if raw == nil {
		t.Fatal("no request captured")
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}

	if body["system"] != "You are a test." {
		t.Errorf("system = %v, want lifted to top level", body["system"])
	}
	if _, ok := body["temperature"]; ok {
		t.Error("temperature must not be sent (rejected with thinking on)")
	}
	if _, ok := body["thinking"]; !ok {
		t.Error("thinking block missing from request")
	}
	if _, ok := body["tools"]; !ok {
		t.Error("tools missing from request")
	}

	msgs, _ := body["messages"].([]any)
	// After merging, the trailing user "thanks" folds into the tool_result user turn:
	// [user "weather?"], [assistant tool_use], [user: tool_result + "thanks"].
	if len(msgs) != 3 {
		t.Fatalf("want 3 messages after merge, got %d: %v", len(msgs), msgs)
	}
	if role := msgRole(msgs[0]); role != "user" {
		t.Errorf("msg[0] role = %q, want user", role)
	}
	if role := msgRole(msgs[1]); role != "assistant" {
		t.Errorf("msg[1] role = %q, want assistant", role)
	}
	if bt := firstBlockType(msgs[1]); bt != "tool_use" {
		t.Errorf("msg[1] first block = %q, want tool_use", bt)
	}
	if role := msgRole(msgs[2]); role != "user" {
		t.Errorf("msg[2] role = %q, want user", role)
	}
	if bt := firstBlockType(msgs[2]); bt != "tool_result" {
		t.Errorf("msg[2] first block = %q, want tool_result", bt)
	}
}

func msgRole(m any) string {
	mm, _ := m.(map[string]any)
	r, _ := mm["role"].(string)
	return r
}

func firstBlockType(m any) string {
	mm, _ := m.(map[string]any)
	content, _ := mm["content"].([]any)
	if len(content) == 0 {
		return ""
	}
	b, _ := content[0].(map[string]any)
	t, _ := b["type"].(string)
	return t
}

func TestToAnthropicMessagesMerge(t *testing.T) {
	sys, out, err := toAnthropicMessages([]Message{
		{Role: RoleSystem, Content: "sys1"},
		{Role: RoleSystem, Content: "sys2"},
		{Role: RoleUser, Content: "a"},
		{Role: RoleUser, Content: "b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sys != "sys1\n\nsys2" {
		t.Errorf("system = %q, want the two system messages joined", sys)
	}
	if len(out) != 1 {
		t.Fatalf("want 1 merged user message, got %d", len(out))
	}
	if out[0].Role != "user" || len(out[0].Content) != 2 {
		t.Errorf("merge failed: %+v", out[0])
	}
}

func TestToAnthropicMessagesEmptyAssistantDropped(t *testing.T) {
	// An assistant message with no text and no tool calls has nothing to send.
	_, out, err := toAnthropicMessages([]Message{
		{Role: RoleUser, Content: "hi"},
		{Role: RoleAssistant, Content: ""},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 {
		t.Fatalf("want 1 message (empty assistant dropped), got %d", len(out))
	}
}
