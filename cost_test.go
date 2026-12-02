package main

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestCostTracker(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "sess.jsonl")
	// One response split over two lines with the same id, a user line, and a
	// partial line that is not finished yet.
	lines := `{"type":"user","message":{"content":"hi"}}
{"type":"assistant","requestId":"r1","message":{"id":"m1","model":"claude-opus-5-5","usage":{"input_tokens":1000000,"output_tokens":10,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}
{"type":"assistant","requestId":"r1","message":{"id":"m1","model":"claude-opus-5-5","usage":{"input_tokens":1000000,"output_tokens":100000,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}
{"type":"assistant","message":{"id":"m2","model":"claude-opus-5-5","usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":1000000,"cache_creation_input_tokens":2000000,"cache_creation":{"ephemeral_5m_input_tokens":1000000,"ephemeral_1h_input_tokens":1000000}}}}
{"type":"assistant","message":{"id":"m3","model":"<synthetic>","usage":{"input_tokens":5,"output_tokens":5}}}
{"type":"assistant","message":{"id":"m4","model":"claude-opus`
	if err := os.WriteFile(main, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(dir, "sess", "subagents")
	os.MkdirAll(subDir, 0o700)
	sub := `{"type":"assistant","message":{"id":"s1","model":"claude-haiku-4-5-20251001","usage":{"input_tokens":1000000,"output_tokens":0,"speed":"standard"}}}
{"type":"assistant","message":{"id":"s2","model":"some-other-model","usage":{"input_tokens":1,"output_tokens":1}}}
`
	os.WriteFile(filepath.Join(subDir, "agent-a.jsonl"), []byte(sub), 0o600)

	tr := newCostTracker()
	c, changed := tr.update("x", []string{main})
	if !changed {
		t.Fatal("expected a change")
	}
	// m1: 4 + 0.1M*20 = 4 + 2 = 6; m2: 0.2 + 1.25*4 + 2*4 = 13.2; s1: 1
	if want := 20.2; math.Abs(c.USD-want) > 1e-9 {
		t.Fatalf("usd = %v, want %v", c.USD, want)
	}
	if math.Abs(c.SubagentUSD-1) > 1e-9 {
		t.Fatalf("subagent usd = %v, want 1", c.SubagentUSD)
	}
	if len(c.UnpricedModels) != 1 || c.UnpricedModels[0] != "some-other-model" {
		t.Fatalf("unpriced = %v", c.UnpricedModels)
	}

	if _, changed := tr.update("x", []string{main}); changed {
		t.Fatal("unchanged files reported a change")
	}

	// Finish the partial line in fast mode: billed at 2x.
	f, _ := os.OpenFile(main, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`-5-5","usage":{"input_tokens":0,"output_tokens":1000000,"speed":"fast"}}}` + "\n")
	f.Close()
	c, changed = tr.update("x", []string{main})
	if !changed || math.Abs(c.USD-60.2) > 1e-9 {
		t.Fatalf("after append: usd = %v changed = %v, want 60.2", c.USD, changed)
	}
}

func TestLookupPrice(t *testing.T) {
	for model, want := range map[string]float64{
		"claude-opus-5-5":                4,
		"claude-opus-5":                  5,
		"claude-opus-4-1-20250805":       15,
		"us.anthropic.claude-sonnet-5-5": 2,
		"claude-sonnet-4-5-20250929":     3,
	} {
		p, ok := lookupPrice(model)
		if !ok || p.in != want {
			t.Errorf("%s: in = %v ok = %v, want %v", model, p.in, ok, want)
		}
	}
}

// After /clear the session continues under a new transcript; the usage of the
// old transcript must still count.
func TestCostSurvivesClear(t *testing.T) {
	dir := t.TempDir()
	line := func(id string) string {
		return `{"type":"assistant","message":{"id":"` + id + `","model":"claude-opus-5-5","usage":{"input_tokens":1000000,"output_tokens":0}}}` + "\n"
	}
	oldT, newT := filepath.Join(dir, "old.jsonl"), filepath.Join(dir, "new.jsonl")
	os.WriteFile(oldT, []byte(line("a")), 0o600)

	s := newStore(filepath.Join(dir, "sessions.json"))
	tr := newCostTracker()
	ev := func(id, name, transcript string, extra map[string]any) {
		p := map[string]any{"session_id": id, "hook_event_name": name, "transcript_path": transcript, "_pid": float64(99)}
		for k, v := range extra {
			p[k] = v
		}
		s.apply(p)
	}
	ev("old", "SessionStart", oldT, nil)
	s.updateCosts(tr)
	if c := s.sessions["old"].Cost; c == nil || c.USD != 4 {
		t.Fatalf("old cost = %+v, want 4", c)
	}

	ev("old", "SessionEnd", oldT, map[string]any{"reason": "clear"})
	os.WriteFile(newT, nil, 0o600)
	ev("new", "SessionStart", newT, map[string]any{"source": "clear"})
	if c := s.sessions["new"].Cost; c == nil || c.USD != 4 {
		t.Fatalf("cost right after /clear = %+v, want 4", c)
	}
	os.WriteFile(newT, []byte(line("b")), 0o600)
	s.updateCosts(tr)
	if c := s.sessions["new"].Cost; c == nil || c.USD != 8 {
		t.Fatalf("cost after /clear = %+v, want 8", c)
	}

	// A second /clear keeps both earlier transcripts.
	third := filepath.Join(dir, "third.jsonl")
	os.WriteFile(third, []byte(line("c")), 0o600)
	ev("third", "SessionStart", third, map[string]any{"source": "clear"})
	s.updateCosts(tr)
	if c := s.sessions["third"].Cost; c == nil || c.USD != 12 {
		t.Fatalf("cost after second /clear = %+v, want 12", c)
	}
}
