// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package store

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// EntryKind discriminates the typed entries in a conversation log.
type EntryKind string

const (
	KindMessage   EntryKind = "msg"
	KindSummary   EntryKind = "summary"
	KindReasoning EntryKind = "reasoning" // the model's thinking trace for the answer that follows it
	KindToolCall  EntryKind = "toolcall"  // a tool the model used (name in Content), for the display trail
)

// Entry is one entry in a conversation's append-only log (conversation.md). A
// message carries a role and body; a summary (compaction — a later increment)
// shadows an id-range rather than being deleted. The log is only appended to,
// never rewritten, so the file on disk stays the full truth — see
// docs/architecture.md → "Compaction is a projection, never a deletion".
type Entry struct {
	ID      string    `json:"id"`
	Kind    EntryKind `json:"kind"`
	Role    string    `json:"role,omitempty"` // msg: user|assistant|system|tool
	Name    string    `json:"name,omitempty"`   // toolcall: the tool the model used
	Result  string    `json:"result,omitempty"` // toolcall: the tool's result — the basis for the Claude tool_use/tool_result projection (display drops it, so the trail looks the same)
	Time    time.Time `json:"time"`
	Content string    `json:"content"`

	// Message-only (assistant turns): the generation speed of the turn (tokens/sec),
	// persisted in the marker like the timestamp so the per-response tok/s shows
	// again on reopen. Zero (omitted) for user/system messages and older logs.
	TokPerSec float64 `json:"tokPerSec,omitempty"`

	// Message-only (user turns): names of images (in the chat's attachments/) the
	// user attached as vision input. Serialized in the marker as images=<comma-joined>
	// (attachment names are random + path-safe, so no spaces/commas to escape); empty
	// for turns without images and for older logs.
	Images []string `json:"images,omitempty"`

	// Summary-only (Kind == KindSummary): the id-range this summary shadows and
	// the accounting the context builder reports when it substitutes it.
	CoversFrom    string `json:"coversFrom,omitempty"`
	CoversTo      string `json:"coversTo,omitempty"`
	Model         string `json:"model,omitempty"`
	Replaced      int    `json:"replaced,omitempty"`
	SummaryTokens int    `json:"summaryTokens,omitempty"`
}

// AppendMessage appends a message entry to a conversation's log and bumps its
// Updated time. Append-only: nothing already written is touched.
func (s *Store) AppendMessage(id, role, content string) (Entry, error) {
	return s.AppendMessageTimed(id, role, content, 0)
}

// AppendMessageTimed is AppendMessage with the turn's generation speed
// (tokens/sec) to persist alongside the message — used for the assistant turn so
// the per-response tok/s survives a reopen. A tokPerSec of 0 stores nothing.
func (s *Store) AppendMessageTimed(id, role, content string, tokPerSec float64) (Entry, error) {
	dir, err := s.conversationDir(id)
	if err != nil {
		return Entry{}, err
	}
	eid, err := newEntryID()
	if err != nil {
		return Entry{}, err
	}
	e := Entry{ID: eid, Kind: KindMessage, Role: role, Time: time.Now().UTC(), Content: content, TokPerSec: tokPerSec}
	if err := appendEntry(filepath.Join(dir, "conversation.md"), e); err != nil {
		return Entry{}, err
	}
	if err := touchUpdated(filepath.Join(dir, "meta.json"), e.Time); err != nil {
		return Entry{}, err
	}
	return e, nil
}

// AppendUserMessage appends a user turn, optionally carrying the names of images
// (in the chat's attachments/) the user attached as vision input. Append-only, and
// it bumps the conversation's Updated time like any message.
func (s *Store) AppendUserMessage(id, content string, images []string) (Entry, error) {
	dir, err := s.conversationDir(id)
	if err != nil {
		return Entry{}, err
	}
	eid, err := newEntryID()
	if err != nil {
		return Entry{}, err
	}
	e := Entry{ID: eid, Kind: KindMessage, Role: "user", Time: time.Now().UTC(), Content: content, Images: images}
	if err := appendEntry(filepath.Join(dir, "conversation.md"), e); err != nil {
		return Entry{}, err
	}
	if err := touchUpdated(filepath.Join(dir, "meta.json"), e.Time); err != nil {
		return Entry{}, err
	}
	return e, nil
}

// AppendAssistant appends an assistant turn: its reasoning trace (when non-empty,
// as a display-only entry before the answer) and then the answer. A reasoning
// entry is display-only — Project keeps only messages and summaries, so the trace
// is shown when a chat is reopened but never re-enters the prompt or the token
// budget. See docs/architecture.md → "Effort / thinking".
func (s *Store) AppendAssistant(id, content, reasoning string) (Entry, error) {
	if err := s.AppendReasoning(id, reasoning); err != nil {
		return Entry{}, err
	}
	return s.AppendMessage(id, "assistant", content)
}

// AppendReasoning appends a display-only thinking-trace entry (a no-op when the
// trace is blank). Like a tool-use entry, Project excludes it, so it is shown on
// reopen but never sent back to the model.
func (s *Store) AppendReasoning(id, reasoning string) error {
	if strings.TrimSpace(reasoning) == "" {
		return nil
	}
	return s.appendTrail(id, Entry{Kind: KindReasoning, Content: reasoning})
}

// AppendToolUse appends a display-only entry recording that the model used the named
// tool, with its raw arguments as the body and the tool's result (when captured) in
// Result. Display-only: Project excludes it, so the stripped (small-model) prompt never
// sees it; the Claude projection re-emits it as tool_use/tool_result so a disciplined
// model can stand behind its prior tool-backed answer. result may be "" (not captured).
// Persisting it is unconditional — the basis a future capable local model would reuse by
// opting into the same projection.
func (s *Store) AppendToolUse(id, name, arguments, result string) error {
	if strings.TrimSpace(name) == "" {
		return nil
	}
	return s.appendTrail(id, Entry{Kind: KindToolCall, Name: name, Content: arguments, Result: result})
}

// appendTrail writes a display-only trail entry (reasoning or tool use): it fills
// in a fresh id and timestamp and appends, without bumping the conversation's
// Updated time — the answer that follows does that.
func (s *Store) appendTrail(id string, e Entry) error {
	dir, err := s.conversationDir(id)
	if err != nil {
		return err
	}
	eid, err := newEntryID()
	if err != nil {
		return err
	}
	e.ID, e.Time = eid, time.Now().UTC()
	return appendEntry(filepath.Join(dir, "conversation.md"), e)
}

// LoadConversation returns a conversation's entries in log order.
func (s *Store) LoadConversation(id string) ([]Entry, error) {
	dir, err := s.conversationDir(id)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, "conversation.md"))
	if err != nil {
		return nil, fmt.Errorf("store: read conversation log: %w", err)
	}
	_, entries := parseConversation(data)
	return entries, nil
}

// SummaryInput is the data for a compaction summary entry: the id-range it
// shadows, the model that produced it, the summary text, and the token
// accounting (what it replaced vs. its own size) for honest reporting.
type SummaryInput struct {
	CoversFrom    string
	CoversTo      string
	Model         string
	Content       string
	Replaced      int
	SummaryTokens int
}

// AppendSummary appends a compaction summary entry shadowing [CoversFrom,
// CoversTo]. Append-only: the messages it summarizes are left untouched, so the
// file on disk stays the full truth.
func (s *Store) AppendSummary(id string, in SummaryInput) (Entry, error) {
	dir, err := s.conversationDir(id)
	if err != nil {
		return Entry{}, err
	}
	eid, err := newEntryID()
	if err != nil {
		return Entry{}, err
	}
	e := Entry{
		ID: eid, Kind: KindSummary, Time: time.Now().UTC(),
		CoversFrom: in.CoversFrom, CoversTo: in.CoversTo,
		Model: in.Model, Content: in.Content,
		Replaced: in.Replaced, SummaryTokens: in.SummaryTokens,
	}
	if err := appendEntry(filepath.Join(dir, "conversation.md"), e); err != nil {
		return Entry{}, err
	}
	if err := touchUpdated(filepath.Join(dir, "meta.json"), e.Time); err != nil {
		return Entry{}, err
	}
	return e, nil
}

// Project applies compaction to a conversation's entries: the active summary
// (the one shadowing the largest prefix of messages) stands in for the messages
// it covers, followed by the messages it does not. Without a summary the
// messages are returned unchanged. The stored log is never modified — this is
// the projection the context builder sends to the model. Entries that are
// neither messages nor summaries (reasoning traces) are display-only and
// excluded here, so the thinking never re-enters the prompt.
func Project(entries []Entry) []Entry {
	var msgs, summaries []Entry
	for _, e := range entries {
		switch e.Kind {
		case KindMessage:
			msgs = append(msgs, e)
		case KindSummary:
			summaries = append(summaries, e)
		}
	}
	if len(summaries) == 0 {
		return msgs
	}
	active, cut := activeSummary(msgs, summaries)
	if active == nil {
		return msgs
	}
	return append([]Entry{*active}, msgs[cut+1:]...)
}

// ActiveSummary returns the summary shadowing the largest prefix of a
// conversation's messages and the number of messages it covers (nil, 0 when
// there is no summary). Compaction uses it to skip already-folded messages.
func ActiveSummary(entries []Entry) (*Entry, int) {
	var msgs, summaries []Entry
	for _, e := range entries {
		switch e.Kind {
		case KindMessage:
			msgs = append(msgs, e)
		case KindSummary:
			summaries = append(summaries, e)
		}
	}
	if len(summaries) == 0 {
		return nil, 0
	}
	active, cut := activeSummary(msgs, summaries)
	if active == nil {
		return nil, 0
	}
	return active, cut + 1
}

// activeSummary returns the summary whose covered range reaches furthest along
// the message sequence, and the index of its last covered message (-1 if none
// of the summaries name a known message).
func activeSummary(msgs, summaries []Entry) (*Entry, int) {
	best := -1
	var active *Entry
	for i := range summaries {
		if c := indexOfID(msgs, summaries[i].CoversTo); c > best {
			best = c
			active = &summaries[i]
		}
	}
	return active, best
}

func indexOfID(msgs []Entry, id string) int {
	for i := range msgs {
		if msgs[i].ID == id {
			return i
		}
	}
	return -1
}

// conversationDir resolves a conversation id to its directory, whether it is a
// free chat (chat/<id>) or a project session (folder/<project>/<id>).
func (s *Store) conversationDir(id string) (string, error) {
	chatDir := filepath.Join(s.root, "chat", id)
	if fileExists(filepath.Join(chatDir, "meta.json")) {
		return chatDir, nil
	}
	if entries, err := os.ReadDir(s.folderRoot()); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			sessDir := filepath.Join(s.folderRoot(), e.Name(), id)
			if fileExists(filepath.Join(sessDir, "meta.json")) {
				return sessDir, nil
			}
		}
	}
	return "", fmt.Errorf("store: conversation %q not found", id)
}

func appendEntry(path string, e Entry) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return fmt.Errorf("store: open conversation log: %w", err)
	}
	defer f.Close()
	block := "\n" + marshalMarker(e) + "\n\n" + strings.TrimRight(e.Content, "\n") + "\n"
	if _, err := f.WriteString(block); err != nil {
		return fmt.Errorf("store: append conversation log: %w", err)
	}
	return nil
}

func touchUpdated(metaPath string, t time.Time) error {
	var m ConversationMeta
	if err := readJSON(metaPath, &m); err != nil {
		return fmt.Errorf("store: read meta for update: %w", err)
	}
	m.Updated = t
	return writeJSON(metaPath, m)
}

// Rename changes a conversation's display title in meta.json. The append-only
// conversation.md is left untouched — its "# title" header is only a file header;
// the title the app lists and shows comes from meta.json.
func (s *Store) Rename(id, title string) error {
	dir, err := s.conversationDir(id)
	if err != nil {
		return err
	}
	metaPath := filepath.Join(dir, "meta.json")
	var m ConversationMeta
	if err := readJSON(metaPath, &m); err != nil {
		return fmt.Errorf("store: read meta for rename: %w", err)
	}
	m.Title = title
	return writeJSON(metaPath, m)
}

// Default titles a fresh conversation carries until it earns one. Kept here so
// MaybeAutoTitle can tell "still unnamed" from "the user renamed it" — the web and
// CLI shells create new conversations with these exact titles.
const (
	DefaultChatTitle    = "New chat"
	DefaultSessionTitle = "New session"
)

// MaybeAutoTitle gives a conversation a tentative, human-readable title derived from
// its first user message — deterministically, no model call — but only while the title
// is still a default. A user rename is never clobbered, and it no-ops once the title is
// non-default (i.e. after the first message), so callers can run it on every user turn.
func (s *Store) MaybeAutoTitle(id, userContent string) error {
	dir, err := s.conversationDir(id)
	if err != nil {
		return err
	}
	metaPath := filepath.Join(dir, "meta.json")
	var m ConversationMeta
	if err := readJSON(metaPath, &m); err != nil {
		return fmt.Errorf("store: read meta for auto-title: %w", err)
	}
	if m.Title != DefaultChatTitle && m.Title != DefaultSessionTitle {
		return nil // named already — a user rename, or we're past the first message
	}
	title := deriveTitle(userContent)
	if title == "" {
		return nil // nothing usable in the message — keep the default
	}
	m.Title = title
	return writeJSON(metaPath, m)
}

// deriveTitle makes a short, human title from a message: its first non-blank line,
// trimmed and truncated at a word boundary — never splitting a word, except a single
// over-long token (e.g. a URL) that has no boundary to fall back to.
func deriveTitle(content string) string {
	line := ""
	for _, l := range strings.Split(content, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			line = l
			break
		}
	}
	if line == "" {
		return ""
	}
	const max = 48 // runes, so multi-byte titles count characters not bytes
	runes := []rune(line)
	if len(runes) <= max {
		return line
	}
	cut := runes[:max]
	// Back off to the last word boundary within the limit, unless that would cut too
	// much (a single long token) — then hard-cut rather than return a tiny fragment.
	if sp := lastSpaceRune(cut); sp > max/2 {
		cut = cut[:sp]
	}
	return strings.TrimRight(string(cut), " \t.,;:—-") + "…"
}

func lastSpaceRune(rs []rune) int {
	for i := len(rs) - 1; i >= 0; i-- {
		if rs[i] == ' ' || rs[i] == '\t' {
			return i
		}
	}
	return -1
}

// ConversationTools returns the tool names curated off for this conversation
// (empty for a fresh chat — everything is offered). Stored per-chat in meta.json,
// so each chat carries its own toolset.
func (s *Store) ConversationTools(id string) ([]string, error) {
	dir, err := s.conversationDir(id)
	if err != nil {
		return nil, err
	}
	var m ConversationMeta
	if err := readJSON(filepath.Join(dir, "meta.json"), &m); err != nil {
		return nil, fmt.Errorf("store: read meta for tools: %w", err)
	}
	return m.DisabledTools, nil
}

// SetConversationTools persists which tools are curated off for this conversation.
func (s *Store) SetConversationTools(id string, disabled []string) error {
	dir, err := s.conversationDir(id)
	if err != nil {
		return err
	}
	metaPath := filepath.Join(dir, "meta.json")
	var m ConversationMeta
	if err := readJSON(metaPath, &m); err != nil {
		return fmt.Errorf("store: read meta for tools: %w", err)
	}
	m.DisabledTools = disabled
	return writeJSON(metaPath, m)
}

// BudgetStatus is a chat's context accounting from its last turn (used tokens,
// the context window, and the health level) — persisted in meta.json so the
// status bar can show it again on reopen without re-metering the prompt.
type BudgetStatus struct {
	Used  int    `json:"used"`
	NCtx  int    `json:"nCtx"`
	Level string `json:"level"`
}

// ConversationBudget returns the chat's last-turn budget (ok=false when no turn
// has run yet).
func (s *Store) ConversationBudget(id string) (BudgetStatus, bool, error) {
	dir, err := s.conversationDir(id)
	if err != nil {
		return BudgetStatus{}, false, err
	}
	var m ConversationMeta
	if err := readJSON(filepath.Join(dir, "meta.json"), &m); err != nil {
		return BudgetStatus{}, false, fmt.Errorf("store: read meta for budget: %w", err)
	}
	if m.LastBudget == nil {
		return BudgetStatus{}, false, nil
	}
	return *m.LastBudget, true, nil
}

// SetConversationBudget records the chat's last-turn budget for the status bar.
func (s *Store) SetConversationBudget(id string, b BudgetStatus) error {
	dir, err := s.conversationDir(id)
	if err != nil {
		return err
	}
	metaPath := filepath.Join(dir, "meta.json")
	var m ConversationMeta
	if err := readJSON(metaPath, &m); err != nil {
		return fmt.Errorf("store: read meta for budget: %w", err)
	}
	m.LastBudget = &b
	return writeJSON(metaPath, m)
}

// Delete removes a conversation (chat or session) and its directory from disk.
// The listing self-heals from the files, so nothing else needs updating.
func (s *Store) Delete(id string) error {
	dir, err := s.conversationDir(id)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("store: delete conversation: %w", err)
	}
	return nil
}

// marshalEntries renders a full conversation.md: a human title line, then each
// entry as an HTML-comment marker (machine-readable metadata, invisible in any
// Markdown viewer) followed by its body. appendEntry writes the same per-entry
// shape, so an appended log and a marshaled one parse identically.
func marshalEntries(title string, entries []Entry) []byte {
	var b strings.Builder
	b.WriteString("# ")
	b.WriteString(title)
	b.WriteString("\n")
	for _, e := range entries {
		b.WriteString("\n")
		b.WriteString(marshalMarker(e))
		b.WriteString("\n\n")
		b.WriteString(strings.TrimRight(e.Content, "\n"))
		b.WriteString("\n")
	}
	return []byte(b.String())
}

// marshalMarker renders an entry's marker line: a visible bold speaker label
// (so a Markdown viewer shows who said what) then the machine-readable HTML
// comment (invisible when rendered). parseConversation reads the comment and
// ignores the label, which marshalMarker regenerates from the role on write.
func marshalMarker(e Entry) string {
	return entryLabel(e) + " " + rawMarker(e)
}

func rawMarker(e Entry) string {
	if e.Kind == KindSummary {
		return fmt.Sprintf("<!-- llamingo:summary id=%s covers=%s..%s model=%s t=%s replaced=%d summary=%d -->",
			e.ID, e.CoversFrom, e.CoversTo, e.Model, e.Time.UTC().Format(time.RFC3339), e.Replaced, e.SummaryTokens)
	}
	if e.Kind == KindReasoning {
		return fmt.Sprintf("<!-- llamingo:reasoning id=%s t=%s -->",
			e.ID, e.Time.UTC().Format(time.RFC3339))
	}
	if e.Kind == KindToolCall {
		m := fmt.Sprintf("<!-- llamingo:toolcall id=%s name=%s t=%s",
			e.ID, e.Name, e.Time.UTC().Format(time.RFC3339))
		if e.Result != "" {
			// base64 so the (multi-line, arbitrary) result stays a single whitespace-free
			// marker attribute; the display ignores it, the Claude projection decodes it.
			m += " result=" + base64.StdEncoding.EncodeToString([]byte(e.Result))
		}
		return m + " -->"
	}
	marker := fmt.Sprintf("<!-- llamingo:msg id=%s role=%s t=%s",
		e.ID, e.Role, e.Time.UTC().Format(time.RFC3339))
	if e.TokPerSec > 0 {
		marker += fmt.Sprintf(" tps=%.1f", e.TokPerSec)
	}
	if len(e.Images) > 0 {
		marker += " images=" + strings.Join(e.Images, ",")
	}
	return marker + " -->"
}

// entryLabel is the bold speaker label shown before an entry's marker.
func entryLabel(e Entry) string {
	switch e.Kind {
	case KindSummary:
		return "**Summary**"
	case KindReasoning:
		return "**Thinking**"
	case KindToolCall:
		if e.Name != "" {
			return "**Tool** " + e.Name
		}
		return "**Tool**"
	}
	switch e.Role {
	case "user":
		return "**You**"
	case "assistant":
		return "**Assistant**"
	case "system":
		return "**System**"
	case "tool":
		return "**Tool**"
	}
	return "**" + e.Role + "**"
}

// A marker line may carry a visible speaker-label prefix (see marshalMarker), so
// the comment is matched at the end of the line rather than anchored to its start.
var entryMarker = regexp.MustCompile(`<!--\s*llamingo:(\w+)\s+(.*?)\s*-->\s*$`)

// parseConversation parses a conversation.md into its title and entries. It is
// lenient: a line that is not a recognized marker is body text for the current
// entry (or preamble before the first). A body line that itself looks like a
// marker would be misread — rare, and only reachable by hand-editing.
func parseConversation(data []byte) (string, []Entry) {
	var (
		title   string
		entries []Entry
		cur     *Entry
		content []string
	)
	flush := func() {
		if cur != nil {
			cur.Content = strings.Trim(strings.Join(content, "\n"), "\n")
			entries = append(entries, *cur)
		}
		cur, content = nil, nil
	}
	for _, line := range strings.Split(string(data), "\n") {
		if m := entryMarker.FindStringSubmatch(line); m != nil {
			flush()
			attrs := parseAttrs(m[2])
			e := Entry{Kind: EntryKind(m[1]), ID: attrs["id"], Time: parseTimeAttr(attrs["t"])}
			if e.Kind == KindSummary {
				e.CoversFrom, e.CoversTo = splitCovers(attrs["covers"])
				e.Model = attrs["model"]
				e.Replaced = atoi(attrs["replaced"])
				e.SummaryTokens = atoi(attrs["summary"])
			} else if e.Kind == KindToolCall {
				e.Name = attrs["name"]
				if r := attrs["result"]; r != "" {
					if b, derr := base64.StdEncoding.DecodeString(r); derr == nil {
						e.Result = string(b)
					}
				}
			} else {
				e.Role = attrs["role"]
				e.TokPerSec = atof(attrs["tps"])
				if im := attrs["images"]; im != "" {
					e.Images = strings.Split(im, ",")
				}
			}
			cur = &e
			continue
		}
		if cur == nil {
			if title == "" {
				if s := strings.TrimSpace(line); strings.HasPrefix(s, "# ") {
					title = strings.TrimSpace(s[2:])
				}
			}
			continue
		}
		content = append(content, line)
	}
	flush()
	return title, entries
}

func parseAttrs(s string) map[string]string {
	out := make(map[string]string)
	for _, f := range strings.Fields(s) {
		if i := strings.IndexByte(f, '='); i > 0 {
			out[f[:i]] = f[i+1:]
		}
	}
	return out
}

func parseTimeAttr(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t.UTC()
}

func splitCovers(s string) (string, string) {
	if i := strings.Index(s, ".."); i >= 0 {
		return s[:i], s[i+2:]
	}
	return s, ""
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func atof(s string) float64 {
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

func newEntryID() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("store: generate entry id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
