package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func tempHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := os.MkdirAll(filepath.Join(home, dataDirName), 0o755); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestSilenced(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 1, 2, h, m, 0, 0, time.Local) }
	ev := Event{SessionID: "s1", CWD: "/w/app/sub"}
	for _, c := range []struct {
		name string
		cfg  config
		now  time.Time
		want bool
	}{
		{"plain", config{}, at(12, 0), false},
		{"snoozed", config{SnoozeUntil: at(12, 30).Unix()}, at(12, 0), true},
		{"snooze over", config{SnoozeUntil: at(11, 0).Unix()}, at(12, 0), false},
		{"overnight, late", config{QuietFrom: "22:00", QuietTo: "08:00"}, at(23, 0), true},
		{"overnight, early", config{QuietFrom: "22:00", QuietTo: "08:00"}, at(7, 59), true},
		{"overnight, end", config{QuietFrom: "22:00", QuietTo: "08:00"}, at(8, 0), false},
		{"daytime", config{QuietFrom: "09:00", QuietTo: "18:00"}, at(9, 0), true},
		{"half set", config{QuietFrom: "09:00"}, at(9, 30), false},
		{"session", config{MutedSessions: []string{"s1"}}, at(12, 0), true},
		{"other session", config{MutedSessions: []string{"s2"}}, at(12, 0), false},
		{"project", config{MutedProjects: []string{"/w/app"}}, at(12, 0), true},
		{"sibling project", config{MutedProjects: []string{"/w/ap"}}, at(12, 0), false},
	} {
		if got := c.cfg.silenced(ev, c.now); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if (config{MutedSessions: []string{""}}).silenced(Event{Kind: "limit"}, at(12, 0)) {
		t.Error("an event without a session matched a session mute")
	}
}

func TestLimitCrossings(t *testing.T) {
	reset := time.Date(2026, 1, 2, 15, 0, 0, 0, time.UTC)
	seen := map[string]limitSeen{}
	step := func(pct float64, r time.Time) int {
		return len(limitCrossings([]limitBucket{{Key: "five_hour", Utilization: pct, ResetsAt: r}}, seen))
	}
	for i, c := range []struct {
		pct   float64
		reset time.Time
		want  int
	}{
		{79, reset, 0}, {80, reset, 1}, {85, reset.Add(time.Second), 0}, {96, reset, 1}, {99, reset, 0},
		{82, reset, 0}, {10, reset.Add(5 * time.Hour), 0}, {97, reset.Add(5 * time.Hour), 1},
	} {
		if got := step(c.pct, c.reset); got != c.want {
			t.Errorf("step %d (%v%%): %d alerts, want %d", i, c.pct, got, c.want)
		}
	}
}

func TestNtfy(t *testing.T) {
	tempHome(t)
	var got map[string]any
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		got, path = nil, r.URL.Path
		_ = json.Unmarshal(data, &got)
	}))
	defer srv.Close()
	ev := Event{Kind: "attention", Title: "한글 제목", Message: "secret excerpt"}
	if err := sendNtfy(srv.URL+"/my-topic/", ev, false); err != nil {
		t.Fatal(err)
	}
	if got["topic"] != "my-topic" || path != "/" || !strings.Contains(got["title"].(string), "한글 제목") {
		t.Fatalf("published %v to %q", got, path)
	}
	if strings.Contains(got["message"].(string), "secret") {
		t.Fatal("message text sent without being asked for")
	}
	if _ = sendNtfy(srv.URL+"/my-topic", ev, true); got["message"] != "secret excerpt" {
		t.Fatalf("message = %v", got["message"])
	}
	for _, bad := range []string{"", "ntfy.sh/x", "ftp://ntfy.sh/x", "https://ntfy.sh", "https://ntfy.sh/a b"} {
		if _, _, err := parseNtfyURL(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestNagAndTurn(t *testing.T) {
	tempHome(t)
	s := &daemonState{}
	s.applySessionUpdate(sessionUpdate{SessionID: "a", Kind: "prompt", Prompt: "x"})
	start := s.sessions["a"].TurnStart
	if sec := s.finishTurn("a", start.Add(12*time.Minute)); sec != 720 {
		t.Fatalf("turn took %d s", sec)
	}
	if sec := s.finishTurn("a", start.Add(20*time.Minute)); sec != 0 {
		t.Fatal("one prompt counted twice")
	}
	s.applySessionUpdate(sessionUpdate{SessionID: "a", Kind: "waiting"})
	now := time.Now()
	if n := len(s.nagsDue(now.Add(4*time.Minute), 5*time.Minute)); n != 0 {
		t.Fatal("reminded too early")
	}
	if n := len(s.nagsDue(now.Add(6*time.Minute), 5*time.Minute)); n != 1 {
		t.Fatal("no reminder")
	}
	if n := len(s.nagsDue(now.Add(60*time.Minute), 5*time.Minute)); n != 0 {
		t.Fatal("reminded twice")
	}
	s.applySessionUpdate(sessionUpdate{SessionID: "a", Kind: "waiting"})
	s.events = []Event{{SessionID: "a", Read: true}}
	if n := len(s.nagsDue(now.Add(60*time.Minute), 5*time.Minute)); n != 0 {
		t.Fatal("reminded of an event already read")
	}
}

func TestClaudeEventKind(t *testing.T) {
	for in, want := range map[string]string{
		`{"hook_event_name":"Stop"}`:                             "done",
		`{"hook_event_name":"Notification"}`:                     "attention",
		`{"hook_event_name":"StopFailure","error":"rate_limit"}`: "error",
		`{"hook_event_name":"PostCompact","trigger":"auto"}`:     "context",
		`{"hook_event_name":"PostCompact","trigger":"manual"}`:   "",
	} {
		var h hookInput
		if err := json.Unmarshal([]byte(in), &h); err != nil {
			t.Fatal(err)
		}
		if got := claudeEventKind(h); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

func TestExportStatsCSV(t *testing.T) {
	tempHome(t)
	now := time.Now()
	recordTurn(now, 60)
	recordTurn(now, 120)
	var buf bytes.Buffer
	if err := exportStats(&buf, "--csv"); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	last := lines[len(lines)-1]
	if len(lines) != 31 || !strings.HasPrefix(last, now.Format("2006-01-02")+",") || !strings.HasSuffix(last, ",2,90") {
		t.Fatalf("%d lines, last %q", len(lines), last)
	}
	if exportStats(&buf, "--xml") == nil {
		t.Fatal("unknown format accepted")
	}
}
