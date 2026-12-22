// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package httpapi

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"testing"

	"github.com/othershore-studio/llamingo/internal/backend"
	"github.com/othershore-studio/llamingo/internal/store"
)

// uploadPart builds a multipart body with one "file" part carrying the given bytes
// and Content-Type (a browser sets a real image type — not octet-stream).
func uploadPart(t *testing.T, filename, contentType string, data []byte) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Disposition", `form-data; name="file"; filename="`+filename+`"`)
	hdr.Set("Content-Type", contentType)
	fw, err := mw.CreatePart(hdr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf, mw.FormDataContentType()
}

// Uploading an image stores it under the chat's attachments/ and returns a ref +
// name + media type; the serve route then hands the bytes back.
func TestUploadAttachment(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c, err := st.NewChat("Vision")
	if err != nil {
		t.Fatal(err)
	}
	srv := New(nil, st) // the upload path never touches the backend

	png := []byte("\x89PNG\r\n\x1a\nFAKEBYTES")
	body, ct := uploadPart(t, "cat.png", "image/png", png)
	req := httptest.NewRequest(http.MethodPost, "/api/conversations/"+c.ID+"/attachments", body)
	req.Header.Set("Content-Type", ct)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload status %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Ref       string `json:"ref"`
		Name      string `json:"name"`
		MediaType string `json:"mediaType"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.MediaType != "image/png" || resp.Ref == "" || resp.Name == "" {
		t.Fatalf("unexpected upload response: %+v", resp)
	}

	// The stored bytes come back from the serve route.
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/conversations/"+c.ID+"/attachments/"+resp.Name, nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("serve uploaded attachment: status %d", rec2.Code)
	}
	if !bytes.Equal(rec2.Body.Bytes(), png) {
		t.Error("served bytes differ from the uploaded image")
	}
}

// A non-image upload (or SVG) is rejected — a vision model takes raster images only.
func TestUploadAttachmentRejectsNonImage(t *testing.T) {
	st, _ := store.Open(t.TempDir())
	c, _ := st.NewChat("Vision")
	srv := New(nil, st)

	body, ct := uploadPart(t, "notes.txt", "text/plain", []byte("hello"))
	req := httptest.NewRequest(http.MethodPost, "/api/conversations/"+c.ID+"/attachments", body)
	req.Header.Set("Content-Type", ct)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("non-image upload status = %d, want 415", rec.Code)
	}
}

// GET /api/props surfaces the model's vision capability so the composer can gate
// the attach-image affordance; the Anthropic backend reports it true.
func TestPropsReportsVision(t *testing.T) {
	st, _ := store.Open(t.TempDir())
	srv := New(backend.NewAnthropic("k"), st)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/props", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("props status %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Vision bool `json:"vision"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Vision {
		t.Error("props vision = false, want true for the Anthropic backend")
	}
}

// The conversation builder loads a user turn's attached images (by name, from
// attachments/) into backend.Message.Images bytes for the vision model.
func TestPriorMessagesLoadsInputImages(t *testing.T) {
	st, _ := store.Open(t.TempDir())
	c, _ := st.NewChat("Vision")
	png := []byte("\x89PNGdata")
	if _, err := st.SaveAttachment(c.ID, "pic.png", png); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendUserMessage(c.ID, "what is this?", []string{"pic.png"}); err != nil {
		t.Fatal(err)
	}
	srv := New(backend.New("http://unused.invalid"), st) // llama path (not anthropic); priorMessages makes no backend call

	entries, err := st.LoadConversation(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	msgs := srv.priorMessages(c.ID, entries)
	var user *backend.Message
	for i := range msgs {
		if msgs[i].Role == backend.RoleUser {
			user = &msgs[i]
		}
	}
	if user == nil {
		t.Fatal("no user message in projection")
	}
	if len(user.Images) != 1 || user.Images[0].MediaType != "image/png" || !bytes.Equal(user.Images[0].Data, png) {
		t.Fatalf("user image not loaded into the message: %+v", user.Images)
	}
}
