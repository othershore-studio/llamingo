// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package httpapi

import (
	"strings"
	"testing"

	"github.com/othershore-studio/llamingo/internal/backend"
	"github.com/othershore-studio/llamingo/internal/store"
)

// A Claude connection audits its own history: the tool trail must come back as a tool_use
// message + the tool's REAL result as a tool_result before the answer, with the answer's
// image markdown stripped (llaminGO appended that link, not the model) and reasoning dropped.
func TestMessagesWithToolHistory(t *testing.T) {
	entries := []store.Entry{
		{Kind: store.KindMessage, Role: "user", Content: "draw a cat"},
		{Kind: store.KindReasoning, Content: "let me think about this"},
		{Kind: store.KindToolCall, ID: "e1", Name: "generate_image", Content: `{"prompt":"a cat"}`, Result: "Image generated with DreamShaperXL: ![generated image](attachments/cat.png)"},
		{Kind: store.KindMessage, Role: "assistant", Content: "Here's a cat ![generated image](attachments/cat.png)"},
	}
	msgs := messagesWithToolHistory(entries, nil)

	var sawUser, sawToolUse, sawRealResult, answerStripped bool
	for _, m := range msgs {
		switch {
		case m.Role == backend.RoleUser && m.Content == "draw a cat":
			sawUser = true
		case m.Role == backend.RoleAssistant && len(m.ToolCalls) == 1 && m.ToolCalls[0].Function.Name == "generate_image":
			sawToolUse = true
		case m.Role == backend.RoleTool && strings.Contains(m.Content, "DreamShaperXL"):
			sawRealResult = true // the tool's real result, not the placeholder
		case m.Role == backend.RoleAssistant && m.Content == "Here's a cat":
			answerStripped = true // the answer's image markdown is removed (not a marker)
		}
		if strings.Contains(m.Content, "let me think") {
			t.Error("reasoning leaked into the prompt")
		}
	}
	if !sawUser {
		t.Error("user message missing")
	}
	if !sawToolUse {
		t.Error("want a tool_use assistant message for generate_image")
	}
	if !sawRealResult {
		t.Error("want the real tool result in the tool_result, not the placeholder")
	}
	if !answerStripped {
		t.Error("the answer's image markdown must be stripped (llaminGO appended it, not the model)")
	}
}

// A summary shadows the turns it covers, including their tool trail.
func TestMessagesWithToolHistorySkipsShadowed(t *testing.T) {
	entries := []store.Entry{
		{ID: "m0", Kind: store.KindMessage, Role: "user", Content: "old q"},
		{Kind: store.KindToolCall, ID: "e0", Name: "get_forecast", Content: "{}", Result: "old result"},
		{ID: "m2", Kind: store.KindMessage, Role: "assistant", Content: "old a"},
		{Kind: store.KindSummary, Content: "they discussed the weather", CoversFrom: "m0", CoversTo: "m2"},
		{Kind: store.KindMessage, Role: "user", Content: "new q"},
	}
	msgs := messagesWithToolHistory(entries, nil)
	for _, m := range msgs {
		if strings.Contains(m.Content, "old a") || strings.Contains(m.Content, "old q") || strings.Contains(m.Content, "old result") {
			t.Errorf("shadowed turn leaked: %q", m.Content)
		}
		if len(m.ToolCalls) > 0 {
			t.Error("a shadowed turn's tool call was re-emitted")
		}
	}
}

// toolExchangesFrom pairs each tool call with its result by tool-call id, in call order.
func TestToolExchangesFrom(t *testing.T) {
	out := []backend.Message{
		{Role: backend.RoleUser, Content: "cat + weather"},
		{Role: backend.RoleAssistant, ToolCalls: []backend.ToolCall{
			{ID: "t1", Function: backend.FunctionCall{Name: "generate_image", Arguments: `{"prompt":"cat"}`}},
			{ID: "t2", Function: backend.FunctionCall{Name: "get_forecast", Arguments: `{"location":"Quito"}`}},
		}},
		{Role: backend.RoleTool, ToolCallID: "t1", Content: "Image generated: ![](attachments/c.png)"},
		{Role: backend.RoleTool, ToolCallID: "t2", Content: `{"temp":12}`},
		{Role: backend.RoleAssistant, Content: "done"},
	}
	ex := toolExchangesFrom(out)
	if len(ex) != 2 {
		t.Fatalf("want 2 exchanges, got %d", len(ex))
	}
	if ex[0].name != "generate_image" || !strings.Contains(ex[0].result, "attachments/c.png") {
		t.Errorf("exchange 0 = %+v", ex[0])
	}
	if ex[1].name != "get_forecast" || !strings.Contains(ex[1].result, `"temp":12`) {
		t.Errorf("exchange 1 = %+v", ex[1])
	}
}

// Regression: for the Claude backend the loop's output begins with the projected history
// (messagesWithToolHistory re-emits prior tool_use/tool_result). The post-loop assembly must
// look only at THIS turn's messages — else prior exchanges get re-persisted into the current
// turn and a prior image (a cat) leaks into a later answer (a news turn). turnMessages is the
// boundary: everything past the base request.
func TestTurnMessagesExcludesProjectedHistory(t *testing.T) {
	base := []backend.Message{
		{Role: backend.RoleUser, Content: "draw a cat"},
		{Role: backend.RoleAssistant, ToolCalls: []backend.ToolCall{
			{ID: "h_cat", Function: backend.FunctionCall{Name: "generate_image", Arguments: `{"prompt":"a cat"}`}},
		}},
		{Role: backend.RoleTool, ToolCallID: "h_cat", Content: "Image generated: ![generated image](attachments/cat.png)"},
		{Role: backend.RoleAssistant, Content: "here's a cat"},
		{Role: backend.RoleUser, Content: "get the news"}, // THIS turn's user message
	}
	baseLen := len(base)
	out := append(append([]backend.Message{}, base...),
		backend.Message{Role: backend.RoleAssistant, ToolCalls: []backend.ToolCall{
			{ID: "n1", Function: backend.FunctionCall{Name: "latest_news", Arguments: ""}},
		}},
		backend.Message{Role: backend.RoleTool, ToolCallID: "n1", Content: `{"items":[]}`},
		backend.Message{Role: backend.RoleAssistant, Content: "here are the headlines"},
	)

	turn := turnMessages(out, baseLen)

	// Persist side: only this turn's latest_news, never the prior cat/forecast exchanges.
	ex := toolExchangesFrom(turn)
	if len(ex) != 1 || ex[0].name != "latest_news" {
		t.Fatalf("want only this turn's latest_news exchange, got %+v", ex)
	}
	// Image side: the prior cat's tool_result is behind the base cut, so RecoverToolImages
	// (which scans these messages) can't surface it into the news answer.
	for _, m := range turn {
		if m.Role == backend.RoleTool && strings.Contains(m.Content, "![") {
			t.Errorf("a history image leaked into this turn's messages: %q", m.Content)
		}
	}
}

func TestBackendKeepsToolHistory(t *testing.T) {
	claude := &Server{be: backend.NewSwitch(backend.NewAnthropic("k"))}
	if !claude.backendKeepsToolHistory() {
		t.Error("Claude backend should keep tool history")
	}
	llama := &Server{be: backend.New("http://x:8080")}
	if llama.backendKeepsToolHistory() {
		t.Error("llama backend should not keep tool history")
	}
}
