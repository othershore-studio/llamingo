// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package backend_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/othershore-studio/llamingo/internal/backend"
	"github.com/othershore-studio/llamingo/internal/debuglog"
)

// The debug log now records the RAW request the backend actually sends, so the
// sampler (temperature, min_p) appears — the old loop-layer reconstruction logged
// only messages/tools and dropped it. The record lands under the exchange id the
// loop sets (so it pairs with the response).
func TestChatStreamLogsRawRequestWithSampler(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	be := backend.New(srv.URL, backend.WithHTTPClient(srv.Client()))
	temp, minP := 0.2, 0.05
	be.SetSampling(&temp, &minP)

	dir := t.TempDir()
	ctx := debuglog.WithExchangeID(debuglog.With(context.Background(), &debuglog.Sink{Dir: dir, Full: true}), "ex1")
	msg := backend.ChatRequest{Messages: []backend.Message{{Role: backend.RoleUser, Content: "hi"}}}
	if err := be.ChatStream(ctx, msg, func(backend.Delta) error { return nil }); err != nil {
		t.Fatal(err)
	}

	b, err := os.ReadFile(filepath.Join(dir, "LLAMA-REQUEST-ex1.json"))
	if err != nil {
		t.Fatalf("raw request not logged: %v", err)
	}
	var rec struct {
		Payload map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Payload["temperature"] != 0.2 {
		t.Errorf("logged temperature = %v, want 0.2 (the sampler must be in the raw request)", rec.Payload["temperature"])
	}
	if rec.Payload["min_p"] != 0.05 {
		t.Errorf("logged min_p = %v, want 0.05", rec.Payload["min_p"])
	}
	if _, ok := rec.Payload["messages"]; !ok {
		t.Error("the logged raw request should still include the messages")
	}
}

// Debug off → no files written (the backend's Record is a no-op without a sink).
func TestChatStreamNoLogWhenDebugOff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	be := backend.New(srv.URL, backend.WithHTTPClient(srv.Client()))
	msg := backend.ChatRequest{Messages: []backend.Message{{Role: backend.RoleUser, Content: "hi"}}}
	// No sink in the context → nothing recorded, and no panic.
	if err := be.ChatStream(context.Background(), msg, func(backend.Delta) error { return nil }); err != nil {
		t.Fatal(err)
	}
}
