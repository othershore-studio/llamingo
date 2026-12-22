// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package backend_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/othershore-studio/llamingo/internal/anthropictest"
	"github.com/othershore-studio/llamingo/internal/backend"
)

// Vision capability comes from /props modalities, across the two shapes seen in the
// wild (a {"vision":true} boolean and an {"input":[...]} list); absent modalities —
// an older build or a text-only server — defaults to false so the UI hides the
// attach-image affordance rather than offering something the server will reject.
func TestLlamaPropsVision(t *testing.T) {
	cases := []struct {
		name  string
		props string
		want  bool
	}{
		{"vision bool true", `{"n_ctx":4096,"modalities":{"vision":true}}`, true},
		{"vision bool false", `{"n_ctx":4096,"modalities":{"vision":false}}`, false},
		{"input array has image", `{"n_ctx":4096,"modalities":{"input":["text","image"]}}`, true},
		{"input array text only", `{"n_ctx":4096,"modalities":{"input":["text"]}}`, false},
		{"no modalities field", `{"n_ctx":4096}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/props" {
					io.WriteString(w, c.props)
					return
				}
				http.NotFound(w, r)
			}))
			defer srv.Close()
			p, err := backend.New(srv.URL, backend.WithHTTPClient(srv.Client())).Props(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if p.Vision != c.want {
				t.Errorf("Vision = %v, want %v", p.Vision, c.want)
			}
		})
	}
}

// A user message carrying an image is sent to llama-server as OpenAI content parts
// (text + an image_url data URL), not the plain-string content shape — and the
// base64 is built at the wire boundary, so the raw bytes are what the Message holds.
func TestLlamaChatStreamEncodesImage(t *testing.T) {
	imgBytes := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 1, 2, 3}
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	be := backend.New(srv.URL, backend.WithHTTPClient(srv.Client()))
	err := be.ChatStream(context.Background(), backend.ChatRequest{
		Messages: []backend.Message{{
			Role:    backend.RoleUser,
			Content: "what is this?",
			Images:  []backend.Image{{MediaType: "image/png", Data: imgBytes}},
		}},
	}, func(backend.Delta) error { return nil })
	if err != nil {
		t.Fatal(err)
	}

	var body struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(gotBody, &body); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	if len(body.Messages) != 1 {
		t.Fatalf("messages = %d, want 1", len(body.Messages))
	}
	var parts []map[string]any
	if err := json.Unmarshal(body.Messages[0].Content, &parts); err != nil {
		t.Fatalf("content is not a parts array: %v (raw: %s)", err, body.Messages[0].Content)
	}
	var sawText, sawImage bool
	wantURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(imgBytes)
	for _, p := range parts {
		switch p["type"] {
		case "text":
			sawText = true
		case "image_url":
			sawImage = true
			iu, _ := p["image_url"].(map[string]any)
			if iu["url"] != wantURL {
				t.Errorf("image_url.url = %v, want %v", iu["url"], wantURL)
			}
		}
	}
	if !sawText || !sawImage {
		t.Errorf("parts missing something: sawText=%v sawImage=%v (%v)", sawText, sawImage, parts)
	}
}

// Every current Claude model accepts image input and the Messages API exposes no
// capability flag, so the Anthropic backend reports vision unconditionally.
func TestAnthropicPropsVision(t *testing.T) {
	p, err := backend.NewAnthropic("k").Props(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !p.Vision {
		t.Error("Anthropic Props.Vision = false, want true")
	}
}

// A user message with an image becomes an Anthropic image block with a base64 source.
func TestAnthropicChatStreamEncodesImage(t *testing.T) {
	imgBytes := []byte{0x89, 'P', 'N', 'G', 7, 7, 7}
	srv := anthropictest.NewServer(anthropictest.TextTurn("ok", 5, 1))
	defer srv.Close()
	a := backend.NewAnthropic("k",
		backend.WithAnthropicBaseURL(srv.URL),
		backend.WithAnthropicHTTPClient(srv.Client()),
		backend.WithAnthropicModel("claude-haiku-5-5"))

	err := a.ChatStream(context.Background(), backend.ChatRequest{
		Messages: []backend.Message{{
			Role:    backend.RoleUser,
			Content: "what is this?",
			Images:  []backend.Image{{MediaType: "image/png", Data: imgBytes}},
		}},
	}, func(backend.Delta) error { return nil })
	if err != nil {
		t.Fatal(err)
	}

	raw := srv.LastRequest()
	if raw == nil {
		t.Fatal("no request captured")
	}
	var body struct {
		Messages []struct {
			Role    string           `json:"role"`
			Content []map[string]any `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	if len(body.Messages) == 0 {
		t.Fatal("no messages in request")
	}
	var img map[string]any
	for _, b := range body.Messages[0].Content {
		if b["type"] == "image" {
			img = b
		}
	}
	if img == nil {
		t.Fatalf("no image block in user content: %+v", body.Messages[0].Content)
	}
	src, _ := img["source"].(map[string]any)
	if src["type"] != "base64" || src["media_type"] != "image/png" {
		t.Errorf("image source = %+v, want type base64, media_type image/png", src)
	}
	if src["data"] != base64.StdEncoding.EncodeToString(imgBytes) {
		t.Error("image data is not the base64 of the input bytes")
	}
}
