// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package httpapi_test

import (
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/othershore-studio/llamingo/internal/backend"
	"github.com/othershore-studio/llamingo/internal/httpapi"
	"github.com/othershore-studio/llamingo/internal/mcp"
	"github.com/othershore-studio/llamingo/internal/store"
)

// Opening Settings (GET /api/mcp) must not block on connecting a dead global server:
// the list renders immediately from config, the connect runs in the background, and the
// server shows "connecting" until it resolves. Regression for the "Settings takes forever
// to open" hang.
func TestMCPServersViewNonBlocking(t *testing.T) {
	// A global MCP server that accepts the connection but stalls — connecting would block.
	// It self-terminates (short cap) so test cleanup never waits long.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(1500 * time.Millisecond):
		}
	}))
	defer srv.Close()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := mcp.SaveServers(filepath.Join(st.Root(), "mcp.json"), map[string]mcp.ServerConfig{
		"stalled": {URL: srv.URL, Type: "http"},
	}); err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(httpapi.New(backend.New("http://unused.invalid"), st))
	t.Cleanup(api.Close)

	start := time.Now()
	var got mcpResp
	getJSONInto(t, api.URL+"/api/mcp", &got)
	if elapsed := time.Since(start); elapsed > 800*time.Millisecond {
		t.Errorf("GET /api/mcp took %v; it must not block on connecting a dead server", elapsed)
	}

	var found bool
	for _, s := range got.Servers {
		if s.Name == "stalled" {
			found = true
			if s.Status != "connecting" {
				t.Errorf("stalled server status = %q, want connecting (background connect still in flight)", s.Status)
			}
		}
	}
	if !found {
		t.Error("stalled server not listed")
	}
}

// A global server that can't be reached settles to "unreachable" once the background
// connect fails — so the Settings chip resolves rather than spinning forever.
func TestMCPStatusResolvesUnreachable(t *testing.T) {
	// A listener opened then closed → connecting is refused, so the connect fails fast.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := mcp.SaveServers(filepath.Join(st.Root(), "mcp.json"), map[string]mcp.ServerConfig{
		"gone": {URL: "http://" + addr + "/mcp", Type: "http"},
	}); err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(httpapi.New(backend.New("http://unused.invalid"), st))
	t.Cleanup(api.Close)

	deadline := time.Now().Add(3 * time.Second)
	for {
		var got mcpResp
		getJSONInto(t, api.URL+"/api/mcp", &got)
		status := ""
		for _, s := range got.Servers {
			if s.Name == "gone" {
				status = s.Status
			}
		}
		if status == "unreachable" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("status did not settle to unreachable (last = %q)", status)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
