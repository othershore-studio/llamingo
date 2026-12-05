// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package main

import (
	"context"
	"testing"

	"github.com/othershore-studio/llamingo/internal/backend"
)

func TestBuildBackendLlama(t *testing.T) {
	be, url, err := buildBackend("llama", "", "", connection{url: "http://host:8080"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := be.(*backend.LlamaCppNative); !ok {
		t.Errorf("want *LlamaCppNative, got %T", be)
	}
	if url != "http://host:8080" {
		t.Errorf("displayURL = %q", url)
	}
}

func TestBuildBackendDefaultsToLlama(t *testing.T) {
	be, _, err := buildBackend("", "", "", connection{url: "http://host:8080"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := be.(*backend.LlamaCppNative); !ok {
		t.Errorf("empty -backend should default to llama, got %T", be)
	}
}

func TestBuildBackendAnthropic(t *testing.T) {
	be, _, err := buildBackend("anthropic", "sk-test", "claude-sonnet-5-5", connection{})
	if err != nil {
		t.Fatal(err)
	}
	a, ok := be.(*backend.Anthropic)
	if !ok {
		t.Fatalf("want *Anthropic, got %T", be)
	}
	p, _ := a.Props(context.Background())
	if p.ModelID != "claude-sonnet-5-5" {
		t.Errorf("model = %q, want claude-sonnet-5-5", p.ModelID)
	}
}

func TestBuildBackendAnthropicKeyFromEnv(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-from-env")
	be, _, err := buildBackend("claude", "", "", connection{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := be.(*backend.Anthropic); !ok {
		t.Errorf("want *Anthropic, got %T", be)
	}
}

func TestBuildBackendAnthropicNoKey(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	if _, _, err := buildBackend("anthropic", "", "", connection{}); err == nil {
		t.Error("want an error when no API key is available")
	}
}

func TestBuildBackendUnknown(t *testing.T) {
	if _, _, err := buildBackend("bogus", "", "", connection{}); err == nil {
		t.Error("want an error for an unknown backend")
	}
}
