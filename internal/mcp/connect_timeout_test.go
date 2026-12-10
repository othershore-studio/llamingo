// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package mcp_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/othershore-studio/llamingo/internal/mcp"
)

// A powered-off or moved-away HTTP MCP server must not hang the connect handshake:
// a context deadline bounds Add (initialize + tools/list), so the caller fails fast
// and skips the server instead of freezing. This is what keeps opening Settings from
// hanging on a dead server — httpapi.connectGlobalServers wraps each Add in a timeout.
func TestRegistryAddBoundedByContext(t *testing.T) {
	// The handler stalls past the connect deadline so Add must time out, but it
	// self-terminates (either when the client's request context is cancelled, or after
	// a short cap) so httptest.Server.Close never waits on it — the test can't hang.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	}))
	defer srv.Close()

	c := mcp.NewHTTPClient(srv.URL, nil)
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := mcp.NewRegistry(nil).Add(ctx, mcp.Server{
		Name:   "dead",
		Scope:  mcp.ScopeGlobal,
		Config: mcp.ServerConfig{Type: "http", URL: srv.URL},
	}, c)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("Add to a stalled server should fail once the connect deadline passes, not hang")
	}
	if elapsed > 800*time.Millisecond {
		t.Errorf("Add took %v; the 200ms context deadline should bound it, not wait on the server", elapsed)
	}
}
