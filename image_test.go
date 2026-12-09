package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHandleImage(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store := newStore(filepath.Join(t.TempDir(), "s.json"))
	store.sessions["s1"] = &Session{ID: "s1", TmuxPane: "%1", Status: StatusStarting}
	c := &controller{store: store}
	mux := http.NewServeMux()
	c.routes(mux)

	post := func(ct string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/sessions/s1/image", bytes.NewReader(body))
		req.Header.Set("Content-Type", ct)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	if rec := post("text/plain", []byte("x")); rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("non-image: got %d", rec.Code)
	}
	if rec := post("image/png", nil); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("empty: got %d", rec.Code)
	}
	if rec := post("image/png", make([]byte, maxImageBytes+1)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("too large: got %d", rec.Code)
	}
	rec := post("image/png", []byte("\x89PNG data"))
	if rec.Code != http.StatusOK {
		t.Fatalf("png: got %d %s", rec.Code, rec.Body)
	}
	var out struct{ Path string }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.Path, imageDir()) || !strings.HasSuffix(out.Path, ".png") {
		t.Errorf("unexpected path %q", out.Path)
	}
	if got, err := os.ReadFile(out.Path); err != nil || string(got) != "\x89PNG data" {
		t.Errorf("saved file mismatch: %v %q", err, got)
	}
}

func TestPruneImages(t *testing.T) {
	dir := t.TempDir()
	old, fresh := filepath.Join(dir, "old.png"), filepath.Join(dir, "fresh.png")
	os.WriteFile(old, []byte("x"), 0o600)
	os.WriteFile(fresh, []byte("x"), 0o600)
	past := time.Now().Add(-8 * 24 * time.Hour)
	os.Chtimes(old, past, past)
	pruneImages(dir, 7*24*time.Hour)
	if _, err := os.Stat(old); err == nil {
		t.Error("old image should be removed")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("fresh image should remain")
	}
}
