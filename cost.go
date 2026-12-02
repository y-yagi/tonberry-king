package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Cost is a rough estimate of what a session has spent, computed from the
// usage recorded in its transcript (and its subagents' transcripts) at list
// API prices. Subscription plans are not billed this way, so it is only a guide.
type Cost struct {
	USD            float64  `json:"usd"`
	SubagentUSD    float64  `json:"subagent_usd,omitempty"`
	InputTokens    int64    `json:"input_tokens"`
	OutputTokens   int64    `json:"output_tokens"`
	CacheRead      int64    `json:"cache_read_tokens"`
	CacheWrite     int64    `json:"cache_write_tokens"`
	UnpricedModels []string `json:"unpriced_models,omitempty"`
}

// price is USD per million tokens. Cache writes are 1.25x input (5 minutes)
// and 2x input (1 hour); cache reads differ by model.
type price struct{ in, out, cacheRead float64 }

// modelPrices is matched by prefix, longest first. Update when prices change.
var modelPrices = map[string]price{
	"claude-fable-5-2":  {8, 40, 0.20},
	"claude-mythos-5-2": {8, 40, 0.20},
	"claude-fable-5-1":  {10, 50, 0.25},
	"claude-mythos-5-1": {10, 50, 0.25},
	"claude-fable-5":    {10, 50, 1.00},
	"claude-mythos-5":   {10, 50, 1.00},
	"claude-opus-5-5":   {4, 20, 0.20},
	"claude-opus-5":     {5, 25, 0.50},
	"claude-opus-4-8":   {5, 25, 0.50},
	"claude-opus-4-7":   {5, 25, 0.50},
	"claude-opus-4-6":   {5, 25, 0.50},
	"claude-opus-4-5":   {5, 25, 0.50},
	"claude-opus-4-1":   {15, 75, 1.50},
	"claude-opus-4":     {15, 75, 1.50},
	"claude-sonnet-5-5": {2, 10, 0.10},
	"claude-sonnet-5":   {2, 10, 0.20},
	"claude-sonnet-4":   {3, 15, 0.30},
	"claude-haiku-5-5":  {0.10, 0.50, 0.01},
	"claude-haiku-4-5":  {1, 5, 0.10},
	"claude-3-5-haiku":  {0.80, 4, 0.08},
}

var priceKeys = func() []string {
	keys := make([]string, 0, len(modelPrices))
	for k := range modelPrices {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int { return len(b) - len(a) })
	return keys
}()

const webSearchUSD = 10.0 / 1000 // per search request

func lookupPrice(model string) (price, bool) {
	// Bedrock / Vertex style ids: "us.anthropic.claude-...", "claude-...@2025..."
	if i := strings.Index(model, "claude-"); i > 0 {
		model = model[i:]
	}
	for _, k := range priceKeys {
		if strings.HasPrefix(model, k) {
			return modelPrices[k], true
		}
	}
	return price{}, false
}

// msgUsage is the usage of one API response. A response is written to the
// transcript as several lines (one per content block) carrying the same id.
type msgUsage struct {
	model, speed           string
	in, out, cr, cw5, cw1h int64
	searches               int64
	sub                    bool
}

func (u msgUsage) usd() (float64, bool) {
	p, ok := lookupPrice(u.model)
	if !ok {
		return 0, false
	}
	m := 1.0
	if u.speed == "fast" {
		m = 2 // fast mode is billed at twice the standard rate
	}
	const M = 1e6
	v := m * (float64(u.in)*p.in/M + float64(u.out)*p.out/M + float64(u.cr)*p.cacheRead/M +
		float64(u.cw5)*p.in*1.25/M + float64(u.cw1h)*p.in*2/M)
	return v + float64(u.searches)*webSearchUSD, true
}

type transcriptLine struct {
	Type        string `json:"type"`
	IsSidechain bool   `json:"isSidechain"`
	RequestID   string `json:"requestId"`
	Message     struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Usage *struct {
			Input         int64 `json:"input_tokens"`
			Output        int64 `json:"output_tokens"`
			CacheRead     int64 `json:"cache_read_input_tokens"`
			CacheCreation int64 `json:"cache_creation_input_tokens"`
			Breakdown     *struct {
				M5 int64 `json:"ephemeral_5m_input_tokens"`
				H1 int64 `json:"ephemeral_1h_input_tokens"`
			} `json:"cache_creation"`
			ServerToolUse struct {
				WebSearch int64 `json:"web_search_requests"`
			} `json:"server_tool_use"`
			Speed string `json:"speed"`
		} `json:"usage"`
	} `json:"message"`
}

func parseUsageLine(b []byte, sub bool) (string, msgUsage, bool) {
	if !bytes.Contains(b, []byte(`"usage"`)) {
		return "", msgUsage{}, false
	}
	var l transcriptLine
	if json.Unmarshal(b, &l) != nil || l.Type != "assistant" || l.Message.Usage == nil || l.Message.Model == "" || l.Message.Model == "<synthetic>" {
		return "", msgUsage{}, false
	}
	key := l.Message.ID
	if key == "" {
		key = l.RequestID
	}
	if key == "" {
		return "", msgUsage{}, false
	}
	u := l.Message.Usage
	m := msgUsage{model: l.Message.Model, speed: u.Speed, in: u.Input, out: u.Output, cr: u.CacheRead,
		searches: u.ServerToolUse.WebSearch, sub: sub || l.IsSidechain}
	if bd := u.Breakdown; bd != nil && bd.M5+bd.H1 > 0 {
		m.cw5, m.cw1h = bd.M5, bd.H1
	} else {
		m.cw5 = u.CacheCreation
	}
	return key, m, true
}

type fileCursor struct {
	offset int64
	size   int64
	mtime  time.Time
}

// costTracker reads transcripts incrementally: each file is read from where
// the previous pass stopped, so an unchanged file costs one stat.
type costTracker struct {
	sessions map[string]*sessionUsage
}

type sessionUsage struct {
	files map[string]*fileCursor
	msgs  map[string]msgUsage
}

func newCostTracker() *costTracker { return &costTracker{sessions: map[string]*sessionUsage{}} }

// subagentTranscripts lists the transcripts Claude Code writes for subagents
// next to the main one: <session>.jsonl -> <session>/subagents/*.jsonl.
func subagentTranscripts(main string) []string {
	files, _ := filepath.Glob(filepath.Join(strings.TrimSuffix(main, ".jsonl"), "subagents", "*.jsonl"))
	return files
}

// update reads what is new in the session's transcripts (the current one and
// those from before /clear, each with its subagents). It reports whether
// anything changed.
func (t *costTracker) update(id string, transcripts []string) (Cost, bool) {
	su := t.sessions[id]
	if su == nil {
		su = &sessionUsage{files: map[string]*fileCursor{}, msgs: map[string]msgUsage{}}
		t.sessions[id] = su
	}
	changed := false
	for _, main := range transcripts {
		paths := append([]string{main}, subagentTranscripts(main)...)
		for i, p := range paths {
			cur := su.files[p]
			if cur == nil {
				cur = &fileCursor{}
				su.files[p] = cur
				changed = true // a newly added transcript changes the total even when empty
			}
			if readUsage(p, cur, i > 0, su.msgs) {
				changed = true
			}
		}
	}
	return su.total(), changed
}

func (t *costTracker) forget(keep map[string]bool) {
	for id := range t.sessions {
		if !keep[id] {
			delete(t.sessions, id)
		}
	}
}

func readUsage(path string, cur *fileCursor, sub bool, msgs map[string]msgUsage) bool {
	st, err := os.Stat(path)
	if err != nil {
		return false
	}
	if st.Size() == cur.size && st.ModTime().Equal(cur.mtime) {
		return false
	}
	if st.Size() < cur.offset { // rewritten; start over
		cur.offset = 0
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if _, err := f.Seek(cur.offset, io.SeekStart); err != nil {
		return false
	}
	r := bufio.NewReaderSize(f, 1<<16)
	changed := false
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			break // EOF or a partial last line: read it again next time
		}
		cur.offset += int64(len(line))
		if key, u, ok := parseUsageLine(line, sub); ok {
			// Later lines of the same response carry the final counts.
			if old, seen := msgs[key]; !seen || old != u {
				msgs[key] = u
				changed = true
			}
		}
	}
	cur.size, cur.mtime = st.Size(), st.ModTime()
	return changed
}

func (su *sessionUsage) total() Cost {
	var c Cost
	unpriced := map[string]bool{}
	for _, u := range su.msgs {
		c.InputTokens += u.in
		c.OutputTokens += u.out
		c.CacheRead += u.cr
		c.CacheWrite += u.cw5 + u.cw1h
		v, ok := u.usd()
		if !ok {
			unpriced[u.model] = true
			continue
		}
		c.USD += v
		if u.sub {
			c.SubagentUSD += v
		}
	}
	for m := range unpriced {
		c.UnpricedModels = append(c.UnpricedModels, m)
	}
	slices.Sort(c.UnpricedModels)
	return c
}

// updateCosts refreshes the cost of every session with a transcript. File
// reads happen outside the store lock.
func (s *Store) updateCosts(t *costTracker) {
	type ref struct {
		id    string
		paths []string
	}
	var refs []ref
	keep := map[string]bool{}
	s.mu.Lock()
	for id, x := range s.sessions {
		if x.TranscriptPath != "" {
			paths := append(slices.Clone(x.PrevTranscripts), x.TranscriptPath)
			refs = append(refs, ref{id, paths})
			keep[id] = true
		}
	}
	s.mu.Unlock()
	t.forget(keep)

	type result struct {
		id string
		c  Cost
	}
	var results []result
	for _, r := range refs {
		if c, changed := t.update(r.id, r.paths); changed {
			results = append(results, result{r.id, c})
		}
	}
	if len(results) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range results {
		if sess, ok := s.sessions[r.id]; ok && sess.TranscriptPath != "" {
			c := r.c
			sess.Cost = &c
		}
	}
	s.changedLocked()
}
