package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

// rawEntry covers the JSONL line shapes we care about. "summary" lines
// carry a session title (only present after compaction/resume);
// "assistant" lines carry Claude's messages; "user" lines give us the
// first prompt (title fallback, same thing the resume picker shows) and
// the last request (context for the AI summary). Content is either a
// plain string or an array of typed blocks.
type rawEntry struct {
	Type        string    `json:"type"`
	IsMeta      bool      `json:"isMeta"`
	IsSidechain bool      `json:"isSidechain"`
	IsCompact   bool      `json:"isCompactSummary"` // the "continued from a previous conversation" recap
	Summary     string    `json:"summary"`
	GitBranch   string    `json:"gitBranch"`
	Timestamp   time.Time `json:"timestamp"`
	Message     struct {
		Model   string          `json:"model"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		t := strings.TrimSpace(b.Text)
		// Drop injected non-prompt text (system reminders, command XML).
		if b.Type != "text" || t == "" || strings.HasPrefix(t, "<") {
			continue
		}
		parts = append(parts, t)
	}
	return strings.Join(parts, " ")
}

// transcriptDetail is what a transcript gives us for one notification.
type transcriptDetail struct {
	Title         string // derived title: AI title, else summary, else first prompt
	CustomTitle   string // the user's /rename — wins over every derived title
	LastUser      string // most recent user request, for summary context
	LastAssistant string // Claude's final message = its report of the work
	Branch        string // git branch the session was on (last entry wins)
	Model         string // model of the last assistant message
	DurationSec   int64  // wall time from first to last entry
}

func transcriptInfo(path string) transcriptDetail {
	var d transcriptDetail
	if path == "" {
		return d
	}
	const tailSize = 512 * 1024

	f, err := os.Open(path)
	if err != nil {
		return d
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return d
	}
	offset := int64(0)
	if st.Size() > tailSize {
		offset = st.Size() - tailSize
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return d
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return d
	}

	lines := bytes.Split(data, []byte("\n"))
	if offset > 0 && len(lines) > 0 {
		lines = lines[1:] // first line is partial after seeking
	}
	tail := scanLines(lines)
	d.Title = tail.title
	d.LastUser = tail.lastUser
	d.LastAssistant = tail.lastAssistant
	d.Branch = tail.branch
	d.Model = tail.model
	firstTS := tail.firstTS

	firstUser := tail.firstUser
	var head []byte
	if offset > 0 {
		// Titles, the first prompt, and the session start time live at the
		// head of the file.
		firstUser = ""
		if _, err := f.Seek(0, io.SeekStart); err == nil {
			head = make([]byte, 64*1024)
			n, _ := io.ReadFull(f, head)
			head = head[:n]
			headLines := bytes.Split(head, []byte("\n"))
			if len(headLines) > 1 {
				headLines = headLines[:len(headLines)-1] // last line may be partial
			}
			hs := scanLines(headLines)
			if d.Title == "" {
				d.Title = hs.title
			}
			firstUser = hs.firstUser
			firstTS = hs.firstTS
		}
	}
	d.CustomTitle = oneLine(explicitTitle(path, data, head))
	if ai := jsonStr(data, "aiTitle", true); ai != "" {
		d.Title = oneLine(ai)
	} else if ai := jsonStr(head, "aiTitle", true); ai != "" {
		d.Title = oneLine(ai)
	}
	if d.Title == "" {
		d.Title = condense(firstUser, 60)
	}
	if !firstTS.IsZero() && !tail.lastTS.IsZero() && tail.lastTS.After(firstTS) {
		d.DurationSec = int64(tail.lastTS.Sub(firstTS).Seconds())
	}
	return d
}

type scanResult struct {
	title         string
	firstUser     string
	lastUser      string
	lastAssistant string
	branch        string
	model         string
	firstTS       time.Time
	lastTS        time.Time
}

func scanLines(lines [][]byte) scanResult {
	var r scanResult
	for _, line := range lines {
		if len(line) == 0 {
			continue
		}
		var e rawEntry
		if json.Unmarshal(line, &e) != nil || e.IsMeta {
			continue
		}
		if e.GitBranch != "" {
			r.branch = e.GitBranch
		}
		if !e.Timestamp.IsZero() {
			if r.firstTS.IsZero() {
				r.firstTS = e.Timestamp
			}
			r.lastTS = e.Timestamp
		}
		// Sidechain entries are subagent traffic: their content would leak
		// into the title/summary as if the main session said it.
		if e.IsSidechain {
			continue
		}
		switch e.Type {
		case "summary":
			if e.Summary != "" {
				r.title = e.Summary
			}
		case "user":
			if t := contentText(e.Message.Content); t != "" {
				if r.firstUser == "" {
					r.firstUser = t
				}
				r.lastUser = clip(t, 1000)
			}
		case "assistant":
			if t := contentText(e.Message.Content); t != "" {
				r.lastAssistant = clip(t, 4000)
			}
			if e.Message.Model != "" && e.Message.Model != "<synthetic>" {
				r.model = e.Message.Model
			}
		}
	}
	return r
}

// explicitTitle is the user's /rename: the latest customTitle entry in the
// transcript (tail first, then head), else the custom-title.json some
// front ends keep beside it. Notifications and the cleaner both use it,
// so a renamed session reads the same everywhere.
func explicitTitle(path string, tail, head []byte) string {
	if t := jsonStr(tail, "customTitle", true); t != "" {
		return t
	}
	if t := jsonStr(head, "customTitle", true); t != "" {
		return t
	}
	if d, err := os.ReadFile(filepath.Join(strings.TrimSuffix(path, ".jsonl"), "custom-title.json")); err == nil {
		var o struct {
			CustomTitle string `json:"customTitle"`
		}
		_ = json.Unmarshal(d, &o)
		return o.CustomTitle
	}
	return ""
}

// sessionName returns the session's name from a config dir's sessions/
// when the user set it explicitly (nameSource != "derived"; derived names
// are just directory-based like "personal-53"). Every config dir counts:
// a second account (~/.claude-r2) keeps its own pid files.
func sessionName(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	for _, root := range cleanerRoots(home, os.Getenv) {
		dir := filepath.Join(root, "sessions")
		entries, _ := os.ReadDir(dir)
		for _, ent := range entries {
			if !strings.HasSuffix(ent.Name(), ".json") {
				continue
			}
			data, err := os.ReadFile(filepath.Join(dir, ent.Name()))
			if err != nil || len(data) > 64*1024 {
				continue
			}
			var s struct {
				SessionID  string `json:"sessionId"`
				Name       string `json:"name"`
				NameSource string `json:"nameSource"`
			}
			if json.Unmarshal(data, &s) != nil {
				continue
			}
			if s.SessionID == sessionID && s.Name != "" && s.NameSource != "derived" {
				return s.Name
			}
		}
	}
	return ""
}

// sessionTitle is what a Claude session is called, most explicit first:
// the user's /rename, a name set on the session, the VSCode tab title,
// then what the transcript derives. ideBundle is the IDE the title came
// from, for click-to-focus.
func sessionTitle(sessionID string, info transcriptDetail) (title, ideBundle string) {
	title = info.Title
	vs, bundle := vscodeTitle(sessionID)
	if vs != "" {
		title = vs
	}
	if n := sessionName(sessionID); n != "" {
		title = n
	}
	if info.CustomTitle != "" {
		title = info.CustomTitle
	}
	return title, bundle
}

func clip(s string, max int) string {
	r := []rune(s)
	if len(r) > max {
		return string(r[:max])
	}
	return s
}

// condense collapses whitespace/markdown noise into a single notification-
// sized line.
func condense(s string, max int) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			space = true
			continue
		}
		if r == '`' || r == '*' || r == '#' {
			continue
		}
		if space && b.Len() > 0 {
			b.WriteRune(' ')
		}
		space = false
		b.WriteRune(r)
	}
	out := []rune(b.String())
	if len(out) > max {
		return string(out[:max-1]) + "…"
	}
	return string(out)
}
