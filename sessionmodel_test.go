package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestProjectModel(t *testing.T) {
	dir := t.TempDir()
	path := projectSettingsPath(dir)
	if err := setProjectModel(dir, modelPref{}); err != nil || fileExists(path) {
		t.Fatalf("clearing nothing created a file (%v)", err)
	}
	if err := setProjectModel(dir, modelPref{Model: "opus", Effort: "low"}); err != nil {
		t.Fatal(err)
	}
	if p := projectModel(dir); p != (modelPref{"opus", "low"}) {
		t.Fatalf("read back %+v", p)
	}
	// other keys, big numbers and <> survive an edit
	_ = os.WriteFile(path, []byte(`{"permissions":{"allow":["Bash(a <b> && c)"]},"n":12345678901234567890,"model":"opus"}`), 0o600)
	if err := setProjectModel(dir, modelPref{Effort: "high"}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	for _, want := range []string{`Bash(a <b> && c)`, `12345678901234567890`, `"effortLevel": "high"`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("lost %s in %s", want, data)
		}
	}
	if strings.Contains(string(data), "opus") {
		t.Error("model not cleared")
	}
	_ = os.WriteFile(path, []byte(`{broken`), 0o600)
	if err := setProjectModel(dir, modelPref{Model: "opus"}); err == nil {
		t.Error("edited a file that doesn't parse")
	}
	if data, _ := os.ReadFile(path); string(data) != `{broken` {
		t.Error("broken file was overwritten")
	}
}

func TestKeepClaudeDefaults(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real.json")
	link := filepath.Join(root, "settings.json")
	_ = os.WriteFile(real, []byte(`{"model":"opus","modelSettings":{"m":{"effortLevel":"high"}}}`), 0o600)
	if err := os.Symlink(real, link); err != nil {
		t.Skip(err)
	}
	keepClaudeDefaults([]string{root}, func() {
		_ = os.WriteFile(real, []byte(`{"model":"sonnet","effortLevel":"low","modelSettings":{"m":{"effortLevel":"low"}},"theme":"dark"}`), 0o600)
	})
	var got map[string]any
	data, _ := os.ReadFile(link)
	_ = json.Unmarshal(data, &got)
	if got["model"] != "opus" || got["theme"] != "dark" || got["effortLevel"] != nil || !strings.Contains(string(data), "high") {
		t.Fatalf("after: %s", data)
	}
	if st, _ := os.Lstat(link); st.Mode()&os.ModeSymlink == 0 {
		t.Fatal("symlink replaced by a file")
	}
}

func TestSetSessionModels(t *testing.T) {
	tempHome(t)
	s := &daemonState{sessions: map[string]*sessionInfo{
		"busy":  {ID: "busy", Source: "claude", Activate: ghosttyBundle, Surface: "AB-12"},
		"panel": {ID: "panel", Source: "claude", Activate: "com.microsoft.VSCode"},
	}}
	items := []cleanerSession{{SID: "busy", Running: true}, {SID: "panel", Running: true}, {SID: "ended"}}
	p := modelPref{Model: "sonnet", Effort: "low"}
	if later := s.setSessionModels(items, p); later != 1 {
		t.Fatalf("later = %d, want the panel only", later)
	}
	if s.modelState["busy"] != modelPending || s.modelState["panel"] != modelLater || s.modelState["ended"] != "" {
		t.Fatalf("states: %v", s.modelState)
	}
	if got := strings.Join(loadConfig().SessionModels["ended"].flags(), " "); got != "--model sonnet --effort low" {
		t.Fatalf("flags: %s", got)
	}
	s.setSessionModels(items, modelPref{})
	if n := len(loadConfig().SessionModels); n != 0 {
		t.Fatalf("%d choices left after clearing", n)
	}
	if (modelPref{Model: "opus; rm"}).valid() || (modelPref{Effort: "ultra"}).valid() {
		t.Fatal("unknown value accepted")
	}
}

// only a session at its input box may be typed into
func TestAtPrompt(t *testing.T) {
	s := &daemonState{}
	for _, c := range []struct {
		u    sessionUpdate
		want bool
	}{
		{sessionUpdate{Kind: "prompt"}, false},
		{sessionUpdate{Kind: "idle"}, true},
		{sessionUpdate{Kind: "waiting", AtPrompt: true}, true},
		{sessionUpdate{Kind: "waiting"}, false}, // permission dialog
		{sessionUpdate{Kind: "pretool"}, false},
	} {
		c.u.SessionID = "a"
		s.applySessionUpdate(c.u)
		if s.sessions["a"].AtPrompt != c.want {
			t.Errorf("%+v: AtPrompt = %v", c.u, !c.want)
		}
	}
}

func TestLastClaudeModel(t *testing.T) {
	tail := `{"message":{"model":"claude-opus-5-6"}}
{"message":{"model":"claude-sonnet-5-6"}}
{"message":{"model":"<synthetic>","content":"\"model\":\"claude-x\""}}`
	if m := lastClaudeModel([]byte(tail)); m != "claude-sonnet-5-6" {
		t.Fatal(m)
	}
}

func TestHookEventSupported(t *testing.T) {
	if hookEventSupported("StopFailure", "2.0.0") || !hookEventSupported("StopFailure", "2.1.354") || !hookEventSupported("Stop", "2.0.0") {
		t.Fatal("version gate")
	}
}

func TestSettleModels(t *testing.T) {
	home := tempHome(t)
	proj := filepath.Join(home, ".claude", "projects", "-p")
	pids := filepath.Join(home, ".claude", "sessions")
	for _, d := range []string{proj, pids} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	user := `{"type":"user","message":{"content":"say \"model\":\"claude-opus-5-5\""}}` + "\n"
	think := `{"type":"assistant","message":{"id":"m","model":"claude-opus-5-5","content":[{"type":"thinking","signature":"x"}]}}` + "\n"
	text := `{"type":"assistant","message":{"id":"m","model":"claude-opus-5-5","content":[{"type":"text","text":"ok <b> 한글"}]},"requestedModel":"claude-opus-5-5"}` + "\n"
	after := `{"type":"assistant","isSidechain":true,"message":{"model":"claude-haiku-5-5","content":[]}}` + "\n" +
		`{"type":"assistant","message":{"model":"<synthetic>","content":[]}}` + "\n" + `{"type":"last-prompt"}` + "\n"
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	write := func(sid, data string) string {
		p := filepath.Join(proj, sid+".jsonl")
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(p, old, old)
		return p
	}
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
	full := user + think + text + after
	ended, live, bare := write("ended-1", full), write("live", full), write("bare", user+think)
	if err := os.WriteFile(filepath.Join(pids, "1.json"), []byte(`{"pid":`+strconv.Itoa(os.Getpid())+`,"sessionId":"live"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &daemonState{}
	p := modelPref{Model: "haiku", Effort: "low"}
	s.setSessionModels([]cleanerSession{{SID: "ended-1"}, {SID: "live", Running: true}, {SID: "bare"}}, p)
	s.settleModels()

	want := user + think + strings.Replace(text, `"model":"claude-opus-5-5"`, `"model":"`+modelIDs["haiku"]+`"`, 1) + after
	if got := read(ended); got != want {
		t.Fatalf("ended:\n%s\nwant:\n%s", got, want)
	}
	if read(modelBackupPath("ended-1")) != full {
		t.Fatal("backup differs from the original")
	}
	if st, _ := os.Stat(ended); st.ModTime().Sub(old) > time.Second || st.Mode().Perm() != 0o600 && runtime.GOOS != "windows" {
		t.Fatalf("mtime %v mode %v", st.ModTime(), st.Mode())
	}
	if read(live) != full || read(bare) != user+think {
		t.Fatal("touched a running session or a thinking-only reply")
	}
	got := loadConfig().SessionModels
	if got["ended-1"] != (modelPref{Effort: "low"}) || got["live"] != p || got["bare"] != p {
		t.Fatalf("choices left: %v", got)
	}
	// closed: written then
	_ = os.Remove(filepath.Join(pids, "1.json"))
	s.applySessionUpdate(sessionUpdate{SessionID: "live", Kind: "end"})
	s.settleModels()
	if read(live) != want {
		t.Fatal("not written once the session ended")
	}
	if left, _ := filepath.Glob(filepath.Join(proj, "*tmp")); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
	cleanerDelete([]cleanerSession{{SID: "ended-1", Agent: "claude"}}, true, home, nil)
	if _, err := os.Stat(modelBackupPath("ended-1")); err == nil {
		t.Fatal("backup outlives its deleted session")
	}
}

func TestNewestModel(t *testing.T) {
	cleaner.mu.Lock()
	saved := cleaner.cache
	cleaner.cache = map[string]map[string]metaCacheEntry{"claude": {
		"a": {meta: transcriptMeta{model: "claude-opus-9-1"}}, "b": {meta: transcriptMeta{model: "claude-opus-4-8"}},
		"c": {meta: transcriptMeta{model: "claude-sonnet-4-8"}}, "d": {meta: transcriptMeta{model: "claude-opus-x"}},
	}}
	cleaner.mu.Unlock()
	defer func() { cleaner.mu.Lock(); cleaner.cache = saved; cleaner.mu.Unlock() }()
	if m := newestModel("opus"); m != "claude-opus-9-1" {
		t.Fatal(m)
	}
	if m := newestModel("sonnet"); m != modelIDs["sonnet"] {
		t.Fatal(m)
	}
	if m := newestModel("claude-opus-4-8"); m != "claude-opus-4-8" {
		t.Fatal(m)
	}
	if v := strings.Join(modelVersions("opus"), " "); v != "claude-opus-9-1 "+modelIDs["opus"]+" claude-opus-4-8" {
		t.Fatal(v)
	}
}

func TestPickedVersion(t *testing.T) {
	for m, want := range map[string]bool{
		"": true, "opus": true, "claude-opus-5": true, "claude-opus-5-5": true,
		"claude-opus": false, "claude-opus-5-5; rm": false, "claude-opus-5-5\n": false, "gpt-5": false,
	} {
		if (modelPref{Model: m}).valid() != want {
			t.Errorf("valid(%q) = %v", m, !want)
		}
	}
	for _, c := range []struct {
		id, picked string
		want       bool
	}{
		{"claude-opus-5-5", "opus", true}, {"claude-opus-5-5", "claude-opus-5-5", true},
		{"claude-opus-5-5", "claude-opus-5", false}, {"claude-haiku-4-5-20251001", "claude-haiku-4-5", true},
		{"claude-opus-5-5", "sonnet", false},
	} {
		if modelIs(c.id, c.picked) != c.want {
			t.Errorf("modelIs(%s, %s) = %v", c.id, c.picked, !c.want)
		}
	}
}
