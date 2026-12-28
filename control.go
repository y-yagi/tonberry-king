package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Keys that may be sent via tmux (arbitrary keys are not allowed).
var allowedKeys = map[string]bool{
	"Enter": true, "Escape": true, "Up": true, "Down": true, "Left": true, "Right": true,
	"Tab": true, "BTab": true, "C-c": true,
	"1": true, "2": true, "3": true, "4": true, "5": true, "6": true, "7": true, "8": true, "9": true,
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

func tmuxOutput(sock string, stdin []byte, args ...string) (string, error) {
	bin, err := exec.LookPath("tmux")
	if err != nil {
		return "", errors.New("tmux not found (install it, e.g. sudo apt install tmux)")
	}
	if sock != "" {
		args = append([]string{"-S", sock}, args...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("tmux %s: %v %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

func paneAlive(sock, pane string) bool {
	if pane == "" {
		return false
	}
	out, err := tmuxOutput(sock, nil, "display-message", "-p", "-t", pane, "#{pane_id} #{pane_dead}")
	return err == nil && strings.TrimSpace(out) == pane+" 0"
}

type controller struct {
	store     *Store
	claudeBin string
	limit     []string      // command prefix that puts claude under the memory limit (see memlimit.go; may be nil)
	remote    bool          // serves the remote (phone) listener: no launch, actions are tagged in the event log
	prompts   *promptStore  // templates and recent initial instructions (PC only; may be nil)
	tasks     *taskStore    // the TODO list (may be nil)
	projects  *orchestrator // multi-agent projects (may be nil)
}

func (c *controller) routes(mux *http.ServeMux) {
	if !c.remote {
		mux.HandleFunc("POST /api/launch", c.handleLaunch)
		if c.prompts != nil {
			c.prompts.routes(mux)
		}
	}
	if c.tasks != nil {
		c.tasks.routes(mux, c)
	}
	if c.projects != nil {
		c.projects.routes(mux, c.remote)
	}
	mux.HandleFunc("POST /api/sessions/{id}/send", c.handleSend)
	mux.HandleFunc("POST /api/sessions/{id}/keys", c.handleKeys)
	mux.HandleFunc("POST /api/sessions/{id}/stop", c.handleStop)
	mux.HandleFunc("POST /api/sessions/{id}/note", c.handleNote)
	mux.HandleFunc("POST /api/sessions/{id}/image", c.handleImage)
	mux.HandleFunc("GET /api/sessions/{id}/screen", c.handleScreen)
	mux.HandleFunc("POST /api/sessions/{id}/resize", c.handleResize)
	mux.HandleFunc("GET /api/sessions/{id}/skills", c.handleSkills)
}

// logEvent records a dashboard action; actions from the remote listener are
// marked so they can be told apart from the PC.
func (c *controller) logEvent(id, name, detail string) {
	if c.remote {
		detail = strings.TrimSpace("[remote] " + detail)
	}
	c.store.logEvent(id, name, detail)
}

func readJSON(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func expandDir(d string) (string, error) {
	d = strings.TrimSpace(d)
	if d == "~" || strings.HasPrefix(d, "~/") {
		home, _ := os.UserHomeDir()
		d = filepath.Join(home, strings.TrimPrefix(d, "~"))
	}
	if !filepath.IsAbs(d) {
		return "", errors.New("directory must be an absolute path (or ~/...)")
	}
	d = filepath.Clean(d)
	st, err := os.Stat(d)
	if err != nil || !st.IsDir() {
		return "", fmt.Errorf("directory does not exist: %s", d)
	}
	return d, nil
}

// launchSession starts claude in a new tmux session in dir (already expanded),
// registers it and remembers the prompt and directory for the launch dialog.
func (c *controller) launchSession(dir, prompt, extraArgs string) (*Session, error) {
	sess, err := c.launch(launchOptions{dir: dir, name: filepath.Base(dir), prompt: prompt, args: strings.Fields(extraArgs)})
	if err != nil {
		return nil, err
	}
	if c.prompts != nil {
		if err := c.prompts.addRecent(prompt); err != nil {
			log.Printf("save recent prompt: %v", err)
		}
		if err := c.prompts.addDir(dir); err != nil {
			log.Printf("save recent directory: %v", err)
		}
	}
	return sess, nil
}

type launchOptions struct {
	dir     string
	name    string // readable part of the tmux session name
	prompt  string
	args    []string // extra claude arguments
	env     []string // KEY=value pairs for the session
	note    string
	project string // the project the session works for
}

// launch starts claude in a new tmux session and registers it.
func (c *controller) launch(o launchOptions) (*Session, error) {
	bin, err := exec.LookPath(c.claudeBin)
	if err != nil {
		return nil, fmt.Errorf("claude not found: %v", err)
	}

	rb := make([]byte, 3)
	rand.Read(rb)
	base := unsafeName.ReplaceAllString(o.name, "_")
	if len(base) > 24 {
		base = base[:24]
	}
	name := "tk-" + base + "-" + hex.EncodeToString(rb)

	args := historyLimitArgs()
	args = append(args, "new-session", "-d", "-P", "-F", "#{pane_id}\t#{socket_path}",
		"-s", name, "-c", o.dir)
	for _, e := range o.env {
		args = append(args, "-e", e)
	}
	args = append(args, "-x", "200", "-y", "50")
	args = append(args, c.limit...)
	args = append(args, bin)
	args = append(args, o.args...)
	if p := strings.TrimSpace(o.prompt); p != "" {
		args = append(args, "--", p)
	}
	out, err := tmuxOutput("", nil, args...)
	if err != nil {
		return nil, err
	}
	pane, sock, _ := strings.Cut(strings.TrimSpace(out), "\t")
	return c.store.addStarting(name, pane, sock, o), nil
}

func (c *controller) handleLaunch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Dir    string `json:"dir"`
		Prompt string `json:"prompt"`
		Args   string `json:"args"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	dir, err := expandDir(req.Dir)
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	sess, err := c.launchSession(dir, req.Prompt, req.Args)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": sess.ID, "tmux_session": sess.TmuxSession})
}

func (c *controller) target(w http.ResponseWriter, r *http.Request) (Session, bool) {
	sess, ok := c.store.get(r.PathValue("id"))
	if !ok {
		fail(w, http.StatusNotFound, errors.New("session not found"))
		return sess, false
	}
	return sess, true
}

func (c *controller) requirePane(w http.ResponseWriter, sess Session) bool {
	if sess.TmuxPane == "" {
		fail(w, http.StatusConflict, errors.New("cannot send input to a session started outside tmux"))
		return false
	}
	if sess.Status == StatusEnded {
		fail(w, http.StatusConflict, errors.New("session has ended"))
		return false
	}
	return true
}

// sendText pastes text into the session's pane and optionally presses Enter.
func sendText(sess Session, text string, submit bool) error {
	if text != "" {
		// Paste with bracketed paste so newlines do not submit the prompt midway.
		rb := make([]byte, 4)
		rand.Read(rb)
		buf := "tk-" + hex.EncodeToString(rb)
		if _, err := tmuxOutput(sess.TmuxSocket, []byte(text), "load-buffer", "-b", buf, "-"); err != nil {
			return err
		}
		if _, err := tmuxOutput(sess.TmuxSocket, nil, "paste-buffer", "-d", "-p", "-r", "-b", buf, "-t", sess.TmuxPane); err != nil {
			return err
		}
	}
	if submit {
		time.Sleep(200 * time.Millisecond)
		if _, err := tmuxOutput(sess.TmuxSocket, nil, "send-keys", "-t", sess.TmuxPane, "Enter"); err != nil {
			return err
		}
	}
	return nil
}

func (c *controller) handleSend(w http.ResponseWriter, r *http.Request) {
	sess, ok := c.target(w, r)
	if !ok || !c.requirePane(w, sess) {
		return
	}
	var req struct {
		Text   string `json:"text"`
		Submit *bool  `json:"submit"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	text := strings.ReplaceAll(strings.TrimRight(req.Text, "\r\n"), "\r\n", "\n")
	if err := sendText(sess, text, req.Submit == nil || *req.Submit); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	c.logEvent(sess.ID, "WebSend", truncate(text, 120))
	w.WriteHeader(http.StatusNoContent)
}

func (c *controller) handleKeys(w http.ResponseWriter, r *http.Request) {
	sess, ok := c.target(w, r)
	if !ok || !c.requirePane(w, sess) {
		return
	}
	var req struct {
		Keys []string `json:"keys"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if len(req.Keys) == 0 || len(req.Keys) > 10 {
		fail(w, http.StatusBadRequest, errors.New("keys must contain 1 to 10 entries"))
		return
	}
	for _, k := range req.Keys {
		if !allowedKeys[k] {
			fail(w, http.StatusBadRequest, fmt.Errorf("key not allowed: %s", k))
			return
		}
	}
	args := append([]string{"send-keys", "-t", sess.TmuxPane}, req.Keys...)
	if _, err := tmuxOutput(sess.TmuxSocket, nil, args...); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	c.logEvent(sess.ID, "WebKeys", strings.Join(req.Keys, " "))
	w.WriteHeader(http.StatusNoContent)
}

// handleNote sets the memo that tells sessions apart on the dashboard.
func (c *controller) handleNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Note string `json:"note"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if !c.store.setNote(r.PathValue("id"), req.Note) {
		fail(w, http.StatusNotFound, errors.New("session not found"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *controller) handleStop(w http.ResponseWriter, r *http.Request) {
	sess, ok := c.target(w, r)
	if !ok {
		return
	}
	var req struct {
		Mode string `json:"mode"` // interrupt | exit
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	switch req.Mode {
	case "interrupt":
		if !c.requirePane(w, sess) {
			return
		}
		if _, err := tmuxOutput(sess.TmuxSocket, nil, "send-keys", "-t", sess.TmuxPane, "Escape"); err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		c.logEvent(sess.ID, "WebInterrupt", "")
	case "exit":
		switch {
		case sess.PID > 0 && isClaudeProcess(sess.PID):
			if err := syscall.Kill(sess.PID, syscall.SIGTERM); err != nil {
				fail(w, http.StatusInternalServerError, err)
				return
			}
			go func(pid int) { // Force kill if it does not exit within the grace period.
				for i := 0; i < 50; i++ {
					time.Sleep(100 * time.Millisecond)
					if !isClaudeProcess(pid) {
						return
					}
				}
				syscall.Kill(pid, syscall.SIGKILL)
			}(sess.PID)
		case sess.Status == StatusStarting && sess.TmuxPane != "":
			if _, err := tmuxOutput(sess.TmuxSocket, nil, "kill-pane", "-t", sess.TmuxPane); err != nil {
				fail(w, http.StatusInternalServerError, err)
				return
			}
		default:
			fail(w, http.StatusConflict, errors.New("no process to stop"))
			return
		}
		c.logEvent(sess.ID, "WebExit", "")
	default:
		fail(w, http.StatusBadRequest, errors.New("mode must be interrupt or exit"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// maxScreenHistory caps how many scrollback lines /screen returns. Launched
// sessions get a tmux history-limit of at least this, so the lines exist.
const maxScreenHistory = 50000

// historyLimitArgs returns a tmux command (ending in ";") that raises the global
// history-limit to maxScreenHistory before new-session, since a pane's scrollback
// size is fixed when it is created. It never lowers a larger user setting.
func historyLimitArgs() []string {
	if cur, err := tmuxOutput("", nil, "show-options", "-gv", "history-limit"); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(cur)); err == nil && n >= maxScreenHistory {
			return nil
		}
	}
	return []string{"set-option", "-g", "history-limit", strconv.Itoa(maxScreenHistory), ";"}
}

func (c *controller) handleScreen(w http.ResponseWriter, r *http.Request) {
	sess, ok := c.target(w, r)
	if !ok || !c.requirePane(w, sess) {
		return
	}
	// history=N also includes up to N lines of tmux scrollback above the visible area.
	args := []string{"capture-pane", "-p", "-t", sess.TmuxPane}
	if n, err := strconv.Atoi(r.URL.Query().Get("history")); err == nil && n > 0 {
		args = append(args, "-S", strconv.Itoa(-min(n, maxScreenHistory)))
	}
	out, err := tmuxOutput(sess.TmuxSocket, nil, args...)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	if size, err := tmuxOutput(sess.TmuxSocket, nil, "display-message", "-p", "-t", sess.TmuxPane, "#{pane_width}x#{pane_height}"); err == nil {
		w.Header().Set("X-Pane-Size", strings.TrimSpace(size))
	}
	// Capture again with attributes to pick up the dimmed prompt suggestion.
	if styled, err := tmuxOutput(sess.TmuxSocket, nil, "capture-pane", "-p", "-e", "-t", sess.TmuxPane); err == nil {
		if sug := parseSuggestion(styled); sug != "" {
			w.Header().Set("X-Suggestion", url.QueryEscape(sug))
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	io.WriteString(w, strings.TrimRight(out, "\n")+"\n")
}

// parseSuggestion extracts the prompt suggestion Claude Code shows as dimmed
// text in an empty input box: "❯\u00a0" followed by a run in SGR 2 (older
// versions) or in a foreground color such as 38;5;240 (newer versions). Typed
// text has no styling, so it returns "" when the input box holds typed text or
// no suggestion is shown.
func parseSuggestion(styled string) string {
	const prompt = "❯\u00a0"
	lines := strings.Split(styled, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		idx := strings.LastIndex(lines[i], prompt)
		if idx < 0 {
			continue
		}
		rest, ok := strings.CutPrefix(lines[i][idx+len(prompt):], "\x1b[")
		if !ok {
			return ""
		}
		params, body, ok := strings.Cut(rest, "m")
		if !ok || !isSuggestionSGR(params) {
			return ""
		}
		text, _, _ := strings.Cut(body, "\x1b[")
		return strings.TrimSpace(text)
	}
	return ""
}

// isSuggestionSGR reports whether SGR parameters start dimmed or colored text.
func isSuggestionSGR(params string) bool {
	first, _, _ := strings.Cut(params, ";")
	n, err := strconv.Atoi(first)
	if err != nil {
		return false
	}
	return n == 2 || n == 38 || (n >= 30 && n <= 37) || (n >= 90 && n <= 97)
}

// handleResize changes the column count of the tmux window. With auto=true it
// restores automatic sizing to the attached clients.
func (c *controller) handleResize(w http.ResponseWriter, r *http.Request) {
	sess, ok := c.target(w, r)
	if !ok || !c.requirePane(w, sess) {
		return
	}
	var req struct {
		Cols int  `json:"cols"`
		Auto bool `json:"auto"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	args := []string{"resize-window", "-t", sess.TmuxPane}
	switch {
	case req.Auto:
		args = append(args, "-A")
	case req.Cols >= 40 && req.Cols <= 500:
		args = append(args, "-x", strconv.Itoa(req.Cols))
	default:
		fail(w, http.StatusBadRequest, errors.New("cols must be between 40 and 500"))
		return
	}
	if _, err := tmuxOutput(sess.TmuxSocket, nil, args...); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// maxImageBytes caps an uploaded screenshot.
const maxImageBytes = 10 << 20

// imageTypes maps the accepted Content-Type values to file extensions.
var imageTypes = map[string]string{
	"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp",
}

func imageDir() string { return filepath.Join(stateDir(), "images") }

// pruneImages removes uploaded images older than maxAge.
func pruneImages(dir string, maxAge time.Duration) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > maxAge {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// handleImage stores an uploaded screenshot on disk and returns its absolute
// path, which the dashboard inserts into the instruction as an @-reference so
// Claude Code reads the image.
func (c *controller) handleImage(w http.ResponseWriter, r *http.Request) {
	sess, ok := c.target(w, r)
	if !ok || !c.requirePane(w, sess) {
		return
	}
	ct, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	ext, ok := imageTypes[strings.TrimSpace(strings.ToLower(ct))]
	if !ok {
		fail(w, http.StatusUnsupportedMediaType, errors.New("image must be png, jpeg, gif or webp"))
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxImageBytes+1))
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if len(data) == 0 || len(data) > maxImageBytes {
		fail(w, http.StatusRequestEntityTooLarge, fmt.Errorf("image must be 1 byte to %d MB", maxImageBytes>>20))
		return
	}
	dir := imageDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	pruneImages(dir, 7*24*time.Hour)
	rb := make([]byte, 8)
	rand.Read(rb)
	path := filepath.Join(dir, time.Now().Format("20060102-150405")+"-"+hex.EncodeToString(rb)+ext)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	c.logEvent(sess.ID, "WebImage", filepath.Base(path))
	writeJSON(w, http.StatusOK, map[string]string{"path": path})
}
