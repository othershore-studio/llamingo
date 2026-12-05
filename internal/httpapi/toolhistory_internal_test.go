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

// A Claude connection audits its own history: the tool trail must come back as a
// tool_use message + a placeholder tool_result before the answer, with image markdown
// kept (not neutralized) and reasoning dropped — so the model sees its answer was
// tool-backed instead of flagging it as an unsupported claim.
func TestMessagesWithToolHistory(t *testing.T) {
	entries := []store.Entry{
		{Kind: store.KindMessage, Role: "user", Content: "draw a cat"},
		{Kind: store.KindReasoning, Content: "let me think about this"},
		{Kind: store.KindToolCall, ID: "e1", Name: "generate_image", Content: `{"prompt":"a cat"}`},
		{Kind: store.KindMessage, Role: "assistant", Content: "Here's a cat ![generated image](attachments/cat.png)"},
	}
	msgs := messagesWithToolHistory(entries)

	var sawUser, sawToolUse, sawToolResult, sawImage bool
	for _, m := range msgs {
		switch {
		case m.Role == backend.RoleUser && m.Content == "draw a cat":
			sawUser = true
		case m.Role == backend.RoleAssistant && len(m.ToolCalls) == 1 && m.ToolCalls[0].Function.Name == "generate_image":
			sawToolUse = true
		case m.Role == backend.RoleTool && strings.Contains(m.Content, "not retained"):
			sawToolResult = true
		case m.Role == backend.RoleAssistant && strings.Contains(m.Content, "![generated image](attachments/cat.png)"):
			sawImage = true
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
	if !sawToolResult {
		t.Error("want a placeholder tool_result")
	}
	if !sawImage {
		t.Error("want the image markdown kept (not stripped) on the Claude path")
	}
}

// A summary shadows the turns it covers, including their tool trail.
func TestMessagesWithToolHistorySkipsShadowed(t *testing.T) {
	entries := []store.Entry{
		{Kind: store.KindMessage, Role: "user", Content: "old q"},
		{Kind: store.KindToolCall, ID: "e0", Name: "get_forecast", Content: "{}"},
		{Kind: store.KindMessage, Role: "assistant", Content: "old a"},
		{Kind: store.KindSummary, Content: "they discussed the weather", CoversFrom: "", CoversTo: ""},
		{Kind: store.KindMessage, Role: "user", Content: "new q"},
	}
	// Point the summary at the first two messages so it is the active one.
	entries[3].CoversFrom = entries[0].ID
	entries[3].CoversTo = entries[2].ID
	// Entry ids are needed for ActiveSummary's range match; assign simple ones.
	entries[0].ID, entries[2].ID = "m0", "m2"
	entries[3].CoversFrom, entries[3].CoversTo = "m0", "m2"

	msgs := messagesWithToolHistory(entries)
	for _, m := range msgs {
		if strings.Contains(m.Content, "old a") || strings.Contains(m.Content, "old q") {
			t.Errorf("shadowed turn leaked: %q", m.Content)
		}
		if len(m.ToolCalls) > 0 {
			t.Error("a shadowed turn's tool call was re-emitted")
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
