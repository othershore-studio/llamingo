// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/othershore-studio/llamingo/internal/backend"
	"github.com/othershore-studio/llamingo/internal/debuglog"
	"github.com/othershore-studio/llamingo/internal/mcp"
)

// abortingBackend streams some reasoning, then fails mid-generation — the shape of a
// lost-in-thought abort, where the wall-clock watchdog cancels and ChatStream returns
// an error before the turn ever finishes.
type abortingBackend struct{}

func (abortingBackend) Props(context.Context) (backend.Props, error) {
	return backend.Props{NCtx: 4096}, nil
}
func (abortingBackend) Tokenize(context.Context, string) (int, error) { return 1, nil }
func (abortingBackend) ApplyTemplate(context.Context, []backend.Message) (string, error) {
	return "", nil
}
func (abortingBackend) ChatStream(_ context.Context, _ backend.ChatRequest, fn func(backend.Delta) error) error {
	_ = fn(backend.Delta{Reasoning: "and another thought and another and never stopping "})
	return fmt.Errorf("llama: the model got lost in thought — it ran for 5m0s without finishing")
}

// On an aborted turn the loop records the partial (garbled) response — content plus the
// reasoning that caused the stall — under the request's exchange id, so the most useful
// turn to analyze isn't lost with only the request logged. (The old behaviour returned
// on the error before recording anything.)
func TestLoopLogsAbortedResponse(t *testing.T) {
	dir := t.TempDir()
	ctx := debuglog.With(context.Background(), &debuglog.Sink{Dir: dir})

	msgs := []backend.Message{{Role: backend.RoleUser, Content: "translate this document"}}
	if _, err := mcp.Run(ctx, abortingBackend{}, mcp.NewRegistry(nil), msgs, nil, 8, nil); err == nil {
		t.Fatal("expected the aborting backend to surface an error")
	}

	matches, _ := filepath.Glob(filepath.Join(dir, "LLAMA-RESPONSE-*.json"))
	if len(matches) != 1 {
		t.Fatalf("want exactly 1 LLAMA-RESPONSE record on abort, got %d", len(matches))
	}
	b, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	var rec struct {
		Payload map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Payload["aborted"] != true {
		t.Errorf("aborted response record should carry aborted:true, got %v", rec.Payload)
	}
	if r, _ := rec.Payload["reasoning"].(string); !strings.Contains(r, "never stopping") {
		t.Errorf("aborted response should capture the stalled reasoning, got %q", r)
	}
}
