// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package backend

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// ConnectionSpec describes a backend to build: which engine, and its connection.
// It is the engine-agnostic shape the app maps a saved connection onto, so the
// choice of llama vs Anthropic lives in one place (FromSpec / Switch).
type ConnectionSpec struct {
	Kind        string   // "anthropic"/"claude" → the Anthropic API; anything else (incl. "") → llama
	URL         string   // llama base URL, or the Anthropic base (empty = the Anthropic default)
	Token       string   // llama bearer token, or the Anthropic API key when Kind is anthropic
	Model       string   // Anthropic model id (empty = default); ignored for llama
	Temperature       *float64 // llama sampling (ignored by the Anthropic backend)
	MinP              *float64 // llama sampling (ignored by the Anthropic backend)
	DryMultiplier     *float64 // llama DRY repetition control (ignored by the Anthropic backend)
	NoRepeatNgramSize *int     // llama n-gram repetition backstop (ignored by the Anthropic backend)
}

// normalizeKind folds a spec's Kind to the canonical engine name.
func normalizeKind(k string) string {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "anthropic", "claude":
		return "anthropic"
	default:
		return "llama"
	}
}

// FromSpec builds the Backend a spec describes: the local llama-server by default,
// or the Anthropic API when Kind is "anthropic"/"claude". It is the single place the
// engine choice is made, shared by the CLI, the HTTP API, and the connection switch.
func FromSpec(spec ConnectionSpec) (Backend, error) {
	switch normalizeKind(spec.Kind) {
	case "anthropic":
		if strings.TrimSpace(spec.Token) == "" {
			return nil, fmt.Errorf("backend anthropic: no API key (set it on the connection or via ANTHROPIC_API_KEY)")
		}
		var opts []AnthropicOption
		if spec.Model != "" {
			opts = append(opts, WithAnthropicModel(spec.Model))
		}
		if spec.URL != "" {
			opts = append(opts, WithAnthropicBaseURL(spec.URL))
		}
		return NewAnthropic(spec.Token, opts...), nil
	default: // llama
		var opts []Option
		if spec.Token != "" {
			opts = append(opts, WithToken(spec.Token))
		}
		l := New(spec.URL, opts...)
		l.SetSampling(spec.Temperature, spec.MinP)                  // nil/nil = the server/model default
		l.SetRepetition(spec.DryMultiplier, spec.NoRepeatNgramSize) // nil = omit (no repetition control)
		return l, nil
	}
}

// kindOf reports a backend's engine name, for the Switch's rebuild-vs-reconfigure
// decision.
func kindOf(be Backend) string {
	if _, ok := be.(*Anthropic); ok {
		return "anthropic"
	}
	return "llama"
}

// Switch is a Backend whose underlying engine can be swapped at runtime — e.g. to
// move an active connection from the local llama-server to the Anthropic API and
// back. It implements Backend + Reconfigurable.
//
// Activate rebuilds the delegate when the engine kind changes, and reconfigures it
// in place (via Reconfigurable) when only the connection within the same llama kind
// changes — the in-place path preserves the delegate's construction options (e.g. a
// test's injected HTTP client), matching the pre-Switch behavior. Every Backend call
// reads the current delegate under a brief read lock and then calls it with the lock
// released, so an in-flight ChatStream keeps running on the delegate it started with
// while a concurrent Activate swaps in a new one for the next call.
type Switch struct {
	mu       sync.RWMutex
	kind     string
	delegate Backend
}

// NewSwitch wraps an initial backend. The initial delegate is used as-is (its
// construction options preserved) until the first kind change.
func NewSwitch(initial Backend) *Switch {
	return &Switch{kind: kindOf(initial), delegate: initial}
}

var _ Backend = (*Switch)(nil)
var _ Reconfigurable = (*Switch)(nil)

func (s *Switch) current() Backend {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.delegate
}

// Kind reports the current engine ("llama" or "anthropic").
func (s *Switch) Kind() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.kind
}

func (s *Switch) Props(ctx context.Context) (Props, error) { return s.current().Props(ctx) }
func (s *Switch) Tokenize(ctx context.Context, text string) (int, error) {
	return s.current().Tokenize(ctx, text)
}
func (s *Switch) ApplyTemplate(ctx context.Context, msgs []Message) (string, error) {
	return s.current().ApplyTemplate(ctx, msgs)
}
func (s *Switch) ChatStream(ctx context.Context, req ChatRequest, fn func(Delta) error) error {
	return s.current().ChatStream(ctx, req, fn)
}

// BaseURL / Token / SetConnection / SetSampling delegate to the current backend when
// it is Reconfigurable (both implementations are), so the Switch itself satisfies
// Reconfigurable for callers that re-point the connection without a kind change.
func (s *Switch) BaseURL() string {
	if rc, ok := s.current().(Reconfigurable); ok {
		return rc.BaseURL()
	}
	return ""
}

func (s *Switch) Token() string {
	if rc, ok := s.current().(Reconfigurable); ok {
		return rc.Token()
	}
	return ""
}

func (s *Switch) SetConnection(baseURL, token string) {
	if rc, ok := s.current().(Reconfigurable); ok {
		rc.SetConnection(baseURL, token)
	}
}

func (s *Switch) SetSampling(temperature, minP *float64) {
	if rc, ok := s.current().(Reconfigurable); ok {
		rc.SetSampling(temperature, minP)
	}
}

func (s *Switch) SetRepetition(dryMultiplier *float64, noRepeatNgram *int) {
	if rc, ok := s.current().(Reconfigurable); ok {
		rc.SetRepetition(dryMultiplier, noRepeatNgram)
	}
}

// Activate moves the switch to the connection the spec describes. A same-kind llama
// change is applied in place (preserving the delegate's options); a kind change — or
// any anthropic activation, whose model/base aren't expressible via SetConnection —
// rebuilds the delegate via FromSpec. On a build error the switch is left unchanged.
func (s *Switch) Activate(spec ConnectionSpec) error {
	newKind := normalizeKind(spec.Kind)
	s.mu.Lock()
	defer s.mu.Unlock()
	if newKind == "llama" && s.kind == "llama" {
		if rc, ok := s.delegate.(Reconfigurable); ok {
			rc.SetConnection(spec.URL, spec.Token)
			rc.SetSampling(spec.Temperature, spec.MinP)
			rc.SetRepetition(spec.DryMultiplier, spec.NoRepeatNgramSize)
			return nil
		}
	}
	be, err := FromSpec(spec)
	if err != nil {
		return err
	}
	s.delegate = be
	s.kind = newKind
	return nil
}
