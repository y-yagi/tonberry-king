package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The handoff feature lets a session save a note, /clear itself and resume from
// the note. Claude writes the note following the embedded skill; the hook
// (with -handoff) injects it after /clear and warns about a large context; the
// server types /clear into the tmux pane.

//go:embed skills/handoff/SKILL.md
var handoffSkill string

const (
	handoffMaxAge       = 24 * time.Hour // older notes are considered stale and not loaded
	handoffResumePrompt = "引き継ぎ資料の「次にやること」から作業を再開してください"
)

// Delays around the automatic /clear; variables so tests can shorten them.
var (
	handoffSettle       = time.Second      // let claude return to its input prompt
	handoffClearTimeout = 20 * time.Second // how long to wait for the cleared session
)

func handoffDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude", "handoffs")
}

func handoffNotePath(cwd string) string {
	return filepath.Join(handoffDir(), strings.ReplaceAll(cwd, "/", "-")+".md")
}

// handoffMarkerPath is the /clear reservation of one tmux pane. It is keyed by
// pane, not directory, so another session in the same directory is not cleared.
func handoffMarkerPath(tmux, pane string) string {
	sock, _, _ := strings.Cut(tmux, ",")
	return filepath.Join(handoffDir(), ".clear", unsafeName.ReplaceAllString(sock+pane, "_"))
}

func envInt(k string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(k)); err == nil && n >= 0 {
		return n
	}
	return def
}

// runHandoff implements the subcommands the skill calls.
func runHandoff(args []string, addr string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: tonberry-king handoff path|reserve|cancel|wait|install-skill [-force]")
	}
	tmux, pane := os.Getenv("TMUX"), os.Getenv("TMUX_PANE")
	switch args[0] {
	case "path":
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		if err := os.MkdirAll(handoffDir(), 0o700); err != nil {
			return err
		}
		fmt.Fprintln(out, handoffNotePath(cwd))
	case "reserve":
		if pane == "" || !serverUp(addr) {
			fmt.Fprintln(out, "manual")
			return nil
		}
		marker := handoffMarkerPath(tmux, pane)
		if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(marker, nil, 0o600); err != nil {
			return err
		}
		fmt.Fprintln(out, "auto")
	case "cancel":
		if err := os.Remove(handoffMarkerPath(tmux, pane)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	case "wait":
		// Grace period before an automatic handoff: Esc interrupts the turn.
		time.Sleep(time.Duration(envInt("HANDOFF_WAIT_SECONDS", 10)) * time.Second)
		fmt.Fprintln(out, "待機終了: 停止依頼がなければ handoff スキルを実行してください")
	case "install-skill":
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		path, err := installHandoffSkill(home, exe, len(args) > 1 && args[1] == "-force")
		if err != nil {
			return err
		}
		fmt.Fprintln(out, path)
	default:
		return fmt.Errorf("unknown handoff command: %s", args[0])
	}
	return nil
}

func serverUp(addr string) bool {
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/api/info", nil)
	if err != nil {
		return false
	}
	req.Header.Set("X-Tonberry-Token", readToken())
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// installHandoffSkill writes the embedded skill to ~/.claude/skills/handoff. It
// never writes through a symlink and keeps a differing file unless force is set.
func installHandoffSkill(home, exe string, force bool) (string, error) {
	dir := filepath.Join(home, ".claude", "skills", "handoff")
	path := filepath.Join(dir, "SKILL.md")
	for _, p := range []string{dir, path} {
		if st, err := os.Lstat(p); err == nil && st.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%s is a symlink; remove it first", p)
		}
	}
	if unsafeName.MatchString(strings.NewReplacer("/", "", ".", "").Replace(exe)) {
		exe = shellQuote(exe)
	}
	text := strings.ReplaceAll(handoffSkill, "{{exe}}", exe)
	if old, err := os.ReadFile(path); err == nil && string(old) != text && !force {
		return "", fmt.Errorf("%s already exists and differs; use -force to overwrite", path)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return path, os.WriteFile(path, []byte(text), 0o644)
}

// takeClearReservation consumes this pane's reservation, if any.
func takeClearReservation() bool {
	pane := os.Getenv("TMUX_PANE")
	return pane != "" && os.Remove(handoffMarkerPath(os.Getenv("TMUX"), pane)) == nil
}

// handoffHookContext returns the text a hook event should add to Claude's
// context ("" for none), and a function to call once it has been written.
func handoffHookContext(p map[string]any) (string, func()) {
	switch str(p["hook_event_name"]) {
	case "SessionStart":
		if str(p["source"]) == "clear" {
			return loadHandoffNote(str(p["cwd"]), time.Now())
		}
	case "UserPromptSubmit":
		return contextWarning(str(p["session_id"]), str(p["transcript_path"])), nil
	}
	return "", nil
}

func loadHandoffNote(cwd string, now time.Time) (string, func()) {
	if cwd == "" {
		return "", nil
	}
	path := handoffNotePath(cwd)
	st, err := os.Stat(path)
	if err != nil || now.Sub(st.ModTime()) > handoffMaxAge {
		return "", nil
	}
	note, err := os.ReadFile(path)
	if err != nil {
		return "", nil
	}
	return "前のセッションからの引き継ぎ資料です(handoff スキルで作成。ファイルは読み込み後に削除済み)。内容を一、二行で要約したら、ユーザーに確認せず「次にやること」の1番から作業を続けてください。資料に「再開前にユーザーに確認」等の指示がある場合や、ユーザーが別の指示をした場合はそちらに従ってください。\n\n" + string(note),
		func() { os.Remove(path) }
}

// contextWarning asks Claude to hand off once the main conversation uses more
// than HANDOFF_THRESHOLD_TOKENS, and again every HANDOFF_STEP_TOKENS.
func contextWarning(session, transcript string) string {
	used := contextTokens(transcript)
	if session == "" || used == 0 || used < envInt("HANDOFF_THRESHOLD_TOKENS", 150000) {
		return ""
	}
	dir := filepath.Join(handoffDir(), ".warned")
	state := filepath.Join(dir, unsafeName.ReplaceAllString(session, "_"))
	b, _ := os.ReadFile(state)
	last, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if last > 0 && used < last+envInt("HANDOFF_STEP_TOKENS", 50000) {
		return ""
	}
	// Without the state the warning would repeat on every prompt.
	if os.MkdirAll(dir, 0o700) != nil || os.WriteFile(state, []byte(strconv.Itoa(used)), 0o600) != nil {
		return ""
	}
	pruneImages(dir, 7*24*time.Hour)

	exe, err := os.Executable()
	if err != nil {
		exe = "tonberry-king"
	}
	exe = shellQuote(exe)
	return fmt.Sprintf("コンテキスト使用量が約 %d トークンに達しています。今のユーザーの依頼を最後まで終えた後、了承を求めずに次の手順で引き継いでください。"+
		"(1)「%d秒後に引き継ぎを開始し、/clear します。止めるには Esc を押してください」と伝える。"+
		"(2) Bash で `%s handoff wait` をフォアグラウンドで実行して待つ。"+
		"(3) 停止依頼がなければ handoff スキルを実行する。"+
		"待機中や引き継ぎ中にユーザーから停止依頼が届いたら中止し、/clear を予約済みなら `%s handoff cancel` で取り消す。"+
		"ユーザーへの質問や確認の返答待ちでターンを終える場合は、今回は引き継ぎをしない。", used, envInt("HANDOFF_WAIT_SECONDS", 10), exe, exe)
}

// contextTokens returns the context size of the last main-agent response.
func contextTokens(transcript string) int {
	lines := tailLines(transcript, 4<<20)
	for i := len(lines) - 1; i >= 0; i-- {
		var rec struct {
			Type        string `json:"type"`
			IsSidechain bool   `json:"isSidechain"`
			Message     struct {
				Usage *struct {
					Input         int `json:"input_tokens"`
					CacheCreation int `json:"cache_creation_input_tokens"`
					CacheRead     int `json:"cache_read_input_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(lines[i], &rec) != nil || rec.Type != "assistant" || rec.IsSidechain || rec.Message.Usage == nil {
			continue
		}
		u := rec.Message.Usage
		if n := u.Input + u.CacheCreation + u.CacheRead; n > 0 {
			return n
		}
	}
	return 0
}

func writeHookContext(out io.Writer, event, text string) error {
	return json.NewEncoder(out).Encode(map[string]any{
		"hookSpecificOutput": map[string]string{"hookEventName": event, "additionalContext": text},
	})
}

// clearedSession finds the session that took over pane after /clear of oldID.
func (s *Store) clearedSession(oldID, sock, pane string, since time.Time) (Session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, x := range s.sessions {
		if id != oldID && x.TmuxPane == pane && x.TmuxSocket == sock && x.Status != StatusEnded && x.StartedAt.After(since) {
			return *x, true
		}
	}
	return Session{}, false
}

// autoClear types /clear into the session's pane after a reserved handoff and,
// once the new session has started, a prompt that makes it pick up the note.
func (c *controller) autoClear(id string, resume bool) {
	time.Sleep(handoffSettle)
	sess, ok := c.store.get(id)
	if !ok || sess.TmuxPane == "" {
		return
	}
	if !sess.TurnEnded || sess.Status == StatusEnded {
		c.logEvent(id, "Handoff", "/clear skipped: the session is working again")
		return
	}
	since := time.Now()
	c.logEvent(id, "Handoff", "/clear")
	if err := sendText(sess, "/clear", true); err != nil {
		c.logEvent(id, "Handoff", "/clear failed: "+err.Error())
		return
	}
	if !resume {
		return
	}
	for time.Since(since) < handoffClearTimeout {
		time.Sleep(100 * time.Millisecond)
		next, ok := c.store.clearedSession(id, sess.TmuxSocket, sess.TmuxPane, since)
		if !ok {
			continue
		}
		time.Sleep(handoffSettle)
		if cur, ok := c.store.get(next.ID); !ok || cur.Status != StatusInput {
			return // the user was faster
		}
		if err := sendText(next, handoffResumePrompt, true); err != nil {
			c.logEvent(next.ID, "Handoff", "resume failed: "+err.Error())
			return
		}
		c.logEvent(next.ID, "Handoff", "resume")
		return
	}
	c.logEvent(id, "Handoff", "no new session after /clear; resume prompt not sent")
}
