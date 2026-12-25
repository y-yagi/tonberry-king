package main

import (
	"strings"
	"time"
)

// No hook fires when a permission dialog is answered: the next one is
// PostToolUse, which arrives only after the tool has finished. So while a
// session waits for permission, its pane is watched for the dialog to close.

// permissionGrace gives the dialog time to be drawn after PermissionRequest.
const permissionGrace = 2 * time.Second

// parsePermissionAnswered reports whether the screen shows the input box, which
// a dialog replaces, and if so whether the turn was interrupted by the answer.
// The input box is a "❯\u00a0" line right below a horizontal rule; the options
// of a dialog use a plain space after "❯". With unsent text in the input box,
// the box stays below the dialog, which then asks to send or clear it first.
func parsePermissionAnswered(screen string) (answered, interrupted bool) {
	lines := strings.Split(screen, "\n")
	for i := len(lines) - 1; i > 0; i-- {
		if !strings.HasPrefix(lines[i], "❯\u00a0") || !strings.HasPrefix(lines[i-1], "───") {
			continue
		}
		// Only the lines just above the input box belong to the latest turn.
		for _, l := range lines[max(0, i-6) : i-1] {
			if strings.Contains(l, "Send or clear your message to answer") {
				return false, false
			}
			if strings.Contains(l, "⎿") && strings.Contains(l, "Interrupted ·") {
				return true, true
			}
		}
		return true, false
	}
	return false, false
}

// checkPermissions moves sessions whose permission dialog has closed out of
// StatusPermission.
func (s *Store) checkPermissions() {
	type paneRef struct {
		id, sock, pane string
		since          time.Time
	}
	var waiting []paneRef
	s.mu.Lock()
	for id, x := range s.sessions {
		if x.Status == StatusPermission && x.TmuxPane != "" && time.Since(x.StatusSince) >= permissionGrace {
			waiting = append(waiting, paneRef{id, x.TmuxSocket, x.TmuxPane, x.StatusSince})
		}
	}
	s.mu.Unlock()

	for _, r := range waiting {
		// Run tmux outside the lock.
		screen, err := tmuxOutput(r.sock, nil, "capture-pane", "-p", "-t", r.pane)
		if err != nil {
			continue
		}
		answered, interrupted := parsePermissionAnswered(screen)
		if !answered {
			continue
		}
		s.mu.Lock()
		// A hook may have changed the state while the pane was captured.
		if sess, ok := s.sessions[r.id]; ok && sess.Status == StatusPermission && sess.StatusSince.Equal(r.since) {
			now := time.Now()
			st := StatusRunning
			switch {
			case interrupted:
				st = StatusInput
				sess.ToolRunning = false
			case sess.TurnEnded && len(sess.Subagents) > 0:
				st = StatusSubagents
			}
			s.setStatus(sess, st, now)
			sess.Message = ""
			sess.UpdatedAt = now
			s.changedLocked()
		}
		s.mu.Unlock()
	}
}
