package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestTaskStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasks.json")
	ts := newTaskStore(path)

	if _, err := ts.add(Task{Title: " ", Body: "  "}); err == nil {
		t.Fatal("task without title and instruction accepted")
	}
	plain, err := ts.add(Task{Title: "buy milk"})
	if err != nil || plain.Body != "" || plain.Title != "buy milk" {
		t.Fatalf("plain todo = %+v, %v", plain, err)
	}
	ts.remove(plain.ID)
	if _, err := ts.add(Task{Body: "x", Dir: "relative/dir"}); err == nil {
		t.Fatal("relative directory accepted")
	}
	a, err := ts.add(Task{Body: "fix the bug\nsee issue 12", Dir: "/tmp"})
	if err != nil {
		t.Fatal(err)
	}
	if a.Title != "fix the bug" || a.Status != TaskTodo {
		t.Fatalf("task = %+v", a)
	}

	// Persisted across restarts.
	ts = newTaskStore(path)
	none := func(string) (Session, bool) { return Session{}, false }
	if got := ts.snapshot(none); len(got) != 1 || got[0].ID != a.ID {
		t.Fatalf("reloaded = %+v", got)
	}

	// A running task follows its session and turns into review when it ends.
	ts.update(a.ID, func(x *Task) error { x.Status, x.SessionID = TaskRunning, "s1"; return nil })
	alive := func(string) (Session, bool) { return Session{Status: StatusRunning}, true }
	ended := func(string) (Session, bool) { return Session{Status: StatusEnded}, true }
	if got := ts.snapshot(alive)[0].Status; got != TaskRunning {
		t.Fatalf("alive: %s", got)
	}
	if got := ts.snapshot(ended)[0].Status; got != TaskReview {
		t.Fatalf("ended: %s", got)
	}
	if got := ts.snapshot(none)[0].Status; got != TaskReview {
		t.Fatalf("gone: %s", got)
	}

	if err := ts.remove(a.ID); err != nil {
		t.Fatal(err)
	}
	if err := ts.remove(a.ID); err != errNoTask {
		t.Fatalf("second remove = %v", err)
	}
}

func TestTaskRoutesRemote(t *testing.T) {
	store := newStore(filepath.Join(t.TempDir(), "s.json"))
	ts := newTaskStore(filepath.Join(t.TempDir(), "tasks.json"))
	mux := newMux(store, &controller{store: store, remote: true, tasks: ts}, true, func(*http.Request) bool { return true })

	do := func(method, path, body string) int {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		return w.Code
	}
	if c := do("POST", "/api/tasks", `{"body":"from phone"}`); c != 200 {
		t.Fatalf("add = %d", c)
	}
	if c := do("GET", "/api/tasks", ""); c != 200 {
		t.Fatalf("list = %d", c)
	}
	id := ts.snapshot(func(string) (Session, bool) { return Session{}, false })[0].ID
	for _, r := range [][2]string{{"POST", "/api/tasks/" + id + "/run"}, {"DELETE", "/api/tasks/" + id}, {"PUT", "/api/tasks/" + id}, {"POST", "/api/tasks/" + id + "/status"}} {
		if c := do(r[0], r[1], `{}`); c == 200 {
			t.Fatalf("%s %s allowed on remote", r[0], r[1])
		}
	}
}

// A launched task stays running while its session changes its ID.
func TestTaskFollowsSession(t *testing.T) {
	store := newStore(filepath.Join(t.TempDir(), "s.json"))
	ts := newTaskStore(filepath.Join(t.TempDir(), "tasks.json"))
	c := &controller{store: store, tasks: ts}
	a, err := ts.add(Task{Body: "x", Dir: "/tmp"})
	if err != nil {
		t.Fatal(err)
	}
	sess := store.addStarting("tk-x", "%1", "/sock", launchOptions{dir: "/tmp"})
	ts.update(a.ID, func(x *Task) error { x.Status, x.SessionID = TaskRunning, sess.ID; return nil })
	check := func(id, status string) {
		t.Helper()
		if got := ts.snapshot(c.taskSession)[0]; got.SessionID != id || got.Status != status {
			t.Fatalf("got %s %s, want %s %s", got.SessionID, got.Status, id, status)
		}
	}
	check(sess.ID, TaskRunning)

	ev := map[string]any{"hook_event_name": "SessionStart", "_pid": 42.0, "_tmux_pane": "%1", "_tmux_socket": "/sock", "cwd": "/tmp"}
	ev["session_id"] = "first"
	store.apply(ev)
	check("first", TaskRunning)
	ev["session_id"], ev["source"] = "second", "clear"
	store.apply(ev)
	check("second", TaskRunning)

	// An ended session in the same tmux session does not hide the live one.
	store.mu.Lock()
	store.sessions["old"] = &Session{ID: "old", TmuxSession: "tk-x", Status: StatusEnded}
	store.mu.Unlock()
	for range 20 {
		check("second", TaskRunning)
	}
	store.apply(map[string]any{"hook_event_name": "SessionEnd", "session_id": "second"})
	if got := ts.snapshot(c.taskSession)[0]; got.Status != TaskReview {
		t.Fatalf("after the end: %s", got.Status)
	}
}
