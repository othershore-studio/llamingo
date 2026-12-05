// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package httpapi_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/othershore-studio/llamingo/internal/backend"
	"github.com/othershore-studio/llamingo/internal/httpapi"
	"github.com/othershore-studio/llamingo/internal/lcpptest"
	"github.com/othershore-studio/llamingo/internal/store"
)

// TestActivateSwitchesEngineToAnthropic drives the live connection switch from the
// local llama backend to the Anthropic API over the HTTP API, and asserts the switch
// rebuilt the engine (the active URL becomes the Anthropic base) and persisted the
// choice (the surfaced active connection reports backend=anthropic + the model).
func TestActivateSwitchesEngineToAnthropic(t *testing.T) {
	llama := lcpptest.NewServer()
	defer llama.Close()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	be := backend.New(llama.URL, backend.WithHTTPClient(llama.Client()))
	api := httptest.NewServer(httpapi.New(be, st))
	defer api.Close()

	// Activate a Claude connection (no URL — the API base defaults).
	activate(t, api.URL, map[string]any{
		"id": "c1", "backend": "anthropic", "token": "sk-test", "model": "claude-sonnet-5-5",
	}, http.StatusNoContent)

	// The live backend is now Anthropic, and the active connection reflects it.
	var conns struct {
		ActiveURL   string `json:"activeUrl"`
		Connections []struct {
			Backend string `json:"backend"`
			Model   string `json:"model"`
		} `json:"connections"`
	}
	getJSON(t, api.URL+"/api/connections", &conns)
	if conns.ActiveURL != "https://api.anthropic.com" {
		t.Errorf("activeUrl = %q, want the Anthropic base", conns.ActiveURL)
	}
	if len(conns.Connections) == 0 {
		t.Fatal("no connections returned")
	}
	if conns.Connections[0].Backend != "anthropic" || conns.Connections[0].Model != "claude-sonnet-5-5" {
		t.Errorf("active connection = %+v, want backend=anthropic model=claude-sonnet-5-5", conns.Connections[0])
	}
}

func TestActivateAnthropicWithoutKeyIs400(t *testing.T) {
	llama := lcpptest.NewServer()
	defer llama.Close()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	be := backend.New(llama.URL, backend.WithHTTPClient(llama.Client()))
	api := httptest.NewServer(httpapi.New(be, st))
	defer api.Close()

	activate(t, api.URL, map[string]any{"id": "c1", "backend": "anthropic"}, http.StatusBadRequest)
}

func activate(t *testing.T, base string, body map[string]any, wantStatus int) {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(base+"/api/connections/activate", "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != wantStatus {
		msg, _ := io.ReadAll(resp.Body)
		t.Fatalf("activate status = %d, want %d: %s", resp.StatusCode, wantStatus, msg)
	}
}

func getJSON(t *testing.T, url string, out any) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d", url, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
}
