package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHandoffNoteLoadedOnceAfterClear(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := handoffNotePath("/tmp/x")
	os.MkdirAll(filepath.Dir(path), 0o700)
	os.WriteFile(path, []byte("# note"), 0o600)
	ev := map[string]any{"hook_event_name": "SessionStart", "source": "startup", "cwd": "/tmp/x"}
	if text, _ := handoffHookContext(ev); text != "" {
		t.Fatal("note must only load after /clear")
	}
	ev["source"] = "clear"
	text, done := handoffHookContext(ev)
	if !strings.HasSuffix(text, "# note") {
		t.Fatalf("unexpected context %q", text)
	}
	done()
	if text, _ := handoffHookContext(ev); text != "" {
		t.Fatal("note loaded twice")
	}
	os.WriteFile(path, []byte("# old"), 0o600)
	if text, _ := loadHandoffNote("/tmp/x", time.Now().Add(25*time.Hour)); text != "" {
		t.Fatal("stale note loaded")
	}
}

func TestContextWarning(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("HANDOFF_THRESHOLD_TOKENS", "1000")
	t.Setenv("HANDOFF_STEP_TOKENS", "500")
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	write := func(n string) {
		os.WriteFile(tr, []byte(`{"type":"assistant","message":{"usage":{"input_tokens":1,"cache_creation_input_tokens":2,"cache_read_input_tokens":`+n+`}}}
{"type":"assistant","isSidechain":true,"message":{"usage":{"input_tokens":999999}}}
{"type":"user"}
`), 0o600)
	}
	for _, c := range []struct {
		n    string
		warn bool
	}{{"900", false}, {"1000", true}, {"1400", false}, {"1500", true}} {
		write(c.n)
		if got := contextWarning("s1", tr) != ""; got != c.warn {
			t.Errorf("%s tokens: warn=%v, want %v", c.n, got, c.warn)
		}
	}
}

func TestReserveIsPerPane(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TMUX", "/tmp/sock,1,0")
	t.Setenv("TMUX_PANE", "%1")
	reserve := func(addr string) string {
		var out bytes.Buffer
		if err := runHandoff([]string{"reserve"}, addr, &out); err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out.String())
	}
	if got := reserve("127.0.0.1:1"); got != "manual" || takeClearReservation() {
		t.Fatalf("without a server: %q", got)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	if got := reserve(strings.TrimPrefix(srv.URL, "http://")); got != "auto" {
		t.Fatalf("got %q", got)
	}
	t.Setenv("TMUX_PANE", "%2")
	if takeClearReservation() {
		t.Fatal("another pane took the reservation")
	}
	t.Setenv("TMUX_PANE", "%1")
	if !takeClearReservation() || takeClearReservation() {
		t.Fatal("reservation must be consumed exactly once")
	}
}

func TestInstallHandoffSkill(t *testing.T) {
	home := t.TempDir()
	path, err := installSkill(home, "handoff", "/opt/tonberry-king", false)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "\n/opt/tonberry-king handoff path\n") || strings.Contains(string(b), "{{exe}}") {
		t.Fatal("exe not filled in")
	}
	os.WriteFile(path, []byte("mine"), 0o644)
	if _, err := installSkill(home, "handoff", "/opt/tonberry-king", false); err == nil {
		t.Fatal("overwrote a modified skill")
	}
	if _, err := installSkill(home, "handoff", "/opt/tonberry-king", true); err != nil {
		t.Fatal(err)
	}

	home = t.TempDir()
	os.MkdirAll(filepath.Join(home, ".claude", "skills"), 0o755)
	os.Symlink(t.TempDir(), filepath.Join(home, ".claude", "skills", "handoff"))
	if _, err := installSkill(home, "handoff", "/opt/tonberry-king", true); err == nil {
		t.Fatal("wrote through a symlink")
	}
}

// Runs against a private tmux server whose pane records what is typed.
func TestAutoClear(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	defer func(d time.Duration) { handoffSettle = d }(handoffSettle)
	handoffSettle = 50 * time.Millisecond

	dir, err := os.MkdirTemp("", "tk") // short path: unix socket names are limited
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock, typed := filepath.Join(dir, "s"), filepath.Join(dir, "typed")
	pane, err := tmuxOutput(sock, nil, "-f", "/dev/null", "new-session", "-d", "-P", "-F", "#{pane_id}", "cat > "+typed)
	if err != nil {
		t.Fatal(err)
	}
	defer tmuxOutput(sock, nil, "kill-server")
	pane = strings.TrimSpace(pane)

	waitTyped := func(want string) {
		t.Helper()
		var b []byte
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if b, _ = os.ReadFile(typed); string(b) == want {
				return
			}
		}
		t.Fatalf("typed %q, want %q", b, want)
	}

	s := newStore(filepath.Join(dir, "sessions.json"))
	ev := func(id, name, source string) {
		s.apply(map[string]any{"session_id": id, "hook_event_name": name, "source": source,
			"_pid": float64(4242), "_tmux_pane": pane, "_tmux_socket": sock})
	}
	c := &controller{store: s}

	ev("old", "UserPromptSubmit", "")
	c.autoClear("old", true) // the turn is still running: nothing may be typed
	if b, _ := os.ReadFile(typed); len(b) != 0 {
		t.Fatalf("typed %q into a busy session", b)
	}

	ev("old", "Stop", "")
	done := make(chan struct{})
	go func() { c.autoClear("old", true); close(done) }()
	waitTyped("/clear\n")
	ev("new", "SessionStart", "clear")
	waitTyped("/clear\n" + handoffResumePrompt + "\n")
	<-done
}
