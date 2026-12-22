// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Package httpapi exposes the core over one HTTP + SSE API — the single surface
// the web UI consumes, in the Wails desktop app and (v2) the gateway PWA alike.
// Keeping every UI a thin client of this API is what makes the desktop shell
// reversible. See docs/architecture.md → "The core and its three faces".
package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/othershore-studio/llamingo/internal/backend"
	"github.com/othershore-studio/llamingo/internal/contextbudget"
	"github.com/othershore-studio/llamingo/internal/debuglog"
	"github.com/othershore-studio/llamingo/internal/imagegen"
	"github.com/othershore-studio/llamingo/internal/mcp"
	"github.com/othershore-studio/llamingo/internal/permission"
	"github.com/othershore-studio/llamingo/internal/store"
	"github.com/othershore-studio/llamingo/internal/toolreply"
)

// Server is the HTTP handler for the core API.
type Server struct {
	be      backend.Backend
	st      *store.Store
	cfg     *store.Store // SERVER config (connections/Forge/MCP/settings); == st unless WithConfigStore — taita shares one central config store across its per-user cores
	mux     *http.ServeMux
	mode    string     // "local" (a client sidecar) or "server" (taita); see GET /api/mode
	taitaMu sync.Mutex // guards taita (relinkable at runtime via Settings)
	taita   *taitaLink // set → this local sidecar proxies a linked taita (serverproxy.go)

	// Agentic wiring: the tool loop's permission gate reaches the user over the
	// chat stream. The broker + prompter are app-wide; gates are per-conversation
	// so session grants don't leak across chats (see permission.go).
	broker   *broker
	prompter *ssePrompter
	grants   permission.GrantStore
	gates    map[string]*permission.Gate
	gatesMu  sync.Mutex

	// Global MCP servers are connected lazily and reused across chats; the registry
	// is rebuilt in place when the MCP config changes, so edits apply without an
	// app restart (see reloadGlobalServers).
	mcpMu         sync.Mutex
	mcpCond       *sync.Cond        // broadcasts when a background global connect finishes
	mcpGlobal     mcp.Registry      // connected global registry; nil until the first connect finishes
	mcpStatus     map[string]string // global server name -> "connecting"|"connected"|"unreachable"
	mcpConnecting bool              // a background global connect is in flight
	// Per-project MCP servers (from each project's own .mcp.json), keyed by the
	// project's working folder and invalidated by the file's mtime — so a project's
	// servers connect per project, and an edit applies without a restart.
	projectRegs map[string]*projectReg

	// Per-conversation set of files read via read_file, so write_file can enforce
	// read-before-overwrite within a chat (a new file is exempt). In-memory only.
	fileReadsMu sync.Mutex
	fileReads   map[string]map[string]bool
}

// Option configures a Server at construction; without any, it runs in "local"
// mode (a client's sidecar). taita passes ServerMode() for its per-user cores.
type Option func(*Server)

// ServerMode marks this core as a taita server rather than a local client's
// sidecar, surfaced at GET /api/mode so the shared web UI adapts (server =
// chat-only, no Projects, one server-owned chat list). See the memory note
// taita-build-plan → TWO CHAT LISTS.
func ServerMode() Option { return func(s *Server) { s.mode = "server" } }

// WithConfigStore points this core's SERVER CONFIG (connections, Forge, MCP,
// settings) at a store separate from its data (chat) store. taita passes one
// shared config store to every per-user core, so the whole server has a single,
// central, admin-owned configuration; without it, config lives in the data store
// — exactly today's single-user behavior. See docs/taita.md (config/data split).
func WithConfigStore(cs *store.Store) Option { return func(s *Server) { s.cfg = cs } }

// New wires the API over the given backend and store. Without options it is a
// local client sidecar; pass ServerMode() for a taita core.
func New(be backend.Backend, st *store.Store, opts ...Option) *Server {
	br := newBroker()
	s := &Server{
		be:          be,
		st:          st,
		cfg:         st,
		mode:        "local",
		mux:         http.NewServeMux(),
		broker:      br,
		prompter:    newSSEPrompter(br),
		grants:      permission.NewMemoryGrantStore(),
		gates:       map[string]*permission.Gate{},
		projectRegs: map[string]*projectReg{},
		fileReads:   map[string]map[string]bool{},
	}
	s.mcpCond = sync.NewCond(&s.mcpMu)
	for _, opt := range opts {
		opt(s)
	}
	// A linked taita persists in config (set via Settings); adopt it at startup,
	// unless an option already linked one (e.g. tests).
	if !s.taitaLinked() {
		if cfg, cerr := s.cfg.Config(); cerr == nil {
			s.setTaita(cfg.TaitaURL)
		}
	}
	// Wrap the backend so a saved connection can hot-swap the engine (the local
	// llama-server ↔ the Anthropic API) at runtime via /activate, and reconcile to
	// the active connection's engine at startup — the caller builds a llama backend
	// from the stored URL, which is right by default but wrong when the active
	// connection is a Claude one. Best-effort: a missing/invalid key leaves the
	// passed-in backend in place.
	sw := backend.NewSwitch(s.be)
	s.be = sw
	if cfg, cerr := s.cfg.Config(); cerr == nil && sw.Kind() != "anthropic" && isAnthropicBackend(cfg.Backend) {
		_ = sw.Activate(backend.ConnectionSpec{
			Kind: cfg.Backend, URL: cfg.URL, Token: cfg.Token, Model: cfg.Model,
			Temperature: cfg.Temperature, MinP: cfg.MinP,
		})
	}
	s.mux.HandleFunc("GET /api/props", s.handleProps)
	s.mux.HandleFunc("GET /api/mode", s.handleMode)
	s.mux.HandleFunc("GET /api/server/chats", s.handleServerChats)
	s.mux.HandleFunc("POST /api/server/chats", s.handleServerChats)
	s.mux.HandleFunc("GET /api/server/props", s.proxyServer(func(*http.Request) string { return "/api/props" }))
	s.mux.HandleFunc("GET /api/server/conversations/{id}", s.proxyServer(serverConvPath))
	s.mux.HandleFunc("PUT /api/server/conversations/{id}", s.proxyServer(serverConvPath))
	s.mux.HandleFunc("DELETE /api/server/conversations/{id}", s.proxyServer(serverConvPath))
	s.mux.HandleFunc("GET /api/server/conversations/{id}/budget", s.proxyServer(serverConvBudgetPath))
	s.mux.HandleFunc("GET /api/server/conversations/{id}/tools", s.proxyServer(serverConvToolsPath))
	s.mux.HandleFunc("PUT /api/server/conversations/{id}/tools", s.proxyServer(serverConvToolsPath))
	s.mux.HandleFunc("POST /api/server/chat/stream", s.proxyServer(func(*http.Request) string { return "/api/chat/stream" }))
	s.mux.HandleFunc("GET /api/server/memory", s.proxyServer(func(*http.Request) string { return "/api/memory" }))
	s.mux.HandleFunc("PUT /api/server/memory", s.proxyServer(func(*http.Request) string { return "/api/memory" }))
	s.mux.HandleFunc("POST /api/server/memory/ack", s.proxyServer(func(*http.Request) string { return "/api/memory/ack" }))
	s.mux.HandleFunc("GET /api/chats", s.handleListChats)
	s.mux.HandleFunc("POST /api/chats", s.handleNewChat)
	s.mux.HandleFunc("GET /api/projects", s.handleListProjects)
	s.mux.HandleFunc("POST /api/projects", s.handleNewProject)
	s.mux.HandleFunc("GET /api/projects/{id}/sessions", s.handleListSessions)
	s.mux.HandleFunc("POST /api/projects/{id}/sessions", s.handleNewSession)
	s.mux.HandleFunc("POST /api/compact", s.handleCompact)
	s.mux.HandleFunc("GET /api/memory", s.handleGetMemory)
	s.mux.HandleFunc("PUT /api/memory", s.handlePutMemory)
	s.mux.HandleFunc("POST /api/memory/ack", s.handleAckMemory)
	s.mux.HandleFunc("GET /api/conversations/{id}", s.handleGetConversation)
	s.mux.HandleFunc("GET /api/conversations/{id}/budget", s.handleGetBudget)
	s.mux.HandleFunc("PUT /api/conversations/{id}", s.handleRenameConversation)
	s.mux.HandleFunc("DELETE /api/conversations/{id}", s.handleDeleteConversation)
	s.mux.HandleFunc("GET /api/conversations/{id}/attachments/{name}", s.handleGetAttachment)
	s.mux.HandleFunc("POST /api/conversations/{id}/attachments", s.handleUploadAttachment)
	s.mux.HandleFunc("GET /api/settings", s.handleGetSettings)
	s.mux.HandleFunc("PUT /api/settings", s.handlePutSettings)
	s.mux.HandleFunc("GET /api/prefs", s.handleGetPrefs)
	s.mux.HandleFunc("PUT /api/prefs", s.handlePutPrefs)
	s.mux.HandleFunc("GET /api/autostart", s.handleGetAutostart)
	s.mux.HandleFunc("PUT /api/autostart", s.handlePutAutostart)
	s.mux.HandleFunc("GET /api/imagegen", s.handleGetImagegen)
	s.mux.HandleFunc("PUT /api/imagegen", s.handlePutImagegen)
	s.mux.HandleFunc("POST /api/imagegen/fetch", s.handleFetchImagegen)
	s.mux.HandleFunc("GET /api/conversations/{id}/tools", s.handleGetConversationTools)
	s.mux.HandleFunc("PUT /api/conversations/{id}/tools", s.handlePutConversationTools)
	s.mux.HandleFunc("GET /api/mcp", s.handleGetMCP)
	s.mux.HandleFunc("PUT /api/mcp", s.handlePutMCP)
	s.mux.HandleFunc("GET /api/project", s.handleGetProject)
	s.mux.HandleFunc("GET /api/project/status", s.handleGetProjectStatus)
	s.mux.HandleFunc("PUT /api/project", s.handlePutProject)
	s.mux.HandleFunc("GET /api/connections", s.handleGetConnections)
	s.mux.HandleFunc("PUT /api/connections", s.handlePutConnections)
	s.mux.HandleFunc("POST /api/connections/activate", s.handleActivateConnection)
	s.mux.HandleFunc("POST /api/chat/stream", s.handleChatStream)
	s.mux.HandleFunc("POST /api/permission/{id}", s.handlePermission)
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// GET /api/props — the honest connect handshake.
func (s *Server) handleProps(w http.ResponseWriter, r *http.Request) {
	p, err := s.be.Props(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"model": modelDisplayName(p.ModelID, p.ModelAlias), "nCtx": p.NCtx, "thinkingSupported": thinkingSupported(p.ChatTemplate), "vision": p.Vision})
}

// GET /api/mode — whether this core is a local client sidecar ("local") or a
// taita server ("server"). Backend-independent (unlike /api/props), so the shared
// web UI can pick its layout even when the model is down. See taita-build-plan.
func (s *Server) handleMode(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"mode": s.mode, "serverLinked": s.taitaLinked()})
}

// thinkingSupported reports whether the model's chat template exposes an
// enable_thinking variable — i.e. whether a per-request thinking toggle actually
// does anything. A template-string check (data /props already returns); a
// render-diff probe against /apply-template is a stronger v2 upgrade.
func thinkingSupported(chatTemplate string) bool {
	return strings.Contains(chatTemplate, "enable_thinking")
}

// modelDisplayName prefers llama.cpp's --alias as a friendly name, falling back
// to the model file's base name. The alias is ignored when it just echoes the
// path (llama.cpp's default when --alias is unset) or is itself path-like.
func modelDisplayName(path, alias string) string {
	a := strings.TrimSpace(alias)
	if a != "" && a != path && a != baseModelName(path) && !strings.ContainsAny(a, "/\\") && !strings.HasSuffix(a, ".gguf") {
		return a
	}
	return baseModelName(path)
}

// baseModelName is the model file's name without its directory or .gguf suffix.
func baseModelName(path string) string {
	if i := strings.LastIndexAny(path, "/\\"); i >= 0 {
		path = path[i+1:]
	}
	return strings.TrimSuffix(path, ".gguf")
}

// GET /api/chats — the free chats, newest first.
func (s *Server) handleListChats(w http.ResponseWriter, r *http.Request) {
	chats, err := s.st.ListChats()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if chats == nil {
		chats = []store.ConversationMeta{}
	}
	writeJSON(w, chats)
}

// POST /api/chats {title} — create a free chat.
func (s *Server) handleNewChat(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	m, err := s.st.NewChat(body.Title)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, m)
}

// PUT /api/conversations/{id} {title} — rename a chat or session.
func (s *Server) handleRenameConversation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	title := strings.TrimSpace(body.Title)
	if title == "" {
		http.Error(w, "title is required", http.StatusBadRequest)
		return
	}
	if err := s.st.Rename(r.PathValue("id"), title); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// DELETE /api/conversations/{id} — delete a chat or session.
func (s *Server) handleDeleteConversation(w http.ResponseWriter, r *http.Request) {
	if err := s.st.Delete(r.PathValue("id")); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// GET /api/settings — the llama-server connection (url + token), the user's
// saved location, and the Forge image-server URL.
func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	rc, ok := s.be.(backend.Reconfigurable)
	if !ok {
		http.Error(w, "backend is not reconfigurable", http.StatusNotImplemented)
		return
	}
	cfg, _ := s.cfg.Config()
	writeJSON(w, map[string]any{"url": rc.BaseURL(), "token": rc.Token(), "location": cfg.Location, "forgeUrl": cfg.ForgeURL, "taitaUrl": cfg.TaitaURL, "logLevel": cfg.EffectiveLogLevel(), "userAgent": cfg.UserAgent, "fetchMaxChars": cfg.FetchMaxChars})
}

// PUT /api/settings {url, token, location, forgeUrl, debug} — persist and hot-swap
// the connection (the next /props poll reconnects) and save location, Forge URL, debug.
func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	rc, ok := s.be.(backend.Reconfigurable)
	if !ok {
		http.Error(w, "backend is not reconfigurable", http.StatusNotImplemented)
		return
	}
	var body struct {
		URL           string `json:"url"`
		Token         string `json:"token"`
		Location      string `json:"location"`
		ForgeURL      string `json:"forgeUrl"`
		TaitaURL      string `json:"taitaUrl"`
		LogLevel      string `json:"logLevel"`
		UserAgent     string `json:"userAgent"`
		FetchMaxChars int    `json:"fetchMaxChars"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Read-modify-write so any fields this form does not own survive a settings save.
	cfg, _ := s.cfg.Config()
	// The connection now lives in its own card (/api/connections); a Settings save
	// that omits the URL leaves the active connection untouched and updates only the
	// fields below. A URL is still honored (and hot-swapped) for back-compat.
	url := strings.TrimSpace(body.URL)
	if url != "" {
		cfg.URL = url
		cfg.Token = body.Token
	}
	cfg.Location = strings.TrimSpace(body.Location)
	cfg.ForgeURL = strings.TrimSpace(body.ForgeURL)
	cfg.TaitaURL = strings.TrimSpace(body.TaitaURL)
	cfg.LogLevel = strings.TrimSpace(body.LogLevel)
	cfg.Debug = false // superseded by LogLevel (cleared so the legacy bool can't override it)
	cfg.UserAgent = strings.TrimSpace(body.UserAgent)
	cfg.FetchMaxChars = body.FetchMaxChars
	if err := s.cfg.SetConfig(cfg); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if url != "" {
		rc.SetConnection(url, body.Token)
	}
	s.setTaita(cfg.TaitaURL) // relink the client's Server Chats (empty = unlink)
	w.WriteHeader(http.StatusNoContent)
}

// GET /api/projects — the known projects, newest first.
func (s *Server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	ps, err := s.st.ListProjects()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if ps == nil {
		ps = []store.ProjectMeta{}
	}
	writeJSON(w, ps)
}

// POST /api/projects {path, title} — open a working folder as a project.
// Idempotent: re-opening the same path returns the existing project.
func (s *Server) handleNewProject(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path  string `json:"path"`
		Title string `json:"title"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(body.Path) == "" {
		http.Error(w, "path is required", http.StatusBadRequest)
		return
	}
	m, err := s.st.OpenProject(body.Path, body.Title)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, m)
}

// GET /api/projects/{id}/sessions — a project's sessions, newest first.
func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.st.ListSessions(store.ProjectID(r.PathValue("id")))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if sessions == nil {
		sessions = []store.ConversationMeta{}
	}
	writeJSON(w, sessions)
}

// POST /api/projects/{id}/sessions {title} — create a session in a project.
func (s *Server) handleNewSession(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	m, err := s.st.NewSession(store.ProjectID(r.PathValue("id")), body.Title)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, m)
}

// GET /api/conversations/{id} — the conversation's entries in log order, for
// the UI to render when a chat is opened.
func (s *Server) handleGetConversation(w http.ResponseWriter, r *http.Request) {
	entries, err := s.st.LoadConversation(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if entries == nil {
		entries = []store.Entry{}
	}
	writeJSON(w, entries)
}

// GET /api/conversations/{id}/budget — the honest context budget for the chat's
// CURRENT state, with no new turn: memory + the projected history, tokenized by
// the backend. This is what lets the status bar show usage before the first
// message and again when a chat is reopened, not only after a turn's `done`. It
// mirrors handleChatStream's pre-turn estimate, so (as there) tool schemas aren't
// counted — the authoritative correction only lands once a turn actually runs.
func (s *Server) handleGetBudget(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// ?fresh=1 forces a re-meter (e.g. the chat's active tools just changed),
	// ignoring the persisted last-turn count. Otherwise a chat that has had a turn
	// shows that authoritative, tool-inclusive count straight from meta — no
	// re-metering, no MCP connection.
	if r.URL.Query().Get("fresh") == "" {
		if b, ok, err := s.st.ConversationBudget(id); err == nil && ok {
			writeJSON(w, map[string]any{"used": b.Used, "nCtx": b.NCtx, "level": b.Level})
			return
		}
	}
	// A fresh chat has no turn yet: meter the baseline it would start from —
	// memory + the local system tools (no MCP, so opening connects nothing) + the
	// (empty) history — so usage shows before the first message, tools included.
	prior, err := s.st.LoadConversation(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	messages := s.priorMessages(id, prior)
	bud, err := contextbudget.New(s.be).Estimate(r.Context(), s.segmentsFor(id, messages, s.budgetTools(id)))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"used": bud.Used(), "nCtx": bud.NCtx, "level": string(bud.Level())})
}

// POST /api/chat/stream {id, content} — the core is the source of truth for
// history: it loads the conversation's log, appends this turn's user message,
// streams the reply as SSE ("reasoning" and "delta" chunks, then "done" with
// the honest budget), and appends the assistant reply. The client sends only
// the new turn. Reasoning ("thinking") streams live and is persisted as a
// reasoning entry (shown when a chat is reopened) but kept out of the prompt —
// see store.AppendAssistant and store.Project.
func (s *Server) handleChatStream(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID       string   `json:"id"`
		Content  string   `json:"content"`
		Images   []string `json:"images"`   // attachment names (already uploaded) the user attached as vision input
		Thinking *bool    `json:"thinking"` // nil → leave the server default; set → chat_template_kwargs.enable_thinking
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	prior, err := s.st.LoadConversation(body.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if _, err := s.st.AppendUserMessage(body.ID, body.Content, body.Images); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Give a fresh conversation a tentative name from its first message (no-op once
	// named). Best-effort — a title hiccup must not fail the turn.
	_ = s.st.MaybeAutoTitle(body.ID, body.Content)
	userMsg := backend.Message{Role: backend.RoleUser, Content: body.Content}
	if len(body.Images) > 0 {
		userMsg.Images = s.loadInputImages(body.ID, body.Images) // load the attached images' bytes for the vision model
	}
	messages := append(s.priorMessages(body.ID, prior), userMsg)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	// Tell an nginx-family reverse proxy (incl. Nginx Proxy Manager / openresty) not
	// to buffer this response — SSE must stream, or a buffered + idle stream is dropped
	// on the proxy's read-timeout, taking a pending permission prompt with it. The proxy
	// still needs HTTP/1.1 upstream to stream at all; see docs/taita.md.
	w.Header().Set("X-Accel-Buffering", "no")

	bld := contextbudget.New(s.be)
	segs := s.segmentsFor(body.ID, messages, nil)
	bud, err := bld.Estimate(r.Context(), segs)
	if err != nil {
		writeEvent(w, flusher, "error", map[string]any{"error": err.Error()})
		return
	}

	// Auto-compact before the turn when the projected prompt is full, then
	// rebuild the prompt on the folded log and re-meter.
	if shouldAutoCompact(bud) {
		if res, cerr := s.compactConversation(r.Context(), body.ID); cerr == nil && res.Folded > 0 {
			if entries, lerr := s.st.LoadConversation(body.ID); lerr == nil {
				messages = s.priorMessages(body.ID, entries)
				segs = s.segmentsFor(body.ID, messages, nil)
				if b, eerr := bld.Estimate(r.Context(), segs); eerr == nil {
					bud = b
				}
				writeEvent(w, flusher, "compacted", map[string]any{"folded": res.Folded, "saved": res.Saved, "summary": res.Summary})
			}
		}
	}

	// Drive the client-owned tool loop instead of a bare completion: the model
	// may call tools (write_memory now; image gen / MCP servers later), each
	// mediated by this conversation's permission gate. The emitter in the context
	// lets the gate surface a consent prompt on this very SSE stream, and the
	// answer returns on POST /api/permission/{id} (see permission.go).
	emit := func(event string, data any) { writeEvent(w, flusher, event, data) }
	ctx := withEmitter(r.Context(), emit)
	// Debug mode: tee this turn's raw llama/Forge/tool payloads into the chat's
	// own logs/ folder (see internal/debuglog). Off unless the setting is on.
	if cfg, _ := s.cfg.Config(); cfg.EffectiveLogLevel() != "" {
		if dir, derr := s.st.LogDir(body.ID); derr == nil {
			ctx = debuglog.With(ctx, &debuglog.Sink{Dir: dir, Full: cfg.EffectiveLogLevel() == "debug"})
		}
	}
	reg := s.registryFor(body.ID)

	// The thinking toggle maps to the model's chat template: when the client sets
	// it, pass enable_thinking so the user controls reasoning per turn rather than
	// inheriting the server default. Omitted when unset.
	var kwargs map[string]any
	if body.Thinking != nil {
		kwargs = map[string]any{"enable_thinking": *body.Thinking}
	}

	var think strings.Builder
	var timings *backend.Timings
	// mcp.Run appends this turn's assistant/tool messages onto the base request and returns
	// the whole slice; keep the base length so the post-loop assembly looks only at what THIS
	// turn produced. For the Claude backend the base now carries prior turns' tool_use/
	// tool_result (messagesWithToolHistory), so scanning the whole output would re-persist old
	// exchanges and re-surface a prior image (a cat leaking into a later news answer).
	baseMsgs := bld.Messages(segs)
	baseLen := len(baseMsgs)
	out, runErr := mcp.Run(ctx, s.be, reg, baseMsgs, func(d backend.Delta) error {
		if d.Reasoning != "" {
			think.WriteString(d.Reasoning)
			emit("reasoning", map[string]any{"content": d.Reasoning})
		}
		if d.Content != "" {
			emit("delta", map[string]any{"content": d.Content})
		}
		if d.Done {
			for _, tc := range d.ToolCalls {
				emit("tool_call", map[string]any{"name": tc.Function.Name, "arguments": tc.Function.Arguments})
			}
		}
		if d.Usage != nil && d.Usage.PromptTokens > bud.Authoritative {
			bud.Authoritative = d.Usage.PromptTokens
		}
		if d.Timings != nil {
			timings = d.Timings
		}
		return nil
	}, maxToolRounds, kwargs)
	if runErr != nil {
		emit("error", map[string]any{"error": runErr.Error()})
		return
	}
	// Assemble the saved reply as a layered, deterministic result. The model is
	// steered during the post-tool "shaping" round (mcp.shapingGuidance) to write
	// a clean caption and not repeat the image; here we (1) strip any ReAct scratch
	// blob it emitted anyway, then (2) attach the image deterministically from the
	// tool result, so the picture always shows in a consistent place. Finally,
	// persist any linked image and rewrite it to a local ref. See toolblob.go and
	// attachment.go.
	turn := turnMessages(out, baseLen) // only what this turn produced, never the projected history
	answer := toolreply.RecoverToolImages(toolreply.StripLeadingToolBlob(finalAssistant(turn)), turn, imagegen.ToolName)
	answer = toolreply.SurfaceImageDenial(answer, turn) // a declined/timed-out image isn't left as a blank reply
	answer = s.imageAttachments(r.Context(), body.ID, answer)
	// Persist the turn's trail so it survives a reopen: the thinking, the tools it
	// used, then the answer. The trail entries are display-only (Project drops them,
	// like reasoning), so they never re-enter the model's prompt — only the answer
	// does. See store.AppendReasoning / AppendToolUse / Project.
	_ = s.st.AppendReasoning(body.ID, think.String())
	for _, ex := range toolExchangesFrom(turn) {
		_ = s.st.AppendToolUse(body.ID, ex.name, ex.args, ex.result)
	}
	tps := 0.0
	if timings != nil {
		tps = timings.PredictPerSecond
	}
	if _, err := s.st.AppendMessageTimed(body.ID, "assistant", answer, tps); err != nil {
		emit("error", map[string]any{"error": err.Error()})
		return
	}
	donePayload := map[string]any{
		"budget": map[string]any{"used": bud.Used(), "nCtx": bud.NCtx, "level": string(bud.Level())},
	}
	if timings != nil {
		donePayload["timings"] = map[string]any{
			"promptPerSecond":  timings.PromptPerSecond,
			"predictPerSecond": timings.PredictPerSecond,
			"predictN":         timings.PredictN,
		}
	}
	// Persist this turn's accounting so the status bar shows it again on reopen,
	// without re-metering (and with the authoritative count folded in). See
	// handleGetBudget.
	_ = s.st.SetConversationBudget(body.ID, store.BudgetStatus{Used: bud.Used(), NCtx: bud.NCtx, Level: string(bud.Level())})
	emit("done", donePayload)
}

// priorMessages projects a conversation's log into the message list for the active
// backend. A backend that audits its own history (Claude) gets the tool trail re-emitted
// as tool_use/tool_result so it sees its prior answers were tool-backed; others get the
// stripped projection (trail dropped, image markdown neutralized) that small models need.
func (s *Server) priorMessages(convID string, entries []store.Entry) []backend.Message {
	load := func(names []string) []backend.Image { return s.loadInputImages(convID, names) }
	if s.backendKeepsToolHistory() {
		return messagesWithToolHistory(entries, load)
	}
	return messagesFromEntries(store.Project(entries), load)
}

// backendKeepsToolHistory reports whether the active backend should see a tool_use/
// tool_result history — true for the Anthropic (Claude) backend, which otherwise reads its
// own tool-backed answers as unsupported claims (see the canary findings); false for llama,
// where the trail is dropped so a small model doesn't learn to confabulate image paths. This
// gate is the opt-in point: a future capable local model enables the same projection here
// (the results are already persisted for every backend).
func (s *Server) backendKeepsToolHistory() bool {
	if sw, ok := s.be.(*backend.Switch); ok {
		return sw.Kind() == "anthropic"
	}
	_, ok := s.be.(*backend.Anthropic)
	return ok
}

// historyToolResult is the FALLBACK content for a projected tool_result when the real result
// wasn't captured (an older entry from before results were stored, or a tool that returned
// nothing). The common path carries the tool's actual result (store.Entry.Result), so a
// disciplined model can re-verify what it reported.
const historyToolResult = "[tool result not retained in history; the assistant reply below reflects it]"

// messagesWithToolHistory projects a conversation for a backend that audits its history
// (Claude): each kept turn's recorded tool calls become a tool_use message plus the tool's
// real result as a tool_result before the answer, and the answer's image markdown is stripped
// (llaminGO appended that link via RecoverToolImages, not the model, so a disciplined model
// must not read it as a forbidden path it wrote). Reasoning stays dropped, and summary-
// shadowed turns are replaced by the active summary, as in store.Project.
func messagesWithToolHistory(entries []store.Entry, loadImages func([]string) []backend.Image) []backend.Message {
	summary, covered := store.ActiveSummary(entries)
	var msgs []backend.Message
	if summary != nil {
		msgs = append(msgs, backend.Message{Role: backend.RoleSystem, Content: "Summary of earlier conversation:\n" + summary.Content})
	}
	seen := 0
	var pending []store.Entry // this turn's KindToolCall entries (name, args, result), awaiting the answer
	for _, e := range entries {
		switch e.Kind {
		case store.KindToolCall:
			pending = append(pending, e)
		case store.KindMessage:
			seen++
			if seen <= covered { // shadowed by the active summary
				pending = nil
				continue
			}
			if e.Role == "assistant" && len(pending) > 0 {
				var calls []backend.ToolCall
				for _, c := range pending {
					calls = append(calls, backend.ToolCall{
						ID:       "hist_" + c.ID,
						Type:     "function",
						Function: backend.FunctionCall{Name: c.Name, Arguments: c.Content},
					})
				}
				msgs = append(msgs, backend.Message{Role: backend.RoleAssistant, ToolCalls: calls})
				for _, c := range pending {
					result := c.Result
					if strings.TrimSpace(result) == "" {
						result = historyToolResult
					}
					msgs = append(msgs, backend.Message{Role: backend.RoleTool, ToolCallID: "hist_" + c.ID, Content: result})
				}
				msgs = append(msgs, backend.Message{Role: backend.RoleAssistant, Content: toolreply.RemoveImageMarkdown(e.Content)})
			} else {
				content := e.Content
				if e.Role == "assistant" {
					content = toolreply.RemoveImageMarkdown(content) // llaminGO appended the image link, not the model
				}
				m := backend.Message{Role: backend.Role(e.Role), Content: content}
				if e.Role == "user" && len(e.Images) > 0 && loadImages != nil {
					m.Images = loadImages(e.Images) // a prior user turn's attached images, so the model sees them in history
				}
				msgs = append(msgs, m)
			}
			pending = nil
		}
	}
	return msgs
}

// messagesFromEntries maps projected log entries to the message list sent to the
// model: a message entry keeps its role; a summary entry (produced by compaction
// and substituted for its covered range by store.Project) becomes a system
// message carrying the folded context.
func messagesFromEntries(entries []store.Entry, loadImages func([]string) []backend.Image) []backend.Message {
	msgs := make([]backend.Message, 0, len(entries))
	for _, e := range entries {
		if e.Kind == store.KindSummary {
			msgs = append(msgs, backend.Message{Role: backend.RoleSystem, Content: "Summary of earlier conversation:\n" + e.Content})
			continue
		}
		// Rewrite any image markdown out of the model's history so a small model
		// doesn't learn to emit `![](attachments/…)` itself and confabulate a file name
		// instead of calling the tool (see toolreply.StripImageMarkdown). The display
		// reads the raw entry, so the picture still shows.
		m := backend.Message{Role: backend.Role(e.Role), Content: toolreply.StripImageMarkdown(e.Content)}
		if e.Role == "user" && len(e.Images) > 0 && loadImages != nil {
			m.Images = loadImages(e.Images) // the user's attached input images for a vision model
		}
		msgs = append(msgs, m)
	}
	return msgs
}

// maxToolRounds caps the client-owned tool loop so a misbehaving model cannot
// spin forever; 8 rounds is ample for the native tools and typical MCP use.
const maxToolRounds = 8

// finalAssistant returns the content of the loop's last assistant message — the
// answer after any tools have settled. Intermediate tool-call turns and tool
// results are not persisted (model scratch, like reasoning): the live SSE stream
// shows them in the moment, and a tool's durable effect is its own artifact
// (e.g. the memory file). Persisting the tool trail is a later log-schema change.
func finalAssistant(msgs []backend.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == backend.RoleAssistant {
			return msgs[i].Content
		}
	}
	return ""
}

// turnMessages returns the messages the tool loop appended THIS turn — the tail of the loop's
// output past the base request (projected history + the new user message). mcp.Run only appends
// (the transient shaping guidance is never added to the returned slice), so out[baseLen:] is
// exactly this turn's assistant/tool/answer messages. Scanning the whole output instead would,
// for the Claude backend, re-read the prior turns' tool_use/tool_result that messagesWithTool-
// History re-emits — re-persisting old exchanges and re-surfacing a prior image.
func turnMessages(out []backend.Message, baseLen int) []backend.Message {
	if baseLen < 0 {
		baseLen = 0
	}
	if baseLen > len(out) {
		baseLen = len(out)
	}
	return out[baseLen:]
}

// toolExchange is one tool the model invoked this turn — its name, raw args, and the result
// it returned — persisted (display-only) alongside the reasoning. The result is the basis for
// the Claude tool_use/tool_result projection; the display shows only name + args.
type toolExchange struct{ name, args, result string }

// toolExchangesFrom pairs the turn's tool calls with their results, in call order, from the
// loop's message list: an assistant message's tool_use blocks are the calls, and the tool
// messages that follow carry each result (matched by tool-call id).
func toolExchangesFrom(msgs []backend.Message) []toolExchange {
	var ex []toolExchange
	at := map[string]int{} // tool-call id → index in ex
	for _, m := range msgs {
		if m.Role == backend.RoleAssistant {
			for _, tc := range m.ToolCalls {
				at[tc.ID] = len(ex)
				ex = append(ex, toolExchange{name: tc.Function.Name, args: tc.Function.Arguments})
			}
		}
		if m.Role == backend.RoleTool {
			if i, ok := at[m.ToolCallID]; ok {
				ex[i].result = m.Content
			}
		}
	}
	return ex
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeEvent(w http.ResponseWriter, flusher http.Flusher, event string, data any) {
	b, _ := json.Marshal(data)
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
	flusher.Flush()
}
