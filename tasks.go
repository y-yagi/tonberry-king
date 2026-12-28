package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	TaskTodo    = "todo"
	TaskRunning = "running" // an agent session was launched for it and is still alive
	TaskReview  = "review"  // the agent session has ended; waiting for a human to check
	TaskDone    = "done"

	maxTasks = 500
)

// Task is a TODO. Body is the instruction handed to an agent when the task is
// run; it may be empty for a plain TODO that is only tracked.
type Task struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	Dir       string    `json:"dir,omitempty"`  // directory the agent is launched in
	Args      string    `json:"args,omitempty"` // extra claude arguments
	Status    string    `json:"status"`
	SessionID string    `json:"session_id,omitempty"` // the session launched for it, as returned by the launch; snapshots have the current ID
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// taskStore keeps the TODO list in a JSON file next to the session state.
type taskStore struct {
	path  string
	mu    sync.Mutex
	tasks []*Task // oldest first
}

func newTaskStore(path string) *taskStore {
	ts := &taskStore{path: path}
	if b, err := os.ReadFile(path); err == nil {
		json.Unmarshal(b, &ts.tasks)
	}
	return ts
}

// save writes the list atomically. Caller holds mu.
func (ts *taskStore) save() error {
	b, err := json.MarshalIndent(ts.tasks, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(ts.path), 0o700); err != nil {
		return err
	}
	tmp := ts.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, ts.path)
}

// effective is the status shown to the user: a running task whose session
// has ended (or is gone) needs a human review. It is derived rather than
// stored so a missed hook cannot leave a task stuck in running.
func effective(t Task, findSession func(id string) (Session, bool)) string {
	if t.Status != TaskRunning {
		return t.Status
	}
	if s, ok := findSession(t.SessionID); !ok || s.Status == StatusEnded {
		return TaskReview
	}
	return TaskRunning
}

func (ts *taskStore) snapshot(findSession func(id string) (Session, bool)) []Task {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	out := make([]Task, 0, len(ts.tasks))
	for _, t := range ts.tasks {
		c := *t
		c.Status = effective(c, findSession)
		if s, ok := findSession(c.SessionID); ok {
			c.SessionID = s.ID
		}
		out = append(out, c)
	}
	return out
}

func deriveTitle(body string) string {
	first, _, _ := strings.Cut(strings.TrimSpace(body), "\n")
	return truncate(strings.TrimSpace(first), 80)
}

// normalize trims and validates the user-editable fields. A task needs a
// title or an instruction; the title defaults to the instruction's first line.
func normalize(t *Task) error {
	t.Body = strings.TrimSpace(t.Body)
	t.Title = strings.TrimSpace(t.Title)
	if t.Title == "" {
		t.Title = deriveTitle(t.Body)
	}
	if t.Title == "" {
		return errors.New("title or instruction is required")
	}
	if t.Dir = strings.TrimSpace(t.Dir); t.Dir != "" {
		dir, err := expandDir(t.Dir)
		if err != nil {
			return err
		}
		t.Dir = dir
	}
	return nil
}

func (ts *taskStore) add(t Task) (Task, error) {
	if err := normalize(&t); err != nil {
		return Task{}, err
	}
	rb := make([]byte, 4)
	rand.Read(rb)
	now := time.Now()
	t.ID, t.Status, t.SessionID, t.CreatedAt, t.UpdatedAt = hex.EncodeToString(rb), TaskTodo, "", now, now

	ts.mu.Lock()
	defer ts.mu.Unlock()
	if len(ts.tasks) >= maxTasks {
		return Task{}, errors.New("too many tasks; delete finished ones first")
	}
	ts.tasks = append(ts.tasks, &t)
	return t, ts.save()
}

var errNoTask = errors.New("task not found")

// update applies fn to the task under the lock and saves it.
func (ts *taskStore) update(id string, fn func(t *Task) error) (Task, error) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for _, t := range ts.tasks {
		if t.ID != id {
			continue
		}
		if err := fn(t); err != nil {
			return Task{}, err
		}
		t.UpdatedAt = time.Now()
		return *t, ts.save()
	}
	return Task{}, errNoTask
}

func (ts *taskStore) remove(id string) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for i, t := range ts.tasks {
		if t.ID == id {
			ts.tasks = append(ts.tasks[:i], ts.tasks[i+1:]...)
			return ts.save()
		}
	}
	return errNoTask
}

func taskErrCode(err error) int {
	if errors.Is(err, errNoTask) {
		return http.StatusNotFound
	}
	return http.StatusBadRequest
}

// routes registers the task API. The remote (phone) listener may only read
// and add tasks; everything that edits, runs or deletes them is PC only.
func (ts *taskStore) routes(mux *http.ServeMux, c *controller) {
	list := func(w http.ResponseWriter) {
		writeJSON(w, http.StatusOK, map[string]any{"tasks": ts.snapshot(c.taskSession)})
	}
	mux.HandleFunc("GET /api/tasks", func(w http.ResponseWriter, r *http.Request) { list(w) })
	mux.HandleFunc("POST /api/tasks", func(w http.ResponseWriter, r *http.Request) {
		var t Task
		if err := readJSON(r, &t); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if _, err := ts.add(Task{Title: t.Title, Body: t.Body, Dir: t.Dir, Args: t.Args}); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		list(w)
	})
	if c.remote {
		return
	}
	mux.HandleFunc("PUT /api/tasks/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req Task
		if err := readJSON(r, &req); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if err := normalize(&req); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		_, err := ts.update(r.PathValue("id"), func(t *Task) error {
			t.Title, t.Body, t.Dir, t.Args = req.Title, req.Body, req.Dir, req.Args
			return nil
		})
		if err != nil {
			fail(w, taskErrCode(err), err)
			return
		}
		list(w)
	})
	mux.HandleFunc("POST /api/tasks/{id}/status", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Status string `json:"status"`
		}
		if err := readJSON(r, &req); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		// running is only entered through run, which also records the session.
		if req.Status != TaskTodo && req.Status != TaskReview && req.Status != TaskDone {
			fail(w, http.StatusBadRequest, errors.New("status must be todo, review or done"))
			return
		}
		_, err := ts.update(r.PathValue("id"), func(t *Task) error {
			t.Status = req.Status
			if req.Status == TaskTodo {
				t.SessionID = ""
			}
			return nil
		})
		if err != nil {
			fail(w, taskErrCode(err), err)
			return
		}
		list(w)
	})
	mux.HandleFunc("POST /api/tasks/{id}/run", c.handleTaskRun)
	mux.HandleFunc("DELETE /api/tasks/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := ts.remove(r.PathValue("id")); err != nil {
			fail(w, taskErrCode(err), err)
			return
		}
		list(w)
	})
}

// taskSession finds the session launched for a task. The ID given by the launch
// is replaced as soon as claude reports its own, and again on /clear, but the
// tmux session in it stays the same.
func (c *controller) taskSession(id string) (Session, bool) {
	if name, ok := strings.CutPrefix(id, launchIDPrefix); ok {
		return c.store.byTmuxSession(name)
	}
	return c.store.get(id)
}

// handleTaskRun launches a new agent session with the task's instruction.
func (c *controller) handleTaskRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var task Task
	found := false
	for _, t := range c.tasks.snapshot(c.taskSession) {
		if t.ID == id {
			task, found = t, true
		}
	}
	if !found {
		fail(w, http.StatusNotFound, errNoTask)
		return
	}
	if task.Status == TaskRunning {
		fail(w, http.StatusConflict, errors.New("task is already running"))
		return
	}
	if task.Body == "" {
		fail(w, http.StatusBadRequest, errors.New("this task has no instruction for the agent"))
		return
	}
	if task.Dir == "" {
		fail(w, http.StatusBadRequest, errors.New("set a directory before running this task"))
		return
	}
	sess, err := c.launchSession(task.Dir, task.Body, task.Args)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	_, err = c.tasks.update(id, func(t *Task) error {
		t.Status, t.SessionID = TaskRunning, sess.ID
		return nil
	})
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"session_id": sess.ID, "tasks": c.tasks.snapshot(c.taskSession)})
}
