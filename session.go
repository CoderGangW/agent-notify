package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Live session tracking. Lightweight hook events (UserPromptSubmit,
// PreToolUse, PostToolUse, SessionEnd) POST sessionUpdates; Stop and
// Notification enrich the same session with title/branch/model. The
// daemon keeps a small state machine per session id.

// sessionUpdate is what a hook sends to /session.
type sessionUpdate struct {
	SessionID string `json:"session_id"`
	Source    string `json:"source"` // "claude" (default) | "codex"
	CWD       string `json:"cwd"`
	Kind      string `json:"kind"` // prompt | pretool | posttool | idle | waiting | end
	Tool      string `json:"tool"`
	Detail    string `json:"detail"`  // one-line tool_input hint (file, command, …)
	Surface   string `json:"surface"` // Ghostty terminal id, captured daemon-side
	Prompt    string `json:"prompt"`
	Activate  string `json:"activate"`
	Title     string `json:"title"`
	Branch    string `json:"branch"`
	Model     string `json:"model"`
	Mux       muxRef `json:"mux"`
	AtPrompt  bool   `json:"atPrompt"` // waiting: idle at the input box, no dialog open
}

// sessionInfo is the daemon-side state exposed to the window.
type sessionInfo struct {
	ID        string    `json:"id"`
	Source    string    `json:"source"`
	CWD       string    `json:"cwd"`
	Title     string    `json:"title"`  // session title (same chain as events)
	Task      string    `json:"task"`   // current prompt excerpt
	State     string    `json:"state"`  // working | tool | waiting | idle
	Tool      string    `json:"tool"`   // current tool while state == tool
	Detail    string    `json:"detail"` // what the tool is doing, one line
	Surface   string    `json:"-"`      // Ghostty terminal id for exact focus
	Branch    string    `json:"branch"`
	Model     string    `json:"model"`
	Activate  string    `json:"activate"`
	Mux       muxRef    `json:"mux"`
	TurnStart time.Time `json:"turnStart"` // start of the current turn
	LastSeen  time.Time `json:"lastSeen"`
	Hidden    bool      `json:"-"` // excluded from the list by the user
	Prompted  bool      `json:"-"` // TurnStart is a real prompt whose end wasn't counted yet
	AtPrompt  bool      `json:"-"` // turn over, input box open: safe to type into
	Nagged    bool      `json:"-"` // reminded of the current wait
}

func (s *daemonState) applySessionUpdate(u sessionUpdate) {
	if u.SessionID == "" {
		return
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = map[string]*sessionInfo{}
	}
	if u.Kind == "end" {
		delete(s.sessions, u.SessionID)
		delete(s.modelState, u.SessionID)
		return
	}
	info := s.sessions[u.SessionID]
	if info == nil {
		src := u.Source
		if src == "" {
			src = "claude"
		}
		info = &sessionInfo{ID: u.SessionID, Source: src, TurnStart: now}
		s.sessions[u.SessionID] = info
	}
	info.LastSeen = now
	info.Nagged = false
	info.AtPrompt = u.Kind == "idle" || (u.Kind == "waiting" && u.AtPrompt)
	if u.CWD != "" {
		info.CWD = u.CWD
	}
	if u.Activate != "" {
		info.Activate = u.Activate
	}
	if u.Title != "" {
		info.Title = u.Title
		if info.Source == "claude" {
			s.retitleEventsLocked(u.SessionID, u.Title)
		}
	}
	if u.Branch != "" {
		info.Branch = u.Branch
	}
	if u.Model != "" {
		info.Model = u.Model
	}
	if u.Mux.Pane != "" {
		info.Mux = u.Mux
	}
	switch u.Kind {
	case "prompt":
		info.State = "working"
		info.Tool = ""
		info.Detail = ""
		info.TurnStart = now
		info.Prompted = true
		info.Task = condense(u.Prompt, 500)
		info.Hidden = false // a new turn resurfaces a user-hidden session
		if u.Surface != "" {
			info.Surface = u.Surface // a failed capture keeps the last good id
		}
	case "pretool":
		info.State = "tool"
		info.Tool = u.Tool
		info.Detail = u.Detail
	case "posttool":
		info.State = "working"
		info.Tool = ""
		info.Detail = ""
	case "waiting":
		info.State = "waiting"
		info.Tool = ""
		info.Detail = ""
	case "idle":
		info.State = "idle"
		info.Tool = ""
		info.Detail = ""
	}
	if info.AtPrompt && s.modelState[u.SessionID] == modelPending {
		// the hook runs before the input box is back
		time.AfterFunc(1500*time.Millisecond, func() { s.applyPendingModel(u.SessionID) })
	}
}

// sessionListLocked returns active sessions, busiest first; caller holds
// mu. Sessions silent for 2h are evicted (crashed or force-quit CLIs
// never send SessionEnd).
func (s *daemonState) sessionListLocked() []sessionInfo {
	cutoff := time.Now().Add(-2 * time.Hour)
	var out []sessionInfo
	for id, info := range s.sessions {
		if info.LastSeen.Before(cutoff) {
			delete(s.sessions, id)
			continue
		}
		if info.Hidden {
			continue
		}
		out = append(out, *info)
	}
	rank := map[string]int{"tool": 0, "working": 1, "waiting": 2, "idle": 3}
	sort.Slice(out, func(i, j int) bool {
		if rank[out[i].State] != rank[out[j].State] {
			return rank[out[i].State] < rank[out[j].State]
		}
		return out[i].LastSeen.After(out[j].LastSeen)
	})
	return out
}

// retitleEventsLocked gives a Claude session's earlier events its current
// name: a renamed session should read the same in the feed as in the live
// list. Claude only — other agents' event titles are per-turn prompts, not
// a session name. Caller holds mu.
func (s *daemonState) retitleEventsLocked(sid, title string) {
	for i := range s.events {
		if s.events[i].SessionID == sid && evSource(s.events[i]) == "claude" {
			s.events[i].Title = title
		}
	}
}

// titleSeen is what refreshIdleTitles last resolved a session from.
type titleSeen struct {
	path string
	mod  time.Time
}

// titleRefreshLoop picks up renames of idle Claude sessions. Hooks report
// a title only on prompt / turn end, so a /rename made while a session
// waits would otherwise show the old name until its next turn.
func (s *daemonState) titleRefreshLoop() {
	known := map[string]titleSeen{}
	for {
		time.Sleep(10 * time.Second)
		s.refreshIdleTitles(known)
	}
}

// refreshIdleTitles re-resolves idle/waiting Claude sessions whose
// transcript (or custom-title.json) changed since last time. Busy
// sessions are skipped: their transcript changes every second and the
// turn-end hook brings the title anyway.
func (s *daemonState) refreshIdleTitles(known map[string]titleSeen) {
	s.mu.Lock()
	var ids []string
	for id, info := range s.sessions {
		if info.Source == "claude" && (info.State == "idle" || info.State == "waiting") {
			ids = append(ids, id)
		}
	}
	s.mu.Unlock()
	live := map[string]bool{}
	for _, id := range ids {
		live[id] = true
		k := known[id]
		if k.path == "" {
			if k.path = findClaudeTranscript(id); k.path == "" {
				continue
			}
		}
		mod := latestMod(k.path, filepath.Join(strings.TrimSuffix(k.path, ".jsonl"), "custom-title.json"))
		if mod.Equal(k.mod) {
			continue
		}
		k.mod = mod
		known[id] = k
		title, _ := sessionTitle(id, transcriptInfo(k.path))
		if title == "" {
			continue
		}
		s.mu.Lock()
		if info := s.sessions[id]; info != nil && info.Title != title {
			info.Title = title
			s.retitleEventsLocked(id, title)
		}
		s.mu.Unlock()
	}
	for id := range known {
		if !live[id] {
			delete(known, id)
		}
	}
}

// findClaudeTranscript locates a session's transcript under any config dir.
func findClaudeTranscript(sid string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	for _, g := range claudeRootGroups(cleanerRoots(home, os.Getenv)) {
		if m, _ := filepath.Glob(filepath.Join(g[0], "projects", "*", sid+".jsonl")); len(m) > 0 {
			return m[0]
		}
	}
	return ""
}

func latestMod(paths ...string) time.Time {
	var t time.Time
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil && st.ModTime().After(t) {
			t = st.ModTime()
		}
	}
	return t
}
