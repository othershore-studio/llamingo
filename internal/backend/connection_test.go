// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package backend

import (
	"testing"
)

func TestFromSpecLlama(t *testing.T) {
	for _, kind := range []string{"", "llama", "LLAMA"} {
		be, err := FromSpec(ConnectionSpec{Kind: kind, URL: "http://host:8080", Token: "tok"})
		if err != nil {
			t.Fatalf("kind %q: %v", kind, err)
		}
		l, ok := be.(*LlamaCppNative)
		if !ok {
			t.Fatalf("kind %q: want *LlamaCppNative, got %T", kind, be)
		}
		if l.BaseURL() != "http://host:8080" {
			t.Errorf("kind %q: BaseURL = %q", kind, l.BaseURL())
		}
		if l.Token() != "tok" {
			t.Errorf("kind %q: Token = %q", kind, l.Token())
		}
	}
}

func TestFromSpecAnthropic(t *testing.T) {
	for _, kind := range []string{"anthropic", "claude", "Claude"} {
		be, err := FromSpec(ConnectionSpec{Kind: kind, Token: "sk-x", Model: "claude-sonnet-5-5"})
		if err != nil {
			t.Fatalf("kind %q: %v", kind, err)
		}
		a, ok := be.(*Anthropic)
		if !ok {
			t.Fatalf("kind %q: want *Anthropic, got %T", kind, be)
		}
		if a.model != "claude-sonnet-5-5" {
			t.Errorf("kind %q: model = %q", kind, a.model)
		}
	}
}

func TestFromSpecAnthropicNoKey(t *testing.T) {
	if _, err := FromSpec(ConnectionSpec{Kind: "anthropic"}); err == nil {
		t.Error("want an error for anthropic with no API key")
	}
}

func TestSwitchReconfiguresLlamaInPlace(t *testing.T) {
	sw := NewSwitch(New("http://a:1"))
	before := sw.delegate
	if err := sw.Activate(ConnectionSpec{Kind: "llama", URL: "http://b:2/", Token: "t"}); err != nil {
		t.Fatal(err)
	}
	if sw.delegate != before {
		t.Error("a same-kind llama change should reconfigure in place, not rebuild")
	}
	if sw.BaseURL() != "http://b:2" {
		t.Errorf("BaseURL = %q, want http://b:2 (trailing slash trimmed)", sw.BaseURL())
	}
	if sw.Kind() != "llama" {
		t.Errorf("Kind = %q", sw.Kind())
	}
}

func TestSwitchRebuildsOnKindChange(t *testing.T) {
	sw := NewSwitch(New("http://a:1"))
	if sw.Kind() != "llama" {
		t.Fatalf("initial Kind = %q, want llama", sw.Kind())
	}

	if err := sw.Activate(ConnectionSpec{Kind: "anthropic", Token: "sk-x", Model: "claude-haiku-5-5"}); err != nil {
		t.Fatal(err)
	}
	if sw.Kind() != "anthropic" {
		t.Errorf("Kind after anthropic activate = %q", sw.Kind())
	}
	if _, ok := sw.delegate.(*Anthropic); !ok {
		t.Errorf("delegate = %T, want *Anthropic", sw.delegate)
	}

	if err := sw.Activate(ConnectionSpec{Kind: "llama", URL: "http://c:3"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := sw.delegate.(*LlamaCppNative); !ok {
		t.Errorf("delegate = %T, want *LlamaCppNative", sw.delegate)
	}
	if sw.BaseURL() != "http://c:3" {
		t.Errorf("BaseURL = %q", sw.BaseURL())
	}
}

func TestSwitchActivateErrorLeavesUnchanged(t *testing.T) {
	sw := NewSwitch(New("http://a:1"))
	before := sw.delegate
	if err := sw.Activate(ConnectionSpec{Kind: "anthropic", Token: ""}); err == nil {
		t.Fatal("want an error activating anthropic with no key")
	}
	if sw.delegate != before || sw.Kind() != "llama" {
		t.Error("a failed Activate must leave the switch unchanged")
	}
}

// TestSwitchConcurrentReadDuringActivate exercises the delegate swap against
// concurrent reads; run with -race to catch a data race on the delegate.
func TestSwitchConcurrentReadDuringActivate(t *testing.T) {
	sw := NewSwitch(New("http://a:1"))
	done := make(chan struct{})
	go func() {
		for i := 0; i < 2000; i++ {
			_ = sw.BaseURL()
			_ = sw.Token()
			_ = sw.Kind()
		}
		close(done)
	}()
	for i := 0; i < 2000; i++ {
		_ = sw.Activate(ConnectionSpec{Kind: "llama", URL: "http://b:2", Token: "t"})
	}
	<-done
}
