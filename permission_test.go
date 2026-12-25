package main

import "testing"

func TestParsePermissionAnswered(t *testing.T) {
	const rule = "────────────\n"
	tests := []struct {
		name, in              string
		answered, interrupted bool
	}{
		{"dialog", rule + " Bash command\n\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n", false, false},
		{"option right below a rule", rule + "❯ 1. Yes\n", false, false},
		{"running", "● Running (2m)\n\n" + rule + "❯\u00a0\n" + rule, true, false},
		{"interrupted", "  ⎿  Interrupted · What should Claude do instead?\n\n" + rule + "❯\u00a0\n" + rule, true, true},
		{"dialog above unsent text", " Do you want to proceed?\n   1. Yes\n   2. No\n\n  Send or clear your message to answer · ctrl+s to stash\n\n" + rule + "❯\u00a01\n" + rule, false, false},
		{"empty", "", false, false},
	}
	for _, tt := range tests {
		a, i := parsePermissionAnswered(tt.in)
		if a != tt.answered || i != tt.interrupted {
			t.Errorf("%s: got %v %v, want %v %v", tt.name, a, i, tt.answered, tt.interrupted)
		}
	}
}
