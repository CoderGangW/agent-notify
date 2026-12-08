package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Notifications used to ignore /rename (customTitle) and AI titles, and
// only looked for session names in ~/.claude/sessions.
func TestSessionTitleChain(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	sid := "55555555-5555-5555-5555-555555555555"
	dir := filepath.Join(home, ".claude", "projects", "-tmp-x")
	os.MkdirAll(dir, 0o755)
	tr := filepath.Join(dir, sid+".jsonl")
	base := `{"type":"user","message":{"content":"첫 프롬프트"}}
{"type":"summary","summary":"옛 요약"}
{"type":"ai-title","aiTitle":"AI 제목"}
`
	os.WriteFile(tr, []byte(base), 0o644)
	if got, _ := sessionTitle(sid, transcriptInfo(tr)); got != "AI 제목" {
		t.Fatalf("ai title: %q", got)
	}

	os.WriteFile(tr, []byte(base+`{"type":"custom-title","customTitle":"첫 이름"}
{"type":"custom-title","customTitle":"바꾼  이름"}
`), 0o644)
	if got, _ := sessionTitle(sid, transcriptInfo(tr)); got != "바꾼 이름" {
		t.Fatalf("rename must win, latest first: %q", got)
	}

	// a second account's pid file names the session too
	os.WriteFile(tr, []byte(base), 0o644)
	r2 := filepath.Join(home, ".claude-r2")
	os.MkdirAll(filepath.Join(r2, "sessions"), 0o755)
	os.Symlink(filepath.Join(home, ".claude", "projects"), filepath.Join(r2, "projects"))
	os.WriteFile(filepath.Join(r2, "sessions", "1.json"),
		[]byte(`{"sessionId":"`+sid+`","name":"R2 이름","nameSource":"user"}`), 0o644)
	if got, _ := sessionTitle(sid, transcriptInfo(tr)); got != "R2 이름" {
		t.Fatalf("r2 session name: %q", got)
	}
}

// A /rename made while a session waits shows up without a new turn, and
// the session's earlier events take the new name too.
func TestIdleTitleRefresh(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	sid := "66666666-6666-6666-6666-666666666666"
	dir := filepath.Join(home, ".claude", "projects", "-tmp-y")
	os.MkdirAll(dir, 0o755)
	tr := filepath.Join(dir, sid+".jsonl")
	os.WriteFile(tr, []byte(`{"type":"ai-title","aiTitle":"AI 제목"}`+"\n"), 0o644)

	s := &daemonState{
		sessions: map[string]*sessionInfo{sid: {ID: sid, Source: "claude", State: "idle", Title: "옛"}},
		events: []Event{
			{SessionID: sid, Source: "claude", Title: "옛"},
			{SessionID: sid, Source: "codex", Title: "codex 프롬프트"},
		},
	}
	known := map[string]titleSeen{}
	rename := func(name string, bump time.Duration) {
		f, _ := os.OpenFile(tr, os.O_APPEND|os.O_WRONLY, 0)
		f.WriteString(`{"type":"custom-title","customTitle":"` + name + `"}` + "\n")
		f.Close()
		ts := time.Now().Add(bump)
		os.Chtimes(tr, ts, ts) // mtime granularity: make the change visible
	}

	s.refreshIdleTitles(known)
	if s.sessions[sid].Title != "AI 제목" || s.events[0].Title != "AI 제목" {
		t.Fatalf("first pass: %q / %q", s.sessions[sid].Title, s.events[0].Title)
	}
	rename("바꾼 이름", time.Second)
	s.refreshIdleTitles(known)
	if s.sessions[sid].Title != "바꾼 이름" || s.events[0].Title != "바꾼 이름" {
		t.Fatalf("rename: %q / %q", s.sessions[sid].Title, s.events[0].Title)
	}
	if s.events[1].Title != "codex 프롬프트" {
		t.Fatal("other agents' events keep their own titles")
	}

	s.sessions[sid].State = "working" // busy: left to the turn-end hook
	rename("작업 중 이름", 2*time.Second)
	s.refreshIdleTitles(known)
	if s.sessions[sid].Title != "바꾼 이름" {
		t.Fatal("busy session must not be re-read")
	}

	// a hook-reported title renames the feed too
	s.applySessionUpdate(sessionUpdate{SessionID: sid, Kind: "idle", Title: "훅 이름"})
	if s.events[0].Title != "훅 이름" {
		t.Fatalf("hook title: %q", s.events[0].Title)
	}
}
