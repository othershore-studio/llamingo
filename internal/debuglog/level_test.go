// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package debuglog_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/othershore-studio/llamingo/internal/debuglog"
)

func readPayload(t *testing.T, dir, name string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	var rec struct {
		Payload map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatal(err)
	}
	return rec.Payload
}

// The DEFAULT (lean) level keeps the attributable metadata (sampler, etc.) and drops
// the bulky free-text (messages, tools, content); DEBUG keeps everything.
func TestRecordLevels(t *testing.T) {
	payload := map[string]any{
		"temperature":    0.8,
		"dry_multiplier": 0.8,
		"messages":       []any{"a long prompt"},
		"tools":          []any{map[string]any{"name": "x"}},
		"content":        "a long answer",
	}

	// Default: lean — metadata kept, bulk dropped.
	lean := t.TempDir()
	debuglog.Record(debuglog.With(context.Background(), &debuglog.Sink{Dir: lean, Full: false}),
		debuglog.ChannelLlama, debuglog.KindRequest, "ex1", payload)
	p := readPayload(t, lean, "LLAMA-REQUEST-ex1.json")
	if p["temperature"] != 0.8 || p["dry_multiplier"] != 0.8 {
		t.Errorf("default level dropped the sampler metadata: %v", p)
	}
	for _, k := range []string{"messages", "tools", "content"} {
		if _, ok := p[k]; ok {
			t.Errorf("default level should drop %q", k)
		}
	}

	// Debug: full — everything kept.
	full := t.TempDir()
	debuglog.Record(debuglog.With(context.Background(), &debuglog.Sink{Dir: full, Full: true}),
		debuglog.ChannelLlama, debuglog.KindRequest, "ex1", payload)
	pf := readPayload(t, full, "LLAMA-REQUEST-ex1.json")
	for _, k := range []string{"messages", "tools", "content", "temperature"} {
		if _, ok := pf[k]; !ok {
			t.Errorf("debug level should keep %q", k)
		}
	}
}
